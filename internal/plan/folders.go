package plan

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/zone"
)

// FoldersDir holds the apps' views of shared folders: FoldersDir/<app>/<name>.
const FoldersDir = config.FoldersDir

// Sharing is what shared folders need to know about one machine: whose
// folders an app may be given, and where the config folder is, which no app
// is given.
type Sharing struct {
	Owner Owner
	// Config is the config folder, as a full path.
	Config string
}

// Owner is the user that the settings name (owner = ...), as the machine
// has that user. Only a folder of this user can be shared with an app.
type Owner struct {
	// Name is "" when no setting names an owner: hive is not set up on the
	// machine.
	Name string
	// Found says that the machine has a user of that name; UID, GID and
	// Home are that user's.
	Found    bool
	UID, GID int
	Home     string
}

// Folder is one shared folder of one app: a folder of the machine's owner,
// and the view of it that the app's container mounts.
//
// The view is the same folder mounted a second time, with a translation of
// owners (an ID-mapped mount): what belongs to the owner on disk appears in
// the view as belonging to the app's process, and what the app creates
// there is stored as the owner's. Root makes the mount, with a unit of
// systemd that hive writes: rootless Podman cannot.
type Folder struct {
	App, Zone string
	Name      string
	// Source is the app's hive.conf in the config folder, for messages.
	Source string
	// Path is the folder on the machine, and View where the app's view of
	// it is mounted.
	Path, View string
	ReadOnly   bool
	Used       bool
	Owner      Owner
	// As is the app's process inside its container, and AsUID and AsGID
	// what that is on the machine: the IDs the owner's files appear under.
	As           config.Identity
	AsUID, AsGID int
	// ZoneUID is the user of the app's zone, whose user manager starts
	// after the view is mounted.
	ZoneUID int
	// Dir is the folder that holds the app's views. Only the app's zone
	// can enter it: through a view, files that everyone may read on disk
	// could be read by every user of the machine, the other zones included.
	Dir Dir
	// Unit is the mount unit, and UnitName its name, which systemd works
	// out from View.
	Unit     File
	UnitName string
}

// Folders lists every shared folder of the plan, in the order of the zones
// and apps.
func (d *Desired) Folders() []*Folder {
	var all []*Folder
	for i := range d.Zones {
		for j := range d.Zones[i].Apps {
			for k := range d.Zones[i].Apps[j].Folders {
				all = append(all, &d.Zones[i].Apps[j].Folders[k])
			}
		}
	}
	return all
}

// Folder finds the shared folder whose view is at a path, or nil.
func (a *App) Folder(view string) *Folder {
	for i := range a.Folders {
		if a.Folders[i].View == view {
			return &a.Folders[i]
		}
	}
	return nil
}

func buildFolders(ac config.App, z *Zone, sharing Sharing) []Folder {
	var folders []Folder
	for _, fc := range ac.Folders {
		f := Folder{
			App: ac.Name, Zone: z.Name, Name: fc.Name,
			Source:   ac.HiveConfPath(),
			Path:     fc.Path,
			View:     config.ViewPath(ac.Name, fc.Name),
			ReadOnly: fc.ReadOnly,
			Used:     fc.Used,
			Owner:    sharing.Owner,
			As:       ac.As,
			ZoneUID:  z.UID,
			Dir:      Dir{Path: FoldersDir + "/" + ac.Name, Mode: 0o750, GID: z.UID},
		}
		f.AsUID, f.AsGID = ac.As.OnMachine(z.UID)
		f.UnitName = MountUnit(f.View)
		f.Unit = rootFile(SystemUnitsDir+"/"+f.UnitName, mountUnit(&f))
		folders = append(folders, f)
	}
	return folders
}

// The options every view is mounted with, whatever the folder: no program
// of it runs from the view, with or without the rights of its file, and no
// device file in it is a device.
const viewOptions = "nosuid,nodev,noexec"

// Options are the mount options of the view, with its translation of owners:
// in the view, the owner's user is the app's user and the owner's own group
// is the app's group. Every other group is left as it is on the disk (see
// groupRanges); no other user is translated, so a file of another user
// belongs to nobody in the view, and the app can read it at most.
//
// mount(8) writes the fields of X-mount.idmap as "ID in the view, ID on
// disk"; the kernel that this was tried on (6.12, util-linux 2.41) takes
// them the other way round, as written here: the ID on disk first.
func (f *Folder) Options() string {
	mode := "rw"
	if f.ReadOnly {
		mode = "ro"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "bind,%s,%s,X-mount.idmap=u:%d:%d:1", mode, viewOptions, f.Owner.UID, f.AsUID)
	for _, r := range groupRanges(f.Owner.GID, f.AsGID, f.ZoneUID) {
		fmt.Fprintf(&b, " g:%d:%d:%d", r.Disk, r.View, r.Count)
	}
	return b.String()
}

// LastSameGroup is the last group number that a view leaves as it is on the
// disk. Past it nothing is translated: such a group has no number in the
// view.
const LastSameGroup = 65535

// NoID is what the machine shows for a user or a group that a view does not
// translate (the kernel's "overflow" ID, which has the name nobody).
const NoID = 65534

// idRange is one field of a translation: count IDs in a row, from Disk on
// the disk, are the IDs from View on in the view.
type idRange struct {
	Disk, View, Count int
}

// groupRanges is the translation of groups of a view, in the order of the
// numbers on the disk.
//
// The owner's own group is the app's group (asGroup, a number of the
// machine). Every other group from 0 to LastSameGroup is itself in the
// view. To the app such a group is no group of its container: it shows as
// "nobody", and the app cannot give it to a file, whatever capabilities it
// has. But the owner's files that have such a group are the app's to use
// like the others, since their user is the app's: a library whose files
// have the group "users" or a group of the family is the app's as a whole.
//
// One number is left out, always: the group of the app's zone, which has
// the number of the zone's user. It is group 0 inside every container of
// the zone, so with it in the view a container of the zone could leave
// files of the owner's with the zone's group on the disk, setgid included.
//
// No number of the view is written twice, which mount refuses. The numbers
// that stay themselves are at most LastSameGroup, and an app's group on the
// machine is either the number of its zone's user, which is left out, or a
// sub-ID of the zone (config.Identity.OnMachine): zone users start at
// zone.UIDFirst and the sub-IDs of the first one at zone.UIDFirst *
// zone.SubIDCount, far above (TestGroupsOfAZoneAreNoSameGroups).
func groupRanges(ownerGroup, asGroup, zoneGroup int) []idRange {
	var ranges []idRange
	same := func(first, last int) {
		if first <= last {
			ranges = append(ranges, idRange{Disk: first, View: first, Count: last - first + 1})
		}
	}
	// The numbers that are not themselves in the view, in order. A range of
	// no number is not written: mount refuses "g:0:0:0".
	from := 0
	for _, out := range []int{min(ownerGroup, zoneGroup), max(ownerGroup, zoneGroup)} {
		if out < from || out > LastSameGroup {
			continue
		}
		same(from, out-1)
		from = out + 1
	}
	same(from, LastSameGroup)
	ranges = append(ranges, idRange{Disk: ownerGroup, View: asGroup, Count: 1})
	slices.SortFunc(ranges, func(a, b idRange) int { return cmp.Compare(a.Disk, b.Disk) })
	return ranges
}

// GroupInView is the number that a group of the disk has in the view, for
// a process of the machine itself: the app's for the owner's own group, the
// same for the groups that are left as they are, and NoID for the rest.
func (f *Folder) GroupInView(group int) int {
	for _, r := range groupRanges(f.Owner.GID, f.AsGID, f.ZoneUID) {
		if group >= r.Disk && group < r.Disk+r.Count {
			return r.View + group - r.Disk
		}
	}
	return NoID
}

// mountUnit writes the unit of systemd that mounts a view. The unit is
// enabled, so that the view is there at boot, before the zone starts.
func mountUnit(f *Folder) []byte {
	// systemd reads % as the start of a specifier.
	plain := func(s string) string { return strings.ReplaceAll(s, "%", "%%") }
	does := "reads and writes"
	if f.ReadOnly {
		does = "reads"
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# The view of a folder of this machine for one app. Written by "hive apply":
# edit the app's hive.conf in the config folder ([folders]), not this file.
#
#   app:      %s, of the zone %s (%s)
#   folder:   %s, which the app %s
#   on disk:  the files are %s's (%d:%d), and stay so
#   in view:  %s's user is %d and %s's own group is %d: the
#             user and the group of the app's process on this machine
#             (%s inside its container)
#
# The folder is mounted a second time, where the app's zone can reach it,
# with a translation of owners between the two. What the app creates in the
# view is stored as %s's.
#
# Every other group is left as it is on the disk: the app sees it as
# "nobody" and cannot give it to a file. That is every number from 0 to
# %d but one: %d, the group of the app's zone, which is group 0 inside
# every container of the zone.

[Unit]
Description=hive: %s, shared with the app %s
# Without this, systemd would create a folder that is missing itself, as
# root's, and mount that.
AssertPathIsDirectory=%s
# The view is there before the zone starts its apps.
Before=%s

[Mount]
What=%s
Where=%s
Type=none
# In X-mount.idmap, "u:" is for users and "g:" for groups, each with three
# numbers: the first ID on the disk, the first ID in the view, and how many
# IDs in a row.
Options=%s
# What is under the view when it is not mounted: a folder that nobody reads.
DirectoryMode=0000

[Install]
WantedBy=multi-user.target
`,
		f.App, f.Zone, f.Source,
		f.Path, does,
		f.Owner.Name, f.Owner.UID, f.Owner.GID,
		f.Owner.Name, f.AsUID, f.Owner.Name, f.AsGID, f.As, f.Owner.Name,
		LastSameGroup, f.ZoneUID,
		plain(f.Path), f.App,
		plain(f.Path),
		zone.Manager(f.ZoneUID),
		plain(f.Path), f.View, f.Options())
	return []byte(b.String())
}

// mountUnitPrefix starts the name of the mount unit of every view.
var mountUnitPrefix = strings.TrimSuffix(MountUnit(FoldersDir), ".mount") + "-"

// MountUnit is the name systemd gives the mount unit of a path: the path
// without its first "/", with "-" for "/" and \xNN for every byte that is
// not a letter, a digit, ":", "_" or a "." after the first place.
func MountUnit(where string) string {
	p := strings.Trim(where, "/")
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		switch {
		case c == '/':
			b.WriteByte('-')
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == ':', c == '_', c == '.' && i > 0:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, `\x%02x`, c)
		}
	}
	return b.String() + ".mount"
}

// ViewOfUnit is the reverse of MountUnit for the unit of a view: the path
// of the view. ok is false for a unit that is not a view's.
func ViewOfUnit(unit string) (view string, ok bool) {
	name, isMount := strings.CutSuffix(unit, ".mount")
	if !isMount || !strings.HasPrefix(name, mountUnitPrefix) {
		return "", false
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		switch {
		case name[i] == '-':
			b.WriteByte('/')
		case name[i] == '\\' && i+3 < len(name) && name[i+1] == 'x':
			var c byte
			if _, err := fmt.Sscanf(name[i+2:i+4], "%02x", &c); err != nil {
				return "", false
			}
			b.WriteByte(c)
			i += 3
		default:
			b.WriteByte(name[i])
		}
	}
	view = "/" + b.String()
	// A view is FoldersDir/<app>/<name>, and its unit has no other name.
	rest := strings.Split(strings.TrimPrefix(view, FoldersDir+"/"), "/")
	if len(rest) != 2 || !zone.ValidName(rest[0]) || !zone.ValidName(rest[1]) || MountUnit(view) != unit {
		return "", false
	}
	return view, true
}

// Translation says in words what the view does to the owners of files.
func (f *Folder) Translation() string {
	mode := ""
	if f.ReadOnly {
		mode = ", read-only"
	}
	return fmt.Sprintf("%s's user and own group appear there as %d:%d, the app's; every other group is left as it is on the disk%s", f.Owner.Name, f.AsUID, f.AsGID, mode)
}

// OptionsOf reads the mount options out of the unit of a view, as hive
// writes it. ok is false when the unit has no such line.
func OptionsOf(unit []byte) (options string, ok bool) {
	for line := range strings.SplitSeq(string(unit), "\n") {
		if options, ok = strings.CutPrefix(line, "Options="); ok {
			return options, true
		}
	}
	return "", false
}
