package execute

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// mountFolder mounts the view of a shared folder with its unit, which is
// installed already, and enables the unit so that the view is there at
// every boot. A view that was compared as not mounted (creates) is started:
// one that came to be mounted since is not touched. Any other is unmounted
// first: "restart" does both. Then the view must be what the plan has:
// nothing is taken on the word of the unit alone.
func mountFolder(f *plan.Folder, creates bool) error {
	if err := run(systemctl, "enable", "--quiet", f.UnitName); err != nil {
		return err
	}
	verb := "restart"
	if creates {
		verb = "start"
	}
	if err := run(systemctl, verb, f.UnitName); err != nil {
		return fmt.Errorf("%w. See: systemctl status '%s'", err, f.UnitName)
	}
	problem, err := diff.ViewProblem(state.Real{}, f)
	if err != nil {
		return err
	}
	if problem != "" {
		return fmt.Errorf("%s ran, and the view at %s is not what it must be: %s. See: findmnt %s", f.UnitName, f.View, problem, f.View)
	}
	return nil
}

// unmountFolder unmounts the view of a shared folder by stopping its unit,
// which stays. Then nothing must be mounted there: nothing is taken on the
// word of the unit alone.
func unmountFolder(unit, view string) error {
	if of, ok := plan.ViewOfUnit(unit); !ok || of != view {
		return fmt.Errorf("%s is not the unit of a view at %s", unit, view)
	}
	// systemd does not know a unit whose file is gone and whose view is
	// not mounted (status 5): that is a view that is unmounted.
	if err := run(systemctl, "stop", unit); err != nil && status(err) != 5 {
		return fmt.Errorf("%w. See: systemctl status '%s'", err, unit)
	}
	mount, err := state.Real{}.Mount(view)
	if err != nil {
		return err
	}
	if mount.Mounted {
		return fmt.Errorf("%s is still mounted after its unit was stopped. See: findmnt %s", view, view)
	}
	return nil
}

// removeFolder takes the view of a shared folder away: it is unmounted,
// its unit is disabled and removed, and the empty folder it was mounted on
// is removed.
//
// Nothing here deletes what a folder holds. The folder under the view is
// removed only when nothing is mounted on it and it is empty: were the
// view still mounted, its content would be the owner's files.
func removeFolder(unit, view string) error {
	if err := unmountFolder(unit, view); err != nil {
		return fmt.Errorf("nothing is removed: %w", err)
	}
	file := plan.SystemUnitsDir + "/" + unit
	if _, err := os.Lstat(file); err == nil {
		if err := run(systemctl, "disable", "--quiet", unit); err != nil {
			return err
		}
		if err := os.Remove(file); err != nil {
			return err
		}
	}
	// Remove takes a folder away only when it is empty.
	if err := os.Remove(view); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w. hive removes only the empty folder that a view was mounted on: look at what this one holds", err)
	}
	// The folder of the app's views, once its last view is gone.
	if err := os.Remove(filepath.Dir(view)); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTEMPTY) {
		return err
	}
	return nil
}

// removeFoldersOf takes away the views of every app of a zone that is
// deleted: the views in the folders that only this zone could enter.
func removeFoldersOf(uid int) error {
	apps, err := os.ReadDir(plan.FoldersDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	for _, app := range apps {
		dir := filepath.Join(plan.FoldersDir, app.Name())
		info, err := os.Lstat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		if sys, ok := info.Sys().(*syscall.Stat_t); !ok || int(sys.Gid) != uid {
			continue
		}
		views, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, name := range views {
			view := filepath.Join(dir, name.Name())
			if err := removeFolder(plan.MountUnit(view), view); err != nil {
				return err
			}
		}
		// A folder that never had a view.
		if err := os.Remove(dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}
