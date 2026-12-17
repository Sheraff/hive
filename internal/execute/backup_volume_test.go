package execute

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/program"
	"github.com/Sheraff/hive/internal/zonevol"
)

// What "podman unshare cat /proc/self/uid_map" prints in the zone 2001.
const zoneMap = "         0       2001          1\n         1  131137536      65536\n"

const mountTable = `22 1 259:2 / / rw,relatime shared:1 - ext4 /dev/nvme0n1p2 rw
98 22 0:52 / /run/user/2001 rw,nosuid,nodev,relatime shared:50 - tmpfs tmpfs rw,size=1638400k,mode=700,uid=2001,gid=2001
`

// fakePodman is a zone's Podman that keeps its volumes in a test folder,
// as Podman does: <root>/volumes/<name>/_data.
type fakePodman struct {
	t       *testing.T
	root    string
	options map[string]map[string]string // the volumes, with their options
	copyUp  map[string]bool              // NeedsCopyUp, when not true
	ids     []string                     // podman ps --all
	mounts  string                       // podman container inspect --format UsersFormat
	asked   []string
	// broken makes every command whose words start so fail with 125.
	broken string
	// then runs after a command, before its answer.
	then func(words string)
}

func newFakePodman(t *testing.T) *fakePodman {
	return &fakePodman{t: t, root: t.TempDir(), options: map[string]map[string]string{}, copyUp: map[string]bool{}}
}

func (p *fakePodman) dir(name string) string {
	return filepath.Join(p.root, "volumes", name, "_data")
}

// add makes a volume as Podman does: a folder only its user may change.
func (p *fakePodman) add(name string, options map[string]string) string {
	if err := os.MkdirAll(filepath.Join(p.root, "volumes", name), 0o700); err != nil {
		p.t.Fatal(err)
	}
	if err := os.Mkdir(p.dir(name), 0o755); err != nil {
		p.t.Fatal(err)
	}
	if options == nil {
		options = map[string]string{}
	}
	p.options[name] = options
	return p.dir(name)
}

func (p *fakePodman) run(args ...string) (program.Result, error) {
	words := strings.Join(args, " ")
	p.asked = append(p.asked, words)
	if p.then != nil {
		defer p.then(words)
	}
	if p.broken != "" && strings.HasPrefix(words, p.broken) {
		return program.Result{Status: 125, Stderr: "Error: something"}, nil
	}
	name := args[len(args)-1]
	switch {
	case words == "ps --all --quiet --no-trunc":
		return program.Result{Stdout: strings.Join(p.ids, "\n") + "\n"}, nil
	case strings.HasPrefix(words, "container inspect --format "+zonevol.UsersFormat+" -- "):
		return program.Result{Stdout: p.mounts}, nil
	case words == "volume exists -- "+name:
		if _, ok := p.options[name]; ok {
			return program.Result{}, nil
		}
		return program.Result{Status: 1}, nil
	case words == "volume inspect --format json -- "+name:
		options, ok := p.options[name]
		if !ok {
			return program.Result{Status: 125, Stderr: "Error: no such volume " + name}, nil
		}
		copyUp, set := p.copyUp[name]
		v := map[string]any{
			"Name": name, "Driver": "local", "Mountpoint": p.dir(name),
			"CreatedAt": "2026-12-15T19:14:40.539719858Z", "Labels": map[string]string{},
			"Scope": "local", "Options": options, "MountCount": 0, "LockNumber": 5,
		}
		if copyUp || !set {
			v["NeedsCopyUp"] = true
		}
		// As Podman 5.4.2: a uid or gid option is the volume's owner and
		// stops the chown at the first mount.
		if uid, ok := options["UID"]; ok {
			v["UID"], _ = strconv.Atoi(uid)
			v["GID"], _ = strconv.Atoi(options["GID"])
		} else {
			v["NeedsChown"] = true
		}
		out, _ := json.MarshalIndent([]any{v}, "", "     ")
		return program.Result{Stdout: string(out) + "\n"}, nil
	case strings.HasPrefix(words, "volume create --driver local ") && strings.HasSuffix(words, " -- "+name):
		if _, ok := p.options[name]; ok {
			return program.Result{Status: 125, Stderr: "Error: volume with name " + name + " already exists: volume already exists"}, nil
		}
		// What Podman keeps of "--opt nocopy --opt o=uid=U,gid=G".
		options := map[string]string{}
		for _, opt := range regexp.MustCompile(`--opt (\S+)`).FindAllStringSubmatch(words, -1) {
			key, value, _ := strings.Cut(opt[1], "=")
			options[key] = value
			if key == "o" {
				for part := range strings.SplitSeq(value, ",") {
					k, v, _ := strings.Cut(part, "=")
					options[strings.ToUpper(k)] = v
				}
			}
		}
		p.add(name, options)
		return program.Result{Stdout: name + "\n"}, nil
	}
	p.t.Errorf("unexpected podman %s", words)
	return program.Result{Status: 125}, nil
}

// helper is the volume helper of the zone 2001 on the fake Podman, as
// root of the zone's namespace, with the real archive.
func (p *fakePodman) helper() volumeHelper {
	return volumeHelper{
		read: func(path string) ([]byte, error) {
			switch path {
			case "/proc/self/uid_map", "/proc/self/gid_map":
				return []byte(zoneMap), nil
			case "/proc/self/mountinfo":
				return []byte(mountTable), nil
			}
			return nil, fmt.Errorf("read %s", path)
		},
		euid:   0,
		owner:  uint32(os.Getuid()),
		podman: p.run,
		export: func(ctx context.Context, dir string, out io.Writer) error {
			return portable.Export(ctx, dir, false, out)
		},
		imp: func(ctx context.Context, dir string, in io.Reader) error {
			return portable.Import(ctx, dir, false, in)
		},
		sync: syncFS,
	}
}

func runHelper(t *testing.T, h volumeHelper, stdin io.Reader, args ...string) (int, []byte, error) {
	t.Helper()
	var out bytes.Buffer
	code, err := h.run(context.Background(), args, stdin, &out)
	return code, out.Bytes(), err
}

const appID = "a1c0ffee00000000000000000000000000000000000000000000000000000001"

// fill puts what an app leaves in a volume: hidden files, folders with
// their own modes, links of both kinds, an empty file, an empty folder and
// a root folder whose mode is not Podman's.
func fill(t *testing.T, dir string) {
	t.Helper()
	write := func(rel, content string, mode os.FileMode) {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	write(".env", "TOKEN=synthetic\n", 0o600)
	write("db/app.sqlite", strings.Repeat("page", 4096), 0o644)
	write("db/app.sqlite-journal", "", 0o644)
	write("uploads/a b.bin", "\x00\x01\x02binary", 0o640)
	write(".cache/.keep", "", 0o600)
	for _, err := range []error{
		os.Mkdir(filepath.Join(dir, "empty"), 0o700),
		os.Symlink("db/app.sqlite", filepath.Join(dir, "current")),
		os.Link(filepath.Join(dir, "db/app.sqlite"), filepath.Join(dir, "db/hard")),
		os.Chmod(filepath.Join(dir, "uploads"), os.ModeSetgid|0o750),
		os.Chmod(filepath.Join(dir, "db"), 0o700),
		os.Chmod(dir, os.ModeSticky|0o770),
	} {
		if err != nil {
			t.Fatal(err)
		}
	}
	// Times that a copy must keep.
	old := time.Date(2026, 1, 2, 3, 4, 5, 6000, time.UTC)
	if err := os.Chtimes(filepath.Join(dir, "uploads/a b.bin"), old, old); err != nil {
		t.Fatal(err)
	}
}

func summary(t *testing.T, archive []byte) portable.Summary {
	t.Helper()
	s, err := portable.Verify(context.Background(), bytes.NewReader(archive))
	if err != nil {
		t.Fatalf("the archive is not a valid one: %v", err)
	}
	return s
}

func TestAColdVolumeIsCopiedAndRestoredAsItWas(t *testing.T) {
	source := newFakePodman(t)
	dir := source.add("api-data", nil)
	fill(t, dir)
	source.ids = []string{appID}
	source.mounts = `{"name":"api-data","container":"api","state":"exited","options":["nosuid","nodev","rbind"]}` + "\n"

	code, size, err := runHelper(t, source.helper(), nil, "size", "2001", "api-data", "--cold")
	if err != nil || code != zonevol.OK {
		t.Fatalf("size: %v (%d)", err, code)
	}
	code, archive, err := runHelper(t, source.helper(), nil, "export", "2001", "api-data", "--cold")
	if err != nil || code != zonevol.OK {
		t.Fatalf("export: %v (%d)", err, code)
	}
	sum := summary(t, archive)
	var estimate int64
	fmt.Sscan(string(size), &estimate)
	if estimate < int64(len(archive)) {
		t.Errorf("the estimate %d is below the archive's %d bytes", estimate, len(archive))
	}
	if sum.Mode != 0o1770 || sum.UID != os.Getuid() || sum.Entries != 12 {
		t.Errorf("the archive's tree: %+v", sum)
	}

	// Another machine: the volume does not exist yet.
	target := newFakePodman(t)
	code, _, err = runHelper(t, target.helper(), bytes.NewReader(archive), "import", "2001", "api-data")
	if err != nil || code != zonevol.OK {
		t.Fatalf("import: %v (%d)", err, code)
	}
	if !slices.Contains(target.asked, fmt.Sprintf("volume create --driver local --opt nocopy --opt o=uid=%d,gid=%d -- api-data", os.Getuid(), os.Getgid())) {
		t.Errorf("the restored volume was not created without copy-up and chown: %q", target.asked)
	}
	code, again, err := runHelper(t, target.helper(), nil, "export", "2001", "api-data", "--cold")
	if err != nil || code != zonevol.OK {
		t.Fatalf("export of the restored volume (nocopy): %v (%d)", err, code)
	}
	if got := summary(t, again); got != sum {
		t.Errorf("the restored tree differs:\n%+v\n%+v", got, sum)
	}
	info, err := os.Lstat(target.dir("api-data"))
	if err != nil || info.Mode().Perm() != 0o770 || info.Mode()&os.ModeSticky == 0 {
		t.Errorf("the restored root: %v, %v", info.Mode(), err)
	}

	// A restore is never repeated over a volume.
	code, _, err = runHelper(t, target.helper(), bytes.NewReader(archive), "import", "2001", "api-data")
	if code != zonevol.Exists {
		t.Errorf("a second import: %v (%d)", err, code)
	}
	if creates := slices.DeleteFunc(slices.Clone(target.asked), func(w string) bool { return !strings.HasPrefix(w, "volume create") }); len(creates) != 1 {
		t.Error("a second import created the volume again")
	}
}

func TestAnEmptyVolumeIsRestoredEmpty(t *testing.T) {
	source := newFakePodman(t)
	dir := source.add("cache", nil)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Podman copied the image's files in once, and the app removed them.
	source.copyUp["cache"] = false
	code, archive, err := runHelper(t, source.helper(), nil, "export", "2001", "cache", "--cold")
	if err != nil || code != zonevol.OK {
		t.Fatalf("export: %v (%d)", err, code)
	}
	target := newFakePodman(t)
	if code, _, err := runHelper(t, target.helper(), bytes.NewReader(archive), "import", "2001", "cache"); err != nil || code != zonevol.OK {
		t.Fatalf("import: %v (%d)", err, code)
	}
	if o := target.options["cache"]; len(o) != 4 || o["o"] != fmt.Sprintf("uid=%d,gid=%d", os.Getuid(), os.Getgid()) {
		t.Errorf("options %v", o)
	}
	entries, _ := os.ReadDir(target.dir("cache"))
	info, _ := os.Lstat(target.dir("cache"))
	if len(entries) != 0 || info.Mode().Perm() != 0o700 {
		t.Errorf("the restored empty volume: %d entries, %v", len(entries), info.Mode())
	}
}

func TestADisposableVolumeIsPodmansOwnNewVolume(t *testing.T) {
	p := newFakePodman(t)
	code, _, err := runHelper(t, p.helper(), nil, "create", "2001", "sock")
	if err != nil || code != zonevol.OK {
		t.Fatalf("create: %v (%d)", err, code)
	}
	if !slices.Contains(p.asked, "volume create --driver local -- sock") || len(p.options["sock"]) != 0 {
		t.Errorf("asked %q, options %v", p.asked, p.options["sock"])
	}
	code, _, _ = runHelper(t, p.helper(), nil, "create", "2001", "sock")
	if code != zonevol.Exists {
		t.Errorf("a second create: %d", code)
	}
}

// The helper refuses to run outside the zone's own user namespace before
// it asks anything: as the machine's root, it would read and write as root.
func TestTheHelperRunsOnlyAsRootOfTheZonesNamespace(t *testing.T) {
	for what, change := range map[string]func(h *volumeHelper){
		"the machine's namespace": func(h *volumeHelper) {
			read := h.read
			h.read = func(path string) ([]byte, error) {
				if strings.HasSuffix(path, "_map") {
					return []byte("         0          0 4294967295\n"), nil
				}
				return read(path)
			}
		},
		"another zone": func(h *volumeHelper) {
			read := h.read
			h.read = func(path string) ([]byte, error) {
				if strings.HasSuffix(path, "uid_map") {
					return []byte("0 2002 1\n1 131203072 65536\n"), nil
				}
				return read(path)
			}
		},
		"the zone's user itself": func(h *volumeHelper) { h.euid = 2001 },
		"no map": func(h *volumeHelper) {
			h.read = func(string) ([]byte, error) { return nil, os.ErrNotExist }
		},
	} {
		p := newFakePodman(t)
		p.add("api-data", nil)
		h := p.helper()
		change(&h)
		for _, op := range []string{"size", "export", "create", "import"} {
			code, out, err := runHelper(t, h, strings.NewReader("x"), op, "2001", "api-data")
			if code != zonevol.NotConfined || err == nil || len(out) != 0 {
				t.Errorf("%s, %s: %v (%d)", what, op, err, code)
			}
		}
		if len(p.asked) != 0 {
			t.Errorf("%s: Podman was asked %q", what, p.asked)
		}
	}
	// The real program, here: it is not in a zone's namespace.
	var errOut bytes.Buffer
	if code := ZoneVolume([]string{"export", "2001", "api-data"}, nil, io.Discard, &errOut); code != zonevol.NotConfined {
		t.Errorf("the real helper outside a zone: %d, %s", code, errOut.String())
	}
	if code := ZoneVolume([]string{"export", "2001", "/etc"}, nil, io.Discard, io.Discard); code != zonevol.Usage {
		t.Errorf("a path for a name: %d", code)
	}
}

func TestOnlyAPlainFolderIsRead(t *testing.T) {
	for what, c := range map[string]struct {
		change func(t *testing.T, p *fakePodman, h *volumeHelper)
		code   int
	}{
		"a link for the folder": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			elsewhere := t.TempDir()
			os.RemoveAll(p.dir("api-data"))
			os.Symlink(elsewhere, p.dir("api-data"))
		}, zonevol.Unsupported},
		"a link on the way": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			real := filepath.Join(p.root, "real")
			os.Rename(filepath.Join(p.root, "volumes"), real)
			os.Symlink(real, filepath.Join(p.root, "volumes"))
		}, zonevol.Unsupported},
		"a file for the folder": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			os.RemoveAll(p.dir("api-data"))
			os.WriteFile(p.dir("api-data"), nil, 0o644)
		}, zonevol.Unsupported},
		"Podman's folder open to others": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			os.Chmod(filepath.Dir(p.dir("api-data")), 0o777)
		}, zonevol.Unsupported},
		"Podman's folder of another owner": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			h.owner++
		}, zonevol.Unsupported},
		"a mount in the folder": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			read := h.read
			h.read = func(path string) ([]byte, error) {
				if path == "/proc/self/mountinfo" {
					return []byte(mountTable + "500 22 0:80 / " + strings.ReplaceAll(p.dir("api-data"), " ", `\040`) + "/sub rw - nfs4 nas:/x rw\n"), nil
				}
				return read(path)
			}
		}, zonevol.Unsupported},
		"a bind volume": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.options["api-data"] = map[string]string{"type": "none", "o": "bind", "device": "/srv/music"}
		}, zonevol.Unsupported},
		"no such volume": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			delete(p.options, "api-data")
		}, zonevol.Missing},
		"a Podman that does not answer": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.broken = "volume"
		}, zonevol.Podman},
		"a running app": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.mounts = strings.Replace(p.mounts, "exited", "running", 1)
		}, zonevol.InUse},
		"a paused app": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.mounts = strings.Replace(p.mounts, "exited", "paused", 1)
		}, zonevol.InUse},
		"an overlay mount": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.mounts = strings.Replace(p.mounts, `"rbind"`, `"rbind","O"`, 1)
		}, zonevol.MountOption},
		"a container created meanwhile": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.then = func(words string) {
				if strings.HasPrefix(words, "container inspect") {
					p.ids = append(p.ids, strings.Repeat("b", 64))
				}
			}
		}, zonevol.Changed},
		"not container IDs": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.ids = []string{"--format=x"}
		}, zonevol.Podman},
		"a device in the volume": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			if err := syscall.Mkfifo(filepath.Join(p.dir("api-data"), "fifo"), 0o600); err != nil {
				t.Fatal(err)
			}
		}, zonevol.Archive},
	} {
		p := newFakePodman(t)
		fill(t, p.add("api-data", nil))
		p.ids = []string{appID}
		p.mounts = `{"name":"api-data","container":"api","state":"exited","options":["nosuid","nodev","rbind"]}` + "\n"
		h := p.helper()
		c.change(t, p, &h)
		code, _, err := runHelper(t, h, nil, "export", "2001", "api-data", "--cold")
		if code != c.code || err == nil {
			t.Errorf("%s: %v (%d), want %d", what, err, code, c.code)
		}
	}
}

func TestAnAppThatStartsDuringTheCopyFailsIt(t *testing.T) {
	p := newFakePodman(t)
	fill(t, p.add("api-data", nil))
	p.ids = []string{appID}
	p.mounts = `{"name":"api-data","container":"api","state":"exited","options":["nosuid","nodev","rbind"]}` + "\n"
	h := p.helper()
	export := h.export
	h.export = func(ctx context.Context, dir string, out io.Writer) error {
		p.mounts = strings.Replace(p.mounts, "exited", "running", 1)
		return export(ctx, dir, out)
	}
	code, _, err := runHelper(t, h, nil, "export", "2001", "api-data", "--cold")
	if code != zonevol.Changed {
		t.Errorf("%v (%d)", err, code)
	}
	// Files may be copied while the app runs.
	p.mounts = strings.Replace(p.mounts, "running", "exited", 1)
	if code, _, err := runHelper(t, h, nil, "export", "2001", "api-data"); code != zonevol.OK {
		t.Errorf("files: %v (%d)", err, code)
	}
}

func TestABrokenArchiveLeavesTheVolumeForTheOperator(t *testing.T) {
	source := newFakePodman(t)
	fill(t, source.add("api-data", nil))
	_, archive, err := runHelper(t, source.helper(), nil, "export", "2001", "api-data", "--cold")
	if err != nil {
		t.Fatal(err)
	}
	for what, input := range map[string][]byte{
		"cut":      archive[:len(archive)/2],
		"extended": append(slices.Clone(archive), make([]byte, 1024)...),
		"altered":  bytes.Replace(archive, []byte("TOKEN=synthetic"), []byte("TOKEN=Synthetic"), 1),
	} {
		target := newFakePodman(t)
		code, _, err := runHelper(t, target.helper(), bytes.NewReader(input), "import", "2001", "api-data")
		if code != zonevol.Archive || err == nil {
			t.Errorf("%s: %v (%d)", what, err, code)
		}
		if _, ok := target.options["api-data"]; !ok {
			t.Errorf("%s: the partly filled volume is gone", what)
		}
		code, _, _ = runHelper(t, target.helper(), bytes.NewReader(archive), "import", "2001", "api-data")
		if code != zonevol.Exists {
			t.Errorf("%s: a second import over it: %d", what, code)
		}
	}
}

// Before the archive's root folder, nothing is created.
func TestAStreamThatIsNoArchiveCreatesNothing(t *testing.T) {
	for what, input := range map[string]string{
		"empty":             "",
		"garbage":           strings.Repeat("x", 4096),
		"a file first":      tarOf(t, &tar.Header{Name: "./a", Typeflag: tar.TypeReg, Mode: 0o644}),
		"another root name": tarOf(t, &tar.Header{Name: "/", Typeflag: tar.TypeDir, Mode: 0o755}),
		"an owner too high": tarOf(t, &tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 65537}),
		"a negative owner":  tarOf(t, &tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, Gid: -1}),
	} {
		p := newFakePodman(t)
		code, _, err := runHelper(t, p.helper(), strings.NewReader(input), "import", "2001", "db")
		if code != zonevol.Archive || len(p.asked) != 0 {
			t.Errorf("%s: %v (%d), asked %q", what, err, code, p.asked)
		}
	}
}

func tarOf(t *testing.T, hdr *tar.Header) string {
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	if err := tw.WriteHeader(hdr); err != nil {
		t.Fatal(err)
	}
	tw.Close()
	return b.String()
}

func TestANewVolumeMustBeEmptyAndOurs(t *testing.T) {
	source := newFakePodman(t)
	source.add("db", nil)
	_, archive, err := runHelper(t, source.helper(), nil, "export", "2001", "db")
	if err != nil {
		t.Fatal(err)
	}
	p := newFakePodman(t)
	p.then = func(words string) {
		if strings.HasPrefix(words, "volume create") {
			os.WriteFile(filepath.Join(p.dir("db"), "seed"), nil, 0o644)
		}
	}
	if code, _, err := runHelper(t, p.helper(), bytes.NewReader(archive), "import", "2001", "db"); code != zonevol.NotEmpty {
		t.Errorf("a filled new volume: %v (%d)", err, code)
	}
	// Someone else created it between the two questions.
	p = newFakePodman(t)
	p.then = func(words string) {
		if words == "volume exists -- db" && len(p.asked) == 1 {
			p.add("db", nil)
		}
	}
	if code, _, err := runHelper(t, p.helper(), bytes.NewReader(archive), "import", "2001", "db"); code != zonevol.Exists {
		t.Errorf("a volume created meanwhile: %v (%d)", err, code)
	}
	// A Podman that drops the options would copy up and chown later.
	p = newFakePodman(t)
	p.then = func(words string) {
		if strings.HasPrefix(words, "volume create") {
			p.options["db"] = map[string]string{}
		}
	}
	if code, _, err := runHelper(t, p.helper(), bytes.NewReader(archive), "import", "2001", "db"); code != zonevol.Unsupported {
		t.Errorf("a volume without its options: %v (%d)", err, code)
	}
}

func TestPodmanGetsOnlyItsOwnEnvironment(t *testing.T) {
	env := podmanEnv([]string{
		"HOME=/var/lib/hive/zones/alpha", "PATH=/tmp/evil", "LD_PRELOAD=/tmp/x.so",
		"_CONTAINERS_USERNS_CONFIGURED=init", "_CONTAINERS_ROOTLESS_UID=2001",
		"CONTAINERS_GRAPHROOT=/var/lib/hive/zones/alpha/.local/share/containers/storage",
		"XDG_RUNTIME_DIR=/run/user/2001", "SSH_AUTH_SOCK=/tmp/agent", "HOMEX=1",
	})
	want := []string{
		"HOME=/var/lib/hive/zones/alpha", "_CONTAINERS_USERNS_CONFIGURED=init", "_CONTAINERS_ROOTLESS_UID=2001",
		"CONTAINERS_GRAPHROOT=/var/lib/hive/zones/alpha/.local/share/containers/storage", "XDG_RUNTIME_DIR=/run/user/2001",
	}
	if !slices.Equal(env, want) {
		t.Errorf("%q", env)
	}
}

func TestTheSizeIsANumberOnly(t *testing.T) {
	p := newFakePodman(t)
	p.add("api-data", nil)
	code, out, err := runHelper(t, p.helper(), nil, "size", "2001", "api-data")
	var n int64
	if _, scan := fmt.Sscanf(string(out), "%d\n", &n); scan != nil || code != zonevol.OK || err != nil || n <= 0 {
		t.Errorf("%q: %v (%d)", out, err, code)
	}
}

// The size that the helper reports covers what it then exports, before the
// service adds its margin: small files with precise times, long names, and
// links to long paths.
func TestTheSizeCoversTheExport(t *testing.T) {
	p := newFakePodman(t)
	dir := p.add("api-data", nil)
	long := filepath.Join(strings.Repeat("a", 250), strings.Repeat("b", 250), strings.Repeat("c", 250))
	if err := os.MkdirAll(filepath.Join(dir, filepath.Dir(long)), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, long), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for i := range 500 {
		small := filepath.Join(dir, fmt.Sprintf("f%05d", i))
		if err := os.WriteFile(small, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		when := time.Unix(1_700_000_000, 123_456_789)
		if err := os.Chtimes(small, when, when); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(dir, long), filepath.Join(dir, fmt.Sprintf("hard%d", i))); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(long, filepath.Join(dir, fmt.Sprintf("soft%d", i))); err != nil {
			t.Fatal(err)
		}
	}
	code, out, err := runHelper(t, p.helper(), nil, "size", "2001", "api-data")
	if err != nil || code != zonevol.OK {
		t.Fatalf("size: %v (%d)", err, code)
	}
	size, err := strconv.ParseInt(strings.TrimSpace(string(out)), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	code, archive, err := runHelper(t, p.helper(), nil, "export", "2001", "api-data", "--cold")
	if err != nil || code != zonevol.OK {
		t.Fatalf("export: %v (%d)", err, code)
	}
	if size < int64(len(archive)) {
		t.Errorf("the size %d is below the archive's %d bytes", size, len(archive))
	}
}

// checkOnly runs the check and asserts that it asked Podman nothing but to
// describe the volume and printed nothing.
func checkOnly(t *testing.T, p *fakePodman, h volumeHelper, args ...string) (int, error) {
	t.Helper()
	before := len(p.asked)
	code, out, err := runHelper(t, h, nil, append([]string{"check", "2001"}, args...)...)
	if len(out) != 0 {
		t.Errorf("check %q printed %q", args, out)
	}
	for _, words := range p.asked[before:] {
		if !strings.HasPrefix(words, "volume inspect ") && !strings.HasPrefix(words, "volume exists ") {
			t.Errorf("check %q asked podman %s", args, words)
		}
	}
	return code, err
}

func TestACheckLooksAtARestoredVolumeAndChangesNothing(t *testing.T) {
	source := newFakePodman(t)
	fill(t, source.add("api-data", nil))
	source.add("cache", nil)
	_, full, err := runHelper(t, source.helper(), nil, "export", "2001", "api-data")
	if err != nil {
		t.Fatal(err)
	}
	_, empty, err := runHelper(t, source.helper(), nil, "export", "2001", "cache")
	if err != nil {
		t.Fatal(err)
	}
	p := newFakePodman(t)
	for name, archive := range map[string][]byte{"api-data": full, "cache": empty} {
		if code, _, err := runHelper(t, p.helper(), bytes.NewReader(archive), "import", "2001", name); code != zonevol.OK {
			t.Fatalf("import %s: %v (%d)", name, err, code)
		}
	}
	if code, _, err := runHelper(t, p.helper(), nil, "create", "2001", "sock"); code != zonevol.OK {
		t.Fatalf("create: %v (%d)", err, code)
	}
	snapshot := func() []string {
		var all []string
		filepath.Walk(p.root, func(path string, info os.FileInfo, err error) error {
			if err == nil {
				all = append(all, fmt.Sprintf("%s %v %d %d", path, info.Mode(), info.Size(), info.ModTime().UnixNano()))
			}
			return nil
		})
		return all
	}
	before := snapshot()
	h := p.helper()
	for _, c := range []struct {
		args []string
		code int
	}{
		{[]string{"api-data", "--imported", "--nonempty"}, zonevol.OK},
		{[]string{"api-data", "--imported"}, zonevol.OK},
		{[]string{"cache", "--imported"}, zonevol.OK},
		{[]string{"cache", "--imported", "--nonempty"}, zonevol.Empty},
		{[]string{"sock"}, zonevol.OK},
		{[]string{"sock", "--imported"}, zonevol.Shape},
		{[]string{"api-data"}, zonevol.Shape},
		{[]string{"gone"}, zonevol.Missing},
		{[]string{"sock", "--nonempty"}, zonevol.Usage},
	} {
		if code, err := checkOnly(t, p, h, c.args...); code != c.code || (code == zonevol.OK) != (err == nil) {
			t.Errorf("check %q: %v (%d), want %d", c.args, err, code, c.code)
		}
	}
	if after := snapshot(); !slices.Equal(before, after) {
		t.Errorf("the check changed the volumes:\n%q\n%q", before, after)
	}
	// A disposable volume that an app filled since, as a release that is
	// tried again finds it.
	os.WriteFile(filepath.Join(p.dir("sock"), "app.sock"), nil, 0o600)
	p.copyUp["sock"] = false
	if code, err := checkOnly(t, p, h, "sock"); code != zonevol.OK {
		t.Errorf("a used disposable volume: %v (%d)", err, code)
	}
}

func TestACheckRefusesAVolumeThatIsNotPlainOrAsCreated(t *testing.T) {
	for what, c := range map[string]struct {
		change func(t *testing.T, p *fakePodman, h *volumeHelper)
		code   int
	}{
		"a link for the folder": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			os.RemoveAll(p.dir("db"))
			os.Symlink(t.TempDir(), p.dir("db"))
		}, zonevol.Unsupported},
		"a mount in the folder": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			read := h.read
			h.read = func(path string) ([]byte, error) {
				if path == "/proc/self/mountinfo" {
					return []byte(mountTable + "500 22 0:80 / " + p.dir("db") + " rw - nfs4 nas:/x rw\n"), nil
				}
				return read(path)
			}
		}, zonevol.Unsupported},
		"a bind volume": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.options["db"] = map[string]string{"type": "none", "o": "bind", "device": "/srv/music"}
		}, zonevol.Unsupported},
		"options dropped": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.options["db"] = map[string]string{}
		}, zonevol.Shape},
		"a Podman that does not answer": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			p.broken = "volume"
		}, zonevol.Podman},
		"outside the zone": {func(t *testing.T, p *fakePodman, h *volumeHelper) {
			h.euid = 1000
		}, zonevol.NotConfined},
	} {
		p := newFakePodman(t)
		owner := [2]int{os.Getuid(), os.Getgid()}
		if _, err := p.helper().create("db", &owner); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(p.dir("db"), "seed"), nil, 0o600)
		h := p.helper()
		c.change(t, p, &h)
		if code, _, err := runHelper(t, h, nil, "check", "2001", "db", "--imported", "--nonempty"); code != c.code || err == nil {
			t.Errorf("%s: %v (%d), want %d", what, err, code, c.code)
		}
	}
}

func TestAnEmptyFolderIsToldByOneName(t *testing.T) {
	dir := t.TempDir()
	if empty, err := emptyFolder(dir); err != nil || !empty {
		t.Errorf("an empty folder: %v, %v", empty, err)
	}
	os.WriteFile(filepath.Join(dir, ".hidden"), nil, 0o600)
	if empty, err := emptyFolder(dir); err != nil || empty {
		t.Errorf("a folder with a hidden file: %v, %v", empty, err)
	}
	link := filepath.Join(t.TempDir(), "link")
	os.Symlink(dir, link)
	if _, err := emptyFolder(link); err == nil {
		t.Error("a link is followed")
	}
	if _, err := emptyFolder(filepath.Join(dir, ".hidden")); err == nil {
		t.Error("a file is taken for a folder")
	}
}
