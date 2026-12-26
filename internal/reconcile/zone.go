package reconcile

import (
	"fmt"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
)

// A zone owns its account, manager, declared apps and their resources.
// Check the objects in the plan: a zone can be called "proxy" and a
// Caddy site belongs to an app, even though its file has no Zone.
func checkZoneScope(d *plan.Desired, changes []diff.Change, scope, name string) (*Guard, error) {
	var z *plan.Zone
	for i := range d.Zones {
		if d.Zones[i].Name == name {
			if z != nil {
				return nil, fmt.Errorf("ambiguous zone %s for --zone", name)
			}
			z = &d.Zones[i]
		}
	}
	if z == nil {
		return nil, fmt.Errorf("No declared zone %s for --zone. See hive list.", name)
	}

	dirs := map[*plan.Dir]bool{&z.Home: true, &z.DropInDir: true, &z.QuadletDir: true}
	quadlets := map[*plan.File]bool{}
	if z.Network != nil {
		quadlets[z.Network] = true
	}
	apps := map[string]string{} // app name to service
	units := map[string]bool{}
	secrets := map[*plan.Secret]bool{}
	mounts := map[string]*plan.Folder{}
	system := map[*plan.File]bool{&z.DropIn: true}
	for i := range z.Apps {
		a := &z.Apps[i]
		apps[a.Name] = a.Unit
		units[a.Unit] = true
		quadlets[&a.Container] = true
		for j := range a.Secrets {
			secrets[&a.Secrets[j]] = true
		}
		for j := range a.Folders {
			f := &a.Folders[j]
			mounts[f.UnitName] = f
			system[&f.Unit] = true
			dirs[&f.Dir] = true
		}
	}
	sites := map[*plan.File]bool{}
	for i := range d.Proxy.Sites {
		site := &d.Proxy.Sites[i]
		if _, ok := apps[site.App]; ok {
			sites[&site.File] = true
		}
	}

	// A new view can require the shared parent directory. Remounting a
	// declared view can require stopping the app and unmounting it first.
	// Stale units, sites, views and secrets have no such declaration.
	newView := false
	remount := map[*plan.Folder]bool{}
	for _, ch := range changes {
		f := ch.Folder
		if ch.Zone == z && ch.Kind == diff.MountFolder && f != nil && mounts[f.UnitName] == f {
			if ch.Creates {
				newView = true
			} else {
				remount[f] = true
			}
		}
	}

	g := &Guard{Target: scope, Allowed: true, Effects: make([]string, len(changes))}
	// A reload needs a preceding installation it can be attributed to.
	var proxyChanged, quadletChanged, systemChanged bool
	for i, ch := range changes {
		effect := "target"
		switch {
		case ch.PendingProxy != nil:
			effect = "outside"
		case ch.OfProxy() && ch.Kind == diff.InstallFile && sites[ch.File]:
			proxyChanged = true
		case ch.OfProxy() && ch.Kind == diff.ReloadUnit && ch.Unit == plan.ProxyUnit && proxyChanged:
			effect, proxyChanged = "shared-reload", false
		case ch.Zone == nil && ch.Kind == diff.CreateDir && ch.Dir == &d.FoldersDir && newView:
		case ch.Zone != z:
			effect = "outside"
		case ch.Kind == diff.CreateUser, ch.Kind == diff.AddSubIDs, ch.Kind == diff.DenyCron,
			ch.Kind == diff.EnableLinger, ch.Kind == diff.RegistryLogin:
		case ch.Kind == diff.CreateDir && dirs[ch.Dir]:
		case ch.Kind == diff.InstallFile && ch.File != nil && ch.File == z.RootOnlyShell:
		case removesShellRestriction(ch):
		case ch.Kind == diff.InstallFile && system[ch.File]:
			systemChanged = true
		case ch.Kind == diff.ReloadSystemd && systemChanged && (ch.Folder == nil || mounts[ch.Folder.UnitName] == ch.Folder):
			effect, systemChanged = "shared-reload", false
		case ch.Kind == diff.MountFolder && ch.Folder != nil && mounts[ch.Folder.UnitName] == ch.Folder:
		case ch.Kind == diff.EnableUnit && mounts[ch.Unit] != nil:
		case ch.Kind == diff.UnmountFolder && remount[ch.Folder] && ch.Folder.UnitName == ch.Unit && ch.Folder.View == ch.Path:
		case ch.Kind == diff.ZoneStop && remount[ch.Folder] && apps[ch.Folder.App] == ch.Unit:
		case (ch.Kind == diff.StartUnit || ch.Kind == diff.RestartUnit) && ch.Unit == z.Manager:
		case ch.Kind == diff.StoreSecret && secrets[ch.Secret]:
		case ch.Kind == diff.InstallFile && quadlets[ch.File]:
			quadletChanged = true
		case ch.Kind == diff.ZoneReload && quadletChanged:
			effect, quadletChanged = "shared-reload", false
		case (ch.Kind == diff.ZoneStart || ch.Kind == diff.ZoneRestart) && units[ch.Unit]:
		default:
			effect = "outside"
		}
		g.Effects[i] = effect
		if effect == "outside" {
			g.Allowed = false
		}
	}
	return g, nil
}

func removesShellRestriction(ch diff.Change) bool {
	return ch.Kind == diff.Remove && ch.Zone != nil && ch.Zone.RootOnlyShell == nil &&
		ch.Path == ch.Zone.QuadletDir.Path+"/"+plan.RootOnlyShellFile
}
