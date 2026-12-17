package diff

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// CompareHeld lists what a held recovery changes for the machine behind r
// to hold the zones of d without their apps: the firewall, the zones'
// accounts, settings and user managers, their logins and secrets, and the
// views of shared folders, as Compare has them. It plans no Quadlet file of
// a zone, no start of an app and no change of the web proxy: those wait for
// the release, which is an ordinary apply.
//
// The hold is kept by what is not on the machine, not by stopping anything:
// a user manager that starts, at boot too, finds no unit of an app. So an
// installed Quadlet file of a zone, or an app unit that runs, is refused.
func CompareHeld(d *plan.Desired, r state.Reader) (*Result, error) {
	return compare(d, r, true, false)
}

// ReleaseViews lists the changes (MountFolder) that mount the views which
// the release of a held recovery may mount: those that are not mounted, as
// after a boot into a target that does not start them, while all else of
// the zones is as the recovery made it. It reads only.
//
// Check every view before requesting the first mount. A failed mount can
// leave some views in place for a retry. A view that is mounted wrong is
// always a problem, never a view to mount again.
//
// releasing says that a release began: apps may be installed and run.
// Without it an app unit that is there, or runs, is a problem.
func ReleaseViews(d *plan.Desired, r state.Reader, releasing bool) (mounts []Change, problems []string, err error) {
	// Use the very same comparison as apply, including the source and
	// ownership checks, even on a retry with all the views mounted.
	result, err := compare(d, r, true, releasing)
	if err != nil {
		return nil, nil, err
	}
	problems = append(problems, result.Refusals...)
	views := map[string]bool{plan.FoldersDir: true}
	for _, f := range d.Folders() {
		views[f.UnitName], views[f.Unit.Path], views[f.Dir.Path] = true, true, true
		problem, err := unitOverride(r, f.UnitName)
		if err != nil {
			return nil, nil, err
		}
		if problem != "" {
			problems = append(problems, fmt.Sprintf("The view %s of %s has an unexpected unit. %s.", f.View, f.Path, problem))
		}
	}
	missing := slices.ContainsFunc(result.Changes, func(c Change) bool { return c.Kind == MountFolder && c.Creates })
	for _, c := range result.Changes {
		switch {
		case c.Kind == MountFolder && c.Creates:
			problem, err := mountPointProblem(r, c.Folder)
			if err != nil {
				return nil, nil, err
			}
			if problem != "" {
				problems = append(problems, fmt.Sprintf("The view %s of %s cannot be mounted because %s.", c.Folder.View, c.Folder.Path, problem))
			}
			mounts = append(mounts, c)
		case c.Kind == StoreSecret || c.Kind == RegistryLogin:
			// The apply of the release installs the owner's own files.
		case missing || c.Folder != nil || c.Kind == RemoveFolder || views[c.Unit] ||
			c.File != nil && views[c.File.Path] || c.Dir != nil && views[c.Dir.Path]:
			problems = append(problems, fmt.Sprintf("The recovery did not expect this change before release: %s.", c))
		}
	}
	if len(problems) > 0 {
		return nil, problems, nil
	}
	return mounts, nil, nil
}

// mountPointProblem says why the place of a view that is not mounted is not
// the empty folder of root's that its unit left there, or "".
func mountPointProblem(r state.Reader, f *plan.Folder) (string, error) {
	unit, err := r.SystemUnit(f.UnitName)
	if err != nil {
		return "", err
	}
	if unit.Active {
		return f.UnitName + " is active without its mount", nil
	}
	if !unit.Enabled {
		return f.UnitName + " is not enabled", nil
	}
	over, err := r.Mount(path.Dir(f.View))
	if err != nil {
		return "", err
	}
	if over.Mounted {
		return "something else is mounted at " + path.Dir(f.View), nil
	}
	info, err := r.Stat(f.View)
	if err != nil {
		return "", err
	}
	if info.Kind != state.Dir || info.UID != 0 || info.GID != 0 || info.Mode&0o022 != 0 {
		return "its mount point is not a folder of root's that only root can write", nil
	}
	names, err := r.ReadDir(f.View)
	if err != nil {
		return "", err
	}
	if len(names) > 0 {
		return "its mount point holds files that the view would hide", nil
	}
	return "", nil
}

// The folders that systemd reads the machine's units from, as systemd.unit(5)
// lists them: those that come before plan.SystemUnitsDir, and the others.
var (
	unitDirsBefore = []string{"/etc/systemd/system.control", "/run/systemd/system.control", "/run/systemd/transient", "/run/systemd/generator.early"}
	unitDirsAfter  = []string{"/etc/systemd/system.attached", "/run/systemd/system", "/run/systemd/system.attached", "/run/systemd/generator",
		"/usr/local/lib/systemd/system", "/usr/lib/systemd/system", "/run/systemd/generator.late"}
)

// unitOverride says what makes systemd mount a view otherwise than the file
// that hive installed for it, or "": another file that comes first, or a
// drop-in for the unit, for the units whose name starts alike or for all
// mounts.
func unitOverride(r state.Reader, unit string) (string, error) {
	for _, dir := range unitDirsBefore {
		info, err := r.Stat(dir + "/" + unit)
		if err != nil {
			return "", err
		}
		if info.Kind != state.Absent {
			return fmt.Sprintf("%s/%s comes before its unit", dir, unit), nil
		}
	}
	dropIns := []string{unit + ".d", "mount.d"}
	for i, b := range strings.TrimSuffix(unit, ".mount") {
		if b == '-' {
			dropIns = append(dropIns, unit[:i+1]+".mount.d")
		}
	}
	for _, dir := range slices.Concat([]string{plan.SystemUnitsDir}, unitDirsBefore, unitDirsAfter) {
		for _, dropIn := range dropIns {
			names, err := r.ReadDir(dir + "/" + dropIn)
			if err != nil {
				return "", err
			}
			for _, name := range names {
				if strings.HasSuffix(name, ".conf") {
					return fmt.Sprintf("%s/%s/%s changes its unit", dir, dropIn, printable(name)), nil
				}
			}
		}
	}
	return "", nil
}

// heldApps refuses what would let an app of the zone run during a held
// recovery.
func (c *comparer) heldApps(z *plan.Zone) {
	if c.releasing {
		return
	}
	if names := c.list(z.QuadletDir.Path); len(names) > 0 {
		shown := make([]string, len(names))
		for i, name := range names {
			shown[i] = printable(name)
		}
		c.refuse("%s: %s holds %s. A held recovery installs no unit of an app: it restores to a machine without any.",
			z.Name, z.QuadletDir.Path, strings.Join(shown, ", "))
	}
	if _, exists := c.users[z.User]; !exists || !c.systemUnit(z.Manager).Active {
		return
	}
	for _, a := range z.Apps {
		if c.zoneUnitActive(z.UID, a.Unit) {
			c.refuse("%s: %s runs during a held recovery. Nothing may start an app before the release.", z.Name, a.Unit)
		}
	}
}
