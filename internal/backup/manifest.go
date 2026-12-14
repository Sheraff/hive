package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/Sheraff/hive/internal/buildinfo"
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
	// Schema is the version of the manifest this Hive writes and reads.
	Schema = 1

	dataDir     = "data"
	maxManifest = 32 << 20
	maxEntries  = 100_000
	maxPath     = 4096
)

var (
	generationForm = regexp.MustCompile(`^[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}$`)
	checksumForm   = regexp.MustCompile(`^([0-9a-f]{64})  ` + regexp.QuoteMeta(ManifestName) + "\n$")
	hashForm       = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Manifest describes one generation: what was planned, which Hive made it,
// and every folder and file its exports hold. Checksums, its own in
// manifest.sha256 included, detect damage; they do not authenticate an
// archive.
type Manifest struct {
	Schema       int            `json:"schema"`
	Created      time.Time      `json:"created"`
	Hive         buildinfo.Info `json:"hive"`
	ConfigSHA256 string         `json:"configSHA256"`
	Plan         Plan           `json:"plan"`
	Exports      []Export       `json:"exports"`
	Directories  []string       `json:"directories"`
	Files        []File         `json:"files"`
}

// Export is what one job left in its folder.
type Export struct {
	Zone      string `json:"zone"`
	App       string `json:"app,omitempty"`
	Directory string `json:"directory"` // relative to the generation
	Files     int    `json:"files"`
	Bytes     int64  `json:"bytes"`
	// VerifyHook says that a verify.sh accepted the export when it was made.
	VerifyHook bool `json:"verifyHook"`
}

// File is one regular file, by its path relative to the generation.
type File struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Result describes a verified generation. Directory is its exact path:
// pin it, rather than the output root, to keep consuming the same one.
// Files and Bytes count what the exports hold, not the manifest.
type Result struct {
	Directory      string    `json:"directory"`
	Created        time.Time `json:"created"`
	ManifestSHA256 string    `json:"manifestSHA256"`
	ConfigSHA256   string    `json:"configSHA256"`
	Scope          Scope     `json:"scope"`
	Exports        []Export  `json:"exports"`
	Files          int       `json:"files"`
	Bytes          int64     `json:"bytes"`
}

func jobDir(zone, app string) string {
	if app == "" {
		return dataDir + "/" + zone
	}
	return dataDir + "/" + zone + "/" + app
}

// Verify checks a generation, or the latest one of an output root, against
// its manifest: every file is there, whole, and nothing else is. It runs no
// script, neither from the backup nor from the current configuration, and
// it only says what the exported package holds, not the data that other
// tools keep outside it.
func Verify(ctx context.Context, input string) (Result, error) {
	if input == "" {
		return Result{}, errors.New("no backup folder given")
	}
	dir, err := filepath.Abs(input)
	if err == nil {
		dir, err = filepath.EvalSymlinks(dir)
	}
	if err != nil {
		return Result{}, fmt.Errorf("cannot open backup %s: %w", input, err)
	}
	if _, err := os.Lstat(filepath.Join(dir, ManifestName)); errors.Is(err, fs.ErrNotExist) {
		if dir, err = latest(dir); err != nil {
			return Result{}, err
		}
	}
	m, sum, err := readManifest(dir)
	if err != nil {
		return Result{}, err
	}
	if err := checkTop(dir); err != nil {
		return Result{}, err
	}
	dirs, files, err := walk(ctx, dir, false)
	if err != nil {
		return Result{}, err
	}
	if err := matches(m, dirs, files); err != nil {
		return Result{}, fmt.Errorf("backup %s does not match its manifest: %w", dir, err)
	}
	return result(dir, m, sum), nil
}

// latest follows the LATEST marker of an output root to one of its own
// generations, never elsewhere.
func latest(root string) (string, error) {
	data, err := readSmall(root, LatestName, 256)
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
func readSmall(dir, name string, limit int64) ([]byte, error) {
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, fmt.Errorf("%s/%s is a symbolic link", dir, name)
		}
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("%s/%s is not a regular file of at most %d bytes", dir, name, limit)
	}
	return io.ReadAll(io.LimitReader(f, limit+1))
}

func checksumLine(sum string) []byte {
	return []byte(sum + "  " + ManifestName + "\n")
}

// readManifest reads a generation's manifest, checks it against its
// checksum and on its own, and returns it with that checksum.
func readManifest(dir string) (Manifest, string, error) {
	var m Manifest
	data, err := readSmall(dir, ManifestName, maxManifest)
	if err != nil {
		return m, "", fmt.Errorf("cannot read the manifest of %s: %w", dir, err)
	}
	line, err := readSmall(dir, ChecksumName, 256)
	if err != nil {
		return m, "", fmt.Errorf("cannot read the manifest checksum of %s: %w", dir, err)
	}
	want := checksumForm.FindSubmatch(line)
	if want == nil {
		return m, "", fmt.Errorf("%s/%s is not one line \"SHA256  %s\"", dir, ChecksumName, ManifestName)
	}
	sum := digest(data)
	if string(want[1]) != sum {
		return m, "", fmt.Errorf("the manifest of %s is damaged: its checksum differs from %s", dir, ChecksumName)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&m); err != nil {
		return m, "", fmt.Errorf("the manifest of %s is not valid: %w", dir, err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return m, "", fmt.Errorf("the manifest of %s has data after its end", dir)
	}
	if err := checkManifest(m); err != nil {
		return m, "", fmt.Errorf("the manifest of %s is not consistent: %w", dir, err)
	}
	return m, sum, nil
}

// checkManifest checks a manifest on its own: schema, plan, exports, and
// that every path is a plain one inside its job's folder. A manifest
// without exports is one of metadata only, for a plan without script data.
func checkManifest(m Manifest) error {
	switch {
	case m.Schema != Schema:
		return fmt.Errorf("schema %d is not the one this Hive reads (%d)", m.Schema, Schema)
	case m.Created.IsZero():
		return errors.New("no creation time")
	case !hashForm.MatchString(m.ConfigSHA256) || m.Plan.ConfigSHA256 != m.ConfigSHA256:
		return errors.New("its configuration digest is missing or differs from its plan's")
	case len(m.Plan.Problems) > 0:
		return errors.New("its plan had problems")
	case len(m.Exports) != len(m.Plan.Jobs):
		return errors.New("its exports are not its plan's jobs")
	case len(m.Files)+len(m.Directories) > maxEntries:
		return fmt.Errorf("more than %d entries", maxEntries)
	}
	if err := checkJobs(m.Plan); err != nil {
		return err
	}
	parents := map[string]bool{dataDir: true}
	for i, e := range m.Exports {
		j := m.Plan.Jobs[i]
		if e.Zone != j.Zone || e.App != j.App || e.Directory != jobDir(j.Zone, j.App) {
			return fmt.Errorf("export %d is not job %s", i+1, jobDir(j.Zone, j.App))
		}
		if e.App != "" {
			parents[dataDir+"/"+e.Zone] = true
		}
	}
	owner := func(p string) int {
		for i, e := range m.Exports {
			if strings.HasPrefix(p, e.Directory+"/") || p == e.Directory {
				return i
			}
		}
		return -1
	}
	for i, d := range m.Directories {
		if !validRel(d) || (i > 0 && d <= m.Directories[i-1]) {
			return fmt.Errorf("folder %q is unsafe, unsorted or repeated", d)
		}
		if !parents[d] && owner(d) < 0 {
			return fmt.Errorf("folder %q is outside every export", d)
		}
	}
	files, bytes := make([]int, len(m.Exports)), make([]int64, len(m.Exports))
	for i, f := range m.Files {
		if !validRel(f.Path) || (i > 0 && f.Path <= m.Files[i-1].Path) {
			return fmt.Errorf("file %q is unsafe, unsorted or repeated", f.Path)
		}
		o := owner(f.Path)
		if o < 0 || f.Path == m.Exports[o].Directory {
			return fmt.Errorf("file %q is outside every export", f.Path)
		}
		if f.Size < 0 || !hashForm.MatchString(f.SHA256) {
			return fmt.Errorf("file %q has an invalid size or checksum", f.Path)
		}
		files[o]++
		bytes[o] += f.Size
	}
	for i, e := range m.Exports {
		if e.Files != files[i] || e.Bytes != bytes[i] || e.Bytes <= 0 {
			return fmt.Errorf("export %s is empty or its totals are wrong", e.Directory)
		}
	}
	return nil
}

// checkJobs refuses jobs whose folders would be unsafe or collide, and
// script data that no job exports: such a plan is never one of metadata
// only.
func checkJobs(p Plan) error {
	zones, apps, covered := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, j := range p.Jobs {
		for _, k := range j.Keys {
			covered[j.Zone+"/"+k] = true
		}
		if !zone.ValidName(j.Zone) || (j.App != "" && !zone.ValidName(j.App)) {
			return fmt.Errorf("job %q/%q has an invalid name", j.Zone, j.App)
		}
		if j.App == "" {
			if zones[j.Zone] || apps[j.Zone] {
				return fmt.Errorf("zone %s has more than one job", j.Zone)
			}
			zones[j.Zone] = true
			continue
		}
		key := j.Zone + "/" + j.App
		if zones[j.Zone] || apps[key] {
			return fmt.Errorf("%s has more than one job", key)
		}
		apps[key], apps[j.Zone] = true, true
	}
	for _, m := range p.Mounts {
		if m.Policy == PolicyScript && (m.App == "" || !covered[m.Zone+"/"+m.App+":"+m.Key]) {
			return fmt.Errorf("no export job covers the script data %s of %s/%s", m.Key, m.Zone, m.App)
		}
	}
	return nil
}

// validRel says whether p is a plain relative path that cannot leave its
// folder, without strange characters.
func validRel(p string) bool {
	if p == "" || len(p) > maxPath || p != path.Clean(p) || path.IsAbs(p) || !utf8.ValidString(p) {
		return false
	}
	for _, c := range p {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	for part := range strings.SplitSeq(p, "/") {
		if part == ".." || part == "." {
			return false
		}
	}
	return p == dataDir || strings.HasPrefix(p, dataDir+"/")
}

// checkTop refuses anything at the top of a generation but its manifest
// and its data folder.
func checkTop(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		switch {
		case (e.Name() == ManifestName || e.Name() == ChecksumName) && e.Type().IsRegular():
		case e.Name() == dataDir && e.IsDir():
		default:
			return fmt.Errorf("backup %s holds %q, which is not part of a generation", dir, e.Name())
		}
	}
	return nil
}

// walk lists and hashes everything below the generation's data folder,
// without following links. Anything but folders and regular files with a
// single link is refused. sync also flushes them to disk.
func walk(ctx context.Context, gen string, sync bool) (dirs []string, files []File, err error) {
	root, err := os.OpenRoot(gen)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), dataDir, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !validRel(name) {
			return fmt.Errorf("%q has an unsafe name", name)
		}
		if len(dirs)+len(files) >= maxEntries {
			return fmt.Errorf("more than %d entries", maxEntries)
		}
		switch d.Type() {
		case fs.ModeDir:
			dirs = append(dirs, name)
			if sync {
				return syncIn(root, name)
			}
			return nil
		case 0:
			f, err := hashFile(ctx, root, name, sync)
			files = append(files, f)
			return err
		}
		return fmt.Errorf("%s is a %s; an export holds only folders and regular files", name, kind(d.Type()))
	})
	if errors.Is(err, fs.ErrNotExist) && len(dirs) == 0 {
		err = fmt.Errorf("%s has no %s folder", gen, dataDir)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("checking %s: %w", gen, err)
	}
	slices.Sort(dirs)
	slices.SortFunc(files, func(a, b File) int { return strings.Compare(a.Path, b.Path) })
	return dirs, files, nil
}

func kind(m fs.FileMode) string {
	switch {
	case m&fs.ModeSymlink != 0:
		return "symbolic link"
	case m&fs.ModeSocket != 0:
		return "socket"
	case m&fs.ModeNamedPipe != 0:
		return "named pipe"
	case m&fs.ModeDevice != 0:
		return "device"
	}
	return "special file"
}

func syncIn(root *os.Root, name string) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func hashFile(ctx context.Context, root *os.Root, name string, sync bool) (File, error) {
	f, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return File{}, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !info.Mode().IsRegular() || !ok {
		return File{}, fmt.Errorf("%s is not a regular file", name)
	}
	if st.Nlink != 1 {
		return File{}, fmt.Errorf("%s has %d hard links; an export holds only files of its own", name, st.Nlink)
	}
	hash := sha256.New()
	n, err := io.Copy(hash, ctxReader{ctx, f})
	if err != nil {
		return File{}, fmt.Errorf("reading %s: %w", name, err)
	}
	if n != info.Size() {
		return File{}, fmt.Errorf("%s changed while it was read", name)
	}
	if sync {
		if err := f.Sync(); err != nil {
			return File{}, err
		}
	}
	return File{Path: name, Size: n, SHA256: hex.EncodeToString(hash.Sum(nil))}, nil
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

// matches compares what a generation holds with its manifest.
func matches(m Manifest, dirs []string, files []File) error {
	if !slices.Equal(m.Directories, dirs) {
		return errors.New("its folders differ from the manifest's")
	}
	have := map[string]File{}
	for _, f := range files {
		have[f.Path] = f
	}
	for _, f := range m.Files {
		got, ok := have[f.Path]
		switch {
		case !ok:
			return fmt.Errorf("%s is missing", f.Path)
		case got.Size != f.Size:
			return fmt.Errorf("%s has %d bytes instead of %d", f.Path, got.Size, f.Size)
		case got.SHA256 != f.SHA256:
			return fmt.Errorf("%s is damaged: its checksum differs", f.Path)
		}
		delete(have, f.Path)
	}
	for _, f := range files {
		if _, extra := have[f.Path]; extra {
			return fmt.Errorf("%s is not in the manifest", f.Path)
		}
	}
	return nil
}

func result(dir string, m Manifest, sum string) Result {
	r := Result{Directory: dir, Created: m.Created, ManifestSHA256: sum, ConfigSHA256: m.ConfigSHA256, Scope: m.Plan.Scope, Exports: m.Exports}
	if r.Exports == nil {
		r.Exports = []Export{}
	}
	for _, e := range m.Exports {
		r.Files += e.Files
		r.Bytes += e.Bytes
	}
	return r
}
