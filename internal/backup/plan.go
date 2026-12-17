package backup

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
)

// problem is tagged with what it blocks, so that unrelated storage never
// blocks an independent scoped plan: host problems block everything, app
// problems block plans selecting one of apps, and every problem blocks the
// host plan and the plan of its zone.
type problem struct {
	host bool
	zone string
	apps []string
	text string
	// failure classifies a problem with the observed state of an app or
	// zone, and is nil for any other.
	failure *Failure
}

type builder struct {
	cfg      *config.Config
	scope    Scope
	problems []problem
	mounts   []Mount
	// unready says, by zone/app, why a running app is not fit to be
	// interrupted.
	unready map[string]problem
}

// Build classifies the storage of the whole host from local facts only and
// selects the part in scope. declared and live must be unfiltered, live
// already compared (Compare and CompareViews), and status complete. Build
// reads no data and runs nothing.
func Build(cfg *config.Config, declared look.Storage, live look.LiveStorage, status look.Status, scope Scope) Plan {
	p := Plan{Scope: scope, Apps: []App{}, Mounts: []Mount{}, Stores: []Store{}, Stops: []Stop{}, Problems: []string{}}
	if cfg == nil {
		p.Problems = append(p.Problems, "No valid configuration. Fix the problems that hive validate reports, then plan again.")
		return p
	}
	b := &builder{cfg: cfg, scope: scope, unready: map[string]problem{}}
	p.ConfigSHA256 = cfg.BackupDigest()
	b.checkScope()
	b.collectMounts(declared, false)
	b.checkPolicies()
	b.checkVolumes(live, status)
	b.checkViews(live)
	b.checkNesting()
	apps := b.apps(status)
	stores := b.stores()

	for _, a := range apps {
		if b.selected(a.Zone, a.Name) {
			p.Apps = append(p.Apps, a)
		}
	}
	linked := map[string]bool{}
	for _, m := range b.mounts {
		if m.App != "" && b.selected(m.Zone, m.App) || m.App == "" && b.scope.App == "" && b.selected(m.Zone, "") {
			p.Mounts = append(p.Mounts, m)
			if m.Store != "" {
				linked[m.Store] = true
			}
		}
	}
	for _, id := range slices.Sorted(maps.Keys(linked)) {
		p.Stores = append(p.Stores, stores[id])
	}
	stops, late := b.stops(p.Mounts, apps)
	p.Stops = stops
	seen := map[string]bool{}
	for _, pr := range append(slices.DeleteFunc(b.problems, func(pr problem) bool { return !b.relevant(pr) }), late...) {
		if !seen[pr.text] {
			seen[pr.text] = true
			p.Problems = append(p.Problems, pr.text)
		}
		// The first fact wins over any state that could not be read.
		if pr.failure != nil && (p.Failure == nil || p.Inconclusive() && pr.failure.Code != CodeObservationFailed) {
			p.Failure = pr.failure
		}
	}
	return p
}

// observed is a problem with the state of a zone, or of one app of it.
func observed(code, zone, app, format string, args ...any) problem {
	pr := problem{zone: zone, text: fmt.Sprintf(format, args...)}
	if app != "" {
		pr.apps, pr.text = []string{app}, zone+"/"+app+": "+pr.text
	}
	pr.failure = &Failure{Code: code, Phase: PhasePlan, Zone: zone, App: app, Cause: errors.New(pr.text)}
	return pr
}

// unsettledCode classifies an app by a state that lacks something.
func unsettledCode(state string) string {
	switch state {
	case look.Starting:
		return CodeAppStarting
	case look.Running, look.Unknown:
		// It counts as running, or as nothing: what is missing is the
		// confirmation.
		return CodeObservationFailed
	}
	return CodeAppNotRunning
}

// unreadiness says why a running app is not look.App.Ready: its problem is
// reported only if a capture would interrupt it.
func unreadiness(zone string, s look.App) (problem, bool) {
	switch {
	case s.State != look.Running || s.Ready():
		return problem{}, false
	case s.Health == "unhealthy":
		return observed(CodeAppUnhealthy, zone, s.Name, "its health check fails. Hive stops only healthy apps, since it must confirm that they come back. Check hive status --app %s, then plan again.", s.Name), true
	case s.Health == "starting":
		return observed(CodeAppStarting, zone, s.Name, "its health check has not passed yet. Back up once it is healthy. Check hive status --app %s, then plan again.", s.Name), true
	}
	return observed(CodeObservationFailed, zone, s.Name, "Podman did not confirm its running container, image and health. Check hive status --app %s, then plan again.", s.Name), true
}

func (b *builder) selected(zone, app string) bool {
	switch {
	case b.scope.App != "":
		return app == b.scope.App
	case b.scope.Zone != "":
		return zone == b.scope.Zone
	}
	return true
}

func (b *builder) relevant(pr problem) bool {
	switch {
	case pr.host, b.scope == Scope{}:
		return true
	case b.scope.App != "":
		return slices.Contains(pr.apps, b.scope.App)
	}
	return pr.zone == b.scope.Zone
}

func (b *builder) hostProblem(format string, args ...any) {
	b.problems = append(b.problems, problem{host: true, text: fmt.Sprintf(format, args...)})
}

// zoneProblem blocks the zone and host plans, and those of apps.
func (b *builder) zoneProblem(zone string, apps []string, format string, args ...any) {
	b.problems = append(b.problems, problem{zone: zone, apps: apps, text: fmt.Sprintf(format, args...)})
}

func (b *builder) appProblem(zone, app, format string, args ...any) {
	b.zoneProblem(zone, []string{app}, "%s/%s: %s", zone, app, fmt.Sprintf(format, args...))
}

func (b *builder) zone(name string) *config.Zone {
	i := slices.IndexFunc(b.cfg.Zones, func(z config.Zone) bool { return z.Name == name })
	if i < 0 {
		return nil
	}
	return &b.cfg.Zones[i]
}

func appNames(z *config.Zone) []string {
	if z == nil {
		return nil
	}
	names := make([]string, len(z.Apps))
	for i, a := range z.Apps {
		names[i] = a.Name
	}
	return names
}

func (b *builder) checkScope() {
	s := b.scope
	switch {
	case s.App != "" && s.Zone != "":
		b.hostProblem("Choose either --app or --zone, not both.")
	case s.Zone != "" && b.zone(s.Zone) == nil:
		b.hostProblem("No zone %q in the configuration. See hive list for declared zones.", s.Zone)
	case s.App != "":
		for _, z := range b.cfg.Zones {
			if slices.ContainsFunc(z.Apps, func(a config.App) bool { return a.Name == s.App }) {
				return
			}
		}
		b.hostProblem("No app %q in the configuration. See hive list for declared apps.", s.App)
	}
}

// collectMounts pairs each declared inventory row with its config line, in
// the order of InspectStorage: Volume= then Mount= lines, then unused
// shared folders. Only ConfigStores accepts an offline inventory.
func (b *builder) collectMounts(declared look.Storage, offline bool) {
	if declared.Offline && !offline || declared.App != "" || declared.Zone != "" {
		b.hostProblem("The declared storage inventory is filtered or offline. Plan from the installed configuration of the whole host.")
		return
	}
	rows := map[string][]look.StorageMount{}
	for _, m := range declared.Mounts {
		rows[m.Zone+"/"+m.App] = append(rows[m.Zone+"/"+m.App], m)
	}
	for zi := range b.cfg.Zones {
		z := &b.cfg.Zones[zi]
		for ai := range z.Apps {
			a := &z.Apps[ai]
			key := z.Name + "/" + a.Name
			r := rows[key]
			delete(rows, key)
			var unused []config.Folder
			for _, f := range a.Folders {
				if !f.Used {
					unused = append(unused, f)
				}
			}
			if len(r) != len(a.Volumes)+len(unused) {
				b.appProblem(z.Name, a.Name, "the declared storage inventory does not match the configuration. Plan again once configuration edits have settled.")
				continue
			}
			for i, v := range a.Volumes {
				b.addMount(a, v.ForInventory(), r[i])
			}
			for i, f := range unused {
				row := r[len(a.Volumes)+i]
				b.mounts = append(b.mounts, Mount{Zone: z.Name, App: a.Name, Kind: look.VolumeShared, Key: config.BackupFolderPrefix + f.Name,
					Name: f.Name, Path: row.Path, View: row.View, Access: "unused"})
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(rows)) {
		b.hostProblem("The declared storage inventory names %s, which the configuration does not. Plan again once configuration edits have settled.", key)
	}
}

func (b *builder) addMount(a *config.App, v config.Volume, row look.StorageMount) {
	m := Mount{Zone: a.Zone, App: a.Name, Kind: row.Kind, Name: row.Name, Path: row.Path, Target: row.Target, View: row.View}
	m.Access, m.Chown = access(v.Options, row.Kind)
	switch row.Kind {
	case config.VolumeNamed:
		// Podman resolves the name in the zone's namespace at copy time.
		// Its private storage path is neither an input nor a destination.
		m.Key, m.Path = row.Name, ""
	case config.VolumeBind:
		if path.Clean(row.Path) == config.SocketDir {
			m.Policy, m.Access = PolicyRuntime, "ro"
		} else {
			m.Key = config.BackupBindPrefix + row.Target
		}
	case look.VolumeShared:
		m.Name = path.Base(row.View)
		m.Key = config.BackupFolderPrefix + m.Name
	default:
		what := map[string]string{
			config.VolumeAnonymous: "an anonymous volume at " + row.Target,
			config.VolumeUnit:      "the .volume unit " + row.Name,
			config.VolumeOther:     "a Volume= line Hive cannot parse",
			config.VolumeMount:     "a Mount= line Hive cannot parse",
		}[row.Kind]
		b.appProblem(a.Zone, a.Name, "Hive cannot identify the data behind %s. Use a named volume (Volume=NAME:/target) or a bind mount, then classify it under [backup] in %s.",
			cmp.Or(what, "a "+row.Kind+" mount"), hiveConf(a.Zone, a.Name))
		m.Access = "unknown"
	}
	if m.Access == "unknown" && m.Key != "" {
		b.appProblem(a.Zone, a.Name, "the options %q on %s are not supported for backups. Use ro or rw, or :U on a named volume.", v.Options, cmp.Or(row.Target, row.Name))
	}
	b.mounts = append(b.mounts, m)
}

// access accepts plain ro/rw and, for a named volume only, Podman's :U,
// which the live references can confirm. Anything else stays unknown.
func access(options, kind string) (string, bool) {
	switch options {
	case "", "rw":
		return "rw", false
	case "ro":
		return "ro", false
	}
	if kind != config.VolumeNamed {
		return "unknown", false
	}
	mode, chown := "", false
	for opt := range strings.SplitSeq(options, ",") {
		switch {
		case opt == "U" && !chown:
			chown = true
		case (opt == "ro" || opt == "rw") && mode == "":
			mode = opt
		default:
			return "unknown", false
		}
	}
	if !chown {
		return "unknown", false
	}
	return cmp.Or(mode, "rw"), true
}

func hiveConf(zone, app string) string { return "zones/" + zone + "/" + app + "/hive.conf" }

// allowed reports whether a store of kind may have policy: Hive copies
// named volumes and shared folders cold, but never a plain bind mount; a
// retained volume (no app) is kept cold or left out, since no app runs.
func allowed(m Mount, policy string) bool {
	switch {
	case policy == PolicyDisposable || policy == PolicyCold && m.Kind != config.VolumeBind:
		return true
	case policy == PolicyFiles:
		return m.App != "" || m.Kind != config.VolumeNamed
	}
	return false
}

// identity groups mounts of the same data: a named volume per zone, a host
// path anywhere.
func identity(m Mount) string {
	switch {
	case m.Policy == PolicyRuntime:
		return ""
	case m.Kind == config.VolumeNamed:
		return "volume " + m.Zone + "/" + m.Name
	case (m.Kind == config.VolumeBind || m.Kind == look.VolumeShared) && m.Path != "":
		return "path " + path.Clean(m.Path)
	}
	return ""
}

func (b *builder) checkPolicies() {
	keys := map[string]map[string]bool{}
	for i := range b.mounts {
		m := &b.mounts[i]
		if m.Key == "" {
			continue
		}
		owner := m.Zone + "/" + m.App
		if keys[owner] == nil {
			keys[owner] = map[string]bool{}
		}
		keys[owner][m.Key] = true
		a := b.app(m.Zone, m.App)
		policy, ok := a.Backup[m.Key]
		switch {
		case !ok && m.Kind == config.VolumeNamed:
			// An ordinary named volume: copied while its zone is stopped.
			m.Policy = PolicyCold
		case !ok && m.Kind == look.VolumeShared:
			b.appProblem(m.Zone, m.App, "no backup policy for %s. Add one line under [backup] in %s: %q to copy it while the zone is stopped, %q when the external backup captures %s at its place (never for a live database), or %q to leave it out.",
				describe(*m), hiveConf(m.Zone, m.App), m.Key+" = cold", m.Key+" = files", m.Path, m.Key+" = disposable")
		case !ok:
			b.appProblem(m.Zone, m.App, "no backup policy for %s. Add one line under [backup] in %s: %q when the external backup captures %s at its place (never for a live database), or %q to leave it out. Hive copies a named volume itself: mount one (Volume=NAME:%s) for data it should stop and copy.",
				describe(*m), hiveConf(m.Zone, m.App), m.Key+" = files", m.Path, m.Key+" = disposable", m.Target)
		case !allowed(*m, policy):
			b.appProblem(m.Zone, m.App, "[backup] %s = %q is not allowed for %s. Use files or disposable for a bind mount; cold, files or disposable otherwise.", m.Key, policy, describe(*m))
		default:
			m.Policy = policy
		}
	}
	for _, z := range b.cfg.Zones {
		for _, a := range z.Apps {
			for _, k := range slices.Sorted(maps.Keys(a.Backup)) {
				if keys[z.Name+"/"+a.Name][k] {
					continue
				}
				hint := "Remove it, or name a mount of the app: a named volume, folder:NAME or bind:/container/target."
				if k == config.BackupBindPrefix+config.SocketDir {
					hint = "The Hive socket holds nothing to back up. Remove the line."
				}
				b.appProblem(z.Name, a.Name, "[backup] %s in %s matches no mount. %s", k, hiveConf(z.Name, a.Name), hint)
			}
		}
	}

	// Shared data needs one policy. A cold store is copied while its zone
	// is stopped, one zone at a time, so its users share one zone.
	groups := map[string][]int{}
	for i, m := range b.mounts {
		if id := identity(m); id != "" {
			groups[id] = append(groups[id], i)
		}
	}
	for _, id := range slices.Sorted(maps.Keys(groups)) {
		users, policies, zones := []string{}, []string{}, []string{}
		for _, i := range groups[id] {
			m := b.mounts[i]
			if u := m.Zone + "/" + m.App; !slices.Contains(users, u) {
				users = append(users, u)
			}
			if m.Policy != "" && !slices.Contains(policies, m.Policy) {
				policies = append(policies, m.Policy)
			}
			if !slices.Contains(zones, m.Zone) {
				zones = append(zones, m.Zone)
			}
		}
		if len(users) < 2 {
			continue
		}
		for _, i := range groups[id] {
			m := &b.mounts[i]
			for _, u := range users {
				if u != m.Zone+"/"+m.App {
					m.SharedWith = append(m.SharedWith, u)
				}
			}
		}
		var apps []string
		for _, u := range users {
			apps = append(apps, u[strings.Index(u, "/")+1:])
		}
		switch {
		case len(policies) > 1:
			b.sharedProblem(zones, apps, "%s is shared by %s with different policies (%s). Give it the same policy in each app's [backup]; a named volume without a line is cold.",
				id, strings.Join(users, ", "), strings.Join(policies, ", "))
		case len(policies) == 1 && policies[0] == PolicyCold && len(zones) > 1:
			b.sharedProblem(zones, apps, "%s is shared across zones by %s, but a cold copy stops one zone at a time. Use files for it, or keep its users in one zone.",
				id, strings.Join(users, ", "))
		}
	}
}

// checkNesting refuses a source inside another one of a different policy:
// the external backup would copy data meant to be copied cold or left out,
// or an exclusion would drop data meant to be copied. It refuses nested
// cold sources too: each is copied and restored whole. Nested sources of
// files or disposable are compatible, and so are unrelated ones.
func (b *builder) checkNesting() {
	for i, first := range b.mounts {
		if first.Kind == config.VolumeBind || first.Kind == look.VolumeShared {
			// Never rely on a particular Podman storage layout to decide
			// which parts of a zone home can be copied independently.
			p := path.Clean(first.Path)
			if p == "/" || p == plan.HomesDir || strings.HasPrefix(p, plan.HomesDir+"/") || strings.HasPrefix(plan.HomesDir, p+"/") {
				b.appProblem(first.Zone, first.App, "%s reaches into Podman's storage of a zone. Use a named volume or a folder outside the zone homes.", describe(first))
			}
		}
		for _, inner := range b.mounts[i+1:] {
			outer := first
			if outer.Policy == "" || inner.Policy == "" || outer.Policy == PolicyRuntime || inner.Policy == PolicyRuntime ||
				outer.Path == "" || inner.Path == "" || outer.Policy == inner.Policy && outer.Policy != PolicyCold {
				continue
			}
			o, n := path.Clean(outer.Path), path.Clean(inner.Path)
			if strings.HasPrefix(o, n+"/") {
				outer, inner, o, n = inner, outer, n, o
			}
			if !strings.HasPrefix(n, o+"/") {
				continue
			}
			var zones, apps []string
			for _, m := range []Mount{outer, inner} {
				zones = append(zones, m.Zone)
				if m.App != "" {
					apps = append(apps, m.App)
				}
			}
			advice := "Give both the same policy, or mount sources that do not overlap."
			if inner.Policy == outer.Policy {
				advice = "A cold source is copied and restored whole: mount sources that do not overlap."
			}
			b.sharedProblem(slices.Compact(zones), apps, "%s (%s, %s) lies inside %s (%s, %s). %s",
				n, owner(inner), inner.Policy, o, owner(outer), outer.Policy, advice)
		}
	}
}

func owner(m Mount) string {
	if m.App == "" {
		return "zone " + m.Zone
	}
	return m.Zone + "/" + m.App
}

func (b *builder) sharedProblem(zones, apps []string, format string, args ...any) {
	for _, z := range zones {
		b.zoneProblem(z, apps, format, args...)
	}
}

func describe(m Mount) string {
	switch m.Kind {
	case config.VolumeNamed:
		return "the named volume " + m.Name
	case look.VolumeShared:
		return "the shared folder " + m.Name + " (" + m.Path + ")"
	}
	return "the bind mount " + m.Path + " at " + m.Target
}

func (b *builder) app(zone, name string) *config.App {
	z := b.zone(zone)
	if z == nil {
		return nil
	}
	i := slices.IndexFunc(z.Apps, func(a config.App) bool { return a.Name == name })
	if i < 0 {
		return nil
	}
	return &z.Apps[i]
}

func (b *builder) checkVolumes(live look.LiveStorage, status look.Status) {
	if live.App != "" || live.Zone != "" {
		b.hostProblem("The live storage inventory is filtered. Plan from the inventory of the whole host.")
	}
	if live.Problem != "" {
		b.hostProblem("Live storage inventory incomplete: %s Check hive storage --live, then plan again.", strings.TrimSpace(live.Problem))
	} else if !live.Complete && live.ViewProblem == "" && !slices.ContainsFunc(live.Zones, func(z look.StorageZone) bool { return z.Problem != "" }) {
		b.hostProblem("The live storage inventory is incomplete. Check hive storage --live, then plan again.")
	}
	seen := map[string]bool{}
	for _, lz := range live.Zones {
		if seen[lz.Zone] {
			b.hostProblem("The live storage inventory lists zone %s twice. Check hive storage --live, then plan again.", lz.Zone)
			continue
		}
		seen[lz.Zone] = true
		z := b.zone(lz.Zone)
		if z == nil {
			b.zoneProblem(lz.Zone, nil, "Zone %s has Podman storage but no configuration. Restore its configuration, or review hive storage --live before planning a host backup.", lz.Zone)
			continue
		}
		if lz.Problem != "" {
			pr := observed(CodeObservationFailed, z.Name, "", "No complete storage inventory for zone %s: %s", z.Name, strings.TrimSpace(lz.Problem))
			pr.apps = appNames(z)
			// A zone known to be down has no inventory to read.
			if slices.ContainsFunc(status.Zones, func(s look.Zone) bool {
				return s.Name == z.Name && (s.State == look.ZoneStopped || s.State == look.ZoneMissing)
			}) {
				pr.failure = nil
			}
			b.problems = append(b.problems, pr)
			continue
		}
		claimed := map[string]bool{}
		for _, v := range lz.Volumes {
			if _, dup := claimed[v.Name]; dup {
				b.zoneProblem(z.Name, appNames(z), "The live storage inventory lists volume %s/%s twice. Check hive storage --live, then plan again.", z.Name, v.Name)
				continue
			}
			claimed[v.Name] = len(v.Claims) > 0
			b.checkVolume(z, v)
		}
		for _, name := range slices.Sorted(maps.Keys(z.Retained)) {
			file := "zones/" + z.Name + "/backup.conf"
			switch c, present := claimed[name]; {
			case !present:
				b.zoneProblem(z.Name, nil, "[retained] %s in %s matches no volume of zone %s. Remove the line.", name, file, z.Name)
			case c:
				b.zoneProblem(z.Name, nil, "[retained] %s in %s names a volume that an app declares. Move its policy to that app's [backup] and remove the line.", name, file)
			}
		}
		// A declared volume must appear in a complete zone inventory,
		// compared or not.
		for _, m := range b.mounts {
			if m.Zone == z.Name && m.App != "" && m.Kind == config.VolumeNamed && !slices.ContainsFunc(lz.Volumes, func(v look.LiveVolume) bool { return v.Name == m.Name }) {
				b.appProblem(z.Name, m.App, "the live storage inventory does not list volume %s. Check hive storage --live, then plan again.", m.Name)
			}
		}
	}
	// Without a zone's inventory, neither retained volumes nor volumes
	// its containers mount without a declaration can be ruled out.
	for _, z := range b.cfg.Zones {
		if !seen[z.Name] {
			b.zoneProblem(z.Name, appNames(&z), "No live storage inventory for zone %s. Check hive storage --live, then plan again.", z.Name)
		}
	}
}

func (b *builder) checkVolume(z *config.Zone, v look.LiveVolume) {
	var claimants, users []string
	for _, c := range v.Claims {
		if !slices.Contains(claimants, c.Container) {
			claimants = append(claimants, c.Container)
		}
	}
	users = append(users, claimants...)
	for _, r := range v.References {
		if b.app(z.Name, r.Container) != nil && !slices.Contains(users, r.Container) {
			users = append(users, r.Container)
		}
	}
	comparison := v.Comparison
	if comparison == "unknown" && len(v.Claims) > 0 {
		comparison = b.chownComparison(z.Name, v)
	}
	for i := range b.mounts {
		if m := &b.mounts[i]; m.Zone == z.Name && m.Kind == config.VolumeNamed && m.Name == v.Name {
			m.Live = comparison
		}
	}
	name := z.Name + "/" + v.Name
	switch comparison {
	case "matching":
	case "missing":
		b.zoneProblem(z.Name, users, "Volume %s does not exist yet. Deploy and start %s with hive apply --zone %s, or remove the declaration.", name, strings.Join(claimants, ", "), z.Name)
	case "unattached":
		b.zoneProblem(z.Name, users, "Volume %s exists but no container uses it. Check hive status --zone %s and recreate the containers with hive apply --zone %s.", name, z.Name, z.Name)
	case "different":
		b.zoneProblem(z.Name, users, "Volume %s is used by containers or targets that differ from the configuration. Review hive storage --live and hive apply --zone %s --dry-run.", name, z.Name)
	case "retained", "unclaimed":
		b.retained(z, v, users)
	case "unknown-options":
		// Reported with the mount.
	default:
		b.zoneProblem(z.Name, users, "Volume %s cannot be compared with its declarations (%s). Review hive storage --live.", name, comparison)
	}
}

// chownComparison redoes the live comparison when Compare gave up on
// declared options, accepting only access that addMount understood.
func (b *builder) chownComparison(zone string, v look.LiveVolume) string {
	expected := map[look.VolumeUse]int{}
	for _, c := range v.Claims {
		i := slices.IndexFunc(b.mounts, func(m Mount) bool {
			return m.Zone == zone && m.App == c.Container && m.Kind == config.VolumeNamed && m.Name == v.Name && m.Target == c.Target
		})
		if i < 0 || b.mounts[i].Access == "unknown" {
			return "unknown-options"
		}
		c.Access = b.mounts[i].Access
		expected[c]++
	}
	if len(v.References) != len(v.Claims) {
		return "different"
	}
	for _, r := range v.References {
		r.State = ""
		if expected[r] == 0 {
			return "different"
		}
		expected[r]--
	}
	return "matching"
}

func (b *builder) retained(z *config.Zone, v look.LiveVolume, users []string) {
	file := "zones/" + z.Name + "/backup.conf"
	m := Mount{Zone: z.Name, Kind: config.VolumeNamed, Key: v.Name, Name: v.Name, Access: "none", Live: v.Comparison}
	policy, ok := z.Retained[v.Name]
	switch {
	case !ok:
		b.zoneProblem(z.Name, users, "Zone %s keeps volume %s that no app declares. Declare it in the app that owns it, or acknowledge it under [retained] in %s: %q to keep its data, or %q to leave it out.",
			z.Name, v.Name, file, v.Name+" = cold", v.Name+" = disposable")
	case !allowed(m, policy):
		b.zoneProblem(z.Name, users, "[retained] %s = %q in %s is not allowed. Use cold or disposable.", v.Name, policy, file)
	default:
		m.Policy = policy
	}
	if len(v.References) > 0 {
		var containers []string
		for _, r := range v.References {
			containers = append(containers, r.Container)
		}
		b.zoneProblem(z.Name, users, "Volume %s/%s is mounted by %s but declared by no app. Declare it in that app's .container and [backup], or recreate the container with hive apply --zone %s.",
			z.Name, v.Name, strings.Join(slices.Compact(containers), ", "), z.Name)
	}
	b.mounts = append(b.mounts, m)
}

// checkViews reads the views from the configuration, not from the
// comparison, so an uncompared inventory cannot hide one.
func (b *builder) checkViews(live look.LiveStorage) {
	problem := strings.TrimSpace(live.ViewProblem)
	if problem == "" && (live.ViewSource != "mountinfo" || live.Views == nil) {
		problem = "No mount inventory from the service. Check the installed Hive version."
	}
	if problem != "" {
		// Leftover views can belong to any app: block every zone, and the
		// apps whose own views are unknown.
		for _, z := range b.cfg.Zones {
			var apps []string
			for _, a := range z.Apps {
				if len(a.Folders) > 0 {
					apps = append(apps, a.Name)
				}
			}
			b.zoneProblem(z.Name, apps, "Shared folder views are unknown, so views left mounted cannot be ruled out: %s", problem)
		}
		return
	}
	views := map[string]look.LiveView{}
	for _, v := range live.Views {
		views[v.View] = v
	}
	declared := map[string]bool{}
	for _, z := range b.cfg.Zones {
		for _, a := range z.Apps {
			for _, f := range a.Folders {
				declared[a.Name+"/"+f.Name] = true
				v, ok := views[a.Name+"/"+f.Name]
				want := "rw"
				if f.ReadOnly {
					want = "ro"
				}
				if i := slices.IndexFunc(b.mounts, func(m Mount) bool {
					return m.Zone == z.Name && m.App == a.Name && m.Kind == look.VolumeShared && m.Name == f.Name
				}); i >= 0 && ok {
					b.mounts[i].Live = v.Access
				}
				switch {
				case !ok:
					b.appProblem(z.Name, a.Name, "no live view of the shared folder %s. Check hive storage --live.", f.Name)
				case v.Access != want:
					b.appProblem(z.Name, a.Name, "the view of %s is %s on the host but declared %s. Review hive apply --app %s --dry-run.", f.Name, v.Access, want, a.Name)
				}
			}
		}
	}
	for _, v := range live.Views {
		if declared[v.View] {
			continue
		}
		app, _, _ := strings.Cut(v.View, "/")
		zone := ""
		for _, z := range b.cfg.Zones {
			if slices.ContainsFunc(z.Apps, func(a config.App) bool { return a.Name == app }) {
				zone = z.Name
			}
		}
		b.zoneProblem(zone, []string{app}, "The undeclared view %s is still mounted. Review hive apply --all --dry-run.", v.View)
	}
}

// apps records identities and refuses stale, missing or changing
// deployments.
func (b *builder) apps(status look.Status) []App {
	if status.App != "" || status.Zone != "" {
		b.hostProblem("The status is filtered. Plan from the status of the whole host.")
	}
	if status.ConfigError != "" {
		b.hostProblem("The service could not read the configuration: %s", strings.TrimSpace(status.ConfigError))
	}
	for _, sz := range status.Zones {
		if b.zone(sz.Name) == nil {
			b.zoneProblem(sz.Name, nil, "Zone %s is installed without configuration and may hold data. Restore its configuration before planning a host backup.", sz.Name)
		}
	}
	var out []App
	for _, z := range b.cfg.Zones {
		all := appNames(&z)
		si := slices.IndexFunc(status.Zones, func(s look.Zone) bool { return s.Name == z.Name })
		var sz *look.Zone
		switch {
		case si < 0:
			b.zoneProblem(z.Name, all, "Zone %s is absent from the status. Check hive status --zone %s.", z.Name, z.Name)
		default:
			sz = &status.Zones[si]
			switch sz.State {
			case look.ZoneRunning:
			case look.ZoneMissing:
				b.zoneProblem(z.Name, all, "Zone %s is not installed. %s", z.Name, look.MissingZoneAdvice(z.Name).Inline())
			case look.ZoneUnknown:
				pr := observed(CodeObservationFailed, z.Name, "", "Zone %s is %s. Check hive status --zone %s.", z.Name, sz.State, z.Name)
				pr.apps = all
				b.problems = append(b.problems, pr)
			default:
				b.zoneProblem(z.Name, all, "Zone %s is %s. Check hive status --zone %s.", z.Name, sz.State, z.Name)
			}
			if len(sz.Strays) > 0 {
				b.zoneProblem(z.Name, nil, "Containers %s run in zone %s without configuration and may hold data. Restore their configuration or remove them.", strings.Join(sz.Strays, ", "), z.Name)
			}
			for _, s := range sz.Apps {
				if !slices.Contains(all, s.Name) {
					b.zoneProblem(z.Name, nil, "App %s is installed in zone %s without configuration and may hold data. Restore its configuration, or review hive apply --zone %s --dry-run.", s.Name, z.Name, z.Name)
				}
			}
		}
		bound := map[string]string{}
		for _, a := range z.Apps {
			r := App{Zone: z.Name, Name: a.Name, Image: a.Image, Network: a.Network, Secrets: slices.Clone(a.Secrets),
				PinnedDigest: pinnedDigest(a)}
			if len(a.Folders) > 0 {
				r.User = fmt.Sprintf("%d:%d", a.As.UID, a.As.GID)
			} else if user, group, ok := a.ContainerUser(); ok {
				r.User, r.Group = user, group
			}
			if sz != nil {
				r.ZoneUser, r.ZoneUID = sz.User, sz.UID
				if i := slices.IndexFunc(sz.Apps, func(s look.App) bool { return s.Name == a.Name }); i < 0 {
					b.appProblem(z.Name, a.Name, "absent from the status. Check hive status --app %s.", a.Name)
				} else if sz.State == look.ZoneRunning {
					b.status(&r, sz.Apps[i])
				}
			}
			if !a.Policy.Valid() {
				if _, err := config.OfflineImage(a.Container); err != nil {
					b.appProblem(z.Name, a.Name, "%s.", err)
				} else if r.ImageID != "" {
					names, err := ImageNames(a.Image, r.RunningImage, r.ImageID)
					if err != nil {
						b.appProblem(z.Name, a.Name, "%s.", err)
					}
					for _, name := range append(names.Tags, names.Digest) {
						if name == "" {
							continue
						}
						if prev := bound[name]; prev != "" && prev != r.ImageID {
							b.appProblem(z.Name, a.Name, "%s would name two different images after a restore.", name)
						}
						bound[name] = r.ImageID
					}
				}
			}
			out = append(out, r)
		}
	}
	return out
}

func (b *builder) status(r *App, s look.App) {
	r.State, r.RunningImage, r.ImageID, r.Version = s.State, s.Image, s.ImageID, s.Version
	if recovery.ValidImageID(r.Image) {
		// Podman may report any of the tags of an image started by ID.
		// These aliases can change when a peer starts from that same ID.
		r.RunningImage = s.ImageID
	}
	if c := s.Container; c != nil {
		r.ContainerID, r.StartedAt = c.ID, c.StartedAt
	}
	if rel := s.Release; rel != nil {
		r.ReleaseDigest, r.LocalImage = rel.VerifiedDigest, rel.Local
		r.PreviousImageID = rel.PreviousImageID
		if rel.Pending || rel.InProgress || rel.RecoveryRequired || rel.Problem != "" {
			b.appProblem(r.Zone, r.Name, "%s Back up after the release settles. Check hive release status --app %s.", rel.Description(), r.Name)
		}
	}
	if pr, ok := unreadiness(r.Zone, s); ok {
		b.unready[r.Zone+"/"+r.Name] = pr
	}
	switch {
	case s.Quadlet != look.QuadletMatching:
		b.appProblem(r.Zone, r.Name, "the installed .container file is %s. Preview with hive apply --app %s --dry-run.", cmp.Or(s.Quadlet, "unverified"), r.Name)
	case r.ContainerID == "":
		b.problems = append(b.problems, observed(unsettledCode(s.State), r.Zone, r.Name, "has no container. Start it with hive apply --app %s, then plan again.", r.Name))
	case r.ImageID == "":
		b.problems = append(b.problems, observed(CodeObservationFailed, r.Zone, r.Name, "the image of its container is unknown, so a restore could not use the same one. Check hive status --app %s, then plan again.", r.Name))
	case (s.State == look.Stopped || s.State == look.Failed) && !CleanStop(s) && slices.ContainsFunc(b.mounts, func(m Mount) bool {
		return m.Zone == r.Zone && m.App == r.Name && m.Policy == PolicyCold
	}):
		b.problems = append(b.problems, observed(CodeAppNotRunning, r.Zone, r.Name, "a cold copy needs a clean stop. Check hive status --app %s and bring it back up before backing up.", r.Name))
	}
}

// CleanStop is the shutdown evidence required of a cold writer, whether
// it was already down or was stopped as part of this capture. Systemd
// can report a failed unit as stopped after a manual SIGTERM.
func CleanStop(a look.App) bool {
	u, c := a.Systemd, a.Container
	return a.State == look.Stopped && u.Active == "inactive" && u.Result == "success" && u.ExitStatus == 0 &&
		(c == nil || (c.State == "exited" || c.State == "stopped") && c.ExitCode == 0)
}

// pinnedDigest is the digest of the app's declared registry pin, or "".
// A managed app follows a tag, so it never has one.
func pinnedDigest(a config.App) string {
	if a.Policy.Valid() {
		return ""
	}
	r, ok := qualified(a.Image)
	if !ok || strings.HasPrefix(r.name, "localhost/") {
		return ""
	}
	return r.digest
}

// storeKey is the store ID that a mount would give its data alone, with
// the kind and name it is made of; all "" for a mount that holds no store.
func storeKey(m Mount) (id, kind, name string) {
	switch {
	case m.Policy == PolicyRuntime:
		return "", "", ""
	case m.Kind == config.VolumeNamed && m.Name != "":
		kind, name = StoreVolume, m.Name
	case m.Kind == look.VolumeShared && m.Name != "" && m.App != "":
		kind, name = StoreShared, m.Name
	case m.Kind == config.VolumeBind && m.App != "" && strings.HasPrefix(m.Target, "/") && len(m.Target) > 1:
		kind, name = StoreBind, m.App+"/"+m.Target[1:]
	default:
		return "", "", ""
	}
	return m.Zone + "/" + kind + "/" + name, kind, name
}

// stores gives every classified mount its store and returns the stores of
// the whole host by ID. Mounts of one data share a store, named by the
// smallest of their keys. Data whose users disagree on its policy has no
// store: that is a problem already.
func (b *builder) stores() map[string]Store {
	groups := map[string][]int{}
	for i, m := range b.mounts {
		if id, _, _ := storeKey(m); id != "" && m.Policy != "" && identity(m) != "" {
			groups[identity(m)] = append(groups[identity(m)], i)
		}
	}
	out := map[string]Store{}
	sources := map[string]string{}
	for _, data := range slices.Sorted(maps.Keys(groups)) {
		members := groups[data]
		best, policy := members[0], b.mounts[members[0]].Policy
		id, kind, name := storeKey(b.mounts[best])
		agree := true
		for _, i := range members {
			agree = agree && b.mounts[i].Policy == policy
			if other, k, n := storeKey(b.mounts[i]); other < id {
				best, id, kind, name = i, other, k, n
			}
		}
		if !agree {
			continue
		}
		m := b.mounts[best]
		if other, taken := sources[id]; taken {
			var zones, apps []string
			for _, i := range members {
				zones, apps = append(zones, b.mounts[i].Zone), append(apps, b.mounts[i].App)
			}
			b.sharedProblem(slices.Compact(slices.Sorted(slices.Values(zones))), apps,
				"The store %s would name both %s and %s. Give the shared folders of one zone different names for different folders.", id, other, data)
			continue
		}
		sources[id] = data
		st := Store{ID: id, Zone: m.Zone, Kind: kind, Name: name, Policy: policy}
		if kind != StoreVolume {
			st.Path = path.Clean(m.Path)
			st.External = policy == PolicyFiles
		}
		out[id] = st
		for _, i := range members {
			b.mounts[i].Store = id
		}
	}
	return out
}

// active reports whether the app runs, and so is stopped by a cold copy
// and started again after it. A stopped or failed app stays as it is.
func active(a App) bool { return a.State == look.Running }

// stops lists the zones that a capture of mounts stops: each zone where an
// app mounts a cold store, with every active app of the zone. apps are the
// apps of the whole host, since a scoped plan stops apps out of its scope
// too: that is refused. So is an app to stop that is not ready: it would
// fail the capture after its slow exports. The problems returned concern
// the selection only.
func (b *builder) stops(mounts []Mount, apps []App) ([]Stop, []problem) {
	cold := map[string]bool{}
	for _, m := range mounts {
		if m.App != "" && m.Policy == PolicyCold {
			cold[m.Zone] = true
		}
	}
	out, problems := []Stop{}, []problem{}
	for _, zone := range slices.Sorted(maps.Keys(cold)) {
		names, unsettled := []string{}, []string{}
		var failures []*Failure
		for _, a := range apps {
			switch {
			case a.Zone != zone:
			case active(a):
				names = append(names, a.Name)
				if pr, ok := b.unready[zone+"/"+a.Name]; ok {
					problems = append(problems, pr)
				}
			case a.State != "" && a.State != look.Stopped && a.State != look.Failed && a.State != look.Missing:
				unsettled = append(unsettled, a.Name+" is "+a.State)
				failures = append(failures, &Failure{Code: unsettledCode(a.State), Phase: PhasePlan, Zone: zone, App: a.Name})
			}
		}
		slices.Sort(names)
		if len(unsettled) > 0 {
			text := fmt.Sprintf("A cold copy stops zone %s, but %s. Back up once it settles. Check hive status --zone %s.",
				zone, strings.Join(unsettled, ", "), zone)
			for _, f := range failures {
				f.Cause = errors.New(text)
				problems = append(problems, problem{text: text, failure: f})
			}
		}
		if len(names) == 0 {
			continue
		}
		if b.scope.App != "" && !slices.Equal(names, []string{b.scope.App}) {
			problems = append(problems, problem{text: fmt.Sprintf("%s/%s: a cold copy of its data stops every active app of zone %s (%s). Use --zone %s to back them up together.",
				zone, b.scope.App, zone, strings.Join(names, ", "), zone)})
		}
		out = append(out, Stop{Zone: zone, Apps: names})
	}
	return out, problems
}

// ConfigStores lists the stores of the whole host from a valid
// configuration and its unfiltered declared inventory (offline or not)
// alone: for a restore on a machine whose live state is gone. For a
// configuration whose full-host plan has no problems, it gives exactly
// that plan's stores. It reads nothing on the machine and refuses whatever
// such a plan would refuse from the configuration alone.
func ConfigStores(cfg *config.Config, declared look.Storage) ([]Store, error) {
	if cfg == nil {
		return nil, errors.New("no valid configuration")
	}
	b := &builder{cfg: cfg}
	b.collectMounts(declared, true)
	b.checkPolicies()
	for _, z := range cfg.Zones {
		for _, name := range slices.Sorted(maps.Keys(z.Retained)) {
			file := "zones/" + z.Name + "/backup.conf"
			if slices.ContainsFunc(b.mounts, func(m Mount) bool { return m.Zone == z.Name && m.Kind == config.VolumeNamed && m.Name == name }) {
				b.zoneProblem(z.Name, nil, "[retained] %s in %s names a volume that an app declares. Move its policy to that app's [backup] and remove the line.", name, file)
				continue
			}
			m := Mount{Zone: z.Name, Kind: config.VolumeNamed, Key: name, Name: name, Access: "none"}
			if policy := z.Retained[name]; allowed(m, policy) {
				m.Policy = policy
			} else {
				b.zoneProblem(z.Name, nil, "[retained] %s = %q in %s is not allowed. Use cold or disposable.", name, policy, file)
			}
			b.mounts = append(b.mounts, m)
		}
	}
	b.checkNesting()
	stores := b.stores()
	var texts []string
	for _, pr := range b.problems {
		if !slices.Contains(texts, pr.text) {
			texts = append(texts, pr.text)
		}
	}
	if len(texts) > 0 {
		return nil, errors.New(strings.Join(texts, "\n"))
	}
	out := []Store{}
	for _, id := range slices.Sorted(maps.Keys(stores)) {
		out = append(out, stores[id])
	}
	return out, nil
}

// ValidateStores checks, from the plan alone, that its stores and stops
// are exactly what its mounts, apps and scope call for: every classified
// mount links one well-formed store of its policy and data, each store is
// listed once and used, and the zones with cold data stop exactly their
// active apps. It is for a plan without problems, such as a manifest's,
// and needs no configuration or machine.
func ValidateStores(p Plan) error {
	s := p.Scope
	if s.App != "" && s.Zone != "" {
		return errors.New("the scope names both an app and a zone")
	}
	inScope := func(zone, app string) bool {
		switch {
		case s.App != "":
			return app == s.App
		case s.Zone != "":
			return zone == s.Zone
		}
		return true
	}
	apps := map[string]bool{}
	for _, a := range p.Apps {
		key := a.Zone + "/" + a.Name
		switch {
		case a.Zone == "" || a.Name == "":
			return fmt.Errorf("app %q has no zone or name", key)
		case apps[key]:
			return fmt.Errorf("app %s is listed twice", key)
		case !inScope(a.Zone, a.Name):
			return fmt.Errorf("app %s is out of the plan's scope", key)
		}
		apps[key] = true
	}

	stores := map[string]Store{}
	data := map[string]string{} // the data of each store
	for i, st := range p.Stores {
		switch {
		case i > 0 && p.Stores[i-1].ID >= st.ID:
			return fmt.Errorf("stores are not sorted by ID, or %s is listed twice", st.ID)
		case st.Kind != StoreVolume && st.Kind != StoreShared && st.Kind != StoreBind:
			return fmt.Errorf("store %s has the unknown kind %q", st.ID, st.Kind)
		case !validStoreName(st.Kind, st.Zone, st.Name) || st.ID != st.Zone+"/"+st.Kind+"/"+st.Name:
			return fmt.Errorf("store %q is not named ZONE/%s/NAME from its fields", st.ID, st.Kind)
		case st.Policy != PolicyCold && st.Policy != PolicyFiles && st.Policy != PolicyDisposable:
			return fmt.Errorf("store %s has the policy %q", st.ID, st.Policy)
		case st.Kind == StoreBind && st.Policy == PolicyCold:
			return fmt.Errorf("store %s is a cold bind mount", st.ID)
		case st.Kind == StoreVolume && st.Path != "":
			return fmt.Errorf("store %s is a named volume with a host path", st.ID)
		case st.Kind != StoreVolume && !cleanPath(st.Path):
			return fmt.Errorf("store %s has no clean host path", st.ID)
		case st.External != (st.Kind != StoreVolume && st.Policy == PolicyFiles):
			return fmt.Errorf("store %s is external=%v, but only a host path with policy files is", st.ID, st.External)
		}
		d := "volume " + st.Zone + "/" + st.Name
		if st.Kind != StoreVolume {
			d = "path " + st.Path
		}
		for id, other := range data {
			if other == d {
				return fmt.Errorf("stores %s and %s hold the same %s", id, st.ID, d)
			}
		}
		stores[st.ID], data[st.ID] = st, d
	}

	used := map[string][]Mount{}
	cold := map[string]bool{}
	for _, m := range p.Mounts {
		what := m.Zone + "/" + m.App + " " + cmp.Or(m.Key, m.Target, m.Name)
		switch {
		case m.App == "" && (s.App != "" || !inScope(m.Zone, "")) || m.App != "" && !inScope(m.Zone, m.App):
			return fmt.Errorf("mount %s is out of the plan's scope", what)
		case m.App != "" && !apps[m.Zone+"/"+m.App]:
			return fmt.Errorf("mount %s belongs to no app of the plan", what)
		case m.Kind == config.VolumeNamed && m.Path != "":
			return fmt.Errorf("volume mount %s has a host path", what)
		case m.Policy == PolicyRuntime:
			if m.Kind != config.VolumeBind || path.Clean(m.Path) != config.SocketDir || m.Store != "" {
				return fmt.Errorf("mount %s is runtime but not the Hive socket alone", what)
			}
			continue
		case m.Policy != PolicyCold && m.Policy != PolicyFiles && m.Policy != PolicyDisposable:
			return fmt.Errorf("mount %s has the policy %q", what, m.Policy)
		case !allowed(m, m.Policy):
			return fmt.Errorf("mount %s may not have the policy %s", what, m.Policy)
		}
		id, _, _ := storeKey(m)
		st, ok := stores[m.Store]
		switch {
		case id == "" || identity(m) == "":
			return fmt.Errorf("mount %s holds no store Hive can name", what)
		case !ok:
			return fmt.Errorf("mount %s uses the store %q, which the plan does not list", what, m.Store)
		case st.Policy != m.Policy:
			return fmt.Errorf("mount %s is %s but its store %s is %s", what, m.Policy, st.ID, st.Policy)
		case identity(m) != data[st.ID]:
			return fmt.Errorf("mount %s does not hold the data of its store %s", what, st.ID)
		case st.ID > id:
			return fmt.Errorf("mount %s would name its store %s, not %s", what, id, st.ID)
		}
		if m.App != "" && m.Policy == PolicyCold {
			cold[m.Zone] = true
		}
		used[st.ID] = append(used[st.ID], m)
	}
	for _, st := range p.Stores {
		users := used[st.ID]
		if len(users) == 0 {
			return fmt.Errorf("no mount uses the store %s", st.ID)
		}
		// The smallest key of its users names a store, unless a user out
		// of the plan's selection may hold it.
		named, outside := false, false
		for _, m := range users {
			id, _, _ := storeKey(m)
			named = named || id == st.ID
			for _, u := range m.SharedWith {
				outside = outside || !apps[u]
			}
		}
		if !named && !outside {
			return fmt.Errorf("no mount of the plan is named %s", st.ID)
		}
	}

	want := []Stop{}
	for _, zone := range slices.Sorted(maps.Keys(cold)) {
		names := []string{}
		for _, a := range p.Apps {
			if a.Zone == zone && active(a) {
				names = append(names, a.Name)
			}
		}
		if len(names) > 0 {
			slices.Sort(names)
			want = append(want, Stop{Zone: zone, Apps: names})
		}
	}
	if !slices.EqualFunc(want, p.Stops, func(x, y Stop) bool { return x.Zone == y.Zone && slices.Equal(x.Apps, y.Apps) }) {
		return fmt.Errorf("the plan stops %s, but its cold data needs %s", stopsText(p.Stops), stopsText(want))
	}
	return nil
}

func stopsText(stops []Stop) string {
	if len(stops) == 0 {
		return "nothing"
	}
	var parts []string
	for _, st := range stops {
		parts = append(parts, st.Zone+" ("+strings.Join(st.Apps, ", ")+")")
	}
	return strings.Join(parts, ", ")
}

// storeName is a zone, app, volume or folder name in a store ID.
var storeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)

// validStoreName checks the parts of a store ID: a zone, and a volume or
// folder name, or APP/TARGET for a bind mount.
func validStoreName(kind, zone, name string) bool {
	plain := storeName
	if !plain.MatchString(zone) || name == "" {
		return false
	}
	if kind != StoreBind {
		return plain.MatchString(name)
	}
	app, target, ok := strings.Cut(name, "/")
	return ok && plain.MatchString(app) && cleanPath("/"+target)
}

func cleanPath(p string) bool {
	return strings.HasPrefix(p, "/") && p != "/" && path.Clean(p) == p && !strings.ContainsAny(p, "\x00\n")
}
