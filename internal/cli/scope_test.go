package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestDeclaredUpdateScope(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                         "import sites/*.caddy\n",
		"zones/beta/peer/peer.container":    "[Container]\nAutoUpdate=local\nAutoUpdate=registry\n[Service]\nAutoUpdate=false\n",
		"zones/beta/notes/notes.container":  "[Container]\nImage=registry.example/notes:main\n",
		"zones/alpha/other/other.container": "[Container]\nAutoUpdate=local\n",
	})
	env := listEnv(t, statetest.Debian())
	run := func(code int, flags ...string) string {
		t.Helper()
		out, stderr, got := runEnv(t, env, append([]string{"release", "update", "--config", dir}, flags...)...)
		if got != code || (code == 0 && stderr != "") {
			t.Fatalf("%v: %d %q %q", flags, got, out, stderr)
		}
		return out
	}
	out := run(0, "--zone", "beta", "--dry-run")
	for _, want := range []string{"Declared policy", "Automatic update check", "Zone beta", "peer  skip, native AutoUpdate= is outside Hive", "notes  skip, no Hive update policy"} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, "other") {
		t.Fatal(out)
	}
	out = run(0, "--all", "--dry-run", "--json")
	var doc struct {
		Source string
		Zones  []updateZone
	}
	if json.Unmarshal([]byte(out), &doc) != nil || doc.Source != "declared" || len(doc.Zones) != 2 || doc.Zones[0].Apps[0].AutoUpdate != "local" {
		t.Fatal(out)
	}
	out = run(0, "--zone=beta", "--dry-run", "--json", "--offline")
	if !strings.Contains(out, `"scope": "zone"`) || !strings.Contains(out, `"target": "beta"`) || strings.Contains(out, "alpha") || !strings.Contains(out, "peer") {
		t.Fatal(out)
	}
	run(1, "--zone", "absent", "--dry-run")
	run(2, "absent", "--dry-run")
	run(1, "--dry-run", "--app=missing")
	run(2, "notes")
	run(2, "--json")
}

func TestGuides(t *testing.T) {
	for topic, want := range map[string]string{"routes": "import private", "quadlet": "zone.network", "zones": "MemoryMax", "updates": "hive release retry", "files": "Volume=", "folders": "--writable", "rights": "may = update", "rollout": "hive apply", "releases": "hive release restore", "checks": "hive check", "installation": "hive setup", "backups": "HIVE_BACKUP_DIR"} {
		out, err, status := runEnv(t, Env{}, "help", topic)
		if status != 0 || err != "" || !strings.Contains(out, want) || !strings.Contains(helpMain, topic) {
			t.Errorf("%s: %d %s, expected %q", topic, status, err, want)
		}
	}
}

// A command wins over a guide in "hive help <name>". A collision once
// made the storage guide unreachable without duplicating it in --help.
func TestHelpTopicsAreReachable(t *testing.T) {
	for topic, guide := range guides {
		if _, exists := commands[topic]; exists || !strings.Contains(helpMain, topic) {
			t.Errorf("help topic %s is hidden", topic)
		}
		got, diag, code := runEnv(t, Env{}, "help", topic)
		if code != 0 || got != guide || diag != "" {
			t.Errorf("hive help %s does not show the guide", topic)
		}
	}
	for name, cmd := range commands {
		for _, hidden := range []string{"--offline", "--signal"} {
			if strings.Contains(cmd.help, hidden) || strings.Contains(helpMain, hidden) || strings.Contains(helpStart, hidden) {
				t.Errorf("%s exposes %s in owner help", name, hidden)
			}
		}
		for _, flag := range cmd.options {
			help := cmd.help
			switch flag {
			case "--signal":
				help = guides["rights"]
			case "--offline":
				help = helpOffline
			}
			if !strings.Contains(help, flag) {
				t.Errorf("%s --help omits %s", name, flag)
			}
		}
	}
}

func TestEmptyUpdatePreview(t *testing.T) {
	for path, message := range map[string]string{"zones/.gitkeep": "No zones declared.", "zones/empty/.gitkeep": "No apps declared."} {
		dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", path: ""})
		out, diag, code := runEnv(t, listEnv(t, statetest.Debian()), "release", "update", "--all", "--dry-run", "--config", dir)
		if code != 0 || diag != "" || !strings.Contains(out, message) {
			t.Fatal(out, diag, code)
		}
	}
}
