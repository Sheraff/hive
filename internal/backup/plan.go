package backup

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/hex"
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
}

type builder struct {
	cfg      *config.Config
	scope    Scope
	problems []problem
	mounts   []Mount
	// coordinated zones have zones/<zone>/backup.sh.
	coordinated map[string]bool
}

// Build classifies the storage of the whole host from local facts only and
// selects the part in scope. declared and live must be unfiltered, live
// already compared (Compare and CompareViews), and status complete. Build
// reads no data and runs nothing.
func Build(cfg *config.Config, declared look.Storage, live look.LiveStorage, status look.Status, scope Scope) Plan {
	p := Plan{Scope: scope, Apps: []App{}, Mounts: []Mount{}, Jobs: []Job{}, Problems: []string{}}
	if cfg == nil {
		p.Problems = append(p.Problems, "No valid configuration. Fix the problems that hive validate reports, then plan again.")
		return p
	}
	b := &builder{cfg: cfg, scope: scope, coordinated: map[string]bool{}}
	p.ConfigSHA256 = cfg.BackupDigest()
	b.checkScope()
	b.collectMounts(declared)
	b.checkPolicies()
	b.checkVolumes(live)
	b.checkViews(live)
	b.checkNesting()
	jobs := b.jobs()
	apps := b.apps(status, jobs)

	for _, a := range apps {
		if b.selected(a.Zone, a.Name) {
			p.Apps = append(p.Apps, a)
		}
	}
	for _, m := range b.mounts {
		if m.App != "" && b.selected(m.Zone, m.App) || m.App == "" && b.scope.App == "" && b.selected(m.Zone, "") {
			p.Mounts = append(p.Mounts, m)
		}
	}
	for _, j := range jobs {
		if j.App != "" && b.selected(j.Zone, j.App) || j.App == "" && b.scope.App == "" && b.selected(j.Zone, "") {
			p.Jobs = append(p.Jobs, j)
		}
	}
	seen := map[string]bool{}
	for _, pr := range b.problems {
		if b.relevant(pr) && !seen[pr.text] {
			seen[pr.text] = true
			p.Problems = append(p.Problems, pr.text)
		}
	}
	return p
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
	for _, z := range b.cfg.Zones {
		b.coordinated[z.Name] = z.Hooks.Prepare != nil
	}
	s := b.scope
	switch {
	case s.App != "" && s.Zone != "":
		b.hostProblem("Choose either --app or --zone, not both.")
	case s.Zone != "" && b.zone(s.Zone) == nil:
		b.hostProblem("No zone %q in the configuration. See hive list for declared zones.", s.Zone)
	case s.App != "":
		for _, z := range b.cfg.Zones {
			if slices.ContainsFunc(z.Apps, func(a config.App) bool { return a.Name == s.App }) {
				if b.coordinated[z.Name] {
					b.appProblem(z.Name, s.App, "zone %s exports all its apps together with zones/%s/backup.sh. Use --zone %s.", z.Name, z.Name, z.Name)
				}
				return
			}
		}
		b.hostProblem("No app %q in the configuration. See hive list for declared apps.", s.App)
	}
}

// collectMounts pairs each declared inventory row with its config line, in
// the order of InspectStorage: Volume= then Mount= lines, then unused
// shared folders.
func (b *builder) collectMounts(declared look.Storage) {
	if declared.Offline || declared.App != "" || declared.Zone != "" {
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
				b.mounts = append(b.mounts, Mount{Zone: z.Name, App: a.Name, Kind: look.VolumeShared, Key: "folder:" + f.Name,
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
		m.Key = row.Name
	case config.VolumeBind:
		if path.Clean(row.Path) == config.SocketDir {
			m.Policy, m.Access = PolicyRuntime, "ro"
		} else if rest, ok := strings.CutPrefix(path.Clean(row.Path), plan.HomesDir+"/"); ok && strings.Contains(rest+"/", "/.local/share/containers/") {
			// Podman's own storage of a zone: a volume, or image layers.
			b.appProblem(a.Zone, a.Name, "the bind mount %s at %s reaches into Podman's storage of a zone, which Hive cannot classify. Mount the named volume itself (Volume=NAME:%s) instead.",
				row.Path, row.Target, row.Target)
			m.Key = "bind:" + row.Target
		} else {
			m.Key = "bind:" + row.Target
		}
	case look.VolumeShared:
		m.Name = path.Base(row.View)
		m.Key = "folder:" + m.Name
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

func validPolicy(p string) bool {
	return p == PolicyFiles || p == PolicyScript || p == PolicyDisposable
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
		case !ok:
			b.appProblem(m.Zone, m.App, "no backup policy for %s. Add one line under [backup] in %s: %q when backup.sh exports it (the safe choice for a live database), %q when the external backup can copy %s as files, or %q to leave it out.",
				describe(*m), hiveConf(m.Zone, m.App), m.Key+" = script", m.Key+" = files", m.Path, m.Key+" = disposable")
		case !validPolicy(policy):
			b.appProblem(m.Zone, m.App, "[backup] %s = %q is not a policy. Use files, script or disposable.", m.Key, policy)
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
				if k == "bind:"+config.SocketDir {
					hint = "The Hive socket holds nothing to back up. Remove the line."
				}
				b.appProblem(z.Name, a.Name, "[backup] %s in %s matches no mount. %s", k, hiveConf(z.Name, a.Name), hint)
			}
		}
	}

	// Shared data needs one policy, and one export.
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
		zone := zones[0]
		switch {
		case len(policies) > 1:
			b.sharedProblem(zones, apps, "%s is shared by %s with different policies (%s). Give it the same policy in each app's [backup].",
				id, strings.Join(users, ", "), strings.Join(policies, ", "))
		case len(policies) == 1 && policies[0] == PolicyScript && len(zones) > 1:
			b.sharedProblem(zones, apps, "%s is shared across zones by %s and would be exported more than once. Use files for it.",
				id, strings.Join(users, ", "))
		case len(policies) == 1 && policies[0] == PolicyScript && !b.coordinated[zone]:
			b.sharedProblem(zones, apps, "%s is shared by %s and would be exported once per app. Export it once with zones/%s/backup.sh instead of per-app scripts.",
				id, strings.Join(users, ", "), zone)
		}
	}
}

// checkNesting refuses a source inside another one of a different policy:
// the external backup would copy data meant to be exported or left out, or
// an exclusion would drop data meant to be copied. Nested sources of one
// policy are compatible, and so are unrelated ones.
func (b *builder) checkNesting() {
	for i, outer := range b.mounts {
		for _, inner := range b.mounts[i+1:] {
			if outer.Policy == "" || inner.Policy == "" || outer.Policy == PolicyRuntime || inner.Policy == PolicyRuntime ||
				outer.Path == "" || inner.Path == "" || outer.Policy == inner.Policy {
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
			b.sharedProblem(slices.Compact(zones), apps, "%s (%s, %s) lies inside %s (%s, %s). Give both the same policy, or mount sources that do not overlap.",
				n, owner(inner), inner.Policy, o, owner(outer), outer.Policy)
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

func (b *builder) checkVolumes(live look.LiveStorage) {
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
			b.zoneProblem(z.Name, appNames(z), "No complete storage inventory for zone %s: %s", z.Name, strings.TrimSpace(lz.Problem))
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
	m := Mount{Zone: z.Name, Kind: config.VolumeNamed, Key: v.Name, Name: v.Name, Path: volumePath(z.Name, v.Name, b.mounts), Access: "none", Live: v.Comparison}
	policy, ok := z.Retained[v.Name]
	switch {
	case !ok:
		b.zoneProblem(z.Name, users, "Zone %s keeps volume %s that no app declares. Declare it in the app that owns it, or classify it under [retained] in %s: %q when its files can be copied as they are (no running database uses it), or %q to leave it out.",
			z.Name, v.Name, file, v.Name+" = files", v.Name+" = disposable")
	case policy != PolicyFiles && policy != PolicyDisposable:
		b.zoneProblem(z.Name, users, "[retained] %s = %q in %s is not allowed. Use files or disposable.", v.Name, policy, file)
	default:
		m.Policy = policy
		if policy == PolicyFiles && m.Path == "" {
			b.zoneProblem(z.Name, users, "Hive cannot tell where volume %s/%s keeps its files: the declared volumes of zone %s are not in its home. Review hive storage --live.", z.Name, v.Name, z.Name)
		}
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

// volumePath is where a retained volume lives, by the convention that
// places every declared volume (plan.Zone.VolumePath in the zone's home).
// It is empty when a declared volume of the zone disagrees, so that a
// files policy never points the external backup at a guessed path.
func volumePath(zone, name string, mounts []Mount) string {
	z := plan.Zone{Name: zone, Home: plan.Dir{Path: plan.HomesDir + "/" + zone}}
	for _, m := range mounts {
		if m.Zone == zone && m.Kind == config.VolumeNamed && m.App != "" && m.Path != z.VolumePath(m.Name) {
			return ""
		}
	}
	return z.VolumePath(name)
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

func digest(data []byte) string {
	if data == nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// emptyHooks names the scripts that exist but hold nothing to run.
func emptyHooks(h config.BackupHooks) []string {
	var names []string
	if h.Prepare != nil && len(bytes.TrimSpace(h.Prepare)) == 0 {
		names = append(names, "backup.sh")
	}
	if h.Verify != nil && len(bytes.TrimSpace(h.Verify)) == 0 {
		names = append(names, "verify.sh")
	}
	return names
}

func (b *builder) jobs() []Job {
	var jobs []Job
	for _, z := range b.cfg.Zones {
		all := appNames(&z)
		zoneFile := "zones/" + z.Name + "/"
		if z.Hooks.Verify != nil && z.Hooks.Prepare == nil {
			b.zoneProblem(z.Name, all, "%sverify.sh has no %sbackup.sh to verify. Add backup.sh or remove verify.sh.", zoneFile, zoneFile)
		}
		for _, name := range emptyHooks(z.Hooks) {
			b.zoneProblem(z.Name, all, "%s%s is empty. Write it, or remove the file.", zoneFile, name)
		}
		zoneJob := Job{Zone: z.Name, Apps: []string{}, Keys: []string{}, Prepare: z.Hooks.Prepare, Verify: z.Hooks.Verify,
			PrepareSHA256: digest(z.Hooks.Prepare), VerifySHA256: digest(z.Hooks.Verify)}
		for _, a := range z.Apps {
			appFile := zoneFile + a.Name + "/"
			var keys []string
			for _, m := range b.mounts {
				if m.Zone == z.Name && m.App == a.Name && m.Policy == PolicyScript && !slices.Contains(keys, a.Name+":"+m.Key) {
					keys = append(keys, a.Name+":"+m.Key)
				}
			}
			h := a.Hooks
			for _, name := range emptyHooks(h) {
				b.appProblem(z.Name, a.Name, "%s%s is empty. Write it, or remove the file.", appFile, name)
			}
			if h.Verify != nil && h.Prepare == nil {
				b.appProblem(z.Name, a.Name, "%sverify.sh has no %sbackup.sh to verify. Add backup.sh or remove verify.sh.", appFile, appFile)
			}
			switch {
			case b.coordinated[z.Name]:
				if h.Prepare != nil || h.Verify != nil {
					b.zoneProblem(z.Name, all, "Both %sbackup.sh and scripts in %s exist. Keep one: the zone script exports every app of the zone once.", zoneFile, appFile)
				}
				if len(keys) > 0 {
					zoneJob.Apps = append(zoneJob.Apps, a.Name)
					zoneJob.Keys = append(zoneJob.Keys, keys...)
				}
			case len(keys) > 0 && h.Prepare == nil:
				b.appProblem(z.Name, a.Name, "%s use script but %sbackup.sh does not exist. Add an export script, or change the policy.", strings.Join(keys, ", "), appFile)
			case len(keys) == 0 && h.Prepare != nil:
				b.appProblem(z.Name, a.Name, "%sbackup.sh exists but no [backup] entry uses script. Remove the script, or set script on the data it exports.", appFile)
			case len(keys) > 0:
				jobs = append(jobs, Job{Zone: z.Name, App: a.Name, Apps: []string{a.Name}, Keys: keys, Prepare: h.Prepare, Verify: h.Verify,
					PrepareSHA256: digest(h.Prepare), VerifySHA256: digest(h.Verify)})
			}
		}
		if b.coordinated[z.Name] {
			if len(zoneJob.Apps) == 0 {
				b.zoneProblem(z.Name, all, "%sbackup.sh exists but no app of zone %s has script data. Remove the script, or set script on the data it exports.", zoneFile, z.Name)
			} else {
				jobs = append(jobs, zoneJob)
			}
		}
	}
	slices.SortStableFunc(jobs, func(x, y Job) int { return cmp.Or(cmp.Compare(x.Zone, y.Zone), cmp.Compare(x.App, y.App)) })
	return jobs
}

// apps records identities and refuses stale, missing or changing
// deployments.
func (b *builder) apps(status look.Status, jobs []Job) []App {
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
		for _, a := range z.Apps {
			r := App{Zone: z.Name, Name: a.Name, Image: a.Image, Network: a.Network, Secrets: slices.Clone(a.Secrets),
				PinnedDigest: pinnedDigest(a), ImageArchiveRequired: true}
			if len(a.Folders) > 0 {
				r.User = fmt.Sprintf("%d:%d", a.As.UID, a.As.GID)
			} else if user, group, ok := a.ContainerUser(); ok {
				r.User, r.Group = user, group
			}
			scripted := false
			for _, j := range jobs {
				if j.Zone == z.Name && slices.Contains(j.Apps, a.Name) {
					scripted = true
					r.Job = "app"
					if j.App == "" {
						r.Job = "zone"
					}
				}
			}
			if sz != nil {
				r.ZoneUser, r.ZoneUID = sz.User, sz.UID
				if i := slices.IndexFunc(sz.Apps, func(s look.App) bool { return s.Name == a.Name }); i < 0 {
					b.appProblem(z.Name, a.Name, "absent from the status. Check hive status --app %s.", a.Name)
				} else if sz.State == look.ZoneRunning {
					b.status(&r, sz.Apps[i], scripted)
					r.ImageArchiveRequired = !fetchable(a, r, sz.Apps[i].Release)
				}
			}
			out = append(out, r)
		}
	}
	return out
}

func (b *builder) status(r *App, s look.App, scripted bool) {
	r.State, r.RunningImage, r.ImageID, r.Version = s.State, s.Image, s.ImageID, s.Version
	if c := s.Container; c != nil {
		r.ContainerID, r.StartedAt = c.ID, c.StartedAt
	}
	if rel := s.Release; rel != nil {
		r.ReleaseDigest, r.LocalImage = rel.VerifiedDigest, rel.Local
		if rel.Pending || rel.InProgress || rel.RecoveryRequired || rel.Problem != "" {
			b.appProblem(r.Zone, r.Name, "%s Back up after the release settles. Check hive release status --app %s.", rel.Description(), r.Name)
		}
	}
	switch {
	case s.Quadlet != look.QuadletMatching:
		b.appProblem(r.Zone, r.Name, "the installed .container file is %s. Preview with hive apply --app %s --dry-run.", cmp.Or(s.Quadlet, "unverified"), r.Name)
	case r.ContainerID == "":
		b.appProblem(r.Zone, r.Name, "has no container. Start it with hive apply --app %s, then plan again.", r.Name)
	case r.ImageID == "":
		b.appProblem(r.Zone, r.Name, "the image of its container is unknown, so a restore could not use the same one. Check hive status --app %s, then plan again.", r.Name)
	case scripted && !s.Up():
		b.appProblem(r.Zone, r.Name, "is %s, but its export needs it running. Check hive status --app %s.", s.State, r.Name)
	}
}

// pinRef is an immutable registry reference: a registry host (with a
// dot or a port), a repository, an optional tag and a sha256 digest.
// Podman runs registry/repo:tag@sha256:... as registry/repo@sha256:..., so
// only the repository and digest identify the image. A short name, a
// localhost build, a bad tag or digest, or an image ID is not one.
var pinRef = regexp.MustCompile(`^([a-z0-9][a-z0-9.-]*(?::[0-9]{1,5})?)((?:/[a-z0-9]+(?:[._-]+[a-z0-9]+)*)+)(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?@(sha256:[0-9a-f]{64})$`)

// immutable splits ref into its registry repository and digest, dropping
// only a valid tag. ok is false unless ref is a fully qualified reference
// to a registry other than localhost's local store.
func immutable(ref string) (repo, digest string, ok bool) {
	m := pinRef.FindStringSubmatch(ref)
	if len(ref) > 512 || m == nil || !strings.ContainsAny(m[1], ".:") {
		return "", "", false
	}
	return m[1] + m[2], m[3], true
}

// pinnedDigest is the digest of the app's declared registry pin, or "".
// A managed app follows a tag, so it never has one.
func pinnedDigest(a config.App) string {
	if a.Policy.Valid() {
		return ""
	}
	_, d, _ := immutable(a.Image)
	return d
}

// fetchable reports whether the running image is proven to be an
// immutable registry reference. A managed release must be settled, from a
// registry source, with a valid verified digest: its running boot tag says
// nothing on its own. A pin must run from the declared repository and
// digest, with or without its tag. An image ID is never a registry digest.
func fetchable(a config.App, r App, rel *look.Release) bool {
	if r.ImageID == "" || r.ContainerID == "" {
		return false
	}
	unsettled := rel != nil && (rel.Local || rel.Pending || rel.InProgress || rel.RecoveryRequired || rel.Problem != "")
	if a.Policy.Valid() {
		return rel != nil && !unsettled && recovery.ValidSource(a.Image) && !recovery.ValidLocalSource(a.Image) &&
			recovery.ValidDigest(rel.VerifiedDigest) && r.ReleaseDigest == rel.VerifiedDigest
	}
	repo, d, ok := immutable(a.Image)
	runRepo, runDigest, running := immutable(r.RunningImage)
	return ok && running && r.PinnedDigest == d && runRepo == repo && runDigest == d && !unsettled
}
