package cli

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

func TestListDeclaredShell(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                           "import sites/*.caddy\n",
		"zones/empty/zone.conf":               "shell = root-only\n",
		"zones/mail/zone.conf":                "memory = 8G\nshell = root-only\n",
		"zones/mail/inbox/inbox.container":    "[Container]\nImage=x/mail:main\n",
		"zones/mail/outbox/outbox.container":  "[Container]\nImage=x/mail:main\n",
		"zones/music/player/player.container": "[Container]\nImage=x/music:main\n",
	})
	list := func(args ...string) string {
		t.Helper()
		out, diag, code := runEnv(t, Env{}, append([]string{"list", "--offline", "--config", dir}, args...)...)
		if code != 0 || diag != "" {
			t.Fatalf("list %v: exit %d: %s %s", args, code, out, diag)
		}
		return out
	}
	if out := list(); strings.Count(out, "Root-only shell access in empty, mail.") != 1 {
		t.Fatal(out)
	}
	if out := list("--app", "inbox"); !strings.Contains(out, "Root-only shell access in mail.") || strings.Contains(out, "empty") {
		t.Fatal(out)
	}
	if out := list("--zone", "music"); strings.Contains(out, "Root-only") {
		t.Fatal(out)
	}
	var l look.Listing
	if out := list("--json"); json.Unmarshal([]byte(out), &l) != nil || len(l.Zones) != 3 ||
		l.Zones[0].Shell != "root-only" || l.Zones[1].Shell != "root-only" || l.Zones[2].Shell != "" ||
		strings.Count(out, `"shell"`) != 2 {
		t.Fatal(out)
	}
}

func TestAppListAndPortMap(t *testing.T) {
	env := listEnv(t, converged(t))
	for _, verb := range []string{"list", "ports"} {
		args := []string{verb, "--app", "demo-clock", "--config", fixture}
		out, diag, code := runEnv(t, env, args...)
		if code != 0 || diag != "" || !strings.Contains(out, "demo-clock") || strings.Contains(out, "demo-graph") || strings.Contains(out, "sso") {
			t.Fatal(args, code, out, diag)
		}
		out, diag, code = runEnv(t, Env{}, append(args, "--offline", "--json")...)
		if code != 0 || diag != "" || !strings.Contains(out, `"offline": true`) || strings.Contains(out, "demo-graph") || strings.Contains(out, "sso") {
			t.Fatal(args, code, out, diag)
		}
		if verb == "list" {
			var l look.Listing
			if json.Unmarshal([]byte(out), &l) != nil || l.App != "demo-clock" || len(l.Zones) != 1 || l.Zones[0].Name != "shared" ||
				len(l.Zones[0].Apps) != 1 || l.Zones[0].Apps[0].Name != l.App {
				t.Fatal(out)
			}
		} else {
			var p struct {
				App   string
				Zones []portBlock
			}
			// A sibling holds 20000, so the zone's next port is 20002.
			if json.Unmarshal([]byte(out), &p) != nil || p.App != "demo-clock" || len(p.Zones) != 1 || p.Zones[0].Name != "shared" ||
				len(p.Zones[0].Used) != 1 || p.Zones[0].Used[0].Port != 20001 || p.Zones[0].Next == nil || *p.Zones[0].Next != 20002 {
				t.Fatal(out)
			}
		}
		out, diag, code = runEnv(t, Env{}, verb, "--app", "absent", "--config", fixture, "--offline", "--json")
		if code != exitRefused || diag != "" || !strings.Contains(out, "No app absent") || !strings.Contains(out, "hive list --offline --config") || strings.Contains(out, "demo-clock") {
			t.Fatal(code, out, diag)
		}
	}
	out, diag, code := runEnv(t, env, "ports", "--app", "worker", "--config", fixture)
	if code != 0 || diag != "" || !strings.Contains(out, "nothing is published by worker") || !strings.Contains(out, "next free: 20101") {
		t.Fatal(code, out, diag)
	}
	out, diag, code = runEnv(t, Env{}, "ports", "--app", "worker", "--next")
	if code != exitUsage || out != "" || !strings.Contains(diag, "--zone") {
		t.Fatal(code, out, diag)
	}
}

func TestZoneStorageOverlaps(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                           "import sites/*.caddy\n",
		"zones/media/reader/reader.container": "[Container]\nImage=x/reader:main\nVolume=/srv/photos:/photos\n",
		"zones/web/gallery/gallery.container": "[Container]\nImage=x/gallery:main\nVolume=/srv/photos/new:/other\n",
		"zones/empty/.gitkeep":                "",
	})
	for _, name := range []string{"media", "empty", "missing"} {
		out, diag, code := runEnv(t, Env{}, "storage", "--zone", name, "--config", dir, "--offline", "--json")
		if name == "missing" {
			if code != exitRefused || diag != "" || !strings.Contains(out, "No zone missing") || !strings.Contains(out, "hive list --offline --config") {
				t.Fatal(code, out, diag)
			}
			continue
		}
		var s look.Storage
		if code != 0 || diag != "" || json.Unmarshal([]byte(out), &s) != nil || s.Zone != name || !s.Offline || s.Mounts == nil || strings.Contains(out, "/other") {
			t.Fatal(code, out, diag)
		}
		if name == "empty" && len(s.Mounts) != 0 || name == "media" && (len(s.Mounts) != 1 || !slices.Equal(s.Mounts[0].AlsoUsedBy, []string{"web/gallery"})) {
			t.Fatal(out)
		}
	}
}

func TestZoneLiveStorage(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                           "import sites/*.caddy\n",
		"zones/media/reader/reader.container": "[Container]\nImage=x/reader:main\nVolume=books:/books\n",
		"zones/web/gallery/gallery.container": "[Container]\nImage=x/gallery:main\nVolume=books:/other\n",
		"zones/future/.gitkeep":               "",
	})
	env := getReply(t, wire.Storage, 200, `{
		"source":"podman","complete":false,"zones":[
			{"zone":"media","volumes":[{"name":"books","present":true},{"name":"old","present":true},
				{"name":"work","present":true,"references":[{"container":"removed","state":"exited","target":"/work","access":"rw"}]}]},
			{"zone":"web","problem":"zone stopped"},
			{"zone":"gone","volumes":[{"name":"retained-data","present":true}]}
		],"viewSource":"mountinfo","views":[
			{"view":"reader/removed-share","access":"ro"},{"view":"gallery/photos","access":"ro"},{"view":"reader-old/music","access":"rw"}
		]}`)
	env.State, env.SettingsPath = statetest.Debian(), settingsFor(t, dir)
	for _, name := range []string{"media", "web", "gone", "future", "missing"} {
		out, diag, code := runEnv(t, env, "storage", "--live", "--zone", name, "--json")
		if name == "missing" {
			if code != exitRefused || diag != "" || !strings.Contains(out, "No zone missing") || strings.Contains(out, "books") {
				t.Fatal(code, out, diag)
			}
			continue
		}
		var s look.LiveStorage
		complete := name == "media" || name == "gone"
		if diag != "" || json.Unmarshal([]byte(out), &s) != nil || (code == 0) != complete || s.Complete != complete ||
			s.Zone != name || len(s.Zones) != 1 || s.Zones[0].Zone != name || s.Views == nil || strings.Contains(out, "reader-old") {
			t.Fatal(code, out, diag)
		}
		z := s.Zones[0]
		switch name {
		case "media":
			if len(z.Volumes) != 3 || z.Volumes[0].Comparison != "unattached" || len(z.Volumes[0].Claims) != 1 ||
				z.Volumes[1].Comparison != "retained" || z.Volumes[2].Comparison != "unclaimed" ||
				len(s.Views) != 1 || s.Views[0].View != "reader/removed-share" || s.Views[0].DeclaredAccess != "none" {
				t.Fatal(out)
			}
		case "gone":
			if len(z.Volumes) != 1 || z.Volumes[0].Comparison != "retained" || len(s.Views) != 0 {
				t.Fatal(out)
			}
		default:
			if z.Problem == "" {
				t.Fatal(out)
			}
		}
	}
}

func TestZoneLiveStoragePartial(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                           "import sites/*.caddy\n",
		"zones/web/gallery/gallery.container": "[Container]\nImage=x/gallery:main\nVolume=photos:/photos\n",
	})
	for _, tc := range []struct {
		name, metadata string
		noConfig       bool
	}{
		{"missing mount inventory", `"complete":true`, false},
		{"unexplained service gap", `"complete":false,"viewSource":"mountinfo","views":[]`, false},
		{"no config", `"complete":true,"viewSource":"mountinfo","views":[{"view":"unknown/removed"}]`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := getReply(t, wire.Storage, 200, `{`+tc.metadata+`,"zones":[{"zone":"media","volumes":[{"name":"old","present":true}]}]}`)
			if !tc.noConfig {
				env.State, env.SettingsPath = statetest.Debian(), settingsFor(t, dir)
			}
			out, diag, code := runEnv(t, env, "storage", "--live", "--zone", "media", "--json")
			var s look.LiveStorage
			if code != exitRefused || diag != "" || json.Unmarshal([]byte(out), &s) != nil || s.Complete || s.Problem+s.ViewProblem == "" ||
				len(s.Zones) != 1 || s.Zone != "media" || len(s.Zones[0].Volumes) != 1 || s.Zones[0].Volumes[0].Name != "old" || len(s.Views) != 0 {
				t.Fatal(code, out, diag)
			}
		})
	}
}

func TestStatusZoneRequiresScopedFrames(t *testing.T) {
	const selected = `{` + statusHeader + `,"zone":"apps","zones":[{"name":"apps","state":"running","apps":[]}]}`
	env := statusReply(t, 200, selected+"\n"+selected)
	out, diag, code := runEnv(t, env, "status", "--zone", "apps", "--watch", "--plain")
	if code != exitRefused || diag == "" || strings.Count(out, "ZONE") != 2 || strings.Count(out, "apps") != 2 || strings.Contains(out, "\x1b") {
		t.Fatal(code, out, diag)
	}
	row := strings.Replace(statusApp, `,"detail":{}`, "", 1)
	for _, bad := range []string{
		strings.Replace(selected, `"zone":"apps",`, "", 1), // old service ignored the selector
		strings.Replace(selected, `"name":"apps"`, `"name":"foreign"`, 1),
		strings.Replace(selected, `"zones":[`, `"zones":[{"name":"foreign","state":"running","apps":[]},`, 1),
		strings.Replace(selected, `"apps":[]`, `"apps":[`+row+","+row+"]", 1),
	} {
		out, diag, code := runEnv(t, statusReply(t, 200, bad), "status", "--zone", "apps", "--json")
		if code != exitRefused || diag != "" || !strings.Contains(out, `"outcome": "unknown"`) || !strings.Contains(out, `"zone": "apps"`) || strings.Contains(out, "foreign") {
			t.Fatal(code, out, diag)
		}
		env := statusReply(t, 200, selected+"\n"+bad)
		out, diag, code = runEnv(t, env, "status", "--zone", "apps", "--watch", "--json")
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if code != exitRefused || diag != "" || len(lines) != 2 || strings.Contains(out, "foreign") {
			t.Fatal(code, out, diag)
		}
		for i, line := range lines {
			var frame struct{ Zone, Outcome string }
			if json.Unmarshal([]byte(line), &frame) != nil || frame.Zone != "apps" || frame.Outcome != []string{"observed", "unknown"}[i] {
				t.Fatal(line)
			}
		}
	}
}
