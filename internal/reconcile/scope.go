package reconcile

import (
	"fmt"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/zone"
)

// Guard records whether the entire plan fits the requested scope.
// Unknown kinds and actions on shared resources block the operation.
// Match the actual plan objects, not filenames, descriptions or a scope
// string (a zone can itself be called "proxy").
type Guard struct {
	Target     string   `json:"target"`
	Allowed    bool     `json:"allowed"`
	Refresh    bool     `json:"refresh,omitempty"`
	VolumeApp  string   `json:"volumeApp,omitempty"`
	NewVolumes []string `json:"newVolumes,omitempty"`
	Effects    []string `json:"-"`
}

func ValidScope(scope string) bool {
	if name, ok := strings.CutPrefix(scope, "zone:"); ok {
		return zone.ValidName(name)
	}
	return ValidVolumeScope(scope)
}

// ValidVolumeScope accepts only selectors that identify one consumer.
func ValidVolumeScope(scope string) bool {
	_, _, share := shareScope(scope)
	return share || zone.ValidName(scope)
}

func shareScope(scope string) (string, string, bool) {
	rest, share := strings.CutPrefix(scope, "share:")
	app, name, ok := strings.Cut(rest, "/")
	return app, name, share && ok && zone.ValidName(app) && zone.ValidName(name)
}

// A scope and its volume checks must resolve to the same unique consumer.
func scopeApp(d *plan.Desired, name string) (*plan.Zone, *plan.App, error) {
	var z *plan.Zone
	var app *plan.App
	for i := range d.Zones {
		current := &d.Zones[i]
		for j := range current.Apps {
			if current.Apps[j].Name != name {
				continue
			}
			if app != nil {
				return nil, nil, fmt.Errorf("ambiguous app %s for --app", name)
			}
			z, app = current, &current.Apps[j]
		}
	}
	if app == nil {
		return nil, nil, fmt.Errorf("No declared app %s for --app. See hive list.", name)
	}
	return z, app, nil
}

func checkScope(d *plan.Desired, changes []diff.Change, scope string) (*Guard, error) {
	if app, folder, share := shareScope(scope); share {
		return checkShareScope(d, changes, scope, app, folder)
	}
	if scope == "" {
		return nil, nil
	}
	if !ValidScope(scope) {
		return nil, fmt.Errorf("invalid apply target %q", scope)
	}
	if name, ok := strings.CutPrefix(scope, "zone:"); ok {
		return checkZoneScope(d, changes, scope, name)
	}
	g := &Guard{Target: scope, Allowed: true, Effects: make([]string, len(changes))}
	z, app, err := scopeApp(d, scope)
	if err != nil {
		return nil, err
	}
	sites := map[*plan.File]bool{}
	for k := range d.Proxy.Sites {
		site := &d.Proxy.Sites[k]
		if site.App == scope {
			sites[&site.File] = true
		}
	}
	unitChanged, siteChanged := false, false
	for _, ch := range changes {
		if ch.Kind == diff.InstallFile {
			unitChanged = unitChanged || ch.Zone == z && ch.File == &app.Container
			siteChanged = siteChanged || ch.OfProxy() && sites[ch.File]
		}
	}
	for k, ch := range changes {
		switch {
		case ch.Kind == diff.InstallFile && ((ch.Zone == z && ch.File == &app.Container) || (ch.OfProxy() && sites[ch.File])):
			g.Effects[k] = "target"
		case ch.Zone == z && (ch.Kind == diff.ZoneStart || ch.Kind == diff.ZoneRestart) && ch.Unit == app.Unit:
			g.Effects[k] = "target"
		case ch.Zone == z && unitChanged && ch.Kind == diff.ZoneReload:
			g.Effects[k] = "shared-reload"
		case ch.OfProxy() && ch.PendingProxy == nil && siteChanged && ch.Kind == diff.ReloadUnit && ch.Unit == plan.ProxyUnit:
			g.Effects[k] = "shared-reload"
		default:
			g.Effects[k] = "outside"
			g.Allowed = false
		}
	}
	return g, nil
}

// A refresh never hides pending work. An interrupted install can leave
// a missing service with its Quadlet already on disk. Reload before
// starting it, even when a plain comparison would only ask for a start.
func (o Request) guardPlan(d *plan.Desired, result *diff.Result) (*Guard, error) {
	// A stale checkout must not silently open shells on an ordinary apply.
	if !o.Root {
		for _, ch := range result.Changes {
			if removesShellRestriction(ch) {
				return nil, fmt.Errorf("Only root can remove shell = root-only from zone %s. Restore the setting in zone.conf or ask the owner to review the change.", ch.Zone.Name)
			}
		}
	}
	if o.Refresh && (!zone.ValidName(o.Scope) || o.Config != "" || len(o.NewVolumes) != 0 || o.NoDNSCheck) {
		return nil, fmt.Errorf("--refresh needs one app and the installed configuration")
	}
	if len(o.NewVolumes) != 0 && !ValidVolumeScope(o.Scope) {
		return nil, fmt.Errorf("--require-new-volume needs --app APP or --share APP/NAME")
	}
	g, err := checkScope(d, result.Changes, o.Scope)
	if g != nil {
		g.NewVolumes = o.NewVolumes
	}
	if err != nil || !o.Refresh {
		return g, err
	}
	g.Refresh = true
	if !g.Allowed {
		return g, nil
	}
	if changes := result.Changes; len(changes) != 0 && (len(changes) != 1 || changes[0].Kind != diff.ZoneStart) {
		g.Allowed = false
		return g, fmt.Errorf("Refresh only reloads installed units and restarts one app. Review pending changes with hive apply --app %s --dry-run first.", o.Scope)
	}
	for i := range d.Zones {
		z := &d.Zones[i]
		for _, a := range z.Apps {
			if a.Name == o.Scope {
				result.Changes = []diff.Change{
					{Kind: diff.ZoneReload, Scope: z.Name, Zone: z, Text: "make the zone's systemd read its units again"},
					{Kind: diff.ZoneRestart, Scope: z.Name, Zone: z, Unit: a.Unit, Text: "restart " + a.Unit + " with the installed settings, even if healthy"},
				}
				g.Effects = []string{"shared-reload", "target"}
				return g, nil
			}
		}
	}
	return nil, fmt.Errorf("No declared app %s for --refresh.", o.Scope)
}

func (g *Guard) outside() bool {
	return slices.Contains(g.Effects, "outside")
}

func (g *Guard) reason() string {
	return fmt.Sprintf("The plan includes changes outside %s. Resolve them separately.", Request{Scope: g.Target}.Target().label())
}

// Validate the caller's assertion against the very plan we are about to
// use. Check after native preflight, under the change gate on real apply.
// The owner still needs a trusted zone. This does not reserve any names.
func (g *Guard) requireAbsent(env Env, d *plan.Desired, names ...string) error {
	if len(names) == 0 {
		return nil
	}
	if g == nil || !g.Allowed || !ValidVolumeScope(g.Target) || env.VolumeAbsent == nil {
		if g != nil {
			g.Allowed = false
		}
		return fmt.Errorf("checking new volumes requires a scope and the installed service")
	}
	g.Allowed = false
	target := g.Target
	if app, _, share := shareScope(target); share {
		target = app
	}
	z, app, err := scopeApp(d, target)
	if err != nil {
		return err
	}
	// Verify every declaration and sibling claim before asking Podman.
	for _, name := range names {
		if !config.ValidNewVolume(name) || !slices.ContainsFunc(app.Volumes, func(v config.Volume) bool {
			v = v.ForInventory()
			return v.Kind == config.VolumeNamed && v.Source == name
		}) {
			return fmt.Errorf("%s must declare named volume %s. Review hive storage", target, name)
		}
		for _, sibling := range z.Apps {
			if sibling.Name != target && slices.ContainsFunc(sibling.Volumes, func(v config.Volume) bool { return v.MayClaim(name) }) {
				return fmt.Errorf("%s may also claim %s in zone %s. Review hive storage", sibling.Name, name, z.Name)
			}
		}
	}
	g.VolumeApp = target
	err = env.VolumeAbsent(z.Name, z.UID, names)
	g.Allowed = err == nil
	return err
}
