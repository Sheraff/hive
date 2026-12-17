// Package diff compares the desired state of the machine with its actual
// state and lists what must change, in the order it must be done.
//
// It reads the machine through state.Reader and writes nothing. The list is
// what "hive apply --all --dry-run" prints and what package execute carries out.
package diff

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// Kind says what a change does. The executor acts on the kind and on the
// fields of the change that go with it, never on the text.
type Kind string

const (
	InstallFile   Kind = "install-file"   // File: write it with this owner, mode and content
	CreateDir     Kind = "create-dir"     // Dir
	SetOwnerMode  Kind = "set-owner-mode" // Dir: it exists with another owner or mode
	MakeLink      Kind = "make-link"      // Link: create or replace it
	Remove        Kind = "remove"         // Path, and all below it
	CreateUser    Kind = "create-user"    // Zone: its group and its user, without sub-IDs
	AddSubIDs     Kind = "add-sub-ids"    // Zone
	DenyCron      Kind = "deny-cron"      // Zone: its user's line in /etc/cron.deny
	EnableLinger  Kind = "enable-linger"  // Zone
	ReloadSystemd Kind = "reload-systemd" // the machine's systemd reads its units again
	EnableUnit    Kind = "enable-unit"    // Unit, of the machine
	StartUnit     Kind = "start-unit"     // Unit, of the machine
	ReloadUnit    Kind = "reload-unit"    // Unit, of the machine
	RestartUnit   Kind = "restart-unit"   // Unit, of the machine
	RegistryLogin Kind = "registry-login" // Zone: install its login to the registries, from the owner's file
	StoreSecret   Kind = "store-secret"   // Zone, Secret: put the owner's file in the zone's secret store
	RemoveSecret  Kind = "remove-secret"  // Zone, Secret: take it out of the zone's store
	ZoneReload    Kind = "zone-reload"    // Zone: its own systemd reads its units again
	ZoneStart     Kind = "zone-start"     // Zone, Unit
	ZoneRestart   Kind = "zone-restart"   // Zone, Unit
	ZoneStop      Kind = "zone-stop"      // Zone, Unit
	RemoveNetwork Kind = "remove-network" // Zone: stop the network unit and remove its Podman network
	MountFolder   Kind = "mount-folder"   // Folder: enable its mount unit and mount the view, again when it is mounted
	UnmountFolder Kind = "unmount-folder" // Unit, Path: unmount a view, whose unit stays
	RemoveFolder  Kind = "remove-folder"  // Unit, Path: unmount a view, remove its unit and the empty folder under it
)

// The parts of the setup that belong to no zone, as Scope names them.
const (
	Rights   = "rights" // what each zone may ask of hive's service
	Firewall = "firewall"
	Zones    = "zones" // what all zones share
	Proxy    = "proxy"
)

// Change is one thing to do.
type Change struct {
	Kind Kind
	// Scope is the part of the setup the change belongs to: "rights",
	// "firewall", "zones" (what all zones share), "proxy", or a zone's name.
	Scope string
	// Text says in one line what will be done.
	Text string

	// PendingProxy marks a reload left unconfirmed by a previous apply.
	// Its effects cannot be attributed to just the current site changes.
	PendingProxy *plan.Proxy

	// Creates identifies an absent file or an unmounted view. A
	// replacement or a remount requires separate review.
	Creates bool
	File    *plan.File
	Dir     *plan.Dir
	Link    *plan.Link
	Path    string
	Unit    string
	// Secret names a secret of a zone's store. It holds names only: the
	// content is read from the owner's file when the change is made.
	Secret *plan.Secret
	// Folder is the shared folder whose view is mounted.
	Folder *plan.Folder
	// Zone is set on every change that belongs to one zone, whatever its
	// kind. A zone may be named like a part of the setup ("proxy"), so
	// the scope alone does not say.
	Zone *plan.Zone
}

// OfProxy reports whether the change is one of the web proxy's. A zone may
// be named like a part of the setup: only a change of no zone counts.
func (ch Change) OfProxy() bool {
	return ch.Zone == nil && ch.Scope == Proxy
}

// Result is the outcome of a comparison.
type Result struct {
	// The immutable plan this result describes. A later check can reuse
	// the comparison only while the same plan is still desired.
	desired *plan.Desired

	// Refusals are reasons why nothing may be changed at all. They need
	// the owner: hive does not repair them.
	Refusals []string
	// Changes are in the order they must be done.
	Changes []Change
	// Notes are things the owner should know that change nothing.
	Notes []string
}

// Matches reports whether the given plan contains the same files,
// account assignments and settings as the one that Compare read.
func (r *Result) Matches(d *plan.Desired) bool {
	return r.desired != nil && reflect.DeepEqual(r.desired, d)
}

// Of returns the changes of one part of the setup that belongs to no zone.
func (r *Result) Of(scope string) []Change {
	var out []Change
	for _, c := range r.Changes {
		if c.Zone == nil && c.Scope == scope {
			out = append(out, c)
		}
	}
	return out
}

// comparer walks the plan in the order it is applied. What an earlier part
// changes decides what a later part must restart, so it keeps three flags.
type comparer struct {
	r   state.Reader
	res Result
	err error // the first read that failed; nothing is trusted after it

	users map[string]state.User
	// units holds the machine's units asked about so far. Several parts of
	// the walk ask about a zone's user manager.
	units map[string]state.Unit
	// current is the zone that is being compared, if one is.
	current *plan.Zone

	// planned holds the views of shared folders that the plan has, and
	// views those that the machine has (machineViews).
	planned map[string]bool
	views   []machineView

	// asked holds what each zone that exists answered before the walk
	// began (askZones), by the zone user's ID.
	asked map[int]*zoneAnswers

	restartManagers   bool // a file that every user manager reads has changed
	restartContainers bool // the Podman settings of the zones have changed
	reloadUnits       bool // the units that exist for zones only have changed

	// held compares for a held recovery (CompareHeld): no app is
	// installed or started, and the web proxy is left alone. releasing
	// says that its release began: apps may be installed and run.
	held, releasing bool
}

// Compare lists what must change for the machine behind r to match d.
func Compare(d *plan.Desired, r state.Reader) (*Result, error) {
	return compare(d, r, false, false)
}

func compare(d *plan.Desired, r state.Reader, held, releasing bool) (*Result, error) {
	c := &comparer{r: r, users: map[string]state.User{}, units: map[string]state.Unit{}, planned: map[string]bool{}, held: held, releasing: releasing}
	users, err := r.Users()
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		c.users[u.Name] = u
	}
	c.askZones(d)

	c.secrets(d)
	c.folderRules(d)
	// First of all: a right on hive that left the config is gone when the
	// rest of the run begins, whatever becomes of that rest. The service
	// reads the file again for every request, so nothing is restarted.
	c.file(Rights, &d.Rights)
	c.firewall(&d.Firewall)
	c.shared(&d.Shared)
	// A site goes before its app goes, and comes after its app has come.
	// A held recovery has no app to serve: the proxy waits for the release.
	pending := ""
	if !c.held {
		pending = c.proxyRemovals(&d.Proxy, c.pendingProxy(&d.Proxy))
	}
	c.dir(Zones, &d.HomesDir)
	if len(d.Folders()) > 0 {
		c.dir(Zones, &d.FoldersDir)
	}
	for i := range d.Zones {
		c.zone(&d.Zones[i])
	}
	c.strayFolders(d)
	if !c.held {
		c.proxy(&d.Proxy, pending)
	}
	c.leftovers(d, users)

	if c.err != nil {
		return nil, c.err
	}
	c.res.desired = d
	return &c.res, nil
}

func (c *comparer) add(change Change) {
	if change.Zone == nil {
		change.Zone = c.current
	}
	c.res.Changes = append(c.res.Changes, change)
}

func (c *comparer) note(format string, args ...any) {
	c.res.Notes = append(c.res.Notes, fmt.Sprintf(format, args...))
}

func (c *comparer) refuse(format string, args ...any) {
	c.res.Refusals = append(c.res.Refusals, fmt.Sprintf(format, args...))
}

// ask makes one read of the machine. The first read that fails is kept, and
// that one and every read after it answer "nothing there", so that the walk
// needs no error handling of its own. Compare returns the error and no
// result.
func ask[T any](c *comparer, read func() (T, error)) (answer T) {
	if c.err != nil {
		return answer
	}
	if answer, c.err = read(); c.err != nil {
		var nothing T
		return nothing
	}
	return answer
}

func (c *comparer) stat(path string) state.Info {
	return ask(c, func() (state.Info, error) { return c.r.Stat(path) })
}

// read returns the content of a file, or nothing when the file is absent.
func (c *comparer) read(path string) []byte {
	return ask(c, func() ([]byte, error) {
		data, err := c.r.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return data, err
	})
}

func (c *comparer) list(path string) []string {
	return ask(c, func() ([]string, error) { return c.r.ReadDir(path) })
}

func (c *comparer) systemUnit(name string) state.Unit {
	return ask(c, func() (state.Unit, error) {
		if unit, known := c.units[name]; known {
			return unit, nil
		}
		unit, err := c.r.SystemUnit(name)
		if err == nil {
			c.units[name] = unit
		}
		return unit, err
	})
}

// file compares one planned file with the machine. It reports whether the
// content will change: an owner or a mode put right changes nothing for
// whoever reads the file, so nothing is restarted for it.
func (c *comparer) file(scope string, f *plan.File) bool {
	info := c.stat(f.Path)
	change := Change{Kind: InstallFile, Scope: scope, File: f}
	switch info.Kind {
	case state.Absent:
		change.Creates = true
		change.Text = "install " + f.Path
	case state.File:
		if bytes.Equal(c.read(f.Path), f.Content) {
			if info.Mode != f.Mode || info.UID != f.UID || info.GID != f.GID {
				change.Text = fmt.Sprintf("set the owner and mode of %s again (%s)", f.Path, ownerMode(f.UID, f.GID, f.Mode))
				c.add(change)
			}
			return false
		}
		change.Text = "replace " + f.Path + ": its content differs"
	default:
		change.Text = "replace " + f.Path + ", which is not a plain file"
	}
	c.add(change)
	return true
}

// dir compares one planned folder with the machine. It reports whether the
// folder will be created.
func (c *comparer) dir(scope string, d *plan.Dir) bool {
	info := c.stat(d.Path)
	switch info.Kind {
	case state.Absent:
		c.add(Change{Kind: CreateDir, Scope: scope, Dir: d, Text: "create the folder " + d.Path})
		return true
	case state.Dir:
		if info.Mode != d.Mode || info.UID != d.UID || info.GID != d.GID {
			c.add(Change{Kind: SetOwnerMode, Scope: scope, Dir: d,
				Text: fmt.Sprintf("set the owner and mode of %s again (%s)", d.Path, ownerMode(d.UID, d.GID, d.Mode))})
		}
	default:
		c.refuse("%s must be a folder and is something else. Look at it, and move or delete it.", d.Path)
	}
	return false
}

// link compares one planned link with the machine and reports whether it
// will change.
func (c *comparer) link(scope string, l *plan.Link) bool {
	info := c.stat(l.Path)
	switch {
	case info.Kind == state.Absent:
		c.add(Change{Kind: MakeLink, Scope: scope, Link: l, Text: fmt.Sprintf("link %s to %s", l.Path, l.Target)})
	case info.Kind == state.Link && info.Target == l.Target:
		return false
	default:
		c.add(Change{Kind: MakeLink, Scope: scope, Link: l, Text: fmt.Sprintf("replace %s with a link to %s", l.Path, l.Target)})
	}
	return true
}

func ownerMode(uid, gid int, mode fs.FileMode) string {
	if uid == 0 && gid == 0 {
		return fmt.Sprintf("owner root, mode %o", mode)
	}
	return fmt.Sprintf("owner %d:%d, mode %o", uid, gid, mode)
}

// firewall: a zone must never run without its firewall rules.
func (c *comparer) firewall(f *plan.Firewall) {
	const scope = Firewall
	tableChanged := c.file(scope, &f.Table)
	if c.file(scope, &f.Unit) {
		c.add(Change{Kind: ReloadSystemd, Scope: scope, Text: "make systemd read its units again"})
	}
	unit := c.systemUnit(plan.FirewallUnit)
	if !unit.Enabled {
		c.add(Change{Kind: EnableUnit, Scope: scope, Unit: plan.FirewallUnit,
			Text: "enable " + plan.FirewallUnit + ", which loads the table at boot"})
	}
	switch {
	case !unit.Active:
		c.add(Change{Kind: StartUnit, Scope: scope, Unit: plan.FirewallUnit, Text: "load the firewall table of the zones"})
	case tableChanged || !c.tableLoaded(f.IDs):
		// Loading replaces the table in one step: zones are never without it.
		c.add(Change{Kind: ReloadUnit, Scope: scope, Unit: plan.FirewallUnit, Text: "load the firewall table of the zones again"})
	}
}

// tableLoaded reports whether the table that is loaded names the zones' IDs.
func (c *comparer) tableLoaded(ids string) bool {
	return strings.Contains(ask(c, c.r.FirewallChain), "skuid { "+ids+" }")
}

// shared: what every zone's user manager is given to read.
func (c *comparer) shared(s *plan.Shared) {
	const scope = Zones
	// A running zone has the old hosts file mounted, and a running
	// container keeps the Podman settings it was started with.
	if c.file(scope, &s.Hosts) {
		c.restartManagers = true
	}
	if c.file(scope, &s.Containers) {
		c.restartContainers = true
	}

	// A zone that already runs was started without the folder.
	if c.dir(scope, &s.UnitsDir) {
		c.restartManagers = true
	}
	planned := map[string]bool{}
	changed := false
	for i := range s.UnitLinks {
		planned[s.UnitLinks[i].Path] = true
		changed = c.link(scope, &s.UnitLinks[i]) || changed
	}
	changed = c.removeStrays(scope, s.UnitsDir.Path, planned, "hive owns this folder") || changed
	if changed {
		c.reloadUnits = true
	}
}

// removeStrays lists for removal what a folder holds and the plan does not.
func (c *comparer) removeStrays(scope, dir string, planned map[string]bool, why string) bool {
	removed := false
	for _, name := range c.list(dir) {
		path := dir + "/" + name
		if planned[path] {
			continue
		}
		c.add(Change{Kind: Remove, Scope: scope, Path: path, Text: fmt.Sprintf("remove %s: %s", path, why)})
		removed = true
	}
	return removed
}

// A marker is written by the service, never by Caddy or a zone.
// Reject unknown formats and never follow a link to read the phase.
func (c *comparer) pendingProxy(p *plan.Proxy) string {
	root := c.stat(plan.EtcDir)
	if root.Kind != state.Absent && (root.Kind != state.Dir || root.UID != 0 || root.Mode&0022 != 0) {
		c.refuse("proxy: %s must be a root-owned directory without group or other write access", plan.EtcDir)
		return ""
	}
	info := c.stat(plan.CaddyPending)
	if info.Kind == state.Absent {
		return ""
	}
	if info.Kind == state.File && info.UID == 0 && info.GID == 0 && info.Mode == 0600 {
		switch phase := string(c.read(plan.CaddyPending)); phase {
		case plan.CaddyRemoving, plan.CaddyInstalling:
			c.checkPendingFiles(p)
			return phase
		}
	}
	c.refuse("proxy: check %s before applying. Expected a root-owned, mode 0600 pending reload record containing remove or install.", plan.CaddyPending)
	return ""
}

// A removal can require reloading an intermediate set before the
// planned replacements. Only trust files that Hive could have installed.
func (c *comparer) checkPendingFiles(p *plan.Proxy) {
	check := func(path string, kind state.Kind) bool {
		info := c.stat(path)
		if info.Kind == state.Absent || (info.Kind == kind && info.UID == 0 && info.Mode&0022 == 0) {
			return true
		}
		c.refuse("proxy: restore the root-owned file or directory %s from a trusted copy before retrying the pending reload", path)
		return false
	}
	if !check(plan.CaddyDir, state.Dir) || !check(p.Caddyfile.Path, state.File) || !check(p.SitesDir.Path, state.Dir) {
		return
	}
	for _, name := range c.list(p.SitesDir.Path) {
		if strings.HasSuffix(name, ".caddy") {
			check(p.SitesDir.Path+"/"+name, state.File)
		}
	}
}

// proxyRemovals takes away the sites whose app is gone, before the zones
// are touched: a site must not point at an app that was just stopped.
func (c *comparer) proxyRemovals(p *plan.Proxy, pending string) string {
	planned := map[string]bool{}
	for _, site := range p.Sites {
		planned[site.Path] = true
	}
	if c.removeStrays(Proxy, p.SitesDir.Path, planned, "no app has this proxy block") || pending == plan.CaddyRemoving {
		c.reloadProxy(p, pending)
		return ""
	}
	return pending
}

// proxy installs the web proxy's files, after the zones: a site must not be
// announced before its app runs.
func (c *comparer) proxy(p *plan.Proxy, pending string) {
	const scope = Proxy
	changed := c.file(scope, &p.Caddyfile)
	c.dir(scope, &p.SitesDir)
	for i := range p.Sites {
		changed = c.file(scope, &p.Sites[i].File) || changed
	}
	if changed || pending != "" {
		c.reloadProxy(p, pending)
	}
	if !c.systemUnit(plan.ProxyUnit).Active {
		c.note("proxy: %s is not running, so no site is served. hive installs the proxy's files and does not start it: sudo systemctl enable --now caddy", plan.ProxyUnit)
	}
}

// reloadProxy tells Caddy only when it runs. A reload keeps open pages and
// event streams; a restart would not.
func (c *comparer) reloadProxy(p *plan.Proxy, pending string) {
	if !c.systemUnit(plan.ProxyUnit).Active {
		return
	}
	change := Change{Kind: ReloadUnit, Scope: Proxy, Unit: plan.ProxyUnit, Text: "reload Caddy"}
	if pending != "" {
		change.PendingProxy = p
		change.Text += " to finish an unconfirmed reload from an earlier apply (review hive apply --all --dry-run)"
	}
	c.add(change)
}
