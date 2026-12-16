// Package zonevol is the fixed contract between hive's service and the
// helper that copies one named Podman volume of a zone, for backups.
//
// The service never reads or writes a volume itself. It asks the zone, as
// the zone's user and under the zone's settings (Machine.InZone), to run
// "podman unshare <hive> __zone-volume <op> <uid> <name>": hive's own
// program, inside the zone's user namespace, where the zone's user is root
// and its sub-IDs are the IDs its containers see. Nothing more is passed: no
// path, no command and no option of the caller. The helper finds the
// volume's folder by asking the zone's Podman, checks it and refuses
// anything that is not a plain local volume.
//
// This package only parses and checks. It runs nothing and writes nothing,
// so that the service and the helper share the same rules and the same
// exit codes.
package zonevol

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

// Verb is the first argument of the hive program that runs the helper.
// main.go hands it to the helper before anything else of the program, and
// the helper refuses to run outside a zone's user namespace.
const Verb = "__zone-volume"

// PodmanPath is the program the service has the zone run, and the one the
// helper asks. "podman unshare" enters the zone's rootless user namespace
// (the one its containers use).
const PodmanPath = "/usr/bin/podman"

// The operations.
const (
	// Size prints an estimate of the archive's size, in bytes.
	Size = "size"
	// Export writes the volume's portable archive to the standard output.
	Export = "export"
	// Create creates a new, empty volume and refuses one that exists.
	Create = "create"
	// Import creates a new volume and fills it from the standard input.
	Import = "import"
	// Check only looks: the volume is a plain local volume in a safe
	// folder, with the options hive gave it (Volume.Shape), and, with
	// NonEmpty, not empty. It writes nothing and prints nothing.
	Check = "check"
)

// The flags, in the only order they may come.
const (
	// Cold is the flag of Size and Export that requires every container
	// that uses the volume to be stopped, before and after the copy.
	Cold = "--cold"
	// Imported is the flag of Check for a volume restored from an archive
	// (Import); without it the volume is a disposable one (Create).
	Imported = "--imported"
	// NonEmpty is the flag of Check, with Imported, for a volume whose
	// archive held more than its root folder: its folder may not be empty.
	NonEmpty = "--nonempty"
)

// Exit codes of the helper. They are far from those of Podman (125-127),
// systemd-run and the shell, so that the service can tell them apart and
// say what happened without passing on anything the zone wrote.
const (
	OK          = 0
	Usage       = 80 // the arguments are not one of the fixed forms
	NotConfined = 81 // not in the zone's user namespace, or not its root
	Missing     = 82 // no such volume
	Exists      = 83 // a volume of that name exists already
	Unsupported = 84 // not a plain local volume, or its folder is not plain
	InUse       = 85 // a container that uses it runs (cold only)
	MountOption = 86 // a container mounts it in a way a copy cannot follow
	Empty       = 87 // a restored volume whose archive held files is empty
	NotEmpty    = 88 // a new volume is not empty
	Archive     = 89 // the archive could not be read or written
	Podman      = 90 // the zone's Podman did not answer
	Changed     = 91 // the containers or the volume changed during the copy
	Shape       = 92 // not the options hive creates a restored or disposable volume with
)

// Message says what an exit code of the helper means, for the volume name
// in the zone uid. Unknown codes and the codes of Podman or systemd-run get
// a general message: the zone's own output is not passed on.
func Message(code int, uid int, name string) string {
	what := fmt.Sprintf("volume %s of the zone with UID %d", name, uid)
	switch code {
	case Usage:
		return fmt.Sprintf("hive's volume helper refused its arguments for %s: the installed hive program may be another version", what)
	case NotConfined:
		return fmt.Sprintf("hive's volume helper for %s did not run as root of the zone's own user namespace", what)
	case Missing:
		return fmt.Sprintf("%s does not exist", what)
	case Exists:
		return fmt.Sprintf("%s exists already; a restore only fills new volumes. Remove it or restore to a fresh machine", what)
	case Unsupported:
		return fmt.Sprintf("%s is not a plain local Podman volume (driver, options, anonymous, a mount or a link in its folder)", what)
	case InUse:
		return fmt.Sprintf("%s is used by a container that is not stopped", what)
	case MountOption:
		return fmt.Sprintf("%s is mounted by a container with an option that keeps writes out of the volume (overlay)", what)
	case Empty:
		return fmt.Sprintf("the restored %s is empty, though its archive was not", what)
	case NotEmpty:
		return fmt.Sprintf("the new %s is not empty", what)
	case Archive:
		return fmt.Sprintf("the archive of %s could not be written or read in full", what)
	case Podman:
		return fmt.Sprintf("the zone's Podman did not describe %s", what)
	case Changed:
		return fmt.Sprintf("the containers that use %s, or the volume itself, changed during the copy", what)
	case Shape:
		return fmt.Sprintf("%s does not have the options hive's restore creates it with", what)
	}
	return fmt.Sprintf("hive's volume helper for %s ended with status %d", what, code)
}

// Podman's own rule for volume names, and the most a folder name may be.
var nameForm = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// ValidName says whether name is a volume name that the helper accepts.
func ValidName(name string) bool {
	return len(name) <= 255 && nameForm.MatchString(name)
}

// Request is one call of the helper.
type Request struct {
	Op   string
	UID  int
	Name string
	Cold bool
	// Imported and NonEmpty are for Check only.
	Imported bool
	NonEmpty bool
}

// flags are the request's flags, in their order.
func (r Request) flags() []string {
	var flags []string
	for _, f := range []struct {
		set  bool
		flag string
	}{{r.Cold, Cold}, {r.Imported, Imported}, {r.NonEmpty, NonEmpty}} {
		if f.set {
			flags = append(flags, f.flag)
		}
	}
	return flags
}

// Command is what the service has the zone uid run for the request: hive's
// program self, in the zone's user namespace.
func Command(self string, r Request) ([]string, error) {
	if err := r.check(); err != nil {
		return nil, err
	}
	if !path.IsAbs(self) {
		return nil, errors.New("the hive program has no absolute path")
	}
	command := []string{PodmanPath, "unshare", self, Verb, r.Op, strconv.Itoa(r.UID), r.Name}
	return append(command, r.flags()...), nil
}

// Parse reads the helper's arguments, after Verb. It accepts exactly what
// Command makes: each flag at most once, in its order.
func Parse(args []string) (Request, error) {
	if len(args) < 3 || len(args) > 5 {
		return Request{}, errors.New("usage: " + Verb + " size|export|create|import|check UID NAME [--cold] [--imported] [--nonempty]")
	}
	uid, err := strconv.Atoi(args[1])
	if err != nil || strconv.Itoa(uid) != args[1] {
		return Request{}, fmt.Errorf("not a zone UID: %q", args[1])
	}
	r := Request{Op: args[0], UID: uid, Name: args[2]}
	for _, flag := range args[3:] {
		switch flag {
		case Cold:
			r.Cold = true
		case Imported:
			r.Imported = true
		case NonEmpty:
			r.NonEmpty = true
		default:
			return Request{}, fmt.Errorf("unknown flag %q", flag)
		}
	}
	if !slices.Equal(r.flags(), args[3:]) {
		return Request{}, fmt.Errorf("flags %q are repeated or out of order", args[3:])
	}
	return r, r.check()
}

func (r Request) check() error {
	switch r.Op {
	case Size, Export:
		if r.Imported || r.NonEmpty {
			return fmt.Errorf("%s takes only %s", r.Op, Cold)
		}
	case Create, Import:
		if r.Cold || r.Imported || r.NonEmpty {
			return fmt.Errorf("%s takes no flag", r.Op)
		}
	case Check:
		if r.Cold {
			return fmt.Errorf("%s takes no %s", r.Op, Cold)
		}
		if r.NonEmpty && !r.Imported {
			return fmt.Errorf("%s is for a volume restored from an archive (%s)", NonEmpty, Imported)
		}
	default:
		return fmt.Errorf("unknown operation %q", r.Op)
	}
	if !zone.IsUID(r.UID) {
		return fmt.Errorf("%d is not the ID of a zone", r.UID)
	}
	if !ValidName(r.Name) {
		return fmt.Errorf("%q is not a volume name", r.Name)
	}
	return nil
}

// Confined checks the ID maps of the helper's user namespace
// (/proc/self/uid_map and gid_map): the namespace of the zone uid, as
// "podman unshare" makes it. Its root is the zone's user and group, and
// every other ID is one of the zone's sub-IDs. The machine's root, or any
// ID of another user, is in neither map. In the machine's own namespace
// ("0 0 4294967295") the helper does not run.
func Confined(uidMap, gidMap string, uid int) error {
	for _, m := range []struct{ what, content string }{{"uid_map", uidMap}, {"gid_map", gidMap}} {
		if err := confined(m.content, uid); err != nil {
			return fmt.Errorf("%s: %w", m.what, err)
		}
	}
	return nil
}

func confined(content string, uid int) error {
	first, last := zone.SubIDs(uid)
	root := false
	lines := 0
	for line := range strings.Lines(content) {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		lines++
		if len(fields) != 3 {
			return fmt.Errorf("unexpected line %q", strings.TrimSpace(line))
		}
		var n [3]int64
		for i, f := range fields {
			v, err := strconv.ParseInt(f, 10, 64)
			if err != nil || v < 0 {
				return fmt.Errorf("unexpected line %q", strings.TrimSpace(line))
			}
			n[i] = v
		}
		inside, outside, count := n[0], n[1], n[2]
		if count < 1 {
			return fmt.Errorf("empty range in %q", strings.TrimSpace(line))
		}
		switch {
		case inside == 0 && outside == int64(uid) && count == 1:
			root = true
		case inside > 0 && outside >= int64(first) && outside+count-1 <= int64(last):
		default:
			return fmt.Errorf("the range %q is not the zone's own", strings.TrimSpace(line))
		}
	}
	if !root || lines == 0 {
		return fmt.Errorf("the zone's ID %d is not root here", uid)
	}
	return nil
}

// A restored volume is created with options of its own, and only it may
// have options. Podman does two things to a new volume at the first mount
// of a container, unless told not to: it copies the image's files into it
// when it is empty (copy-up), and gives its folder the owner of the
// container's user and the mode of the image's folder (chown), also when
// the volume is empty. A volume restored from an archive must stay as the
// archive had it, empty or not, its folder included:
//
//	podman volume create --opt nocopy --opt o=uid=U,gid=G -- name
//
// where U and G own the archive's root folder (IDs of the zone's
// namespace). nocopy stops the copy-up; a uid or gid stops the chown for
// good (Podman's WithVolumeNoChown), and Podman then gives the volume's
// folders that owner when it creates them. Podman keeps such options as
// {"nocopy": "", "o": "uid=U,gid=G", "UID": "U", "GID": "G"}. Nothing else
// of the "o" option (a size, a mount) is accepted.
const NoCopy = "nocopy"

// MostID is the highest ID of a zone's namespace: its root, the zone's
// user, and the zone's sub-IDs.
const MostID = 65536

// RestoreOptions are the arguments of "podman volume create" for a volume
// whose root folder belongs to uid and gid of the namespace.
func RestoreOptions(uid, gid int) ([]string, error) {
	if uid < 0 || gid < 0 || uid > MostID || gid > MostID {
		return nil, fmt.Errorf("the root folder's owner %d:%d is not an ID of a zone", uid, gid)
	}
	return []string{"--opt", NoCopy, "--opt", fmt.Sprintf("o=uid=%d,gid=%d", uid, gid)}, nil
}

// Volume is what the helper needs of "podman volume inspect".
type Volume struct {
	Name        string            `json:"Name"`
	Driver      string            `json:"Driver"`
	Mountpoint  string            `json:"Mountpoint"`
	Options     map[string]string `json:"Options"`
	Anonymous   bool              `json:"Anonymous"`
	NeedsCopyUp bool              `json:"NeedsCopyUp"`
	NeedsChown  bool              `json:"NeedsChown"`
	StorageID   string            `json:"StorageID"`
	// UID and GID are the owner that Podman gave or gives the volume's
	// folder, if any: one it was created with, or the user of a container
	// that mounted it with ":U" or while it was new.
	UID int `json:"UID"`
	GID int `json:"GID"`
}

// ParseVolume reads the output of "podman volume inspect --format json --
// name" and accepts a plain local volume only: the local driver with no
// option (no device, type, size or mount option) but those of a restored
// volume (Restored), named, and kept by Podman in its own folder
// <volumes>/<name>/_data. Its error is Unsupported, or Podman when the
// output is not Podman's.
func ParseVolume(out []byte, name string) (Volume, int, error) {
	var all []Volume
	if err := json.Unmarshal(out, &all); err != nil || len(all) != 1 {
		return Volume{}, Podman, errors.New("not the description of one volume")
	}
	v := all[0]
	_, _, restored := v.Restored()
	switch {
	case v.Name != name:
		return v, Podman, fmt.Errorf("described volume %q, not %q", v.Name, name)
	case v.Driver != "local":
		return v, Unsupported, fmt.Errorf("driver %q, not local", v.Driver)
	case len(v.Options) != 0 && !restored:
		return v, Unsupported, fmt.Errorf("options %v", slices.Sorted(maps.Keys(v.Options)))
	case v.Anonymous:
		return v, Unsupported, errors.New("anonymous")
	case v.StorageID != "":
		return v, Unsupported, errors.New("kept in image storage")
	}
	if err := ValidMountpoint(v.Mountpoint, name); err != nil {
		return v, Unsupported, err
	}
	return v, OK, nil
}

// Restored says whether the volume has exactly the options of a restored
// volume, and with which owner of its root folder.
func (v Volume) Restored() (uid, gid int, ok bool) {
	if len(v.Options) != 4 {
		return 0, 0, false
	}
	if value, ok := v.Options[NoCopy]; !ok || value != "" {
		return 0, 0, false
	}
	uid, okU := canonicalID(v.Options["UID"])
	gid, okG := canonicalID(v.Options["GID"])
	if !okU || !okG || v.Options["o"] != fmt.Sprintf("uid=%d,gid=%d", uid, gid) || v.UID != uid || v.GID != gid {
		return 0, 0, false
	}
	return uid, gid, true
}

// Shape checks the options of a volume that hive created: a restored one
// (imported) has exactly those of RestoreOptions and Podman will not chown
// its folder; a disposable one has none. Nothing else is required of a
// disposable volume: once a container mounted it, Podman copied the image
// into it and chowned it, and a check repeated then still passes.
func (v Volume) Shape(imported bool) error {
	if imported {
		if _, _, ok := v.Restored(); !ok {
			return fmt.Errorf("options %v, not those of a restored volume", slices.Sorted(maps.Keys(v.Options)))
		}
		if v.NeedsChown {
			return errors.New("Podman would still chown the restored volume's folder")
		}
		return nil
	}
	if len(v.Options) != 0 {
		return fmt.Errorf("options %v on a disposable volume", slices.Sorted(maps.Keys(v.Options)))
	}
	return nil
}

func canonicalID(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	if err != nil || strconv.Itoa(n) != s || n < 0 || n > MostID {
		return 0, false
	}
	return n, true
}

// ValidMountpoint accepts the folder where Podman keeps a local volume's
// files: an absolute, clean path that ends in /<name>/_data.
func ValidMountpoint(mountpoint, name string) error {
	if !path.IsAbs(mountpoint) || path.Clean(mountpoint) != mountpoint || strings.ContainsAny(mountpoint, "\x00\n") {
		return fmt.Errorf("folder %q is not a clean absolute path", mountpoint)
	}
	parent, data := path.Split(mountpoint)
	if data != "_data" || path.Base(path.Clean(parent)) != name || path.Clean(parent) == "/"+name {
		return fmt.Errorf("folder %q is not Podman's own folder for %s", mountpoint, name)
	}
	return nil
}

// UsersFormat is the template for "podman container inspect": one line of
// JSON per volume mount of each container.
const UsersFormat = `{{$c := .}}{{range .Mounts}}{{if eq .Type "volume"}}{"name":{{json .Name}},"container":{{json $c.Name}},"state":{{json $c.State.Status}},"options":{{json .Options}}}{{println}}{{end}}{{end}}`

// MostContainers is how many containers of a zone the helper inspects.
const MostContainers = 256

// User is a container that mounts the volume.
type User struct {
	Volume    string   `json:"name"`
	Container string   `json:"container"`
	State     string   `json:"state"`
	Options   []string `json:"options"`
}

// ParseUsers reads the output of "podman container inspect --format
// UsersFormat" and returns the containers that mount the volume name.
func ParseUsers(out string, name string) ([]User, error) {
	var users []User
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var u User
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&u); err != nil || u.Container == "" || u.State == "" {
			return nil, errors.New("not Podman's description of a mount")
		}
		if u.Volume == name {
			users = append(users, u)
		}
	}
	return users, nil
}

// stopped are the states of a container whose processes do not run: it
// cannot write to a volume.
var stopped = map[string]bool{"configured": true, "created": true, "exited": true, "stopped": true}

// CheckUsers refuses a mount that a copy of the volume cannot follow (an
// overlay: the container writes elsewhere) and, for a cold copy, any user
// that is not stopped.
func CheckUsers(users []User, cold bool) (int, error) {
	for _, u := range users {
		for _, o := range u.Options {
			if o == "O" || strings.HasPrefix(o, "upperdir=") || strings.HasPrefix(o, "workdir=") {
				return MountOption, fmt.Errorf("container %s mounts it with %q", u.Container, o)
			}
		}
	}
	if cold {
		for _, u := range users {
			if !stopped[u.State] {
				return InUse, fmt.Errorf("container %s is %s", u.Container, u.State)
			}
		}
	}
	return OK, nil
}

// MountedWithin says whether a mount of the mount table (the content of
// /proc/self/mountinfo) is at dir or inside it. A mount there would put
// files of another file system, or of another place, into the copy.
func MountedWithin(mountinfo, dir string) bool {
	for line := range strings.Lines(mountinfo) {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		at := unescape(fields[4])
		if at == dir || strings.HasPrefix(at, dir+"/") {
			return true
		}
	}
	return false
}

// unescape undoes the kernel's octal escapes of a mount table field
// (space, tab, newline and backslash).
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+4 <= len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Estimate is a generous size of the archive of a tree: each entry's
// header with its name, and each regular file's content in 512-byte blocks.
// The service compares it with the free space before it stops anything.
type Estimate struct {
	bytes int64
}

// Add counts one entry.
func (e *Estimate) Add(name string, size int64) {
	const header, block = 1024, 512
	e.bytes += header + int64(len(name))
	if size > 0 {
		e.bytes += (size + block - 1) / block * block
	}
}

// Bytes is the estimate, with the end of the archive.
func (e *Estimate) Bytes() int64 { return e.bytes + 4096 }
