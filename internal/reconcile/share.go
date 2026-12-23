package reconcile

import (
	"fmt"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
)

// A share scope names one read-only view. It permits creating the
// mount and installing its consumer, never replacing an existing mount,
// altering permissions, removing files, or changing the proxy.
func checkShareScope(d *plan.Desired, changes []diff.Change, scope, app, folder string) (*Guard, error) {
	for i := range d.Zones {
		z := &d.Zones[i]
		for j := range z.Apps {
			a := &z.Apps[j]
			if a.Name != app {
				continue
			}
			f := a.Folder(config.ViewPath(app, folder))
			if f == nil || !f.ReadOnly || !f.Used {
				return nil, fmt.Errorf("%s needs a declared read-only view mounted by %s. Check hive storage --app %s", scope, app, app)
			}
			g := &Guard{Target: scope, Allowed: true, Effects: make([]string, len(changes))}
			unit, view, mount := false, false, false
			for _, ch := range changes {
				if ch.Zone != z {
					continue
				}
				unit = unit || ch.Kind == diff.InstallFile && ch.File == &a.Container
				view = view || ch.Kind == diff.InstallFile && ch.File == &f.Unit && ch.Creates
				mount = mount || ch.Kind == diff.MountFolder && ch.Folder == f && ch.Creates
			}
			for k, ch := range changes {
				switch {
				case mount && ch.Kind == diff.CreateDir && ((ch.Zone == nil && ch.Dir == &d.FoldersDir) || (ch.Zone == z && ch.Dir == &f.Dir)):
					g.Effects[k] = "target"
				case ch.Zone != z:
					g.Effects[k] = "outside"
				case ch.Kind == diff.InstallFile && ch.File == &a.Container:
					g.Effects[k] = "target"
				case mount && ch.Kind == diff.InstallFile && ch.File == &f.Unit && ch.Creates:
					g.Effects[k] = "target"
				case mount && view && ch.Kind == diff.ReloadSystemd && ch.Folder == f:
					g.Effects[k] = "shared-reload"
				case ch.Kind == diff.MountFolder && ch.Folder == f && ch.Creates:
					g.Effects[k] = "target"
				case ch.Kind == diff.ZoneReload && unit:
					g.Effects[k] = "shared-reload"
				case (ch.Kind == diff.ZoneStart || ch.Kind == diff.ZoneRestart) && ch.Unit == a.Unit:
					g.Effects[k] = "target"
				default:
					g.Effects[k] = "outside"
				}
				if g.Effects[k] == "outside" {
					g.Allowed = false
				}
			}
			return g, nil
		}
	}
	return nil, fmt.Errorf("no declared app %s for %s. See hive list", app, scope)
}
