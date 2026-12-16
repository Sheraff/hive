package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/portable"
)

const (
	// rootMarker marks a folder that Hive made into an output root.
	rootMarker = ".hive-backup-root"
	lockName   = ".lock"
)

// Prepare captures a new generation of the plan p under the output root.
//
// p must be the caller's own plan, freshly built from the installed
// configuration: Hive copies cold shared folders from the original paths
// it names, with portable.Export, as the calling owner. The service
// streams every other archived store and every image through
// remote.Capture, stopping the zones of p.Stops only when allowStop is
// set. Each artifact is written once, then read again offline: its tree
// summary (portable.Verify) or its image (imagearchive.Verify), size and
// checksum. Only artifacts that the plan and the reported release records
// require are accepted, and all of them must be there. recheck receives
// the plan expected after the observed restarts (AfterCapture) and must
// compare it with a fresh one.
//
// Only then is the generation published, by renames on one file system,
// and LATEST pointed at it. Nothing that exists is overwritten or deleted:
// on any failure only the unpublished generation of this run is removed.
func Prepare(ctx context.Context, p Plan, output string, allowStop bool, remote Remote, recheck func(Plan) error) (Result, error) {
	switch {
	case os.Getuid() == 0 || os.Geteuid() == 0:
		return Result{}, errors.New("a backup is prepared by Hive's owner, never as root")
	case remote == nil:
		return Result{}, errors.New("no Hive service to capture from")
	case recheck == nil:
		return Result{}, errors.New("no way to check the plan again before publishing")
	case len(p.Problems) > 0:
		return Result{}, fmt.Errorf("the plan has %d problem(s); resolve them first", len(p.Problems))
	case !hashForm.MatchString(p.ConfigSHA256):
		return Result{}, errors.New("the plan has no configuration digest")
	case len(p.Stops) > 0 && !allowStop:
		return Result{}, fmt.Errorf("this backup stops the apps of %d zone(s); allow it explicitly", len(p.Stops))
	}
	if err := checkPlan(p); err != nil {
		return Result{}, fmt.Errorf("the plan is not valid: %w", err)
	}
	if _, err := required(p, nil); err != nil {
		return Result{}, err
	}
	for _, s := range p.Stores {
		if ownerLocal(s) {
			if err := ownFolder(s.Path); err != nil {
				return Result{}, fmt.Errorf("cannot copy shared folder %s: %w", s.ID, err)
			}
		}
	}
	info, err := buildinfo.Current()
	if err != nil {
		return Result{}, fmt.Errorf("cannot identify this Hive: %w", err)
	}
	root, unlock, err := openOutput(output)
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	gen, err := generationName(root)
	if err != nil {
		return Result{}, err
	}
	stage, err := os.MkdirTemp(root, ".staging-")
	if err != nil {
		return Result{}, err
	}
	m, sum, err := build(ctx, p, allowStop, gen, stage, info, remote, recheck)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return Result{}, discard(stage, err)
	}
	dir, err := install(root, stage, gen)
	if dir == "" {
		return Result{}, discard(stage, err)
	}
	// From here on the generation exists: say so, with its folder.
	r := result(dir, m, sum)
	if err != nil {
		return r, fmt.Errorf("%s is complete, but %s could not be synced to disk, so %s was not moved to it: %w", dir, root, LatestName, err)
	}
	if err := pointLatest(root, gen); err != nil {
		return r, fmt.Errorf("%s is complete, but %s may still name an older generation: %w", dir, LatestName, err)
	}
	return r, nil
}

// build captures into stage, verifies what it received, writes the
// manifest and its checksum, and calls recheck.
func build(ctx context.Context, p Plan, allowStop bool, gen, stage string, info buildinfo.Info, remote Remote, recheck func(Plan) error) (Manifest, string, error) {
	m := Manifest{Schema: Schema, Generation: gen, Created: time.Unix(time.Now().Unix(), 0).UTC(), Hive: info, ConfigSHA256: p.ConfigSHA256, Plan: p}
	if err := os.Mkdir(filepath.Join(stage, dataDir), 0o700); err != nil {
		return m, "", err
	}
	root, err := os.OpenRoot(stage)
	if err != nil {
		return m, "", err
	}
	defer root.Close()
	c := &capture{ctx: ctx, root: root, stores: map[string]Store{}, got: map[string]*Artifact{}}
	for _, s := range p.Stores {
		if archived(s) {
			c.stores[s.ID] = s
		}
	}
	// The service counts the volumes and images it sends; the cold shared
	// folders that this owner copies are reserved here, before any stop.
	need, sizes, err := ownerNeed(ctx, p)
	if err != nil {
		return m, "", fmt.Errorf("cannot size the shared folders, nothing was copied or stopped: %w", err)
	}
	free := available(stage)
	if need >= free {
		return m, "", fmt.Errorf("the shared folders may need %d bytes, but %s has only %d free. Nothing was copied or stopped: free space there, or give an --output on a larger disk", need, filepath.Dir(stage), max(free, 0))
	}
	req := CaptureRequest{Plan: p, AllowStop: allowStop, Available: free - need, SharedBytes: sizes}
	report, err := remote.Capture(ctx, req, c.sink)
	if ferr := c.failure(); err == nil && ferr != nil {
		err = ferr
	}
	if err != nil {
		return m, "", fmt.Errorf("the capture failed, nothing was published: %w", err)
	}
	if err := ValidateReleases(p, report.Releases); err != nil {
		return m, "", fmt.Errorf("the capture reported unusable release records: %w", err)
	}
	m.Releases = report.Releases
	want, err := required(p, report.Releases)
	if err != nil {
		return m, "", err
	}
	for _, id := range slices.Sorted(maps.Keys(c.got)) {
		if _, ok := want[id]; !ok {
			return m, "", fmt.Errorf("the capture sent %s, which the plan and release records do not require", id)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(want)) {
		a := c.got[id]
		if a == nil {
			return m, "", fmt.Errorf("the capture did not send %s", id)
		}
		// Read back what was written, offline and outside any stop.
		back, err := inspect(ctx, root, id, a.Path)
		if err == nil && (back.Size != a.Size || back.SHA256 != a.SHA256) {
			err = errors.New("it changed after it was written")
		}
		if err != nil {
			return m, "", fmt.Errorf("artifact %s is not valid: %w", id, err)
		}
		m.Artifacts = append(m.Artifacts, back)
	}
	if err := ValidateManifest(m); err != nil {
		return m, "", fmt.Errorf("the prepared backup is not consistent: %w", err)
	}
	data, err := canonical(m)
	if err != nil {
		return m, "", err
	}
	sum := sumOf(data)
	if err := writeSynced(filepath.Join(stage, ManifestName), data, 0o400); err != nil {
		return m, "", err
	}
	if err := writeSynced(filepath.Join(stage, ChecksumName), checksumLine(sum), 0o400); err != nil {
		return m, "", err
	}
	// What is published is what Verify reads back. The artifacts were
	// just read in full; their sizes and the layout are checked again.
	back, backSum, err := readManifest(stage)
	if err == nil && backSum != sum {
		err = errors.New("the manifest changed while it was written")
	}
	if err == nil && back.Generation != gen {
		err = errors.New("the manifest names another generation")
	}
	if err == nil {
		err = checkLayout(stage, back)
	}
	for _, a := range back.Artifacts {
		if err != nil {
			break
		}
		var info fs.FileInfo
		if info, err = root.Lstat(a.Path); err == nil && (!info.Mode().IsRegular() || info.Size() != a.Size) {
			err = fmt.Errorf("%s changed after it was verified", a.ID)
		}
	}
	if err == nil {
		err = syncIn(root, dataDir)
	}
	if err == nil {
		err = syncDir(stage)
	}
	if err != nil {
		return m, "", fmt.Errorf("the prepared backup cannot be read back: %w", err)
	}
	// Last: the only change allowed is the observed restart of the apps
	// this capture stopped.
	after, err := AfterCapture(p, report)
	if err == nil {
		err = recheck(after)
	}
	if err != nil {
		return m, "", fmt.Errorf("the plan changed during the capture, nothing was published: %w", err)
	}
	return m, sum, nil
}

// capture receives the artifacts of one run, each once, into the
// generation's data folder.
type capture struct {
	ctx    context.Context
	root   *os.Root
	stores map[string]Store // archived stores by ID

	mu     sync.Mutex
	got    map[string]*Artifact // nil while it is being written
	failed error
}

func (c *capture) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed != nil {
		return c.failed
	}
	for id, a := range c.got {
		if a == nil {
			return fmt.Errorf("%s was still being written", id)
		}
	}
	return nil
}

// sink is the Sink given to the service. A nil produce asks this owner to
// copy a cold shared folder itself, from the path of its own plan.
func (c *capture) sink(id string, produce func(io.Writer) error) error {
	err := c.receive(id, produce)
	if err != nil {
		// Even when the service ignores it, a refusal fails the run.
		c.mu.Lock()
		if c.failed == nil {
			c.failed = fmt.Errorf("%s: %w", id, err)
		}
		c.mu.Unlock()
	}
	return err
}

func (c *capture) receive(id string, produce func(io.Writer) error) (err error) {
	if err := c.ctx.Err(); err != nil {
		return err
	}
	store, isStore := c.stores[id]
	_, isImage := imageOf(id)
	switch {
	case !isStore && !isImage:
		return fmt.Errorf("%q is not an artifact of this plan", id)
	case isStore && ownerLocal(store) && produce != nil:
		return fmt.Errorf("shared folder %s is copied by its owner, not by the service", id)
	case produce == nil && !(isStore && ownerLocal(store)):
		return fmt.Errorf("%s has no data", id)
	}
	c.mu.Lock()
	if _, seen := c.got[id]; seen {
		c.mu.Unlock()
		return fmt.Errorf("%s was already sent", id)
	}
	c.got[id] = nil
	c.mu.Unlock()
	name := artifactPath(id)
	f, err := c.root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	h := sha256.New()
	w := &countWriter{ctx: c.ctx, w: io.MultiWriter(f, h)}
	if produce == nil {
		err = exportFolder(c.ctx, store.Path, w)
	} else {
		err = produce(w)
	}
	if err == nil {
		err = c.ctx.Err()
	}
	if err == nil {
		err = f.Chmod(0o400)
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if w.n == 0 {
		return errors.New("it is empty")
	}
	c.mu.Lock()
	c.got[id] = &Artifact{ID: id, Path: name, Size: w.n, SHA256: hex.EncodeToString(h.Sum(nil))}
	c.mu.Unlock()
	return nil
}

// exportFolder archives an original shared folder as its owner. Tests
// replace it to make an export fail.
var exportFolder = func(ctx context.Context, dir string, w io.Writer) error {
	if err := ownFolder(dir); err != nil {
		return err
	}
	return portable.Export(ctx, dir, true, w)
}

// ownFolder accepts a real folder at a clean absolute path, not a link.
func ownFolder(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return fmt.Errorf("%q is not a clean absolute path", dir)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	return nil
}

// ownerNeed is the space that the archives of the cold shared folders of
// p may take. Only external and disposable folders are never sized.
func ownerNeed(ctx context.Context, p Plan) (int64, map[string]int64, error) {
	var total int64
	sizes := map[string]int64{}
	for _, s := range p.Stores {
		if !ownerLocal(s) {
			continue
		}
		n, err := folderNeed(ctx, s.Path)
		if err != nil {
			return 0, nil, fmt.Errorf("shared folder %s: %w", s.ID, err)
		}
		sizes[s.ID] = n
		total = addSat(total, n)
	}
	return total, sizes, nil
}

// tarBlock is the unit in which an archive grows.
const tarBlock = 512

// folderNeed estimates, from the status of its entries alone, the archive
// that portable.Export writes of dir: it reads no file's data and follows
// no link, stays on dir's file system as the export does, and counts the
// data of a multiply linked file once. Sparse files count at their full
// size, as the archive holds them. A margin covers the folder's growth
// while its apps still run.
func folderNeed(ctx context.Context, dir string) (int64, error) {
	if err := ownFolder(dir); err != nil {
		return 0, err
	}
	var dev uint64
	links := map[[2]uint64]int64{} // a linked file's first archive name, by length
	n := int64(4 * tarBlock)       // the summary and the end of the archive
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("cannot read the status of %s", path)
		}
		if path == dir {
			dev = uint64(st.Dev)
		} else if uint64(st.Dev) != dev {
			return fmt.Errorf("%s is on another file system (a mount point), which a shared folder backup cannot hold", path)
		}
		// "./" + the relative name, and "/" after a folder.
		name := int64(len(path)-len(dir)) + 3
		text, data := name, int64(0)
		switch mode := info.Mode(); {
		case mode&fs.ModeSymlink != 0:
			text += info.Size() // the length of its target
		case mode.IsRegular() && st.Nlink > 1:
			key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
			if first, ok := links[key]; ok {
				text += first
				break
			}
			links[key] = name
			data = info.Size()
		case mode.IsRegular():
			data = info.Size()
		}
		// A header, and an extended header whose records hold the names,
		// the time and Hive's own keys.
		n = addSat(n, addSat(2*tarBlock, roundBlock(addSat(text, tarBlock))))
		n = addSat(n, roundBlock(data))
		return nil
	})
	if err != nil {
		return 0, err
	}
	return addSat(addSat(n, n/16), 1<<20), nil
}

// addSat adds two sizes that are not negative, up to the largest one.
func addSat(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

// roundBlock rounds a size up to whole archive blocks.
func roundBlock(n int64) int64 {
	if n > math.MaxInt64-(tarBlock-1) {
		return math.MaxInt64
	}
	return (n + tarBlock - 1) &^ (tarBlock - 1)
}

type countWriter struct {
	ctx context.Context
	w   io.Writer
	n   int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// available is the space left for the run, for the service's preflight.
func available(dir string) int64 {
	var st syscall.Statfs_t
	if syscall.Statfs(dir, &st) != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

// openOutput makes or accepts the output root and locks it. A folder that
// exists must be the caller's own, private, and either empty or already a
// root: Hive never writes into a folder of other files.
func openOutput(output string) (string, func(), error) {
	if output == "" {
		return "", nil, errors.New("no output folder given")
	}
	root, err := filepath.Abs(output)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(root, 0o700); err != nil {
			return "", nil, fmt.Errorf("cannot make output folder %s: %w", root, err)
		}
		if err := writeSynced(filepath.Join(root, rootMarker), []byte("hive backup root\n"), 0o600); err != nil {
			return "", nil, err
		}
	case err != nil:
		return "", nil, err
	case !info.IsDir():
		return "", nil, fmt.Errorf("output %s is not a folder", root)
	default:
		st, _ := info.Sys().(*syscall.Stat_t)
		// Group-writable is refused too: a user's primary group may be shared.
		if st == nil || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
			return "", nil, fmt.Errorf("output %s must belong to you and be writable only by you", root)
		}
		if marker, err := os.Lstat(filepath.Join(root, rootMarker)); err != nil || !marker.Mode().IsRegular() {
			entries, err := os.ReadDir(root)
			if err != nil {
				return "", nil, err
			}
			if len(entries) > 0 {
				return "", nil, fmt.Errorf("output %s already holds other files; give a new or empty folder, or a Hive backup root", root)
			}
			if err := writeSynced(filepath.Join(root, rootMarker), []byte("hive backup root\n"), 0o600); err != nil {
				return "", nil, err
			}
		}
	}
	lock, err := os.OpenFile(filepath.Join(root, lockName), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return "", nil, fmt.Errorf("another backup is being prepared in %s", root)
	}
	return root, func() { lock.Close() }, nil
}

// generationName picks a new generation name, unused in root. The
// manifest holds it, so it is chosen before the capture.
func generationName(root string) (string, error) {
	for range 8 {
		var random [4]byte
		rand.Read(random[:])
		name := time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(random[:])
		if _, err := os.Lstat(filepath.Join(root, name)); errors.Is(err, fs.ErrNotExist) {
			return name, nil
		}
	}
	return "", errors.New("cannot find an unused generation name")
}

// install gives the staged generation its final name, which no other
// folder can have: the name is reserved before the rename replaces it. It
// returns the generation once it exists, even when syncing it fails.
func install(root, stage, name string) (string, error) {
	gen := filepath.Join(root, name)
	if err := os.Mkdir(gen, 0o700); err != nil {
		return "", err
	}
	// A plain rename(2) replaces the empty folder; os.Rename refuses to.
	if err := syscall.Rename(stage, gen); err != nil {
		os.Remove(gen)
		return "", err
	}
	return gen, syncRoot(root)
}

// syncRoot flushes the output root's entries. Tests make it fail.
var syncRoot = syncDir

func pointLatest(root, name string) error {
	tmp, err := os.CreateTemp(root, ".latest-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(name + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(root, LatestName))
	}
	if err == nil {
		err = syncRoot(root)
	}
	return err
}

func writeSynced(name string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func syncIn(root *os.Root, name string) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// discard removes the unpublished generation of this run, and says so in
// the error when it could not.
func discard(stage string, cause error) error {
	if err := os.RemoveAll(stage); err != nil {
		return fmt.Errorf("%w (the unfinished %s could not be removed: %v)", cause, stage, err)
	}
	return cause
}
