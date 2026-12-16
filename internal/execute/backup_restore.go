package execute

import (
	"errors"
	"fmt"
	"strings"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// RunHeld carries out the changes of a held recovery (diff.CompareHeld) on
// m, as Run does, and refuses every other: whatever installs or starts an
// app, and any change of the web proxy. The comparison plans none of
// those; this is the executor's own check that a restore cannot let an
// app start on data that is not all there yet, whatever it is handed.
// r is asked whether an app unit runs, in place of waiting for it.
// onFailure is told each change that failed, and each unit that did.
func RunHeld(changes []diff.Change, m Machine, r state.Reader, onFailure func(diff.Change, error)) Outcome {
	return Run(changes, held{Machine: m, State: r}, func(e Event) {
		if e.What == Failed || e.What == NotUp {
			onFailure(e.Change, e.Err)
		}
	})
}

// held is the machine of RunHeld.
type held struct {
	Machine
	// State is asked, in place of waiting for it, whether an app unit
	// runs: none may while the hold lasts.
	State state.Reader
}

// ErrHeld says that a change was refused because recovery is held.
var ErrHeld = errors.New("recovery is held: this change waits for the release")

// HeldChange returns ErrHeld, wrapped, for a change that a held recovery
// must not make.
func HeldChange(c diff.Change) error {
	refuse := func(why string) error { return fmt.Errorf("%w: %s", ErrHeld, why) }
	if c.OfProxy() || c.PendingProxy != nil {
		return refuse("the web proxy serves no app of a held recovery")
	}
	switch c.Kind {
	case diff.InstallFile:
		if c.File == nil {
			return refuse("a file without a path")
		}
		if under(c.File.Path, plan.QuadletsDir) || under(c.File.Path, plan.CaddyDir) {
			return refuse("no Quadlet or proxy file is installed before the release")
		}
	case diff.Remove:
		if under(c.Path, plan.CaddyDir) {
			return refuse("the web proxy is left alone")
		}
	case diff.StartUnit:
		if !(c.Zone == nil && c.Unit == plan.FirewallUnit) && !(c.Zone != nil && c.Unit == c.Zone.Manager) {
			return refuse("only the firewall and the zones' user managers start")
		}
	case diff.RestartUnit:
		if c.Zone == nil || c.Unit != c.Zone.Manager {
			return refuse("only a zone's user manager, which has no app unit, restarts")
		}
	case diff.ReloadUnit:
		if c.Unit != plan.FirewallUnit {
			return refuse("only the firewall table is loaded again")
		}
	case diff.EnableUnit:
		if c.Unit != plan.FirewallUnit && !strings.HasSuffix(c.Unit, ".mount") {
			return refuse("only the firewall and the mounts of views are enabled")
		}
	case diff.CreateDir, diff.SetOwnerMode, diff.MakeLink, diff.CreateUser, diff.AddSubIDs,
		diff.DenyCron, diff.EnableLinger, diff.ReloadSystemd, diff.RegistryLogin, diff.StoreSecret,
		diff.RemoveSecret, diff.ZoneReload, diff.ZoneStop, diff.MountFolder, diff.UnmountFolder,
		diff.RemoveFolder:
	default:
		// ZoneStart, ZoneRestart, RemoveNetwork and any kind added later.
		return refuse(fmt.Sprintf("%s is not part of a held recovery", c.Kind))
	}
	return nil
}

// under reports whether path is dir or below it.
func under(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, dir+"/")
}

func (h held) Do(c diff.Change) error {
	if err := HeldChange(c); err != nil {
		return err
	}
	return h.Machine.Do(c)
}

func (h held) Proxy([]diff.Change) error {
	return fmt.Errorf("%w: the web proxy serves no app of a held recovery", ErrHeld)
}

// WaitForUnit is asked by Run for every app of a zone whose user manager
// was just started. A held zone has no unit of an app to wait for: it
// makes sure that it does not run.
func (h held) WaitForUnit(z *plan.Zone, unit string) error {
	for _, a := range z.Apps {
		if a.Unit != unit {
			continue
		}
		active, err := h.State.ZoneUnitsActive(z.UID, []string{unit})
		if err != nil {
			return err
		}
		if active[unit] {
			return fmt.Errorf("%s runs while recovery is held", unit)
		}
		return nil
	}
	return h.Machine.WaitForUnit(z, unit)
}

func (h held) DeleteZone(state.User) error {
	return fmt.Errorf("%w: no zone is deleted", ErrHeld)
}
