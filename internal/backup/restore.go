package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/portable"
)

// Local is the restoring owner's own reading of the target, independent
// of the generation: the stores of a plan that the caller built from the
// installed configuration. A restore takes the original paths of shared
// folders only from here, never from a manifest.
type Local struct {
	Stores []Store
}

// Restore restores the generation input into the held, empty recovery
// target of the Hive service behind remote.
//
// It verifies the whole generation offline and the receipt of the
// external system at receiptPath against it, and resolves each shared
// folder of the generation to its original path in local: a cold folder,
// which this owner imports itself, must be absent or an empty folder of
// its own, and is never overwritten; a folder the external system
// restored must be there. Only then does it ask the service, which
// requests each artifact once through the Source it is given. A dry run
// asks the service to check, and supplies no artifact.
func Restore(ctx context.Context, input, receiptPath string, dryRun bool, local Local, remote Remote) (RecoveryResult, error) {
	switch {
	case os.Getuid() == 0 || os.Geteuid() == 0:
		return RecoveryResult{}, errors.New("a backup is restored by Hive's owner, never as root")
	case remote == nil:
		return RecoveryResult{}, errors.New("no Hive service to restore into")
	}
	// Only verify may follow LATEST. A restore always names its point,
	// including when the two invocations are a preview and the real import.
	dir, err := filepath.Abs(input)
	if err != nil {
		return RecoveryResult{}, err
	}
	if !generationForm.MatchString(filepath.Base(dir)) {
		return RecoveryResult{}, errors.New("restore needs the exact generation directory, not the output root")
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return RecoveryResult{}, fmt.Errorf("restore needs a real generation directory at %s", dir)
	}
	m, sum, err := verifyGeneration(ctx, dir, filepath.Base(dir))
	if err != nil {
		return RecoveryResult{}, err
	}
	if m.Plan.Scope != (Scope{}) {
		return RecoveryResult{}, errors.New("restore needs a generation of the whole host made with --all")
	}
	r, err := ReadReceipt(receiptPath)
	if err != nil {
		return RecoveryResult{}, err
	}
	if err := ValidateReceipt(m, sum, r); err != nil {
		return RecoveryResult{}, fmt.Errorf("receipt %s does not match %s: %w", receiptPath, dir, err)
	}
	folders, err := destinations(m.Plan, local)
	if err != nil {
		return RecoveryResult{}, err
	}
	if err := ownerSpace(folders, m.Artifacts); err != nil {
		return RecoveryResult{}, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return RecoveryResult{}, err
	}
	defer root.Close()
	src := &source{ctx: ctx, root: root, dryRun: dryRun, folders: folders, artifacts: map[string]Artifact{}, served: map[string]bool{}}
	for _, a := range m.Artifacts {
		src.artifacts[a.ID] = a
	}
	for _, s := range m.Plan.Stores {
		if ownerLocal(s) {
			src.ownerLocal = append(src.ownerLocal, s.ID)
		}
	}
	res, err := remote.Restore(ctx, RestoreRequest{Manifest: m, Receipt: r, DryRun: dryRun}, src.source)
	if err != nil {
		return res, fmt.Errorf("the restore of %s failed%s: %w", m.Generation, src.populated(), err)
	}
	if ferr := src.failure(); ferr != nil {
		return res, fmt.Errorf("the restore of %s failed%s: %w", m.Generation, src.populated(), ferr)
	}
	switch {
	case res.Generation != m.Generation || res.ManifestSHA256 != sum:
		return res, errors.New("the service reports the recovery of another generation")
	case dryRun && res.Phase != "held":
		return res, fmt.Errorf("the service reports recovery phase %q after a dry run, expected held", res.Phase)
	case dryRun:
		return res, nil
	case res.Phase != "ready":
		return res, fmt.Errorf("the service reports recovery phase %q, not ready", res.Phase)
	}
	for _, a := range m.Artifacts {
		if !src.served[a.ID] {
			return res, fmt.Errorf("the service finished without importing %s", a.ID)
		}
	}
	return res, nil
}

// ReadReceipt reads a receipt strictly: one JSON object, only known
// fields, from a small regular file that is not a link.
func ReadReceipt(name string) (Receipt, error) {
	var r Receipt
	if name == "" {
		return r, errors.New("no receipt given")
	}
	data, err := readSmall(name, maxReceipt)
	if err != nil {
		return r, fmt.Errorf("cannot read receipt %s: %w", name, err)
	}
	if err := decodeReceipt(data, &r); err != nil {
		return r, fmt.Errorf("receipt %s is not valid: %w", name, err)
	}
	return r, nil
}

// Unlike manifests, receipts can come from any JSON writer. Allow any
// formatting and key order, but never let two readers select different
// points because of duplicate keys or case-insensitive field matching.
func decodeReceipt(data []byte, r *Receipt) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if tok, err := d.Token(); err != nil || tok != json.Delim('{') {
		return errors.New("expected one receipt object")
	}
	var stored schema2Receipt
	fields := map[string]any{
		"schema": &stored.Schema, "generation": &stored.Generation,
		"manifestSHA256": &stored.ManifestSHA256, "external": &stored.External,
	}
	for d.More() {
		key, err := d.Token()
		if err != nil {
			return err
		}
		name, _ := key.(string)
		if fields[name] == nil {
			return fmt.Errorf("unknown field or repeated key %q", name)
		}
		if err := d.Decode(fields[name]); err != nil {
			return err
		}
		delete(fields, name)
	}
	if _, err := d.Token(); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("data after its end")
	}
	if len(fields) != 0 {
		return fmt.Errorf("missing receipt fields %s", strings.Join(slices.Sorted(maps.Keys(fields)), ", "))
	}
	if stored.External == nil {
		return errors.New("external must be an array of store IDs, empty if there are none")
	}
	*r = Receipt(stored)
	return nil
}

// destinations resolves every shared folder of the generation's plan to
// the original path that local gives the same store, and checks each one:
// a cold folder must be absent (below an existing folder) or an empty
// folder of the caller, writable either way; an external folder must be
// there, and no two folders may overlap. It returns the paths of the
// cold folders, by store ID.
func destinations(p Plan, local Local) (map[string]string, error) {
	mine := map[string]Store{}
	for _, s := range local.Stores {
		if _, twice := mine[s.ID]; twice {
			return nil, fmt.Errorf("the local plan lists store %s twice", s.ID)
		}
		mine[s.ID] = s
	}
	folders := map[string]string{}
	var all []string // every folder that must exist after the restore
	for _, s := range p.Stores {
		if s.Kind != StoreShared || s.Policy == PolicyDisposable {
			continue
		}
		l, ok := mine[s.ID]
		switch {
		case !ok:
			return nil, fmt.Errorf("shared folder %s is not in the installed configuration", s.ID)
		case l.Zone != s.Zone || l.Kind != s.Kind || l.Name != s.Name || l.Policy != s.Policy || l.External != s.External:
			return nil, fmt.Errorf("shared folder %s is declared differently in the installed configuration", s.ID)
		case !filepath.IsAbs(l.Path) || filepath.Clean(l.Path) != l.Path || l.Path == "/":
			return nil, fmt.Errorf("shared folder %s has no clean absolute path in the installed configuration", s.ID)
		case l.Path == config.FoldersDir || strings.HasPrefix(l.Path, config.FoldersDir+"/"):
			return nil, fmt.Errorf("shared folder %s names a Hive view, not an original folder", s.ID)
		}
		// Include the separator when sorting so /a-backup cannot come
		// between /a/ and /a/data/.
		all = append(all, l.Path+"/")
		if s.External {
			if info, err := os.Lstat(l.Path); err != nil || !info.IsDir() {
				return nil, fmt.Errorf("shared folder %s at %s was not restored by the external system", s.ID, l.Path)
			}
			continue
		}
		if err := freshFolder(l.Path); err != nil {
			return nil, fmt.Errorf("cannot restore shared folder %s: %w", s.ID, err)
		}
		folders[s.ID] = l.Path
	}
	// One import must never land in the folder of another, nor in a
	// folder that the external system restored.
	slices.Sort(all)
	for i := 1; i < len(all); i++ {
		if strings.HasPrefix(all[i], all[i-1]) {
			return nil, fmt.Errorf("shared folders %s and %s overlap", all[i-1], all[i])
		}
	}
	return folders, nil
}

// freshFolder accepts an absent folder in a real folder of the caller's
// that they can write into, or an empty real folder of the caller's that
// they can write into. It checks access without changing anything.
func freshFolder(dir string) error {
	parent := filepath.Dir(dir)
	if path, err := filepath.EvalSymlinks(parent); err != nil || path != parent {
		return fmt.Errorf("the parent of %s is missing or reached through a link", dir)
	}
	if info, err := os.Lstat(parent); err != nil || !info.IsDir() {
		return fmt.Errorf("the parent of %s is not a folder", dir)
	}
	info, err := os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if err := canWrite(parent); err != nil {
			return fmt.Errorf("cannot make %s: %w", dir, err)
		}
		return nil
	}
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.IsDir() || !ok || int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("%s exists and is not a folder of yours", dir)
	}
	if err := canWrite(dir); err != nil {
		return fmt.Errorf("cannot restore into %s: %w", dir, err)
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	if names, err := f.Readdirnames(1); len(names) > 0 {
		return fmt.Errorf("%s is not empty; a restore never overwrites a folder", dir)
	} else if err != nil && err != io.EOF {
		return err
	}
	return nil
}

// canWrite asks the kernel, without writing, whether dir can be listed,
// searched and written: it fails on a folder of other permissions and on
// a read-only file system. access(2) checks the real user, so it must be
// the effective one.
func canWrite(dir string) error {
	const rwx = 4 | 2 | 1 // R_OK | W_OK | X_OK
	if os.Getuid() != os.Geteuid() {
		return errors.New("a restore runs as its owner, not set-user-ID")
	}
	if err := syscall.Access(dir, rwx); err != nil {
		return fmt.Errorf("%s is not writable by you: %w", dir, err)
	}
	return nil
}

// ownerSpace refuses a restore whose cold shared folders cannot fit: it
// adds up, by file system, what the archives of the folders that this
// owner imports may take once extracted, and compares it to the space
// that file system has left for the caller. Each folder counts on the
// file system of its configured destination, or of its parent while it
// is absent, never of a path in the manifest. External and disposable
// folders are not in folders and are never counted.
func ownerSpace(folders map[string]string, artifacts []Artifact) error {
	type disk struct {
		probe string
		need  int64
		free  int64
		ids   []string
	}
	byID := map[string]Artifact{}
	for _, a := range artifacts {
		byID[a.ID] = a
	}
	disks := map[uint64]*disk{}
	for _, id := range slices.Sorted(maps.Keys(folders)) {
		a, ok := byID[id]
		if !ok || a.Tree == nil {
			return fmt.Errorf("shared folder %s has no archive in this generation", id)
		}
		probe := folders[id]
		if _, err := os.Lstat(probe); errors.Is(err, os.ErrNotExist) {
			probe = filepath.Dir(probe)
		}
		dev, free, bsize, err := fileSystem(probe)
		if err != nil {
			return fmt.Errorf("cannot size the file system of %s: %w", probe, err)
		}
		d := disks[dev]
		if d == nil {
			d = &disk{probe: probe, free: free}
			disks[dev] = d
		}
		d.need = addSat(d.need, extractNeed(a, bsize))
		d.ids = append(d.ids, id)
	}
	for _, dev := range slices.Sorted(maps.Keys(disks)) {
		d := disks[dev]
		if d.need >= d.free {
			return fmt.Errorf("shared folders %s may need %d bytes, but the file system of %s has only %d free. Nothing was restored: free space there first", strings.Join(d.ids, ", "), d.need, d.probe, max(d.free, 0))
		}
	}
	return nil
}

// CheckZoneSpace checks the file system of the zone homes, which may
// share a disk with the owner's cold folders. The service supplies its
// configured stores and the zones that need each image. No path in an
// artifact or the owner's request is used to probe the machine.
func CheckZoneSpace(homes string, stores []Store, artifacts map[string]Artifact, images map[string][]string) error {
	probe := func(dir string) string {
		if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
			return filepath.Dir(dir)
		}
		return dir
	}
	dev, free, block, err := fileSystem(probe(homes))
	if err != nil {
		return fmt.Errorf("cannot measure free space for the zone homes: %w", err)
	}
	var need, scratch int64
	for _, st := range stores {
		if !archived(st) {
			continue
		}
		if ownerLocal(st) {
			d, _, _, err := fileSystem(probe(st.Path))
			if err != nil {
				return fmt.Errorf("cannot check the disk of %s: %w", st.ID, err)
			}
			if d != dev {
				continue // the owner checked this disk separately
			}
		}
		a := artifacts[st.ID]
		if a.Tree == nil {
			return fmt.Errorf("missing archive of %s", st.ID)
		}
		need = addSat(need, extractNeed(a, block))
	}
	// Each zone has its own image store. One image at a time loads in
	// all its zones concurrently, with one temporary copy per zone.
	for image, zones := range images {
		size := artifacts[ImageKey(image)].Size
		if size <= 0 {
			return errors.New("missing image archive")
		}
		copies := mulSat(size, int64(len(zones)))
		need = addSat(need, copies)
		scratch = max(scratch, copies)
	}
	need = addSat(addSat(need, scratch), 64<<20)
	if need >= free {
		return fmt.Errorf("restoring volumes, images and shared folders on the zone disk may need %d bytes, but only %d are free", need, free)
	}
	return nil
}

// extractNeed is what the archive a may take once extracted: at least
// the archive itself, and at least the content of its files with a block
// for each entry, plus a margin.
func extractNeed(a Artifact, bsize int64) int64 {
	n := addSat(max(a.Tree.Bytes, 0), mulSat(int64(max(a.Tree.Entries, 0)), max(bsize, tarBlock)))
	n = max(n, a.Size)
	return addSat(addSat(n, n/16), 1<<20)
}

// fileSystem returns the device of path, and the space and block size of
// its file system, as statfs gives them to an unprivileged caller. Tests
// replace it.
var fileSystem = func(path string) (dev uint64, free, bsize int64, err error) {
	var st syscall.Stat_t
	if err := syscall.Stat(path, &st); err != nil {
		return 0, 0, 0, err
	}
	var fs syscall.Statfs_t
	if err := syscall.Statfs(path, &fs); err != nil {
		return 0, 0, 0, err
	}
	bsize = int64(fs.Bsize)
	if bsize <= 0 || fs.Bavail > math.MaxInt64 {
		return 0, 0, 0, errors.New("statfs reports no usable sizes")
	}
	return uint64(st.Dev), mulSat(int64(fs.Bavail), bsize), bsize, nil
}

// mulSat multiplies two sizes that are not negative, up to the largest one.
func mulSat(a, b int64) int64 {
	if a != 0 && b > math.MaxInt64/a {
		return math.MaxInt64
	}
	return a * b
}

// source supplies the verified artifacts of one generation, each once.
type source struct {
	ctx        context.Context
	root       *os.Root
	dryRun     bool
	folders    map[string]string
	artifacts  map[string]Artifact
	ownerLocal []string

	mu       sync.Mutex
	served   map[string]bool
	imported []string // shared folders this owner wrote into
	failed   error
}

func (s *source) failure() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.failed
}

func (s *source) populated() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.imported) == 0 {
		return ""
	}
	return " after writing into " + strings.Join(s.imported, ", ") + ", which Hive does not undo"
}

// source is the Source given to the service. A nil consume asks this
// owner to restore a cold shared folder into its original path.
func (s *source) source(id string, consume func(io.Reader) error) error {
	err := s.supply(id, consume)
	if err != nil {
		// Even when the service ignores it, a refusal fails the restore.
		s.mu.Lock()
		if s.failed == nil {
			s.failed = fmt.Errorf("%s: %w", id, err)
		}
		s.mu.Unlock()
	}
	return err
}

func (s *source) supply(id string, consume func(io.Reader) error) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	a, ok := s.artifacts[id]
	dest, local := s.folders[id]
	switch {
	case s.dryRun:
		return errors.New("a dry run reads no artifact")
	case !ok:
		return fmt.Errorf("%q is not an artifact of this generation", id)
	case local && consume != nil:
		return fmt.Errorf("shared folder %s is restored by its owner, not by the service", id)
	case !local && consume == nil:
		if slices.Contains(s.ownerLocal, id) {
			return fmt.Errorf("shared folder %s has no checked destination", id)
		}
		return fmt.Errorf("%s is restored by the service", id)
	}
	s.mu.Lock()
	if s.served[id] {
		s.mu.Unlock()
		return fmt.Errorf("%s was already supplied; an import is never retried", id)
	}
	s.served[id] = true
	s.mu.Unlock()
	f, size, err := openArtifact(s.root, a.Path)
	if err != nil {
		return err
	}
	defer f.Close()
	if size != a.Size {
		return errors.New("its size changed since it was verified")
	}
	r := &checked{r: ctxReader{s.ctx, f}, h: sha256.New(), want: a}
	if !local {
		if err := consume(r); err != nil {
			return err
		}
		// Whatever the consumer left unread is still checked.
		if _, err := io.Copy(io.Discard, r); err != nil {
			return err
		}
		return r.err
	}
	if err := freshFolder(dest); err != nil {
		return err
	}
	err = os.Mkdir(dest, 0o700)
	made := err == nil
	if err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	s.mu.Lock()
	s.imported = append(s.imported, dest)
	s.mu.Unlock()
	// The import syncs what it writes inside; the new folder's own name
	// is in its parent.
	if made {
		if err := syncParent(filepath.Dir(dest)); err != nil {
			return fmt.Errorf("cannot sync %s: %w", filepath.Dir(dest), err)
		}
	}
	if err := importFolder(s.ctx, dest, r); err != nil {
		return err
	}
	if _, err := io.Copy(io.Discard, r); err != nil {
		return err
	}
	return r.err
}

// syncParent flushes the folder that holds a new shared folder. Tests
// replace it.
var syncParent = syncDir

// importFolder restores an original shared folder as its owner. Tests
// replace it.
var importFolder = func(ctx context.Context, dir string, r io.Reader) error {
	return portable.Import(ctx, dir, true, r)
}

// checked reads an artifact and ends with an error, not io.EOF, when its
// bytes are not the verified ones, so that a consumer fails before it
// commits what it read.
type checked struct {
	r    io.Reader
	h    hash.Hash
	n    int64
	want Artifact
	err  error
}

func (c *checked) Read(p []byte) (int, error) {
	if c.err != nil {
		return 0, c.err
	}
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	c.n += int64(n)
	switch {
	case c.n > c.want.Size:
		c.err = errors.New("it grew since it was verified")
	case err == io.EOF && (c.n != c.want.Size || hex.EncodeToString(c.h.Sum(nil)) != c.want.SHA256):
		c.err = errors.New("it changed since it was verified")
	}
	if c.err != nil {
		return n, c.err
	}
	return n, err
}
