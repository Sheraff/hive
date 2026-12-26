package service

import (
	"bytes"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// installed lists apps by the files hive installs, independent of the
// editable config and of anything the zone reports. A stopped app still
// has a file. A container started by hand cannot nominate itself for exec.
// For a whole-zone restart, require a trusted file for every member of
// that zone. A partial list is useful for diagnostics alone.
func (s *Server) installed(whole string) ([]plan.Zone, error) {
	users, _, err := s.accounts()
	if err != nil {
		return nil, err
	}
	var zones []plan.Zone
	for _, u := range users {
		name, ok := u.ZoneName()
		if !ok || whole != "" && whole != name {
			continue
		}
		dir := plan.QuadletsDir + "/" + strconv.Itoa(u.UID)
		if ok, err := s.rootOwned(dir, state.Dir); err != nil {
			return nil, err
		} else if !ok {
			continue
		}
		files, err := s.State.ReadDir(dir)
		if err != nil {
			return nil, err
		}
		z := plan.Zone{Name: name, User: u.Name, UID: u.UID, Manager: zone.Manager(u.UID)}
		for _, file := range files {
			// Presence alone restricts access, even if the marker is damaged.
			if file == plan.RootOnlyShellFile {
				z.RootOnlyShell = &plan.File{Path: dir + "/" + file}
				continue
			}
			app, ok := strings.CutSuffix(file, ".container")
			if !ok || !zone.ValidName(app) {
				continue
			}
			path := dir + "/" + file
			if ok, err := s.rootOwned(path, state.File); err != nil {
				return nil, err
			} else if ok {
				z.Apps = append(z.Apps, plan.App{Name: app, Unit: app + ".service", Container: plan.File{Path: path}})
			} else if whole != "" {
				return nil, &problem{http.StatusConflict, fmt.Sprintf("Cannot verify the installed Quadlet of %s/%s. No restart requested.", name, app)}
			}
		}
		// Status can also show the shell policy of an empty zone. A
		// whole-zone restart still needs at least one installed app.
		if len(z.Apps) > 0 || whole == "" && z.RootOnlyShell != nil {
			zones = append(zones, z)
		}
	}
	return zones, nil
}

func (s *Server) rootOwned(path string, kind state.Kind) (bool, error) {
	info, err := s.State.Stat(path)
	return info.Kind == kind && info.UID == 0 && info.Mode&0o022 == 0, err
}

// installedZone refuses to guess when a move has left two copies.
func installedZone(zones []plan.Zone, name string) (*plan.Zone, error) {
	var found *plan.Zone
	for i, z := range zones {
		if slices.ContainsFunc(z.Apps, func(a plan.App) bool { return a.Name == name }) {
			if found != nil {
				return nil, &problem{http.StatusConflict, fmt.Sprintf("The app %s is installed in both %s and %s. See: hive status", name, found.Name, z.Name)}
			}
			found = &zones[i]
		}
	}
	return found, nil
}

// Logs and shell always address the installed app, even during a config edit.
func (s *Server) installedApp(name string) (*plan.Zone, error) {
	if refusal := zone.NotAName("an app", name); refusal != "" {
		return nil, &problem{http.StatusBadRequest, refusal}
	}
	zones, err := s.installed("")
	if err != nil {
		return nil, err
	}
	z, err := installedZone(zones, name)
	if err == nil && z == nil {
		return nil, &problem{http.StatusNotFound, fmt.Sprintf("There is no app %s installed. See: hive status", name)}
	}
	return z, err
}

// Use installed Quadlets even if the owner is editing the configuration.
// Never return an empty zone. Logs without any app matches would read the
// entire user journal.
func (s *Server) installedTarget(app, selected string) (*plan.Zone, error) {
	if selected == "" {
		return s.installedApp(app)
	}
	zones, err := s.installed("")
	if err != nil {
		return nil, err
	}
	for i, z := range zones {
		if z.Name == selected && len(z.Apps) > 0 {
			return &zones[i], nil
		}
	}
	return nil, &problem{http.StatusNotFound, fmt.Sprintf("No installed apps found in zone %s. See hive status.", selected)}
}

// A snapshot is local to one look. Only the owner's status command adds
// installed apps to the picture. Check and restart require the config.
type snapshot struct {
	*machine
	configError string
	quadlets    map[string]quadlet // by installed path
	shell       map[string]string  // installed policy by zone, independent of the draft
}

// quadlet is one app's file as this look found it. The comparison with the
// config and the release shown next to it use the same read.
type quadlet struct {
	state   string
	content []byte
	err     error
}

func (l *looker) snapshot(name string) (snapshot, error) {
	m, loadErr := l.s.load()
	if !l.diagnose {
		return snapshot{machine: m}, loadErr
	}
	zones, err := l.s.installed("")
	if err != nil {
		return snapshot{}, err
	}
	selected, err := installedZone(zones, name)
	if err != nil {
		return snapshot{}, err
	}
	p := snapshot{machine: m, quadlets: map[string]quadlet{}, shell: map[string]string{}}
	if loadErr != nil {
		conf, err := l.s.settings()
		if err != nil || len(zones) == 0 || (name != "" && selected == nil) {
			return snapshot{}, loadErr
		}
		p.configError = loadErr.Error()
		p.machine = &machine{folder: conf.Config, desired: &plan.Desired{}, created: map[string]bool{}}
	}
	// The same name can be declared in a new zone while still running in
	// the old one. Show both rows, but resolve a single-app request to the
	// installed zone. Compare only the Quadlet, never infer what is running.
	for _, z := range p.desired.Zones {
		for _, a := range z.Apps {
			p.quadlets[a.Container.Path] = quadlet{state: look.QuadletDesired}
		}
	}
	for _, z := range zones {
		if z.RootOnlyShell != nil {
			p.shell[z.Name] = look.ShellRootOnly
		}
		if len(z.Apps) == 0 {
			continue
		}
		i := slices.IndexFunc(p.desired.Zones, func(w plan.Zone) bool { return w.Name == z.Name })
		if i < 0 {
			i = len(p.desired.Zones)
			p.desired.Zones = append(p.desired.Zones, z)
			p.desired.Zones[i].Apps = nil
		}
		target := &p.desired.Zones[i]
		p.created[z.Name] = true
		for _, a := range z.Apps {
			path := a.Container.Path
			j := slices.IndexFunc(target.Apps, func(w plan.App) bool { return w.Name == a.Name })
			if j < 0 {
				target.Apps = append(target.Apps, a)
			}
			// An app outside the selection is not shown, so its file is
			// not read. It still counts as installed above.
			if name != "" && a.Name != name || l.zoneName != "" && z.Name != l.zoneName {
				continue
			}
			var q quadlet
			q.content, q.err = l.s.State.ReadFile(path)
			switch {
			case loadErr != nil:
				q.state = look.QuadletUnverified
			case j < 0:
				q.state = look.QuadletInstalled
			case q.err != nil:
				q.state = look.QuadletUnverified
			case bytes.Equal(q.content, target.Apps[j].Container.Content):
				q.state = look.QuadletMatching
			default:
				q.state = look.QuadletChanged
			}
			p.quadlets[path] = q
		}
		if selected != nil && selected.Name == z.Name {
			p.desired.Zones = []plan.Zone{*target}
			break
		}
	}
	return p, nil
}

// Compare only this app's installed site and the shared Caddyfile. Do not
// treat a successful GET on somebody else's stale site as an app check.
func (s *Server) proxyProblem(proxy plan.Proxy, name string) string {
	for _, site := range proxy.Sites {
		if site.App != name {
			continue
		}
		if pending, err := s.State.Stat(plan.CaddyPending); err != nil || pending.Kind != state.Absent {
			return "Cannot confirm the last Caddy reload. The pending work is outside every app scope."
		}
		for _, file := range []plan.File{site.File, proxy.Caddyfile} {
			if ok, err := s.rootOwned(file.Path, state.File); err != nil || !ok {
				return "Cannot verify the installed file " + file.Path
			}
			if content, err := s.State.ReadFile(file.Path); err != nil || !bytes.Equal(content, file.Content) {
				return "The declaration differs from the installed file " + file.Path
			}
		}
		return ""
	}
	path := proxy.SitesDir.Path + "/" + name + ".caddy"
	if info, err := s.State.Stat(path); err != nil || info.Kind != state.Absent {
		return "Cannot confirm removal of " + path
	}
	return ""
}
