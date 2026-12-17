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
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/imagearchive"
	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
)

const (
	// ManifestName is the file that describes a generation, at its top.
	ManifestName = "manifest.json"
	// ChecksumName holds the manifest's SHA-256, as sha256sum writes it,
	// so that tools without Hive can check it: sha256sum -c manifest.sha256.
	ChecksumName = "manifest.sha256"
	// LatestName, in an output root, names its newest generation.
	LatestName = "LATEST"
	// Schema is the version of the manifest and of the receipt that this
	// Hive writes and reads. No other version is read.
	Schema = 2

	dataDir      = "data"
	maxManifest  = 32 << 20
	maxReceipt   = 1 << 20
	maxArtifacts = 10_000
)

var (
	generationForm = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$`)
	checksumForm   = regexp.MustCompile(`^([0-9a-f]{64})  ` + regexp.QuoteMeta(ManifestName) + "\n$")
	hashForm       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// verifyImage checks an image archive passively. Tests replace it, since
// they cannot make a real image archive.
var verifyImage = imagearchive.Verify

// Result describes a verified generation. Directory is its exact path:
// pin it, rather than the output root, to keep consuming the same one.
// External lists the store IDs that the external backup system captures
// itself; a receipt for this generation must list exactly these.
type Result struct {
	// Timings belong to this preparation attempt, never to the saved
	// generation. The CLI reports them alongside success or failure.
	Timings        *Timings   `json:"-"`
	Directory      string     `json:"directory"`
	Generation     string     `json:"generation"`
	Created        time.Time  `json:"created"`
	ManifestSHA256 string     `json:"manifestSHA256"`
	ConfigSHA256   string     `json:"configSHA256"`
	Scope          Scope      `json:"scope"`
	Files          int        `json:"files"`
	Bytes          int64      `json:"bytes"`
	Artifacts      []Artifact `json:"artifacts"`
	External       []string   `json:"external"`
}

// ManifestSum is the canonical checksum of a manifest: the SHA-256 of
// its stored form (schema2.go) followed by exactly one line feed, which is
// also the exact content of a generation's manifest.json.
func ManifestSum(m Manifest) (string, error) {
	data, err := canonical(m)
	if err != nil {
		return "", err
	}
	return sumOf(data), nil
}

func canonical(m Manifest) ([]byte, error) {
	data, err := json.Marshal(toSchema2(m))
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func sumOf(data []byte) string {
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:])
}

// artifactPath is the only place where an artifact may be in a
// generation. It derives from the ID alone, so that no manifest can name
// another file, and holds nothing of the ID itself.
func artifactPath(id string) string {
	return dataDir + "/" + sumOf([]byte(id)) + ".tar"
}

// archived says that a store has an artifact in the generation: it is
// neither left out (disposable) nor captured by the external system.
func archived(s Store) bool { return s.Policy != PolicyDisposable && !s.External }

// ownerLocal says that the owner's client archives and restores the store
// itself, from and to its original folder: a cold shared folder, which no
// zone may read.
func ownerLocal(s Store) bool { return archived(s) && s.Kind == StoreShared }

// imageOf returns the image ID of an image artifact ID.
func imageOf(id string) (string, bool) {
	image, ok := strings.CutPrefix(id, ImageKey(""))
	return image, ok && recovery.ValidImageID(image)
}

// required lists every artifact a generation of this plan and these
// release records must hold, and only those: one per archived store, by
// its ID, and one per image that an app runs or that a record promises
// (current and previous), by ImageKey. The value says whether it is a store.
func required(p Plan, releases []recovery.Record) (map[string]bool, error) {
	want := map[string]bool{}
	for _, s := range p.Stores {
		if archived(s) {
			want[s.ID] = true
		}
	}
	for _, a := range p.Apps {
		if !recovery.ValidImageID(a.ImageID) {
			return nil, fmt.Errorf("%s/%s has no valid image ID; every image is archived", a.Zone, a.Name)
		}
		want[ImageKey(a.ImageID)] = false
	}
	for _, r := range releases {
		for _, image := range []string{r.Current, r.Previous} {
			if image != "" {
				want[ImageKey(image)] = false
			}
		}
	}
	return want, nil
}

// externalIDs are the sorted store IDs the external system captures.
func externalIDs(p Plan) []string {
	ids := []string{}
	for _, s := range p.Stores {
		if s.External && s.Policy != PolicyDisposable {
			ids = append(ids, s.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// ValidateManifest checks a manifest on its own, without reading any
// artifact: schema, plan, stops, release records and that its artifacts
// are exactly those the plan and records require, each at its one path.
func ValidateManifest(m Manifest) error {
	switch {
	case m.Schema != Schema:
		return fmt.Errorf("schema %d is not the one this Hive reads (%d); earlier backups cannot be restored by this Hive", m.Schema, Schema)
	case !generationForm.MatchString(m.Generation):
		return errors.New("it does not name a valid generation")
	case m.Created.IsZero() || m.Created.Nanosecond() != 0 || m.Created.Location() != time.UTC:
		return errors.New("its creation time is missing or not whole UTC seconds")
	case !hashForm.MatchString(m.Hive.SHA256):
		return errors.New("it does not identify the Hive that made it")
	case !hashForm.MatchString(m.ConfigSHA256) || m.Plan.ConfigSHA256 != m.ConfigSHA256:
		return errors.New("its configuration digest is missing or differs from its plan's")
	case len(m.Plan.Problems) > 0:
		return errors.New("its plan had problems")
	case len(m.Artifacts) > maxArtifacts:
		return fmt.Errorf("more than %d artifacts", maxArtifacts)
	}
	if err := checkPlan(m.Plan); err != nil {
		return err
	}
	if err := ValidateReleases(m.Plan, m.Releases); err != nil {
		return err
	}
	want, err := required(m.Plan, m.Releases)
	if err != nil {
		return err
	}
	for i, a := range m.Artifacts {
		store, ok := want[a.ID]
		switch {
		case i > 0 && a.ID <= m.Artifacts[i-1].ID:
			return fmt.Errorf("artifact %q is unsorted or repeated", a.ID)
		case !ok:
			return fmt.Errorf("artifact %q is not required by the plan or the release records", a.ID)
		case a.Path != artifactPath(a.ID):
			return fmt.Errorf("artifact %q is not at its path %s", a.ID, artifactPath(a.ID))
		case a.Size <= 0 || !hashForm.MatchString(a.SHA256):
			return fmt.Errorf("artifact %q has an invalid size or checksum", a.ID)
		case store && a.Tree == nil:
			return fmt.Errorf("store artifact %q has no tree summary", a.ID)
		case !store && a.Tree != nil:
			return fmt.Errorf("image artifact %q has a tree summary", a.ID)
		case store && (a.Tree.Entries < 1 || a.Tree.Bytes < 0 || a.Tree.UID < 0 || a.Tree.GID < 0 || !hashForm.MatchString(a.Tree.SHA256)):
			return fmt.Errorf("store artifact %q has an invalid tree summary", a.ID)
		}
		delete(want, a.ID)
	}
	if missing := slices.Sorted(maps.Keys(want)); len(missing) > 0 {
		return fmt.Errorf("no artifact for %s", strings.Join(missing, ", "))
	}
	return nil
}

// checkPlan checks what a generation relies on in its plan: valid stores,
// unique apps and stops that name only the plan's own apps.
func checkPlan(p Plan) error {
	if err := ValidateStores(p); err != nil {
		return fmt.Errorf("its stores are not valid: %w", err)
	}
	ids := map[string]bool{}
	for _, s := range p.Stores {
		if ids[s.ID] {
			return fmt.Errorf("store %q is repeated", s.ID)
		}
		ids[s.ID] = true
		switch s.Policy {
		case PolicyCold, PolicyFiles, PolicyDisposable:
		default:
			return fmt.Errorf("store %q has policy %q", s.ID, s.Policy)
		}
	}
	apps := map[string]bool{}
	for _, a := range p.Apps {
		k := a.Zone + "/" + a.Name
		if !zone.ValidName(a.Zone) || !zone.ValidName(a.Name) || apps[k] {
			return fmt.Errorf("app %q is invalid or repeated", k)
		}
		apps[k] = true
	}
	zones := map[string]bool{}
	for _, s := range p.Stops {
		if !zone.ValidName(s.Zone) || zones[s.Zone] || len(s.Apps) == 0 {
			return fmt.Errorf("the stop of zone %q is invalid, empty or repeated", s.Zone)
		}
		zones[s.Zone] = true
		seen := map[string]bool{}
		for _, name := range s.Apps {
			if !apps[s.Zone+"/"+name] || seen[name] {
				return fmt.Errorf("the stop of zone %s names %q, which is not one of its planned apps or is repeated", s.Zone, name)
			}
			seen[name] = true
		}
	}
	return nil
}

// ValidateReleases checks both the live records before stopping a zone
// and the records carried by a generation. Each verified release needs
// one settled record matching its source or its exact, unretired pin.
func ValidateReleases(p Plan, releases []recovery.Record) error {
	seen := map[string]bool{}
	for _, r := range releases {
		k := r.Zone + "/" + r.App
		i := slices.IndexFunc(p.Apps, func(a App) bool { return a.Zone == r.Zone && a.Name == r.App })
		var a App
		if i >= 0 {
			a = p.Apps[i]
		}
		switch {
		case r.Check(r.Key) != nil:
			return fmt.Errorf("the release record of %s is not valid", k)
		case r.Pending != "" || r.Attempt != "" || r.RollingBack:
			return fmt.Errorf("the release of %s is changing; back up after it settles", k)
		case r.Current == "":
			return fmt.Errorf("the release record of %s has no current image", k)
		case i < 0:
			return fmt.Errorf("the release record of %s is not one of the planned apps", k)
		case a.ReleaseDigest == "":
			return fmt.Errorf("%s has a release record, but the plan does not manage it", k)
		case a.ZoneUID != r.UID:
			return fmt.Errorf("the release record of %s belongs to another zone user", k)
		case (r.Source != a.Image && r.Pin() != a.Image) || recovery.ValidLocalSource(r.Source) != a.LocalImage:
			return fmt.Errorf("the release record of %s follows another source than the plan", k)
		case r.Current != a.ImageID || r.CurrentDigest != a.ReleaseDigest:
			return fmt.Errorf("the release record of %s is not the running release of the plan", k)
		case r.Previous != a.PreviousImageID:
			return fmt.Errorf("the release record of %s has a different rollback image from the plan", k)
		case seen[k]:
			return fmt.Errorf("%s has more than one release record", k)
		}
		seen[k] = true
	}
	for _, a := range p.Apps {
		if (a.ReleaseDigest != "" || a.PreviousImageID != "") && !seen[a.Zone+"/"+a.Name] {
			return fmt.Errorf("the managed app %s/%s has no release record", a.Zone, a.Name)
		}
	}
	return nil
}

// ValidateReceipt checks the external system's receipt against the
// manifest and its checksum sum: same schema, generation and manifest, and
// exactly the external stores of the plan, each once.
func ValidateReceipt(m Manifest, sum string, r Receipt) error {
	canon, err := ManifestSum(m)
	switch {
	case err != nil:
		return err
	case !hashForm.MatchString(sum) || canon != sum:
		return errors.New("the manifest checksum is not the manifest's")
	case r.Schema != Schema:
		return fmt.Errorf("the receipt has schema %d, not %d", r.Schema, Schema)
	case r.Generation != m.Generation:
		return fmt.Errorf("the receipt is for generation %q, not %s", r.Generation, m.Generation)
	case r.ManifestSHA256 != sum:
		return errors.New("the receipt is for another manifest of this generation")
	}
	want := externalIDs(m.Plan)
	got := slices.Clone(r.External)
	slices.Sort(got)
	for i := 1; i < len(got); i++ {
		if got[i] == got[i-1] {
			return fmt.Errorf("the receipt lists %q twice", got[i])
		}
	}
	for _, id := range want {
		if _, found := slices.BinarySearch(got, id); !found {
			return fmt.Errorf("the receipt does not confirm that the external input %q was restored", id)
		}
	}
	for _, id := range got {
		if _, found := slices.BinarySearch(want, id); !found {
			return fmt.Errorf("the receipt lists %q, which is not an external input of this generation", id)
		}
	}
	return nil
}

// Verify checks a generation, or the latest one of an output root,
// against its manifest, offline: every artifact is there, whole, the
// same tree or image, and nothing else is. It changes nothing and runs
// nothing from the backup or the configuration.
func Verify(ctx context.Context, input string) (Result, error) {
	dir, err := locate(input)
	if err != nil {
		return Result{}, err
	}
	m, sum, err := verifyGeneration(ctx, dir, filepath.Base(dir))
	if err != nil {
		return Result{}, err
	}
	return result(dir, m, sum), nil
}

// locate resolves input to a generation folder, following an output
// root's LATEST to one of its own generations.
func locate(input string) (string, error) {
	if input == "" {
		return "", errors.New("no backup folder given")
	}
	dir, err := filepath.Abs(input)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return "", fmt.Errorf("cannot open backup %s: %w", input, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ManifestName)); errors.Is(err, fs.ErrNotExist) {
		return latest(dir)
	}
	return dir, nil
}

// verifyGeneration reads and checks dir, which must be named name, in
// full: manifest, layout, then every artifact's bytes, tree or image.
func verifyGeneration(ctx context.Context, dir, name string) (Manifest, string, error) {
	m, sum, err := readManifest(dir)
	if err != nil {
		return m, "", err
	}
	if m.Generation != name {
		return m, "", fmt.Errorf("backup %s holds generation %s: a generation keeps its name", dir, m.Generation)
	}
	if err := checkLayout(dir, m); err != nil {
		return m, "", fmt.Errorf("backup %s does not match its manifest: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return m, "", err
	}
	defer root.Close()
	for _, a := range m.Artifacts {
		got, err := inspect(ctx, root, a.ID, a.Path)
		if err == nil {
			err = matchArtifact(got, a)
		}
		if err != nil {
			return m, "", fmt.Errorf("backup %s: artifact %s is damaged: %w", dir, a.ID, err)
		}
	}
	return m, sum, nil
}

// matchArtifact compares what inspect read with the manifest's artifact.
func matchArtifact(got, want Artifact) error {
	if got.Size != want.Size || got.SHA256 != want.SHA256 {
		return errors.New("its size or checksum differs from the manifest's")
	}
	if want.Tree != nil && *got.Tree != *want.Tree {
		return errors.New("its files differ from the manifest's summary")
	}
	return nil
}

// inspect reads one artifact file of a generation folder once.
func inspect(ctx context.Context, root *os.Root, id, name string) (Artifact, error) {
	f, size, err := openArtifact(root, name)
	if err != nil {
		return Artifact{}, err
	}
	defer f.Close()
	return inspectReader(ctx, f, size, id, name)
}

// unknownSize has inspectReader accept an artifact of any length.
const unknownSize = -1

// inspectReader reads one artifact of size bytes once: its size and
// checksum, and through the same read its tree summary (a store) or an
// image check (an image). Without an error, it has read r to its end.
func inspectReader(ctx context.Context, r io.Reader, size int64, id, name string) (Artifact, error) {
	h := sha256.New()
	counted := &counter{r: ctxReader{ctx, r}, h: h}
	a := Artifact{ID: id, Path: name}
	var err error
	if image, ok := imageOf(id); ok {
		err = verifyImage(ctx, counted, image)
	} else {
		var sum portable.Summary
		sum, err = portable.Verify(ctx, counted)
		a.Tree = &sum
	}
	if err != nil {
		return a, err
	}
	// The checksum covers the whole file, even what the format ignores.
	if _, err := io.Copy(io.Discard, counted); err != nil {
		return a, err
	}
	if size != unknownSize && counted.n != size {
		return a, errors.New("it changed while it was read")
	}
	a.Size, a.SHA256 = counted.n, hex.EncodeToString(h.Sum(nil))
	return a, nil
}

// openArtifact opens a regular file of its own, not through a link.
func openArtifact(root *os.Root, name string) (*os.File, int64, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, 0, err
	}
	info, err := f.Stat()
	if err == nil {
		st, ok := info.Sys().(*syscall.Stat_t)
		switch {
		case !info.Mode().IsRegular() || !ok:
			err = errors.New("it is not a regular file")
		case st.Nlink != 1:
			err = fmt.Errorf("it has %d hard links", st.Nlink)
		}
	}
	if err != nil {
		f.Close()
		return nil, 0, err
	}
	return f, info.Size(), nil
}

type counter struct {
	r io.Reader
	h hash.Hash
	n int64
}

func (c *counter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.h.Write(p[:n])
	c.n += int64(n)
	return n, err
}

// checkLayout refuses anything in a generation that its manifest does
// not name: at the top only the manifest, its checksum and the data
// folder; in the data folder only the artifacts.
func checkLayout(dir string, m Manifest) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	data := false
	for _, e := range entries {
		switch {
		case (e.Name() == ManifestName || e.Name() == ChecksumName) && e.Type().IsRegular():
		case e.Name() == dataDir && e.Type() == fs.ModeDir:
			data = true
		default:
			return fmt.Errorf("it holds %q, which is not part of a generation", e.Name())
		}
	}
	if !data {
		return fmt.Errorf("it has no %s folder", dataDir)
	}
	entries, err = os.ReadDir(filepath.Join(dir, dataDir))
	if err != nil {
		return err
	}
	want := map[string]bool{}
	for _, a := range m.Artifacts {
		want[a.Path] = true
	}
	for _, e := range entries {
		name := dataDir + "/" + e.Name()
		if !want[name] || !e.Type().IsRegular() {
			return fmt.Errorf("%s is not one of its artifacts", name)
		}
		delete(want, name)
	}
	if missing := slices.Sorted(maps.Keys(want)); len(missing) > 0 {
		return fmt.Errorf("%s is missing", missing[0])
	}
	return nil
}

// latest follows the LATEST marker of an output root to one of its own
// generations, never elsewhere.
func latest(root string) (string, error) {
	data, err := readSmall(filepath.Join(root, LatestName), 256)
	if errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("%s is neither a backup generation (no %s) nor an output root (no %s)", root, ManifestName, LatestName)
	}
	if err != nil {
		return "", err
	}
	name := strings.TrimSuffix(string(data), "\n")
	if !generationForm.MatchString(name) {
		return "", fmt.Errorf("%s/%s does not name a generation", root, LatestName)
	}
	dir := filepath.Join(root, name)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return "", fmt.Errorf("%s/%s names %s, which is not a folder of that root", root, LatestName, name)
	}
	return dir, nil
}

// readSmall reads a regular file, not through a link, up to limit bytes.
func readSmall(name string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s is a symbolic link", name)
		}
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s is not a regular file of at most %d bytes", name, limit)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err == nil && int64(len(data)) > limit {
		err = fmt.Errorf("%s is larger than %d bytes", name, limit)
	}
	return data, err
}

// decodeStrict decodes exactly one JSON value with only known fields.
func decodeStrict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		return errors.New("data after its end")
	}
	return nil
}

func checksumLine(sum string) []byte {
	return []byte(sum + "  " + ManifestName + "\n")
}

// readManifest reads a generation's manifest, checks it against its
// checksum and on its own, and returns it with that checksum.
func readManifest(dir string) (Manifest, string, error) {
	var m Manifest
	data, err := readSmall(filepath.Join(dir, ManifestName), maxManifest)
	if err != nil {
		return m, "", fmt.Errorf("cannot read the manifest of %s: %w", dir, err)
	}
	line, err := readSmall(filepath.Join(dir, ChecksumName), 256)
	if err != nil {
		return m, "", fmt.Errorf("cannot read the manifest checksum of %s: %w", dir, err)
	}
	sum := sumOf(data)
	if err := checkChecksum(line, sum, dir); err != nil {
		return m, "", err
	}
	if m, err = decodeManifest(data, dir); err != nil {
		return m, "", err
	}
	return m, sum, nil
}

// checkChecksum checks the content of manifest.sha256 against the sum of
// the manifest that it came with. from names their backup in errors.
func checkChecksum(line []byte, sum, from string) error {
	want := checksumForm.FindSubmatch(line)
	if want == nil {
		return fmt.Errorf("%s/%s is not one line \"SHA256  %s\"", from, ChecksumName, ManifestName)
	}
	if string(want[1]) != sum {
		return fmt.Errorf("the manifest of %s is damaged: its checksum differs from %s", from, ChecksumName)
	}
	return nil
}

// decodeManifest reads a manifest and checks it on its own. Only the
// canonical encoding is accepted, so that one manifest has one checksum
// and no duplicate or reordered key can mean something else to another
// reader. from names its backup in errors.
func decodeManifest(data []byte, from string) (Manifest, error) {
	var m Manifest
	var probe struct {
		Schema int `json:"schema"`
	}
	if json.Unmarshal(data, &probe) == nil && probe.Schema != Schema {
		return m, fmt.Errorf("the manifest of %s has schema %d; this Hive reads only schema %d", from, probe.Schema, Schema)
	}
	var stored schema2Manifest
	if err := decodeStrict(data, &stored); err != nil {
		return m, fmt.Errorf("the manifest of %s is not valid: %w", from, err)
	}
	m = stored.manifest()
	if again, err := canonical(m); err != nil || !bytes.Equal(again, data) {
		return m, fmt.Errorf("the manifest of %s is not in its canonical form", from)
	}
	if err := ValidateManifest(m); err != nil {
		return m, fmt.Errorf("the manifest of %s is not consistent: %w", from, err)
	}
	return m, nil
}

// ctxReader stops a long read when the context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

func result(dir string, m Manifest, sum string) Result {
	r := Result{Directory: dir, Generation: m.Generation, Created: m.Created, ManifestSHA256: sum, ConfigSHA256: m.ConfigSHA256,
		Scope: m.Plan.Scope, Artifacts: slices.Clone(m.Artifacts), External: externalIDs(m.Plan)}
	if r.Artifacts == nil {
		r.Artifacts = []Artifact{}
	}
	for _, a := range m.Artifacts {
		r.Files++
		r.Bytes += a.Size
	}
	return r
}
