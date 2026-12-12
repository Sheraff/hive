package diff_test

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// desired is the plan of the fixture: the zone shared (ID 2000) with
// demo-clock and demo-graph, the zone sso (ID 2001) with sso and worker.
func desired(t *testing.T) *plan.Desired {
	t.Helper()
	cfg, problems := config.Load(os.DirFS("../../testdata/basic"))
	if len(problems) > 0 {
		t.Fatalf("the fixture has problems: %v", problems)
	}
	d, problems := plan.Build(cfg, map[string]int{"shared": 2000, "sso": 2001}, nil, "4G", plan.Sharing{})
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	return d
}

func converged(t *testing.T, d *plan.Desired) *state.Fake {
	t.Helper()
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func compare(t *testing.T, d *plan.Desired, f *state.Fake) *diff.Result {
	t.Helper()
	result, err := diff.Compare(d, f)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func lines(changes []diff.Change) []string {
	out := make([]string, len(changes))
	for i, c := range changes {
		out[i] = c.String()
	}
	return out
}

// On a machine where hive never ran, everything is to do, in one order.
func TestFreshMachine(t *testing.T) {
	d := desired(t)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	result := compare(t, d, f)
	if len(result.Refusals) > 0 {
		t.Fatalf("refusals: %v", result.Refusals)
	}
	got := strings.Join(lines(result.Changes), "\n") + "\n"
	testkit.Golden(t, "fresh", got)
}

// Once every change is carried out, a second comparison finds nothing: each
// change is recognised as done.
func TestConverges(t *testing.T) {
	d := desired(t)
	f := converged(t, d)
	result := compare(t, d, f)
	testkit.Lines(t, "changes", lines(result.Changes), nil)
	testkit.Lines(t, "refusals", result.Refusals, nil)
	testkit.Lines(t, "notes", result.Notes, nil)
}

// Every payload the executor will need is there.
func TestChangesCarryWhatTheyNeed(t *testing.T) {
	d := desired(t)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	for _, c := range compare(t, d, f).Changes {
		ok := true
		switch c.Kind {
		case diff.InstallFile:
			ok = c.File != nil
		case diff.CreateDir, diff.SetOwnerMode:
			ok = c.Dir != nil
		case diff.MakeLink:
			ok = c.Link != nil
		case diff.Remove:
			ok = c.Path != ""
		case diff.CreateUser, diff.AddSubIDs, diff.DenyCron, diff.EnableLinger, diff.RegistryLogin, diff.ZoneReload:
			ok = c.Zone != nil
		case diff.EnableUnit, diff.StartUnit, diff.ReloadUnit, diff.RestartUnit:
			ok = c.Unit != ""
		case diff.ZoneStart, diff.ZoneRestart, diff.ZoneStop:
			ok = c.Zone != nil && c.Unit != ""
		}
		if !ok || c.Scope == "" || c.Text == "" {
			t.Errorf("the change %q (%s) lacks a field", c, c.Kind)
		}
	}
}

const (
	clockFile   = "/etc/containers/systemd/users/2000/demo-clock.container"
	dropIn2000  = "/etc/systemd/system/user@2000.service.d/hive-zone.conf"
	restartText = "restart its user manager, and with it its containers, for the new settings"
	zoneReload  = "make the zone's systemd read its units again"
)

func setContent(f *state.Fake, path, content string) {
	f.Nodes[path].Content = []byte(content)
}

func setUnit(f *state.Fake, name string, enabled, active bool) {
	f.Units[name] = state.Unit{Enabled: enabled, Active: active}
}

func dropLines(f *state.Fake, path, prefix string) {
	var kept []string
	for _, line := range strings.SplitAfter(string(f.Nodes[path].Content), "\n") {
		if !strings.HasPrefix(line, prefix) {
			kept = append(kept, line)
		}
	}
	setContent(f, path, strings.Join(kept, ""))
}

// Each case changes one thing on a machine that matched, and names every
// change that must follow, in order.
func TestOneDifference(t *testing.T) {
	tests := []struct {
		name   string
		change func(f *state.Fake)
		want   []string
	}{
		// The firewall.
		{
			name:   "the installed firewall table differs",
			change: func(f *state.Fake) { setContent(f, "/etc/hive/zones.nft", "table inet hive_zones\n") },
			want: []string{
				"firewall: replace /etc/hive/zones.nft: its content differs",
				"firewall: load the firewall table of the zones again",
			},
		},
		{
			name:   "the firewall unit is gone",
			change: func(f *state.Fake) { f.Remove("/etc/systemd/system/hive-zones-firewall.service") },
			want: []string{
				"firewall: install /etc/systemd/system/hive-zones-firewall.service",
				"firewall: make systemd read its units again",
			},
		},
		{
			name:   "the firewall unit is not enabled",
			change: func(f *state.Fake) { setUnit(f, plan.FirewallUnit, false, true) },
			want:   []string{"firewall: enable hive-zones-firewall.service, which loads the table at boot"},
		},
		{
			name: "the firewall unit was stopped, and the zones with it",
			change: func(f *state.Fake) {
				setUnit(f, plan.FirewallUnit, true, false)
				setUnit(f, "user@2000.service", false, false)
				setUnit(f, "user@2001.service", false, false)
				f.ZoneUnits = map[string]bool{}
				f.Chain = ""
			},
			want: []string{
				"firewall: load the firewall table of the zones",
				// The managers start their containers themselves. The
				// store of a stopped zone cannot be seen: the app with
				// secrets is started once more, with secrets stored again.
				"shared: start its systemd user manager",
				"sso: start its systemd user manager",
				"sso: " + storedUnseen("sso:.env", "/etc/hive/secrets/sso/.env"),
				"sso: " + storedUnseen("sso:signing.key", "/etc/hive/secrets/sso/signing.key"),
				"sso: (re)start sso.service with its new secrets",
			},
		},
		{
			name:   "the table is not loaded although its unit is active",
			change: func(f *state.Fake) { f.Chain = "" },
			want:   []string{"firewall: load the firewall table of the zones again"},
		},
		{
			name:   "the loaded table names other IDs",
			change: func(f *state.Fake) { f.Chain = statetest.Chain("2000-2999") },
			want:   []string{"firewall: load the firewall table of the zones again"},
		},

		// What all zones share.
		{
			name:   "the zones' hosts file differs: running zones have the old one mounted",
			change: func(f *state.Fake) { setContent(f, "/etc/hive/zone-hosts", "") },
			want: []string{
				"zones: replace /etc/hive/zone-hosts: its content differs",
				"shared: " + restartText,
				"sso: " + restartText,
			},
		},
		{
			name:   "the zones' Podman settings differ: running containers keep the old ones",
			change: func(f *state.Fake) { setContent(f, "/etc/hive/zone-containers.conf", "") },
			want: []string{
				"zones: replace /etc/hive/zone-containers.conf: its content differs",
				"shared: (re)start demo-clock.service with the new settings",
				"shared: (re)start demo-graph.service with the new settings",
				"sso: (re)start sso.service with the new settings",
				"sso: (re)start worker.service with the new settings",
			},
		},
		{
			name:   "the folder of the zones' units is gone",
			change: func(f *state.Fake) { f.Remove("/etc/hive/zone-units") },
			want: []string{
				"zones: create the folder /etc/hive/zone-units",
				"zones: link /etc/hive/zone-units/mpris-proxy.service to /dev/null",
				"zones: link /etc/hive/zone-units/podman-user-wait-network-online.service to /dev/null",
				// A user manager that is restarted reads its units then.
				"shared: " + restartText,
				"sso: " + restartText,
			},
		},
		{
			name:   "a unit nobody planned among the zones' units",
			change: func(f *state.Fake) { f.PutFile("/etc/hive/zone-units/extra.service", 0o644, 0, 0, nil) },
			want: []string{
				"zones: remove /etc/hive/zone-units/extra.service: hive owns this folder",
				"shared: " + zoneReload,
				"sso: " + zoneReload,
			},
		},
		{
			name:   "a link of the zones' units points elsewhere",
			change: func(f *state.Fake) { f.PutLink("/etc/hive/zone-units/mpris-proxy.service", "/usr/lib/x.service") },
			want: []string{
				"zones: replace /etc/hive/zone-units/mpris-proxy.service with a link to /dev/null",
				"shared: " + zoneReload,
				"sso: " + zoneReload,
			},
		},
		{
			name: "a link of the zones' units became a file",
			change: func(f *state.Fake) {
				f.PutFile("/etc/hive/zone-units/mpris-proxy.service", 0o644, 0, 0, nil)
			},
			want: []string{
				"zones: replace /etc/hive/zone-units/mpris-proxy.service with a link to /dev/null",
				"shared: " + zoneReload,
				"sso: " + zoneReload,
			},
		},
		{
			// Whatever the folder holds that the plan does not: a unit, a
			// timer, a folder with a link that switches a timer on. Each is
			// removed, every zone reads its units again, and no app is
			// touched.
			name: "units, a timer and a folder nobody planned among the zones' units",
			change: func(f *state.Fake) {
				const units = "/etc/hive/zone-units/"
				f.PutFile(units+"extra.service", 0o644, 0, 0, []byte("[Service]\nExecStart=/bin/true\n"))
				f.PutFile(units+"extra.timer", 0o644, 0, 0, []byte("[Timer]\nOnCalendar=*:0/2\n"))
				f.PutLink(units+"other.service", "/dev/null")
				f.PutDir(units+"timers.target.wants", 0o755, 0, 0)
				f.PutLink(units+"timers.target.wants/extra.timer", "../extra.timer")
			},
			want: []string{
				"zones: remove /etc/hive/zone-units/extra.service: hive owns this folder",
				"zones: remove /etc/hive/zone-units/extra.timer: hive owns this folder",
				"zones: remove /etc/hive/zone-units/other.service: hive owns this folder",
				"zones: remove /etc/hive/zone-units/timers.target.wants: hive owns this folder",
				"shared: " + zoneReload,
				"sso: " + zoneReload,
			},
		},
		{
			name:   "only the mode of an installed file differs: nothing is restarted for it",
			change: func(f *state.Fake) { f.Nodes["/etc/hive/zone-hosts"].Info.Mode = 0o666 },
			want:   []string{"zones: set the owner and mode of /etc/hive/zone-hosts again (owner root, mode 644)"},
		},
		{
			name:   "only the owner of an installed file differs",
			change: func(f *state.Fake) { f.Nodes[clockFile].Info.UID = 2000 },
			want:   []string{"shared: set the owner and mode of " + clockFile + " again (owner root, mode 644)"},
		},

		// One zone.
		{
			name:   "a zone's home is open to others",
			change: func(f *state.Fake) { f.Nodes["/var/lib/hive/zones/shared"].Info.Mode = 0o755 },
			want:   []string{"shared: set the owner and mode of /var/lib/hive/zones/shared again (owner 2000:2000, mode 700)"},
		},
		{
			name:   "a zone's home belongs to root",
			change: func(f *state.Fake) { f.Nodes["/var/lib/hive/zones/sso"].Info.UID = 0 },
			want:   []string{"sso: set the owner and mode of /var/lib/hive/zones/sso again (owner 2001:2001, mode 700)"},
		},
		{
			name:   "a zone's home is gone",
			change: func(f *state.Fake) { f.Remove("/var/lib/hive/zones/sso") },
			want: []string{
				"sso: create the folder /var/lib/hive/zones/sso",
				// Its login to the registries was in its home.
				"sso: install its login to the registries, to pull private images",
			},
		},
		{
			name: "a zone has no sub-IDs",
			change: func(f *state.Fake) {
				dropLines(f, plan.SubUIDFile, "hive-shared:")
				dropLines(f, plan.SubGIDFile, "hive-shared:")
			},
			want: []string{"shared: give it the sub-IDs 131072000-131137535"},
		},
		{
			name:   "a zone user may use cron",
			change: func(f *state.Fake) { dropLines(f, plan.CronDeny, "hive-sso") },
			want:   []string{"sso: list hive-sso in /etc/cron.deny"},
		},
		{
			name:   "a longer name in cron.deny does not count",
			change: func(f *state.Fake) { setContent(f, plan.CronDeny, "hive-shared2\nhive-sso\n") },
			want:   []string{"shared: list hive-shared in /etc/cron.deny"},
		},
		{
			name:   "there is no cron.deny",
			change: func(f *state.Fake) { f.Remove(plan.CronDeny) },
			want:   []string{"shared: list hive-shared in /etc/cron.deny", "sso: list hive-sso in /etc/cron.deny"},
		},
		{
			name:   "the settings of a zone's user manager differ",
			change: func(f *state.Fake) { setContent(f, dropIn2000, "[Service]\n") },
			want: []string{
				"shared: replace " + dropIn2000 + ": its content differs",
				"shared: make systemd read its units again",
				"shared: " + restartText,
			},
		},
		{
			// The restart starts every app once, from what is installed
			// then: what the apps are started from is put in place first,
			// and nothing is started again after it.
			name: "the settings differ, and with them a file, a secret, the login and a file that the config does not have: the restart comes last",
			change: func(f *state.Fake) {
				setContent(f, "/etc/systemd/system/user@2001.service.d/hive-zone.conf", "[Service]\n")
				setContent(f, "/etc/containers/systemd/users/2001/worker.container", "[Container]\nImage=x/old\n")
				setContent(f, "/etc/hive/secrets/sso/.env", "KEY=another\n")
				f.PutFile("/etc/hive/registry/sso.json", 0o600, 0, 0, []byte(`{"auths":{"registry.example":{"auth":"bmV3"}}}`))
				f.PutFile("/etc/containers/systemd/users/2001/old.container", 0o644, 0, 0, nil)
				f.ZoneUnits[state.ZoneUnitKey(2001, "old.service")] = true
			},
			want: []string{
				"sso: replace /etc/systemd/system/user@2001.service.d/hive-zone.conf: its content differs",
				"sso: make systemd read its units again",
				"sso: replace its login to the registries: /etc/hive/registry/sso.json differs",
				"sso: store the secret sso:.env again: /etc/hive/secrets/sso/.env has changed",
				"sso: stop old.service",
				"sso: remove /etc/containers/systemd/users/2001/old.container: the config has no such file",
				"sso: replace /etc/containers/systemd/users/2001/worker.container: its content differs",
				"sso: " + restartText,
			},
		},
		{
			name: "the settings differ and the user manager is stopped: it starts with the new ones",
			change: func(f *state.Fake) {
				setContent(f, dropIn2000, "[Service]\n")
				setUnit(f, "user@2000.service", false, false)
			},
			want: []string{
				"shared: replace " + dropIn2000 + ": its content differs",
				"shared: make systemd read its units again",
				"shared: start its systemd user manager",
			},
		},
		{
			name:   "the folder of a zone's settings is gone",
			change: func(f *state.Fake) { f.Remove("/etc/systemd/system/user@2001.service.d") },
			want: []string{
				"sso: create the folder /etc/systemd/system/user@2001.service.d",
				"sso: install /etc/systemd/system/user@2001.service.d/hive-zone.conf",
				"sso: make systemd read its units again",
				"sso: " + restartText,
			},
		},
		{
			name:   "lingering is off",
			change: func(f *state.Fake) { f.Remove("/var/lib/systemd/linger/hive-shared") },
			want:   []string{"shared: enable lingering: its containers start at boot with nobody logged in"},
		},
		{
			name: "a zone's user manager is stopped: it starts its containers itself",
			change: func(f *state.Fake) {
				setUnit(f, "user@2001.service", false, false)
				delete(f.ZoneUnits, "2001/sso.service")
				delete(f.ZoneUnits, "2001/worker.service")
			},
			// What its store holds cannot be seen: its secrets are stored
			// again, and the app that reads them is started with them.
			want: []string{
				"sso: start its systemd user manager",
				"sso: " + storedUnseen("sso:.env", "/etc/hive/secrets/sso/.env"),
				"sso: " + storedUnseen("sso:signing.key", "/etc/hive/secrets/sso/signing.key"),
				"sso: (re)start sso.service with its new secrets",
			},
		},
		{
			name: "the owner made a zone's login file again",
			change: func(f *state.Fake) {
				f.PutFile("/etc/hive/registry/shared.json", 0o600, 0, 0, []byte(`{"auths":{"registry.example":{"auth":"bmV3"}}}`))
			},
			want: []string{"shared: replace its login to the registries: /etc/hive/registry/shared.json differs"},
		},
		{
			name: "a zone's installed login can be read by others",
			change: func(f *state.Fake) {
				f.Nodes["/var/lib/hive/zones/shared/.config/containers/auth.json"].Info.Mode = 0o644
			},
			want: []string{"shared: set the owner and mode of its login to the registries again (owner 2000:2000, mode 600)"},
		},
		{
			name:   "a zone's installed login belongs to root",
			change: func(f *state.Fake) { f.Nodes["/var/lib/hive/zones/sso/.config/containers/auth.json"].Info.UID = 0 },
			want:   []string{"sso: set the owner and mode of its login to the registries again (owner 2001:2001, mode 600)"},
		},
		{
			name: "a zone without a login file keeps the login it has",
			change: func(f *state.Fake) {
				f.Remove("/etc/hive/registry/sso.json")
				setContent(f, "/var/lib/hive/zones/sso/.config/containers/auth.json", "made by hand in the zone")
			},
		},
		{
			name: "there is no folder of login files at all",
			change: func(f *state.Fake) {
				f.Remove("/etc/hive/registry")
			},
		},

		// Secrets.
		{
			name:   "a secret file has changed: it is stored again and its app alone restarts",
			change: func(f *state.Fake) { setContent(f, "/etc/hive/secrets/sso/.env", "KEY=new\n") },
			want: []string{
				"sso: store the secret sso:.env again: /etc/hive/secrets/sso/.env has changed",
				"sso: (re)start sso.service with its new secrets",
			},
		},
		{
			name:   "a secret is not in the zone's store",
			change: func(f *state.Fake) { delete(f.Stores[2001], "sso:signing.key") },
			want: []string{
				"sso: store the secret sso:signing.key in the zone's store, from /etc/hive/secrets/sso/signing.key",
				"sso: (re)start sso.service with its new secrets",
			},
		},
		{
			name:   "a secret in the store was not stored by hive",
			change: func(f *state.Fake) { f.Stores[2001]["sso:.env"] = map[string]string{} },
			want: []string{
				"sso: store the secret sso:.env again: /etc/hive/secrets/sso/.env has changed",
				"sso: (re)start sso.service with its new secrets",
			},
		},
		{
			// The label before HMAC: the SHA-256 of the salt, then the content.
			name: "a secret was stored with a label of version 1: it is stored again, and that is no error",
			change: func(f *state.Fake) {
				content, _ := f.ReadFile("/etc/hive/secrets/sso/.env")
				hash := sha256.Sum256(append([]byte("salt"), content...))
				f.Stores[2001]["sso:.env"] = map[string]string{"hive.hash": "1:" + hex.EncodeToString([]byte("salt")) + ":" + hex.EncodeToString(hash[:])}
			},
			want: []string{
				"sso: store the secret sso:.env again: /etc/hive/secrets/sso/.env has changed",
				"sso: (re)start sso.service with its new secrets",
			},
		},
		{
			name: "the store holds secrets that no Secret= line names: hive is its only writer",
			change: func(f *state.Fake) {
				f.Stores[2001]["sso:old.key"] = map[string]string{"hive.hash": "2:00:00"}
				f.Stores[2000] = map[string]map[string]string{"by-hand": {}}
			},
			want: []string{
				"shared: remove the secret by-hand from the zone's store: no Secret= line names it",
				"sso: remove the secret sso:old.key from the zone's store: no Secret= line names it",
			},
		},

		// Containers.
		{
			name:   "an installed .container file differs: only its unit restarts",
			change: func(f *state.Fake) { setContent(f, clockFile, "[Container]\nImage=old\n") },
			want: []string{
				"shared: replace " + clockFile + ": its content differs",
				"shared: " + zoneReload,
				"shared: (re)start demo-clock.service with the new settings",
			},
		},
		{
			name:   "an app is new in a running zone",
			change: func(f *state.Fake) { f.Remove(clockFile); delete(f.ZoneUnits, "2000/demo-clock.service") },
			want: []string{
				"shared: install " + clockFile,
				"shared: " + zoneReload,
				"shared: (re)start demo-clock.service with the new settings",
			},
		},
		{
			name: "an app is gone from the config",
			change: func(f *state.Fake) {
				f.PutFile("/etc/containers/systemd/users/2000/old.container", 0o644, 0, 0, nil)
				f.ZoneUnits["2000/old.service"] = true
			},
			want: []string{
				"shared: stop old.service",
				"shared: remove /etc/containers/systemd/users/2000/old.container: the config has no such file",
				"shared: " + zoneReload,
			},
		},
		{
			name:   "a file that is no container among the installed ones",
			change: func(f *state.Fake) { f.PutFile("/etc/containers/systemd/users/2001/notes.txt", 0o644, 0, 0, nil) },
			want: []string{
				"sso: remove /etc/containers/systemd/users/2001/notes.txt: the config has no such file",
				"sso: " + zoneReload,
			},
		},
		{
			name:   "a unit is not running",
			change: func(f *state.Fake) { delete(f.ZoneUnits, "2001/worker.service") },
			want:   []string{"sso: start worker.service, which is not running"},
		},
		{
			name:   "the folder of a zone's containers is gone",
			change: func(f *state.Fake) { f.Remove("/etc/containers/systemd/users/2001") },
			want: []string{
				"sso: create the folder /etc/containers/systemd/users/2001",
				"sso: install /etc/containers/systemd/users/2001/sso.container",
				"sso: install /etc/containers/systemd/users/2001/worker.container",
				"sso: " + zoneReload,
				"sso: (re)start sso.service with the new settings",
				"sso: (re)start worker.service with the new settings",
			},
		},

		// The web proxy.
		{
			name:   "the installed Caddyfile differs",
			change: func(f *state.Fake) { setContent(f, "/etc/caddy/Caddyfile", "old\n") },
			want:   []string{"proxy: replace /etc/caddy/Caddyfile: its content differs", "proxy: reload Caddy"},
		},
		{
			name:   "an app's proxy block differs",
			change: func(f *state.Fake) { setContent(f, "/etc/caddy/sites/sso.caddy", "old\n") },
			want:   []string{"proxy: replace /etc/caddy/sites/sso.caddy: its content differs", "proxy: reload Caddy"},
		},
		{
			name:   "a proxy block whose app is gone",
			change: func(f *state.Fake) { f.PutFile("/etc/caddy/sites/gone.caddy", 0o644, 0, 0, nil) },
			want: []string{
				"proxy: remove /etc/caddy/sites/gone.caddy: no app has this proxy block",
				"proxy: reload Caddy",
			},
		},
		{
			name: "a Caddyfile with every site in one file",
			change: func(f *state.Fake) {
				setContent(f, "/etc/caddy/Caddyfile", "old\n")
				f.Remove("/etc/caddy/sites")
			},
			want: []string{
				"proxy: replace /etc/caddy/Caddyfile: its content differs",
				"proxy: create the folder /etc/caddy/sites",
				"proxy: install /etc/caddy/sites/demo-clock.caddy",
				"proxy: install /etc/caddy/sites/demo-graph.caddy",
				"proxy: install /etc/caddy/sites/sso.caddy",
				"proxy: reload Caddy",
			},
		},
		{
			name: "Caddy is stopped: its files are installed and it is not told",
			change: func(f *state.Fake) {
				setContent(f, "/etc/caddy/Caddyfile", "old\n")
				setUnit(f, plan.ProxyUnit, false, false)
			},
			want: []string{"proxy: replace /etc/caddy/Caddyfile: its content differs"},
		},

		// Order, when a site comes or goes with its app.
		{
			name: "a new app with a site: the app first, the proxy second",
			change: func(f *state.Fake) {
				f.Remove(clockFile)
				f.Remove("/etc/caddy/sites/demo-clock.caddy")
			},
			want: []string{
				"shared: install " + clockFile,
				"shared: " + zoneReload,
				"shared: (re)start demo-clock.service with the new settings",
				"proxy: install /etc/caddy/sites/demo-clock.caddy",
				"proxy: reload Caddy",
			},
		},
		{
			name: "an app with a site is gone: the proxy first, the app second",
			change: func(f *state.Fake) {
				f.PutFile("/etc/containers/systemd/users/2000/old.container", 0o644, 0, 0, nil)
				f.PutFile("/etc/caddy/sites/old.caddy", 0o644, 0, 0, nil)
			},
			want: []string{
				"proxy: remove /etc/caddy/sites/old.caddy: no app has this proxy block",
				"proxy: reload Caddy",
				"shared: stop old.service",
				"shared: remove /etc/containers/systemd/users/2000/old.container: the config has no such file",
				"shared: " + zoneReload,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := desired(t)
			f := converged(t, d)
			tt.change(f)
			result := compare(t, d, f)
			testkit.Lines(t, "refusals", result.Refusals, nil)
			testkit.Lines(t, "changes", lines(result.Changes), tt.want)

			// And carrying them out leaves nothing to change.
			for _, c := range result.Changes {
				statetest.Apply(f, d, c)
			}
			testkit.Lines(t, "changes left after carrying them out", lines(compare(t, d, f).Changes), nil)
		})
	}
}

func TestRefusals(t *testing.T) {
	const otherSubIDs = "hive-shared has other sub-IDs than 131072000-131137535."
	tests := []struct {
		name   string
		change func(f *state.Fake)
		want   string
	}{
		{
			name: "a zone has another block of sub-IDs",
			change: func(f *state.Fake) {
				setContent(f, plan.SubUIDFile, "hive-shared:100000:65536\nhive-sso:131137536:65536\n")
			},
			want: otherSubIDs,
		},
		{
			name:   "a zone has sub-IDs for users and none for groups",
			change: func(f *state.Fake) { dropLines(f, plan.SubGIDFile, "hive-shared:") },
			want:   otherSubIDs,
		},
		{
			name: "a zone has a second block of sub-IDs",
			change: func(f *state.Fake) {
				setContent(f, plan.SubUIDFile, string(f.Nodes[plan.SubUIDFile].Content)+"hive-shared:500000:65536\n")
			},
			want: otherSubIDs,
		},
		{
			name: "a zone has a block of the right start and another size",
			change: func(f *state.Fake) {
				setContent(f, plan.SubGIDFile, "hive-shared:131072000:1000\nhive-sso:131137536:65536\n")
			},
			want: otherSubIDs,
		},
		{
			name:   "a Secret= line whose file is missing",
			change: func(f *state.Fake) { f.Remove("/etc/hive/secrets/sso/signing.key") },
			want:   "zones/sso/sso/sso.container: Secret=sso:signing.key needs the file /etc/hive/secrets/sso/signing.key, which is missing.",
		},
		{
			name:   "a Secret= line whose file is a folder",
			change: func(f *state.Fake) { f.PutDir("/etc/hive/secrets/sso/.env", 0o700, 0, 0) },
			want:   "Secret=sso:.env needs the file /etc/hive/secrets/sso/.env, which is missing.",
		},
		{
			name:   "there is no secrets folder at all",
			change: func(f *state.Fake) { f.Remove(plan.SecretsDir) },
			want:   "Secret=sso:.env needs the file /etc/hive/secrets/sso/.env, which is missing.",
		},
		{
			name:   "a secret file that is empty",
			change: func(f *state.Fake) { setContent(f, "/etc/hive/secrets/sso/.env", "") },
			want:   "zones/sso/sso/sso.container: the file /etc/hive/secrets/sso/.env has 0 bytes. Podman stores a secret of 1 to 511999 bytes.",
		},
		{
			name:   "a login file that is not one",
			change: func(f *state.Fake) { setContent(f, "/etc/hive/registry/sso.json", "ghp_a-bare-token\n") },
			want:   "/etc/hive/registry/sso.json is not a login file as Podman writes it (JSON with \"auths\"). Make it again: sudo podman login --authfile /etc/hive/registry/sso.json <registry>",
		},
		{
			name:   "a file where a folder must be",
			change: func(f *state.Fake) { f.PutFile("/etc/caddy/sites", 0o644, 0, 0, nil) },
			want:   "/etc/caddy/sites must be a folder and is something else.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := desired(t)
			f := converged(t, d)
			tt.change(f)
			result := compare(t, d, f)
			if len(result.Refusals) == 0 || !strings.Contains(result.Refusals[0], tt.want) {
				t.Errorf("refusals:\n got: %v\nwant: %s", result.Refusals, tt.want)
			}
		})
	}
}

func TestNotes(t *testing.T) {
	tests := []struct {
		name   string
		change func(f *state.Fake)
		want   []string // after the note about secrets
	}{
		{
			name:   "a secret file that no line uses",
			change: func(f *state.Fake) { f.PutFile("/etc/hive/secrets/sso/old.key", 0o600, 0, 0, nil) },
			want:   []string{"/etc/hive/secrets/sso/old.key: no Secret= line of sso uses this file. It reaches no container."},
		},
		{
			name: "a secrets folder of an app that has no Secret= line",
			change: func(f *state.Fake) {
				f.PutDir("/etc/hive/secrets/worker", 0o700, 0, 0)
				f.PutFile("/etc/hive/secrets/worker/.env", 0o600, 0, 0, nil)
			},
			want: []string{"/etc/hive/secrets/worker/.env: no Secret= line of worker uses this file. It reaches no container."},
		},
		{
			name:   "a secrets folder for no app",
			change: func(f *state.Fake) { f.PutDir("/etc/hive/secrets/gone", 0o700, 0, 0) },
			want:   []string{"/etc/hive/secrets/gone: no app is named gone. Nothing uses this folder."},
		},
		{
			name:   "a registry token for no zone",
			change: func(f *state.Fake) { f.PutFile("/etc/hive/secrets/gone.registry-token", 0o600, 0, 0, nil) },
			want:   []string{"/etc/hive/secrets/gone.registry-token: hive does not know this file. Nothing uses it."},
		},
		{
			name:   "a login file for no zone",
			change: func(f *state.Fake) { f.PutFile("/etc/hive/registry/gone.json", 0o600, 0, 0, nil) },
			want:   []string{"/etc/hive/registry/gone.json: no zone has this login file. Nothing uses it. (A zone's file is /etc/hive/registry/<zone>.json.)"},
		},
		{
			name:   "another file among the secrets",
			change: func(f *state.Fake) { f.PutFile("/etc/hive/secrets/notes", 0o600, 0, 0, nil) },
			want:   []string{"/etc/hive/secrets/notes: hive does not know this file. Nothing uses it."},
		},
		{
			name:   "Caddy is not running",
			change: func(f *state.Fake) { setUnit(f, plan.ProxyUnit, true, false) },
			want:   []string{"proxy: caddy.service is not running, so no site is served. hive installs the proxy's files and does not start it: sudo systemctl enable --now caddy"},
		},
		{
			name: "a zone user whose folder is gone",
			change: func(f *state.Fake) {
				f.UserList = append(f.UserList, state.User{Name: "hive-old", UID: 2005, GID: 2005})
			},
			want: []string{`hive-old (ID 2005) has no folder zones/old any more. Its containers and ports can remain active. Review hive storage --live and backups. Pruning deletes the entire zone home.`},
		},
		{
			name: "a user in the zones' range that hive did not make",
			change: func(f *state.Fake) {
				f.UserList = append(f.UserList, state.User{Name: "someone", UID: 2999, GID: 2999}, state.User{Name: "hive-like", UID: 3000}, state.User{Name: "below", UID: 1999})
			},
			want: []string{"someone (ID 2999) is in the range of zone users but was not made by hive. It is left alone."},
		},
		{
			name: "units that a zone user placed for itself",
			change: func(f *state.Fake) {
				home, run := "/var/lib/hive/zones/shared", "/run/user/2000"
				f.PutDir(home+"/.config", 0o755, 2000, 2000)
				f.PutDir(home+"/.config/systemd", 0o755, 2000, 2000)
				f.PutDir(home+"/.config/systemd/user", 0o755, 2000, 2000)
				f.PutFile(home+"/.config/systemd/user/mine.service", 0o644, 2000, 2000, nil)
				f.PutLink(home+"/.config/systemd/user/demo-clock.service", "/dev/null")
				f.PutFile(home+"/.config/containers/systemd/extra.container", 0o644, 2000, 2000, nil)
				f.PutFile(home+"/.local/share/systemd/user/a\x1b[31m.timer", 0o644, 2000, 2000, nil)
				f.PutDir(home+"/.local/share/systemd/user", 0o755, 2000, 2000)
				f.PutFile(run+"/systemd/user.control/override.conf", 0o644, 2000, 2000, nil)
				// Podman's own bookkeeping is not reported.
				f.PutFile(run+"/systemd/transient/podman-1234.scope", 0o644, 2000, 2000, nil)
				f.PutFile(run+"/systemd/transient/libpod-0a1b2c.scope", 0o644, 2000, 2000, nil)
				f.PutFile(run+"/systemd/transient/0a1b2c3d-4e5f6a7b.timer", 0o644, 2000, 2000, nil)
				f.PutFile(run+"/systemd/transient/0a1b2c3d-4e5f6a7b.service", 0o644, 2000, 2000, nil)
				f.PutFile(run+"/systemd/transient/run-u12.service", 0o644, 2000, 2000, nil)
				f.PutFile("/var/spool/cron/crontabs/hive-shared", 0o600, 2000, 2000, nil)
				// Not places a user manager reads.
				f.PutFile(home+"/.config/other/file", 0o644, 2000, 2000, nil)
			},
			want: []string{strings.Join([]string{
				"shared: the zone user has placed these files itself. They are left alone:",
				"    /var/lib/hive/zones/shared/.config/systemd/user/demo-clock.service",
				"    /var/lib/hive/zones/shared/.config/systemd/user/mine.service",
				"    /var/lib/hive/zones/shared/.config/containers/systemd/extra.container",
				"    /var/lib/hive/zones/shared/.local/share/systemd/user/a?[31m.timer",
				"    /run/user/2000/systemd/user.control/override.conf",
				"    /run/user/2000/systemd/transient/run-u12.service",
				"    /var/spool/cron/crontabs/hive-shared",
				"    If nothing you did explains them, treat the zone as broken into: delete it and create it again.",
			}, "\n")},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := desired(t)
			f := converged(t, d)
			tt.change(f)
			result := compare(t, d, f)
			testkit.Lines(t, "changes", lines(result.Changes), nil)
			testkit.Lines(t, "notes", result.Notes, tt.want)
		})
	}
}

// A zone user chooses how many files it places: the list is cut.
func TestOwnUnitsAreCut(t *testing.T) {
	d := desired(t)
	f := converged(t, d)
	dir := "/var/lib/hive/zones/shared/.config/systemd"
	f.PutDir(dir, 0o755, 2000, 2000)
	for i := range 60 {
		f.PutFile(dir+"/"+strings.Repeat("x", i+1)+".service", 0o644, 2000, 2000, nil)
	}
	notes := compare(t, d, f).Notes
	last := notes[len(notes)-1]
	if got := strings.Count(last, "\n"); got != 52 {
		t.Errorf("the note has %d lines after the first, want 50 files, the count of the rest and the advice:\n%s", got, last)
	}
	if !strings.Contains(last, "    and 10 more\n") {
		t.Errorf("the note does not say how many files are left out:\n%s", last)
	}
}

// A read that fails stops everything: half a picture of the machine is not
// compared.
func TestUnreadableMachine(t *testing.T) {
	d := desired(t)
	for _, denied := range []string{plan.SecretsDir, "/var/lib/hive/zones/shared", "/etc/caddy"} {
		f := converged(t, d)
		f.Denied = []string{denied}
		result, err := diff.Compare(d, f)
		if result != nil || !errors.Is(err, fs.ErrPermission) {
			t.Errorf("with %s unreadable: got %v, %v; want no result and a permission error", denied, result, err)
		}
	}
}

// A config with no secret and no zone gives no note and still wants the
// parts that belong to no zone.
func TestNoZones(t *testing.T) {
	cfg := &config.Config{Caddyfile: []byte(config.ImportLine + "\n")}
	d, problems := plan.Build(cfg, nil, nil, "4G", plan.Sharing{})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	result := compare(t, d, statetest.Debian())
	testkit.Lines(t, "notes", result.Notes, nil)
	scopes := map[string]bool{}
	for _, c := range result.Changes {
		scopes[c.Scope] = true
	}
	for _, scope := range []string{"firewall", "zones", "proxy"} {
		if !scopes[scope] {
			t.Errorf("nothing to do for %s on a fresh machine", scope)
		}
	}
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Lines(t, "changes left", lines(compare(t, d, f).Changes), nil)
}

// asked is a machine that keeps every path it is asked about.
type asked struct {
	state.Reader
	paths map[string]bool
}

func (a asked) Stat(path string) (state.Info, error) {
	a.paths[path] = true
	return a.Reader.Stat(path)
}

func (a asked) ReadFile(path string) ([]byte, error) {
	a.paths[path] = true
	return a.Reader.ReadFile(path)
}

func (a asked) ReadDir(path string) ([]string, error) {
	a.paths[path] = true
	return a.Reader.ReadDir(path)
}

// hive looks at its own places on the machine and at nothing else, and
// every change it lists is in one of them. So a file that it does not know,
// in a folder that is not its own, is never listed, noted or removed: not by
// "hive apply", and not by its dry run. That holds for the files of a part
// that hive no longer has: they stay as they are.
func TestOnlyHivesOwnPlacesAreLookedAt(t *testing.T) {
	places := []string{
		plan.EtcDir, plan.CaddyDir, plan.HomesDir, plan.FoldersDir, plan.SystemUnitsDir, plan.QuadletsDir,
		plan.LingerDir, plan.CrontabsDir, plan.CronDeny, plan.SubUIDFile, plan.SubGIDFile,
		"/run/user", // where a zone's user can place units of its own, which are noted
	}
	own := func(path string) bool {
		for _, place := range places {
			if path == place || strings.HasPrefix(path, place+"/") {
				return true
			}
		}
		return false
	}
	// Somebody else's files, next to hive's places. The last is in a folder
	// whose name begins like one of them.
	const elsewhere = "/etc/elsewhere"
	others := map[string]string{
		elsewhere + "/jail.d/caddy.local":  "[caddy]\nenabled = true\n",
		elsewhere + "/filter.d/caddy.conf": "[Definition]\n",
		"/etc/hive-of-another-kind/a.conf": "x\n",
	}
	d := desired(t)
	machines := map[string]*state.Fake{"a fresh machine": statetest.Debian(), "a machine that matches": converged(t, d)}
	statetest.PlaceSecrets(machines["a fresh machine"], d)
	for name, f := range machines {
		t.Run(name, func(t *testing.T) {
			f.PutDir(elsewhere, 0o755, 0, 0)
			for path, content := range others {
				f.PutFile(path, 0o644, 0, 0, []byte(content))
			}
			a := asked{Reader: f, paths: map[string]bool{}}
			result, err := diff.Compare(d, a)
			if err != nil {
				t.Fatal(err)
			}
			if len(a.paths) == 0 {
				t.Fatal("no path was asked about: the test sees nothing")
			}
			for path := range a.paths {
				if !own(path) {
					t.Errorf("%s was looked at, and it is not one of hive's places", path)
				}
			}
			testkit.Lines(t, "refusals", result.Refusals, nil)
			testkit.Lines(t, "notes", result.Notes, nil)
			for _, c := range result.Changes {
				for _, path := range []string{c.Path, pathOf(c)} {
					if path != "" && !own(path) {
						t.Errorf("%q changes %s, which is not one of hive's places", c, path)
					}
				}
				statetest.Apply(f, d, c)
			}
			for path, content := range others {
				if now, err := f.ReadFile(path); err != nil || string(now) != content {
					t.Errorf("%s is not as it was: %q, %v", path, now, err)
				}
			}
		})
	}
}

// pathOf is the file, folder or link that a change installs.
func pathOf(c diff.Change) string {
	switch {
	case c.File != nil:
		return c.File.Path
	case c.Dir != nil:
		return c.Dir.Path
	case c.Link != nil:
		return c.Link.Path
	}
	return ""
}

// storedUnseen is the change for a secret of a zone that was stopped.
func storedUnseen(name, path string) string {
	return "store the secret " + name + " again, from " + path + ": the zone was stopped, and hive cannot see what the store of a stopped zone holds"
}

// askedZones is a machine that notes what its zones are asked, and makes the
// questions about the units of two zones wait for each other.
type askedZones struct {
	state.Reader
	mu      sync.Mutex
	units   []string
	secrets []int
	left    int
	both    chan struct{}
	alone   bool
}

func (a *askedZones) ZoneUnitsActive(uid int, units []string) (map[string]bool, error) {
	a.mu.Lock()
	a.units = append(a.units, fmt.Sprintf("%d: %s", uid, strings.Join(units, " ")))
	if a.left--; a.left == 0 {
		close(a.both)
	}
	a.mu.Unlock()
	select {
	case <-a.both:
	case <-time.After(5 * time.Second):
		a.mu.Lock()
		a.alone = true
		a.mu.Unlock()
	}
	return a.Reader.ZoneUnitsActive(uid, units)
}

func (a *askedZones) ZoneSecrets(uid int) ([]state.Secret, error) {
	a.mu.Lock()
	a.secrets = append(a.secrets, uid)
	a.mu.Unlock()
	return a.Reader.ZoneSecrets(uid)
}

// A comparison asks each zone once which of its units run, for all of them
// together, and once what its secret store holds; and it asks the zones at
// the same time. What it finds is what it found one question at a time.
func TestEachZoneIsAskedOnceAndTheZonesTogether(t *testing.T) {
	d := desired(t)
	f := converged(t, d)
	// One app is down: the answer about it is read, not only asked for.
	delete(f.ZoneUnits, state.ZoneUnitKey(2001, "worker.service"))
	a := &askedZones{Reader: f, left: len(d.Zones), both: make(chan struct{})}
	result, err := diff.Compare(d, a)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Lines(t, "the changes", lines(result.Changes), []string{"sso: start worker.service, which is not running"})
	if a.alone {
		t.Error("a zone was asked about its units, and the other was not asked meanwhile")
	}
	slices.Sort(a.units)
	slices.Sort(a.secrets)
	testkit.Lines(t, "the questions about units", a.units, []string{
		"2000: demo-clock.service demo-graph.service",
		"2001: sso.service worker.service",
	})
	if !slices.Equal(a.secrets, []int{2000, 2001}) {
		t.Errorf("the secret stores that were asked: %v, want each zone's once", a.secrets)
	}
}

func TestPendingProxyReloadOrder(t *testing.T) {
	d := desired(t)
	for _, phase := range []string{plan.CaddyRemoving, plan.CaddyInstalling} {
		f := converged(t, d)
		f.PutFile(plan.CaddyPending, 0600, 0, 0, []byte(phase))
		retry := compare(t, d, f)
		if len(retry.Changes) != 1 || retry.Changes[0].Kind != diff.ReloadUnit || retry.Changes[0].PendingProxy != &d.Proxy {
			t.Fatal(retry)
		}
		// In the presence of unrelated work the two phases intentionally
		// recover on opposite sides of the zone changes.
		f.Remove(d.Zones[0].Apps[0].Container.Path)
		changes := compare(t, d, f).Changes
		idx := slices.IndexFunc(changes, func(ch diff.Change) bool { return ch.PendingProxy != nil })
		if len(changes) < 2 || (phase == plan.CaddyRemoving && idx != 0) || (phase == plan.CaddyInstalling && idx != len(changes)-1) {
			t.Fatal(phase, lines(changes))
		}
	}
}

func TestPendingProxyRecordIsTrusted(t *testing.T) {
	d := desired(t)
	for _, alter := range []func(*state.Fake){
		func(f *state.Fake) { f.PutLink(plan.CaddyPending, "/etc/passwd") },
		func(f *state.Fake) { f.PutFile(plan.CaddyPending, 0600, 2000, 2000, []byte(plan.CaddyRemoving)) },
		func(f *state.Fake) { f.PutFile(plan.CaddyPending, 0666, 0, 0, []byte(plan.CaddyInstalling)) },
		func(f *state.Fake) { f.PutFile(plan.CaddyPending, 0600, 0, 0, []byte("unknown")) },
		func(f *state.Fake) { f.PutDir(plan.EtcDir, 0777, 0, 0) },
		func(f *state.Fake) {
			f.PutFile(plan.CaddyPending, 0600, 0, 0, []byte(plan.CaddyRemoving))
			f.Nodes[d.Proxy.Sites[0].Path].Info.UID = 2000
		},
	} {
		f := converged(t, d)
		alter(f)
		if r := compare(t, d, f); len(r.Refusals) == 0 {
			t.Fatal("did not refuse unsafe pending state")
		}
	}
}
