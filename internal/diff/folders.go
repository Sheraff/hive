package diff

import (
	"cmp"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// What a folder holds when it is somebody's home, or a copy of one: the
// keys and settings of a user. An app that writes there could log in as
// that user, or have a command run at the user's next login.
var homeMarks = []string{".ssh", ".gnupg", ".config", ".profile", ".bashrc"}

// hiveDirs are hive's own places. No app is given one, or a folder around
// or inside one: the secrets, the zones' homes, the other apps' views.
var hiveDirs = []string{plan.EtcDir, "/var/lib/hive"}

// folderRules refuses, before anything changes, a shared folder that the
// machine does not allow. A line in the config must not hand an app a
// folder of root or of another user, a home, or a place of hive's own.
func (c *comparer) folderRules(d *plan.Desired) {
	folders := d.Folders()
	if len(folders) == 0 {
		return
	}
	owner := d.Sharing.Owner
	switch {
	case owner.Name == "":
		c.refuse("%s: an app shares a folder of this machine's owner, and no setting names an owner: hive is not set up on this machine. Set it up first: sudo hive setup --owner <your user name> --config <config folder>", folders[0].Source)
		return
	case !owner.Found:
		c.refuse("%s: an app shares a folder of this machine's owner, and the owner that hive's settings name, %s, is not a user of this machine. Correct the line \"owner\" of the settings.", folders[0].Source, owner.Name)
		return
	}
	for _, f := range folders {
		if problem := c.folderProblem(d, f); problem != "" && c.err == nil {
			c.refuse("%s: %s = %s: %s", f.Source, f.Name, f.Path, problem)
		}
	}
}

// folderProblem returns why one folder is not shared, or "".
func (c *comparer) folderProblem(d *plan.Desired, f *plan.Folder) string {
	owner := d.Sharing.Owner
	if config := d.Sharing.Config; config != "" && related(f.Path, config) {
		return fmt.Sprintf("the config folder is %s. No app is given the config folder, a folder inside it or a folder around it: an app that can write there decides what the next \"hive apply\" does.", config)
	}
	for _, dir := range hiveDirs {
		if related(f.Path, dir) {
			return fmt.Sprintf("%s is hive's own. No app is given it, a folder inside it or a folder around it.", dir)
		}
	}
	users := make([]state.User, 0, len(c.users))
	for _, u := range c.users {
		users = append(users, u)
	}
	slices.SortFunc(users, func(a, b state.User) int { return cmp.Or(cmp.Compare(a.UID, b.UID), cmp.Compare(a.Name, b.Name)) })
	for _, u := range users {
		const why = "An app is given a folder inside a home, never a whole home: a home holds the keys and settings of its user."
		switch {
		case !strings.HasPrefix(u.Home, "/") || u.Home == "/":
		case f.Path == u.Home:
			return fmt.Sprintf("this is the home of %s. %s", u.Name, why)
		case inside(u.Home, f.Path):
			return fmt.Sprintf("this folder holds the home of %s (%s). %s", u.Name, u.Home, why)
		}
	}

	// Every folder on the way is a real folder: a link could be turned
	// towards another folder after this check.
	parts := strings.Split(strings.TrimPrefix(f.Path, "/"), "/")
	var info state.Info
	for i := range parts {
		at := "/" + strings.Join(parts[:i+1], "/")
		info = c.stat(at)
		if c.err != nil {
			return ""
		}
		whole := at == f.Path
		switch {
		case info.Kind == state.Absent && whole:
			return "there is no such folder on this machine. Make it as " + owner.Name + ", or correct the line."
		case info.Kind == state.Absent:
			return fmt.Sprintf("there is no such folder on this machine: %s does not exist.", at)
		case info.Kind == state.Link && whole:
			return "this is a link. Write the path of the folder itself: hive follows no link to a shared folder."
		case info.Kind == state.Link:
			return fmt.Sprintf("%s is a link. Write the path of the folder itself: hive follows no link to a shared folder.", at)
		case info.Kind != state.Dir && whole:
			return "this is not a folder."
		case info.Kind != state.Dir:
			return fmt.Sprintf("%s is not a folder.", at)
		}
	}
	if info.UID != owner.UID {
		return fmt.Sprintf("it belongs to %s. An app shares a folder of %s, the owner that hive's settings name, and of nobody else.", c.userName(info.UID), owner.Name)
	}
	names := c.list(f.Path)
	for _, mark := range homeMarks {
		if slices.Contains(names, mark) {
			return fmt.Sprintf("it holds %s, as a home does: the keys and settings of a user, which no app is given. Share a folder that holds only what the app works on.", mark)
		}
	}
	return ""
}

// userName names the user with an ID, for a message.
func (c *comparer) userName(uid int) string {
	var names []string
	for _, u := range c.users {
		if u.UID == uid {
			names = append(names, u.Name)
		}
	}
	if len(names) == 0 {
		return fmt.Sprintf("the user ID %d", uid)
	}
	slices.Sort(names)
	return names[0]
}

// inside reports whether path is below dir, and related whether one of the
// two is the other or holds it.
func inside(path, dir string) bool {
	return strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

func related(a, b string) bool {
	return a == b || inside(a, b) || inside(b, a)
}

// ViewProblem says what is wrong with the view of a shared folder on the
// machine, in a few words, or "" when it is mounted as the plan has it: it
// shows the folder that the config names, with the owner's files under the
// IDs of the app's process, and with the options of every view.
//
// "The folder that the config names" is checked on the folder itself, not
// on its name: the view and the path lead to the same folder of the same
// disk. A folder that was moved away and made again under its name is
// another folder, and its view still shows the first one.
//
// The translation of owners is looked at in two places. The folder itself
// shows, in the view, the IDs that the plan gives its user and its group.
// And the unit that mounts the view has the options of the plan: the
// kernel does not say what translation a mount has, and the folder shows
// one user and one group of it. A unit with other options means a view
// that was mounted with them. (That the two go together is kept by the
// order of an apply: a view is unmounted before its unit changes.)
func ViewProblem(r state.Reader, f *plan.Folder) (string, error) {
	mount, err := r.Mount(f.View)
	if err != nil {
		return "", err
	}
	if !mount.Mounted {
		return notMounted, nil
	}
	folder, err := r.Stat(f.Path)
	if err != nil {
		return "", err
	}
	view, err := r.Stat(f.View)
	if err != nil {
		return "", err
	}
	var wrong []string
	if folder.Kind != state.Dir || folder.Dev != view.Dev || folder.Ino != view.Ino {
		return fmt.Sprintf("it shows another folder than the one that is at %s now", f.Path), nil
	}
	// The folder is the owner's, with the owner's own group or another.
	asGID := f.GroupInView(folder.GID)
	if !mount.IDMapped || view.UID != f.AsUID || view.GID != asGID {
		wrong = append(wrong, fmt.Sprintf("%s's files appear there as %d:%d, not as %d:%d", f.Owner.Name, view.UID, view.GID, f.AsUID, asGID))
	}
	switch {
	case f.ReadOnly && !mount.ReadOnly:
		wrong = append(wrong, "it can be written, and the app only reads it")
	case !f.ReadOnly && mount.ReadOnly:
		wrong = append(wrong, "it is read-only, and the app writes it")
	}
	var lacks []string
	for _, option := range []struct {
		name string
		set  bool
	}{{"nosuid", mount.NoSuid}, {"nodev", mount.NoDev}, {"noexec", mount.NoExec}} {
		if !option.set {
			lacks = append(lacks, option.name)
		}
	}
	if len(lacks) > 0 {
		wrong = append(wrong, "it is mounted without "+strings.Join(lacks, ", "))
	}
	// Said only when nothing above says what differs: those say it better.
	if len(wrong) == 0 {
		problem, err := unitProblem(r, f)
		if err != nil {
			return "", err
		}
		if problem != "" {
			wrong = append(wrong, problem)
		}
	}
	return strings.Join(wrong, "; "), nil
}

// notMounted is what ViewProblem says of a view that is not mounted.
const notMounted = "it is not mounted"

// unitProblem says what the unit of a view, as the machine has it, lacks to
// be the one that mounted the view as the plan has it, or "". A unit that
// is missing says nothing about how the view was mounted, and one with
// other options says that it was mounted with those.
func unitProblem(r state.Reader, f *plan.Folder) (string, error) {
	const missing = "the unit that mounts it is not there, so nothing says how it was mounted"
	info, err := r.Stat(f.Unit.Path)
	if err != nil {
		return "", err
	}
	if info.Kind != state.File {
		return missing, nil
	}
	unit, err := r.ReadFile(f.Unit.Path)
	if err != nil {
		return "", err
	}
	if options, ok := plan.OptionsOf(unit); !ok || options != f.Options() {
		return "the unit that mounts it has other options than it must have", nil
	}
	return "", nil
}

func (c *comparer) viewProblem(f *plan.Folder) string {
	return ask(c, func() (string, error) { return ViewProblem(c.r, f) })
}

// folders compares the views of a zone's apps with the machine. It comes
// before the zone's user manager is looked at: a manager that starts, at
// boot or here, starts the zone's apps itself, and a view is there before
// the app that mounts it.
//
// It returns the apps whose view is mounted (again) by this run: their
// container holds the view as it was when it started, or holds none, and
// is started again.
func (c *comparer) folders(z *plan.Zone) (mounted map[string]bool) {
	mounted = map[string]bool{}
	// What comes after the units of the zone's views are written, once
	// systemd has read them: the mounts.
	var after []Change
	var rewrittenViews []*plan.Folder
	for i := range z.Apps {
		a := &z.Apps[i]
		for j := range a.Folders {
			f := &a.Folders[j]
			c.planned[f.View] = true
			if j == 0 {
				c.dir(z.Name, &f.Dir)
			}
			at := len(c.res.Changes)
			// The view is looked at as the machine has it now, its unit
			// included, before the unit is compared.
			problem := c.viewProblem(f)
			rewritten := c.file(z.Name, &f.Unit)
			if rewritten {
				rewrittenViews = append(rewrittenViews, f)
			}
			switch {
			case problem == notMounted:
				after = append(after, Change{Kind: MountFolder, Scope: z.Name, Folder: f, Creates: true,
					Text: fmt.Sprintf("mount %s for %s at %s (%s)", f.Path, a.Name, f.View, f.Translation())})
				mounted[a.Name] = true
			case problem != "":
				// What comes before the unit changes, in this order. The
				// container holds a mount of its own of the view as it was:
				// the app is stopped before the view changes under it. And
				// the view is unmounted before its unit is written again:
				// an apply that ends between the two leaves a view that is
				// not mounted, which the next one mounts. A view that is
				// still mounted under a unit that changed could not be told
				// from one that is right.
				var first []Change
				if c.zoneUnitActive(z.UID, a.Unit) {
					first = append(first, Change{Kind: ZoneStop, Scope: z.Name, Zone: z, Folder: f, Unit: a.Unit,
						Text: fmt.Sprintf("stop %s: its folder %s is mounted again", a.Unit, f.Name)})
				}
				if rewritten {
					first = append(first, Change{Kind: UnmountFolder, Scope: z.Name, Zone: z, Folder: f, Unit: f.UnitName, Path: f.View,
						Text: fmt.Sprintf("unmount %s: its unit changes", f.View)})
				}
				c.res.Changes = slices.Insert(c.res.Changes, at, first...)
				after = append(after, Change{Kind: MountFolder, Scope: z.Name, Folder: f,
					Text: fmt.Sprintf("mount %s for %s again at %s (%s): %s", f.Path, a.Name, f.View, f.Translation(), problem)})
				mounted[a.Name] = true
			case !c.systemUnit(f.UnitName).Enabled:
				after = append(after, Change{Kind: EnableUnit, Scope: z.Name, Unit: f.UnitName,
					Text: fmt.Sprintf("enable %s, which mounts %s for %s at boot", f.UnitName, f.Path, a.Name)})
			}
		}
	}
	// One reload for all the units of the zone's views that were written,
	// then the mounts.
	if len(rewrittenViews) > 0 {
		ch := Change{Kind: ReloadSystemd, Scope: z.Name, Text: "make systemd read its units again"}
		if len(rewrittenViews) == 1 {
			ch.Folder = rewrittenViews[0]
		}
		c.add(ch)
	}
	for _, change := range after {
		c.add(change)
	}
	return mounted
}

// machineView is the view of a shared folder as the machine has it: its
// mount point, its unit, or both.
type machineView struct {
	View, Unit string
	// Zone is the ID of the zone that can enter the folder of the view's
	// app: the zone the view was made for. -1 when that folder is gone.
	Zone int
}

// machineViews lists the views that the machine has, by their path: the
// folders under plan.FoldersDir and the mount units that are named after
// one.
func (c *comparer) machineViews() []machineView {
	if c.views != nil {
		return c.views
	}
	c.views = []machineView{}
	seen := map[string]bool{}
	add := func(view string) {
		if seen[view] {
			return
		}
		seen[view] = true
		v := machineView{View: view, Unit: plan.MountUnit(view), Zone: -1}
		if info := c.stat(path.Dir(view)); info.Kind == state.Dir {
			v.Zone = info.GID
		}
		c.views = append(c.views, v)
	}
	for _, app := range c.list(plan.FoldersDir) {
		for _, name := range c.list(plan.FoldersDir + "/" + app) {
			add(plan.FoldersDir + "/" + app + "/" + name)
		}
	}
	for _, name := range c.list(plan.SystemUnitsDir) {
		if view, ok := plan.ViewOfUnit(name); ok {
			add(view)
		}
	}
	slices.SortFunc(c.views, func(a, b machineView) int { return cmp.Compare(a.View, b.View) })
	return c.views
}

// staleFolders takes away the views of a zone that the config no longer
// has: the app is gone, or the line is. It comes after the zone's
// containers: an app is stopped, or started again without the folder,
// before its view is unmounted.
//
// Only the view goes: its unit, and the empty folder it was mounted on.
// The owner's folder is not touched.
func (c *comparer) staleFolders(z *plan.Zone) {
	removed := false
	for _, v := range c.machineViews() {
		if c.planned[v.View] || v.Zone != z.UID {
			continue
		}
		c.add(Change{Kind: RemoveFolder, Scope: z.Name, Unit: v.Unit, Path: v.View,
			Text: fmt.Sprintf("unmount %s and remove its unit, %s: no app has this folder in its file any more", v.View, v.Unit)})
		removed = true
	}
	if removed {
		c.add(Change{Kind: ReloadSystemd, Scope: z.Name, Text: "make systemd read its units again"})
	}
}

// strayFolders takes away the views that belong to no zone at all. The
// views of a zone whose folder is gone stay, like the zone itself, until
// "hive prune" deletes both: its apps still run with them.
func (c *comparer) strayFolders(d *plan.Desired) {
	zones := map[int]bool{}
	for _, z := range d.Zones {
		zones[z.UID] = true
	}
	left := map[int]bool{}
	for _, u := range c.users {
		if zone.IsUID(u.UID) && !zones[u.UID] {
			left[u.UID] = true
		}
	}
	removed := false
	for _, v := range c.machineViews() {
		if c.planned[v.View] || zones[v.Zone] {
			continue
		}
		if left[v.Zone] {
			c.note("Zone ID %d retains the shared view %q. Access may continue. To revoke it, restore the zone config and remove the share before applying. See hive share --help.", v.Zone, v.View)
			continue
		}
		c.add(Change{Kind: RemoveFolder, Scope: Zones, Unit: v.Unit, Path: v.View,
			Text: fmt.Sprintf("unmount %s and remove its unit, %s: no zone has this folder", v.View, v.Unit)})
		removed = true
	}
	if removed {
		c.add(Change{Kind: ReloadSystemd, Scope: Zones, Text: "make systemd read its units again"})
	}
}
