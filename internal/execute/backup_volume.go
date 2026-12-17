package execute

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/program"
	"github.com/Sheraff/hive/internal/zonevol"
	"golang.org/x/sys/unix"
)

// ZoneVolume is hive's volume helper (package zonevol): main.go runs it
// for the arguments after zonevol.Verb, before anything else of the
// program. The service has a zone run it as "podman unshare <hive>
// __zone-volume ...", so it runs as root of the zone's own user namespace,
// where every file of the zone's volumes belongs to an ID it may set.
//
// It refuses to run anywhere else: the ID maps of its namespace must be the
// zone's and nothing more (zonevol.Confined), so it can never read or write
// as the machine's root. It takes no path: it asks the zone's Podman where
// the volume is and checks that folder. Its exit code is one of zonevol's;
// what it writes on the error output is for a person, and the service does
// not pass it on.
func ZoneVolume(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP)
	defer stop()
	h := realVolumeHelper()
	code, err := h.run(ctx, args, stdin, stdout)
	if err != nil {
		fmt.Fprintf(stderr, "hive %s: %v\n", zonevol.Verb, err)
	}
	return code
}

// volumeHelper is the helper, with what it does on the machine given as
// functions, so that tests can run it on a folder of their own.
type volumeHelper struct {
	// read reads a file of /proc.
	read func(path string) ([]byte, error)
	// euid is the helper's effective user ID, in its namespace.
	euid int
	// owner is who must own the folder that holds a volume's files: root
	// of the namespace, which is the zone's user.
	owner uint32
	// podman runs the zone's Podman with arguments and returns what it
	// printed.
	podman func(args ...string) (program.Result, error)
	export func(ctx context.Context, dir string, out io.Writer) error
	imp    func(ctx context.Context, dir string, in io.Reader) error
	// sync makes what was written to the folder's file system durable.
	sync func(dir string) error
}

func realVolumeHelper() volumeHelper {
	return volumeHelper{
		read:   os.ReadFile,
		euid:   os.Geteuid(),
		owner:  0,
		podman: zonePodman,
		export: func(ctx context.Context, dir string, out io.Writer) error {
			return portable.Export(ctx, dir, false, out)
		},
		imp: func(ctx context.Context, dir string, in io.Reader) error {
			return portable.Import(ctx, dir, false, in)
		},
		sync: syncFS,
	}
}

// podmanAsk is how long a question to the zone's Podman may take.
const podmanAsk = time.Minute

// zonePodman runs the zone's Podman inside the namespace "podman unshare"
// made. Podman knows from its environment that it runs there already
// (_CONTAINERS_USERNS_CONFIGURED and the rest) and which user's storage is
// its: that much of the helper's own environment is passed on, and nothing
// else.
func zonePodman(args ...string) (program.Result, error) {
	return program.Run(program.How{Limit: podmanAsk, Env: podmanEnv(os.Environ())}, zonevol.PodmanPath, args...)
}

func podmanEnv(environ []string) []string {
	var env []string
	for _, kv := range environ {
		key, _, _ := strings.Cut(kv, "=")
		switch {
		case key == "HOME", key == "USER", key == "LOGNAME", key == "XDG_RUNTIME_DIR",
			key == "XDG_CONFIG_HOME", key == "XDG_DATA_HOME", key == "DBUS_SESSION_BUS_ADDRESS",
			strings.HasPrefix(key, "_CONTAINERS_"), strings.HasPrefix(key, "CONTAINERS_"):
			env = append(env, kv)
		}
	}
	return env
}

// volumeFailure is an error with the helper's exit code.
type volumeFailure struct {
	code int
	err  error
}

func (f *volumeFailure) Error() string { return f.err.Error() }

func refuse(code int, format string, a ...any) error {
	return &volumeFailure{code: code, err: fmt.Errorf(format, a...)}
}

func (h volumeHelper) run(ctx context.Context, args []string, stdin io.Reader, stdout io.Writer) (int, error) {
	r, err := zonevol.Parse(args)
	if err != nil {
		return zonevol.Usage, err
	}
	if err := h.confined(r.UID); err != nil {
		return zonevol.NotConfined, err
	}
	switch r.Op {
	case zonevol.Size:
		err = h.size(r, stdout)
	case zonevol.Export:
		err = h.exportVolume(ctx, r, stdout)
	case zonevol.Create:
		_, err = h.create(r.Name, nil)
	case zonevol.Import:
		err = h.importVolume(ctx, r, stdin)
	case zonevol.Check:
		err = h.check(r)
	}
	if err == nil {
		return zonevol.OK, nil
	}
	if f, ok := errors.AsType[*volumeFailure](err); ok {
		return f.code, f.err
	}
	return zonevol.Archive, err
}

// confined refuses to go on outside the zone's user namespace, or as
// another user than its root.
func (h volumeHelper) confined(uid int) error {
	uidMap, err := h.read("/proc/self/uid_map")
	if err != nil {
		return err
	}
	gidMap, err := h.read("/proc/self/gid_map")
	if err != nil {
		return err
	}
	if err := zonevol.Confined(string(uidMap), string(gidMap), uid); err != nil {
		return err
	}
	if h.euid != 0 {
		return errors.New("not root of the zone's user namespace")
	}
	return nil
}

// volume asks the zone's Podman for the volume and checks it and its
// folder. It returns the folder.
func (h volumeHelper) volume(name string) (zonevol.Volume, error) {
	res, err := h.podman("volume", "inspect", "--format", "json", "--", name)
	if err != nil {
		return zonevol.Volume{}, refuse(zonevol.Podman, "podman volume inspect: %v", err)
	}
	if res.Status != 0 {
		// "podman volume exists" tells a missing volume from a Podman
		// that does not answer.
		if ex, err := h.podman("volume", "exists", "--", name); err == nil && ex.Status == 1 {
			return zonevol.Volume{}, refuse(zonevol.Missing, "no volume %s", name)
		}
		return zonevol.Volume{}, refuse(zonevol.Podman, "podman volume inspect ended with status %d", res.Status)
	}
	v, code, err := zonevol.ParseVolume([]byte(res.Stdout), name)
	if err != nil {
		return v, &volumeFailure{code: code, err: err}
	}
	if err := h.plainFolder(v); err != nil {
		return v, err
	}
	return v, nil
}

// plainFolder checks the folder of a volume's files: a real folder, not a
// link and with no link on its way, on the same file system as Podman's
// folder for the volume, which belongs to the namespace's root (or to the
// owner a restored volume was created with) and only it may change, and
// with no mount at it or below it.
func (h volumeHelper) plainFolder(v zonevol.Volume) error {
	dir := v.Mountpoint
	if real, err := filepath.EvalSymlinks(dir); err != nil || real != dir {
		return refuse(zonevol.Unsupported, "the folder %s is reached through a link, or is missing", dir)
	}
	parent, err := os.Lstat(filepath.Dir(dir))
	if err != nil || !parent.IsDir() {
		return refuse(zonevol.Unsupported, "Podman's folder for the volume is not a folder")
	}
	data, err := os.Lstat(dir)
	if err != nil || !data.IsDir() {
		return refuse(zonevol.Unsupported, "the volume's files are not in a folder")
	}
	ps, ok1 := parent.Sys().(*syscall.Stat_t)
	ds, ok2 := data.Sys().(*syscall.Stat_t)
	if !ok1 || !ok2 {
		return refuse(zonevol.Unsupported, "no owner for the volume's folders")
	}
	owner := ps.Uid == h.owner
	if uid, _, restored := v.Restored(); restored && ps.Uid == uint32(uid) {
		owner = true
	}
	if !owner || parent.Mode().Perm()&0o022 != 0 {
		return refuse(zonevol.Unsupported, "Podman's folder for the volume may be changed by another user than the zone's")
	}
	if ps.Dev != ds.Dev {
		return refuse(zonevol.Unsupported, "the volume's files are on another file system than Podman's folder")
	}
	mounts, err := h.read("/proc/self/mountinfo")
	if err != nil {
		return refuse(zonevol.Unsupported, "no mount table: %v", err)
	}
	if zonevol.MountedWithin(string(mounts), dir) {
		return refuse(zonevol.Unsupported, "a file system is mounted in the volume's folder")
	}
	return nil
}

// users lists the containers that mount the volume and checks them. It
// returns the IDs of every container of the zone too, to compare after a
// copy.
func (h volumeHelper) users(name string, cold bool) ([]string, error) {
	ids, err := h.containerIDs()
	if err != nil {
		return nil, err
	}
	var users []zonevol.User
	if len(ids) > 0 {
		res, err := h.podman(append([]string{"container", "inspect", "--format", zonevol.UsersFormat, "--"}, ids...)...)
		if err != nil || res.Status != 0 {
			return nil, refuse(zonevol.Podman, "podman container inspect did not answer")
		}
		users, err = zonevol.ParseUsers(res.Stdout, name)
		if err != nil {
			return nil, refuse(zonevol.Podman, "%v", err)
		}
	}
	if code, err := zonevol.CheckUsers(users, cold); err != nil {
		return nil, &volumeFailure{code: code, err: err}
	}
	again, err := h.containerIDs()
	if err != nil {
		return nil, err
	}
	if !slices.Equal(ids, again) {
		return nil, refuse(zonevol.Changed, "containers were created or removed meanwhile")
	}
	return ids, nil
}

func (h volumeHelper) containerIDs() ([]string, error) {
	res, err := h.podman("ps", "--all", "--quiet", "--no-trunc")
	if err != nil || res.Status != 0 {
		return nil, refuse(zonevol.Podman, "podman ps did not answer")
	}
	ids := strings.Fields(res.Stdout)
	if len(ids) > zonevol.MostContainers {
		return nil, refuse(zonevol.Podman, "more than %d containers", zonevol.MostContainers)
	}
	for _, id := range ids {
		if len(id) != 64 || strings.Trim(id, "0123456789abcdef") != "" {
			return nil, refuse(zonevol.Podman, "podman ps printed something else than container IDs")
		}
	}
	slices.Sort(ids)
	return ids, nil
}

// readable checks a volume that is about to be read and the containers
// that use it.
func (h volumeHelper) readable(r zonevol.Request) (zonevol.Volume, []string, error) {
	v, err := h.volume(r.Name)
	if err != nil {
		return v, nil, err
	}
	ids, err := h.users(r.Name, r.Cold)
	if err != nil {
		return v, nil, err
	}
	return v, ids, nil
}

func (h volumeHelper) size(r zonevol.Request, stdout io.Writer) error {
	v, _, err := h.readable(r)
	if err != nil {
		return err
	}
	var e portable.Estimate
	// The size is asked before the apps stop: a file that a running app
	// removes meanwhile is not an error, only not counted. The service adds
	// a margin for what the apps write meanwhile.
	err = filepath.WalkDir(v.Mountpoint, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path != v.Mountpoint {
			return nil
		}
		if err != nil {
			return err
		}
		info, err := d.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(v.Mountpoint, path)
		if err != nil {
			return err
		}
		return e.Add(rel, info)
	})
	if err != nil {
		return refuse(zonevol.Archive, "cannot read the volume: %v", err)
	}
	_, err = fmt.Fprintf(stdout, "%d\n", e.Bytes())
	return err
}

func (h volumeHelper) exportVolume(ctx context.Context, r zonevol.Request, stdout io.Writer) error {
	v, ids, err := h.readable(r)
	if err != nil {
		return err
	}
	out := bufio.NewWriterSize(stdout, 1<<20)
	if err := h.export(ctx, v.Mountpoint, out); err != nil {
		return refuse(zonevol.Archive, "export: %v", err)
	}
	if err := out.Flush(); err != nil {
		return refuse(zonevol.Archive, "export: %v", err)
	}
	// The same volume, in the same folder, and for a cold copy still no
	// container that runs: nothing started meanwhile.
	after, err := h.volume(r.Name)
	if err != nil {
		return err
	}
	if after.Mountpoint != v.Mountpoint {
		return refuse(zonevol.Changed, "the volume moved during the copy")
	}
	again, err := h.users(r.Name, r.Cold)
	if err != nil {
		if f, ok := errors.AsType[*volumeFailure](err); ok && f.code == zonevol.InUse {
			return refuse(zonevol.Changed, "%v after the copy", f.err)
		}
		return err
	}
	if !slices.Equal(ids, again) {
		return refuse(zonevol.Changed, "containers were created or removed during the copy")
	}
	return nil
}

// create creates a new volume, refusing one that exists, and returns its
// empty folder. "podman volume create" without --ignore refuses a name
// that is taken, so a volume made meanwhile is refused too.
//
// A disposable volume (owner nil) is Podman's ordinary new volume: filled
// from the image and given the container user's owner at its first mount,
// as a volume that the app's own unit creates. A volume to fill from an
// archive gets the options of a restored volume (zonevol.RestoreOptions),
// with the owner of the archive's root folder: Podman then neither copies
// the image into it nor changes its folder, even when it is empty.
func (h volumeHelper) create(name string, owner *[2]int) (string, error) {
	args := []string{"volume", "create", "--driver", "local"}
	if owner != nil {
		options, err := zonevol.RestoreOptions(owner[0], owner[1])
		if err != nil {
			return "", refuse(zonevol.Archive, "%v", err)
		}
		args = append(args, options...)
	}
	res, err := h.podman("volume", "exists", "--", name)
	if err != nil {
		return "", refuse(zonevol.Podman, "podman volume exists: %v", err)
	}
	switch res.Status {
	case 0:
		return "", refuse(zonevol.Exists, "volume %s exists", name)
	case 1:
	default:
		return "", refuse(zonevol.Podman, "podman volume exists ended with status %d", res.Status)
	}
	res, err = h.podman(append(args, "--", name)...)
	if err != nil {
		return "", refuse(zonevol.Podman, "podman volume create: %v", err)
	}
	if res.Status != 0 {
		if ex, err := h.podman("volume", "exists", "--", name); err == nil && ex.Status == 0 {
			return "", refuse(zonevol.Exists, "volume %s was created by someone else", name)
		}
		return "", refuse(zonevol.Podman, "podman volume create ended with status %d", res.Status)
	}
	v, err := h.volume(name)
	if err != nil {
		return "", err
	}
	uid, gid, restored := v.Restored()
	switch {
	case owner == nil && (len(v.Options) != 0 || !v.NeedsCopyUp || !v.NeedsChown):
		return "", refuse(zonevol.Unsupported, "Podman did not create an ordinary new volume")
	case owner != nil && (!restored || uid != owner[0] || gid != owner[1] || v.NeedsChown):
		return "", refuse(zonevol.Unsupported, "Podman did not create the volume with the root folder's owner and no chown")
	}
	entries, err := os.ReadDir(v.Mountpoint)
	if err != nil || len(entries) != 0 {
		return "", refuse(zonevol.NotEmpty, "the new volume is not empty")
	}
	return v.Mountpoint, nil
}

// importVolume fills a new volume. A failure leaves the volume as it is,
// partly filled: a restore is not repeated over it (zonevol.Exists).
func (h volumeHelper) importVolume(ctx context.Context, r zonevol.Request, stdin io.Reader) error {
	owner, archive, err := rootOwner(bufio.NewReaderSize(stdin, 1<<20))
	if err != nil {
		return refuse(zonevol.Archive, "%v", err)
	}
	dir, err := h.create(r.Name, &owner)
	if err != nil {
		return err
	}
	if err := h.imp(ctx, dir, archive); err != nil {
		return refuse(zonevol.Archive, "import: %v", err)
	}
	if err := h.sync(dir); err != nil {
		return refuse(zonevol.Archive, "sync: %v", err)
	}
	// Podman's view of the volume is still the same.
	if _, err := h.volume(r.Name); err != nil {
		return err
	}
	return nil
}

// check looks at a volume that a restore made, and changes nothing: it is
// the plain local volume in a safe folder that volume accepts, with the
// options hive created it with (zonevol.Volume.Shape) and, when its
// archive held files, not empty. It reads one name of the folder at most,
// and prints none.
func (h volumeHelper) check(r zonevol.Request) error {
	v, err := h.volume(r.Name)
	if err != nil {
		return err
	}
	if err := v.Shape(r.Imported); err != nil {
		return refuse(zonevol.Shape, "%v", err)
	}
	if !r.NonEmpty {
		return nil
	}
	empty, err := emptyFolder(v.Mountpoint)
	if err != nil {
		return refuse(zonevol.Unsupported, "cannot read the volume's folder: %v", err)
	}
	if empty {
		return refuse(zonevol.Empty, "the volume's folder is empty")
	}
	return nil
}

// emptyFolder says whether the folder dir, not a link, has no entry. It
// reads one entry at most.
func emptyFolder(dir string) (bool, error) {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return false, err
	}
	f := os.NewFile(uintptr(fd), dir)
	defer f.Close()
	names, err := f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return len(names) == 0, nil
}

// mostRootHeader bounds what rootOwner reads: the root folder's header
// and its records. Package portable checks the whole archive afterwards.
const mostRootHeader = 64 << 10

// rootOwner reads the first entry of an archive, its root folder, for its
// owner, and returns the archive again, whole.
func rootOwner(in io.Reader) ([2]int, io.Reader, error) {
	var seen bytes.Buffer
	tr := tar.NewReader(io.TeeReader(io.LimitReader(in, mostRootHeader), &seen))
	hdr, err := tr.Next()
	if err != nil {
		return [2]int{}, nil, fmt.Errorf("the archive does not begin with its root folder: %v", err)
	}
	if hdr.Name != "./" || hdr.Typeflag != tar.TypeDir {
		return [2]int{}, nil, errors.New("the archive does not begin with its root folder")
	}
	if _, err := zonevol.RestoreOptions(hdr.Uid, hdr.Gid); err != nil {
		return [2]int{}, nil, err
	}
	return [2]int{hdr.Uid, hdr.Gid}, io.MultiReader(&seen, in), nil
}

// syncFS writes the file system of dir to its disk.
func syncFS(dir string) error {
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	return unix.Syncfs(fd)
}
