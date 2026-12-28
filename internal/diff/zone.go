package diff

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/secret"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// zone compares one zone with the machine, in the order it is set up: the
// user, then what confines it, then its user manager, then its containers.
//
// A user manager that runs and must be restarted is restarted last: the
// zone's login, secrets and container files are put in place first, and the
// restart then starts every app once, from what is there. The other way
// round, every app would start from its old file under the new settings,
// and the apps whose file changes a second time from the new one. When the
// settings and a file change together because one needs the other (the
// folder of hive's socket, given or taken away), that first start fails,
// or runs without what the app was given.
func (c *comparer) zone(z *plan.Zone) {
	c.current = z
	defer func() { c.current = nil }()
	c.user(z)
	c.dir(z.Name, &z.Home)
	c.subIDs(z)
	c.cron(z)
	outdated := c.restartManagers
	if c.dropIn(z) {
		outdated = true
	}
	// A view of a shared folder is mounted before the manager starts the
	// app that uses it.
	mounted := c.folders(z)
	var stale []plan.Secret
	if outdated && c.systemUnit(z.Manager).Active {
		c.login(z)
		_, stale = c.zoneSecrets(z)
		c.containerFiles(z)
		c.manager(z, outdated)
	} else {
		fresh := c.manager(z, outdated)
		c.login(z)
		// A secret is stored before the container that reads it is
		// started, and taken away after the container that read it is
		// gone.
		var renewed map[string]bool
		renewed, stale = c.zoneSecrets(z)
		c.containers(z, fresh, renewed, mounted)
	}
	for i := range stale {
		c.add(Change{Kind: RemoveSecret, Scope: z.Name, Zone: z, Secret: &stale[i],
			Text: fmt.Sprintf("remove the secret %s from the zone's store: no Secret= line names it", printable(stale[i].Name))})
	}
	c.staleFolders(z)
	c.ownUnits(z)
}

func (c *comparer) user(z *plan.Zone) {
	if _, exists := c.users[z.User]; exists {
		return
	}
	c.add(Change{Kind: CreateUser, Scope: z.Name, Zone: z,
		Text: fmt.Sprintf("create the user %s, ID %d", z.User, z.UID)})
}

// subIDs: rootless containers need a block of sub-IDs, and the firewall
// covers one block per zone only. A zone with other sub-IDs is never
// rewritten: files in its volumes are owned by them.
func (c *comparer) subIDs(z *plan.Zone) {
	want := fmt.Sprintf("%s:%d:%d", z.User, z.SubIDFirst, zone.SubIDCount)
	uids := state.SubIDLines(c.read(plan.SubUIDFile), z.User)
	gids := state.SubIDLines(c.read(plan.SubGIDFile), z.User)
	switch {
	case len(uids) == 0 && len(gids) == 0:
		c.add(Change{Kind: AddSubIDs, Scope: z.Name, Zone: z,
			Text: fmt.Sprintf("give it the sub-IDs %d-%d", z.SubIDFirst, z.SubIDLast)})
	case len(uids) != 1 || uids[0] != want || len(gids) != 1 || gids[0] != want:
		c.refuse("%s has other sub-IDs than %d-%d. The firewall does not cover them. hive never rewrites sub-IDs: files in volumes belong to them. Make %s and %s hold the one line %q for it, or delete the zone and let hive create it again.",
			z.User, z.SubIDFirst, z.SubIDLast, plan.SubUIDFile, plan.SubGIDFile, want)
	}
}

// cron starts a user's jobs itself, outside the zone's user manager and so
// outside everything the drop-in sets up. No zone needs cron: it has timers.
func (c *comparer) cron(z *plan.Zone) {
	if state.HasLine(c.read(plan.CronDeny), z.User) {
		return
	}
	c.add(Change{Kind: DenyCron, Scope: z.Name, Zone: z,
		Text: fmt.Sprintf("list %s in %s", z.User, plan.CronDeny)})
}

// dropIn reports whether the settings of the zone's user manager change.
func (c *comparer) dropIn(z *plan.Zone) bool {
	c.dir(z.Name, &z.DropInDir)
	if !c.file(z.Name, &z.DropIn) {
		return false
	}
	c.add(Change{Kind: ReloadSystemd, Scope: z.Name, Text: "make systemd read its units again"})
	return true
}

// manager reports whether the zone's user manager will be started or
// restarted: it then starts the zone's containers itself, with everything
// that is new. outdated says that it runs with settings that have changed.
func (c *comparer) manager(z *plan.Zone, outdated bool) bool {
	if c.stat(z.Linger).Kind == state.Absent {
		c.add(Change{Kind: EnableLinger, Scope: z.Name, Zone: z,
			Text: "enable lingering: its containers start at boot with nobody logged in"})
	}
	switch {
	case !c.systemUnit(z.Manager).Active:
		// Also what brings a zone back after the firewall unit was stopped.
		c.add(Change{Kind: StartUnit, Scope: z.Name, Unit: z.Manager, Zone: z, Text: "start its systemd user manager"})
	case outdated:
		c.add(Change{Kind: RestartUnit, Scope: z.Name, Unit: z.Manager, Zone: z,
			Text: "restart its user manager, and with it its containers, for the new settings"})
	default:
		return false
	}
	return true
}

// login: private images. The owner makes one file per zone with "podman
// login --authfile", for any registries, and hive installs it where Podman
// reads it in the zone. Without that file the zone's login is not hive's:
// whatever is there is left alone, and nothing is said.
func (c *comparer) login(z *plan.Zone) {
	if c.stat(z.RegistryFile).Kind != state.File {
		return
	}
	want := c.read(z.RegistryFile)
	var parsed struct {
		Auths map[string]json.RawMessage `json:"auths"`
	}
	if json.Unmarshal(want, &parsed) != nil || parsed.Auths == nil {
		if c.err == nil {
			c.refuse("%s is not a login file as Podman writes it (JSON with \"auths\"). Make it again: sudo podman login --authfile %s <registry>", z.RegistryFile, z.RegistryFile)
		}
		return
	}
	have := c.stat(z.RegistryFor)
	text := "install its login to the registries, to pull private images"
	switch {
	case have.Kind == state.Absent:
	case have.Kind != state.File || !bytes.Equal(c.read(z.RegistryFor), want):
		text = "replace its login to the registries: " + z.RegistryFile + " differs"
	case have.Mode != 0o600 || have.UID != z.UID || have.GID != z.UID:
		text = fmt.Sprintf("set the owner and mode of its login to the registries again (%s)", ownerMode(z.UID, z.UID, 0o600))
	default:
		return
	}
	c.add(Change{Kind: RegistryLogin, Scope: z.Name, Zone: z, Text: text})
}

// zoneSecrets compares the zone's secret store with the files the owner
// placed. hive is the only writer of the store: what is in it and is named
// by no Secret= line is removed.
//
// It returns the apps that must be restarted because a secret of theirs
// changes, and the secrets to remove.
//
// A secret is compared through its label, never through its content
// (package secret). Only a zone that runs can be asked what its store
// holds. For one that exists and is stopped, hive cannot tell: every secret
// is stored again once the zone is started, and the apps that read one are
// restarted with it. What its store holds too much is found by the next run.
func (c *comparer) zoneSecrets(z *plan.Zone) (renewed map[string]bool, stale []plan.Secret) {
	renewed = map[string]bool{}
	stored := map[string]map[string]string{}
	_, exists := c.users[z.User]
	unseen := exists && !c.systemUnit(z.Manager).Active
	if exists && !unseen {
		for _, s := range ask(c, func() ([]state.Secret, error) {
			if a := c.asked[z.UID]; a != nil {
				return a.secrets, a.secretsErr
			}
			return c.r.ZoneSecrets(z.UID)
		}) {
			stored[s.Name] = s.Labels
		}
	}
	wanted := map[string]bool{}
	for i := range z.Apps {
		a := &z.Apps[i]
		for j := range a.Secrets {
			s := &a.Secrets[j]
			wanted[s.Name] = true
			if c.stat(s.Path).Kind != state.File {
				continue // refused already
			}
			content := c.read(s.Path)
			if c.err != nil {
				return renewed, nil
			}
			if len(content) == 0 || len(content) > secret.MaxBytes {
				c.refuse("%s: the file %s has %d bytes. Podman stores a secret of 1 to %d bytes.", a.Source, s.Path, len(content), secret.MaxBytes)
				continue
			}
			labels, there := stored[s.Name]
			text := fmt.Sprintf("store the secret %s in the zone's store, from %s", s.Name, s.Path)
			switch {
			case unseen:
				text = fmt.Sprintf("store the secret %s again, from %s: the zone was stopped, and hive cannot see what the store of a stopped zone holds", s.Name, s.Path)
			case !there:
			case secret.Matches(labels[secret.LabelKey], content):
				continue
			default:
				text = fmt.Sprintf("store the secret %s again: %s has changed", s.Name, s.Path)
			}
			c.add(Change{Kind: StoreSecret, Scope: z.Name, Zone: z, Secret: s, Text: text})
			renewed[a.Name] = true
		}
	}
	for name := range stored {
		if !wanted[name] {
			stale = append(stale, plan.Secret{Name: name})
		}
	}
	slices.SortFunc(stale, func(a, b plan.Secret) int { return cmp.Compare(a.Name, b.Name) })
	return renewed, stale
}

// containerFiles makes the zone's installed Quadlet files those of the
// plan: the files that the config does not have are removed, their unit
// stopped first, and the ones that are new or differ are installed. It
// returns the apps whose file changes, and whether anything changes that
// the zone's systemd has to read.
func (c *comparer) containerFiles(z *plan.Zone) (changed map[string]bool, reload bool) {
	c.dir(z.Name, &z.QuadletDir)
	planned := map[string]bool{}
	// Only hive reads the shell policy. Changing it needs no unit reload.
	if z.RootOnlyShell != nil {
		planned[z.RootOnlyShell.Path] = true
		c.file(z.Name, z.RootOnlyShell)
	}
	for _, a := range z.Apps {
		planned[a.Container.Path] = true
	}

	if z.Network != nil {
		planned[z.Network.Path] = true
	}
	var oldNetwork string
	for _, name := range c.list(z.QuadletDir.Path) {
		path := z.QuadletDir.Path + "/" + name
		if planned[path] {
			continue
		}
		if name == plan.RootOnlyShellFile {
			c.add(Change{Kind: Remove, Scope: z.Name, Path: path, Text: "allow the owner to use hive shell in zone " + z.Name})
			continue
		}
		if name == plan.NetworkFile {
			// Stopping the network unit also stops the apps that require
			// it. Keep the file until the apps' new files are in place so
			// an interrupted change will still find the network to remove.
			oldNetwork = path
			c.add(Change{Kind: RemoveNetwork, Scope: z.Name, Zone: z,
				Text: "stop " + plan.NetworkUnit + " and remove the Podman network " + plan.NetworkName})
			continue
		}
		if app, isContainer := strings.CutSuffix(name, ".container"); isContainer {
			c.add(Change{Kind: ZoneStop, Scope: z.Name, Zone: z, Unit: app + ".service", Text: "stop " + app + ".service"})
		}
		c.add(Change{Kind: Remove, Scope: z.Name, Path: path, Text: "remove " + path + ": the config has no such file"})
		reload = true
	}

	// A member's generated service requires the network service. Install
	// the network first. Its only allowed driver is always the same, so
	// editing comments or spelling out the default needs no restart.
	if z.Network != nil && c.file(z.Name, z.Network) {
		reload = true
	}
	changed = map[string]bool{}
	for i := range z.Apps {
		if c.file(z.Name, &z.Apps[i].Container) {
			changed[z.Apps[i].Name] = true
			reload = true
		}
	}
	if oldNetwork != "" {
		c.add(Change{Kind: Remove, Scope: z.Name, Path: oldNetwork, Text: "remove " + oldNetwork + ": the config has no such file"})
		reload = true
	}
	return changed, reload
}

// containers compares the zone's installed Quadlet files with the plan, and
// starts what has to be started again, in a zone whose user manager is not
// restarted after this. fresh says that the user manager will just have
// been started, renewed which apps get a secret that has changed, and
// mounted which apps get a view of a shared folder that was not there, or
// not as it is now.
func (c *comparer) containers(z *plan.Zone, fresh bool, renewed, mounted map[string]bool) {
	changed, reload := c.containerFiles(z)
	if reload || c.reloadUnits {
		c.add(Change{Kind: ZoneReload, Scope: z.Name, Zone: z, Text: "make the zone's systemd read its units again"})
	}

	for _, a := range z.Apps {
		switch {
		// A user manager that was just started has started its containers
		// with everything new, unless the file arrived after it.
		case changed[a.Name] || (c.restartContainers && !fresh):
			c.add(Change{Kind: ZoneRestart, Scope: z.Name, Zone: z, Unit: a.Unit, Text: "(re)start " + a.Unit + " with the new settings"})
		// A container holds the secrets it was started with.
		case renewed[a.Name]:
			c.add(Change{Kind: ZoneRestart, Scope: z.Name, Zone: z, Unit: a.Unit, Text: "(re)start " + a.Unit + " with its new secrets"})
		// A container holds the view of a folder as it was when it started.
		case mounted[a.Name] && !fresh:
			c.add(Change{Kind: ZoneRestart, Scope: z.Name, Zone: z, Unit: a.Unit, Text: "(re)start " + a.Unit + " with its folder as it is mounted now"})
		case !fresh && !c.zoneUnitActive(z.UID, a.Unit):
			c.add(Change{Kind: ZoneStart, Scope: z.Name, Zone: z, Unit: a.Unit, Text: "start " + a.Unit + ", which is not running"})
		}
	}
}

func (c *comparer) zoneUnitActive(uid int, unit string) bool {
	return ask(c, func() (bool, error) {
		if a := c.asked[uid]; a != nil {
			if a.unitsErr != nil {
				return false, a.unitsErr
			}
			if active, known := a.units[unit]; known {
				return active, nil
			}
		}
		active, err := c.r.ZoneUnitsActive(uid, []string{unit})
		return active[unit], err
	})
}

// zoneAnswers is what a zone answered to the two questions that are asked
// inside it.
type zoneAnswers struct {
	units      map[string]bool // which of its apps' units run
	unitsErr   error
	secrets    []state.Secret // what its secret store holds
	secretsErr error
}

// askZones asks every zone of the plan that exists, before the walk: which
// of its apps' units run, in one question for all of them, and what its
// secret store holds. A question is a command run inside the zone, which
// takes a moment each time, so the zones are asked side by side.
//
// The walk then reads these answers where it would have asked the machine,
// and only there: an answer that is an error counts when the walk comes to
// need it, as a read that failed at that point would. Nothing is kept
// beyond this comparison.
func (c *comparer) askZones(d *plan.Desired) {
	c.asked = map[int]*zoneAnswers{}
	var wg sync.WaitGroup
	for i := range d.Zones {
		z := &d.Zones[i]
		if _, exists := c.users[z.User]; !exists {
			continue
		}
		a := &zoneAnswers{}
		c.asked[z.UID] = a
		var units []string
		for j := range z.Apps {
			units = append(units, z.Apps[j].Unit)
		}
		wg.Go(func() { a.units, a.unitsErr = c.r.ZoneUnitsActive(z.UID, units) })
		wg.Go(func() { a.secrets, a.secretsErr = c.r.ZoneSecrets(z.UID) })
	}
	wg.Wait()
}

// Podman keeps units of its own among the zone's transient ones: one for
// its pause process, one per container, and the timers of health checks.
var podmanTransient = regexp.MustCompile(`^(podman-.*\.scope|libpod-.*\.scope|[0-9a-f]+-[0-9a-f]+\.(timer|service))$`)

// Netavark also starts a scope for the namespace and one for aardvark.
// systemd gives the DNS helper a generic name, so check its description.
var networkNamespace = regexp.MustCompile(`^rootless-netns-[0-9a-f]{8}\.scope$`)
var transientScope = regexp.MustCompile(`^run-p[0-9]+-i[0-9]+\.scope$`)

// How many of a zone user's own files are listed. The zone user chooses how
// many there are.
const ownUnitsShown = 50

// ownUnits notes what a zone user has placed to run things of its own. Its
// installed units belong to root, but its user manager also reads these
// places, where it can add units and override the installed ones. That
// cannot be prevented; it can be seen. Nothing is removed: a zone that was
// broken into is deleted and created again, not repaired.
func (c *comparer) ownUnits(z *plan.Zone) {
	home := z.Home.Path
	run := fmt.Sprintf("/run/user/%d", z.UID)
	var found []string
	for _, dir := range []string{
		home + "/.config/systemd", home + "/.config/containers/systemd", home + "/.local/share/systemd",
		run + "/systemd/user", run + "/systemd/user.control", run + "/containers/systemd",
	} {
		found = c.walk(dir, found)
	}
	network := z.Network != nil || c.stat(z.QuadletDir.Path+"/"+plan.NetworkFile).Kind == state.File
	dnsScopes := sync.OnceValue(func() map[string]bool { return c.r.ZoneDNSScopes(z.UID) })
	for _, unit := range c.walk(run+"/systemd/transient", nil) {
		name := path.Base(unit)
		if podmanTransient.MatchString(name) {
			continue
		}
		if network && (networkNamespace.MatchString(name) || transientScope.MatchString(name) && dnsScopes()[name]) {
			continue
		}
		found = append(found, unit)
	}
	if crontab := plan.CrontabsDir + "/" + z.User; c.stat(crontab).Kind != state.Absent {
		found = append(found, crontab)
	}
	if len(found) == 0 {
		return
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%s: the zone user has placed these files itself. They are left alone:\n", z.Name)
	for i, path := range found {
		if i == ownUnitsShown {
			fmt.Fprintf(&b, "    and %d more\n", len(found)-i)
			break
		}
		fmt.Fprintf(&b, "    %s\n", printable(path))
	}
	b.WriteString("    If nothing you did explains them, treat the zone as broken into: delete it and create it again.")
	c.res.Notes = append(c.res.Notes, b.String())
}

// walk lists files and links without following links. The service marks
// the exact transient files of live calls when it reads their metadata.
func (c *comparer) walk(dir string, found []string) []string {
	for _, name := range c.list(dir) {
		path := dir + "/" + name
		info := c.stat(path)
		switch info.Kind {
		case state.Dir:
			found = c.walk(path, found)
		case state.File, state.Link:
			if !info.HiveCall {
				found = append(found, path)
			}
		}
	}
	return found
}

// printable keeps what the zone user chose as a file name from reaching the
// terminal as anything but plain characters.
func printable(s string) string {
	out := []byte(s)
	for i, b := range out {
		if b < 0x20 || b > 0x7e {
			out[i] = '?'
		}
	}
	return string(out)
}
