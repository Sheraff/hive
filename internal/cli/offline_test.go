package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestOfflineDraft(t *testing.T) {
	// A settings read would fail. State and Machine are nil so even asking
	// the local accounts or applying a change would panic.
	env := Env{SettingsPath: t.TempDir(), Adapt: func(proxy.Set) ([]byte, error) {
		t.Error("offline mode called the Caddy adapter")
		return nil, nil
	}}
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                      "import sites/*.caddy\n",
		"zones/shared/web/web.container": "[Container]\nImage=registry.example/web:main\nPublishPort=127.0.0.1:20000:9090\n",
	})
	base := []string{"--offline", "--config", dir}
	run := func(args ...string) (string, string) {
		t.Helper()
		out, stderr, status := runEnv(t, env, append(base, args...)...)
		if status != 0 {
			t.Fatal(args, out, stderr)
		}
		return out, stderr
	}
	out, stderr := run("ports", "--zone", "shared", "--next")
	if out != "20001\n" || !strings.Contains(stderr, "Offline draft") {
		t.Fatal(out, stderr)
	}
	out, _ = run("ports", "--zone", "future")
	if !strings.Contains(out, "provisional ID 2001") || strings.Contains(out, "not created") {
		t.Fatal(out)
	}
	args := []string{"new", "--app", "notes", "--image", "registry.example/notes:main", "--port", "3100", "--zone", "shared", "--host", "notes.home.example.com", "--private"}
	out, stderr = run(append(args, "--dry-run")...)
	if !strings.Contains(out, "import private") || !strings.Contains(out, "127.0.0.1:20001:3100") || !strings.Contains(stderr, "Private suffix unknown") {
		t.Fatal(out, stderr)
	}
	out, _ = run(args...)
	testkit.Wants(t, "private handoff", out, "hive list --zone shared", "notes.home.example.com as private", "hive apply --app notes --dry-run")
	if !strings.Contains(out, "validate --offline --config") {
		t.Fatal(out)
	}
	out, _ = run("share", "--app", "notes", "/home/ada/Archives", "--at", "/archives", "--dry-run")
	testkit.Wants(t, "a read-only share for the scaffold", out, "Volume=/var/lib/hive/folders/notes/archives:/archives:ro")
	out, stderr = run("ports", "--zone", "shared", "--json")
	var blocks struct {
		Offline bool
		Zones   []portBlock
	}
	if stderr != "" || json.Unmarshal([]byte(out), &blocks) != nil || !blocks.Offline || len(blocks.Zones) != 1 || blocks.Zones[0].Next == nil || *blocks.Zones[0].Next != 20002 {
		t.Fatal(out, stderr)
	}
	out, stderr = run("validate", "--json")
	var v validation
	if stderr != "" || json.Unmarshal([]byte(out), &v) != nil || !v.Offline || !v.Valid || v.Config != dir || len(v.Problems) != 0 || !strings.Contains(out, "private hostnames are unchecked") {
		t.Fatal(out, stderr)
	}
	out, _ = run("validate")
	if !strings.Contains(out, "passed offline checks") || strings.Contains(out, "routes passed") {
		t.Fatal(out)
	}
	// Ordinary validation still needs the target settings to be readable.
	if _, stderr, status := runEnv(t, env, "validate", "--config", dir); status != 1 || !strings.Contains(stderr, "cannot be read") {
		t.Fatal(status, stderr)
	}
}

func TestOfflineProblems(t *testing.T) {
	app := func(port string) string {
		return "[Container]\nImage=registry.example/demo:main\nPublishPort=127.0.0.1:" + port + ":8080\n"
	}
	for _, test := range []struct{ zone, port, problem string }{
		{"shared", "20100", "outside the block"},
		{"other", "20001", "Each zone has a block"},
		{"shared", "20000", "already published"},
		{"shared", "19000", "not a port of the zones"},
		{"shared", "abc", "PublishPort"},
	} {
		dir := testkit.Config(t, map[string]string{
			"Caddyfile":                                 "import sites/*.caddy\n",
			"zones/shared/one/one.container":            app("20000"),
			"zones/" + test.zone + "/two/two.container": app(test.port),
		})
		out, stderr, status := runEnv(t, Env{}, "validate", "--offline", "--config="+dir, "--json")
		var v validation
		if status != 1 || stderr != "" || json.Unmarshal([]byte(out), &v) != nil || !v.Offline || v.Valid || !strings.Contains(strings.Join(v.Problems, " "), test.problem) {
			t.Error(test, status, out, stderr)
		}
	}
}

func TestOfflineRequiresExplicitFolder(t *testing.T) {
	for _, args := range [][]string{{"validate", "--offline"}, {"ports", "--offline"}, {"new", "--offline"}, {"apply", "--all", "--offline", "--dry-run", "--config", fixture}, {"validate", "--offline=false", "--config", fixture}} {
		if _, stderr, status := runEnv(t, Env{}, args...); status != 2 || !strings.Contains(stderr, "--offline") {
			t.Error(args, status, stderr)
		}
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte("import sites/*.caddy\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), filepath.Join(dir, "zones")); err != nil {
		t.Fatal(err)
	}
	if _, stderr, status := runEnv(t, Env{}, "validate", "--offline", "--config", dir); status != 1 || !strings.Contains(stderr, "zones") {
		t.Error(status, stderr)
	}
}

func TestOfflineInspection(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                      "import sites/*.caddy\n",
		"zones/shared/web/web.container": "[Container]\nImage=registry.example/web:main\nVolume=web-data:/data\nAutoUpdate=registry\n",
		"zones/shared/web/proxy.caddy":   "web.example.org {\n respond 200\n}\n",
	})
	env := Env{SettingsPath: t.TempDir(), Adapt: func(proxy.Set) ([]byte, error) { t.Error("Caddy called"); return nil, nil }}
	for _, tt := range []struct {
		args []string
		want string
	}{
		{[]string{"list"}, "Hostnames are unknown"},
		{[]string{"storage", "--app", "web"}, "web-data"},
		{[]string{"release", "update", "--zone", "shared", "--dry-run"}, "registry"},
	} {
		out, diag, status := runEnv(t, env, append(tt.args, "--config", dir, "--offline", "--json")...)
		var doc struct{ Offline bool }
		if status != 0 || json.Unmarshal([]byte(out), &doc) != nil || !doc.Offline || !strings.Contains(out, tt.want) {
			t.Fatal(tt.args, status, out, diag)
		}
	}
	if _, _, code := runEnv(t, env, "release", "update", "--app", "web", "--config", dir, "--offline"); code != exitUsage {
		t.Fatal("offline update without preview")
	}
}

func TestOfflineSiteHints(t *testing.T) {
	env := Env{SettingsPath: t.TempDir(), Adapt: func(proxy.Set) ([]byte, error) { t.Error("Caddy called offline"); return nil, nil }}
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                      "# order abort first\n# (private) {\nimport sites/*.caddy\n",
		"zones/shared/web/web.container": "PublishPort=127.0.0.1:20000:9090\n",
	})
	args := []string{"new", "--app", "notes", "--offline", "--config", dir, "--image", "registry.example/notes:main", "--port", "3100", "--zone", "board", "--host", "notes.home.example.com", "--volume", "/data"}
	out, diag, code := runEnv(t, env, append(args, "--dry-run")...)
	if code != 0 || strings.Contains(out, "import private") || !strings.Contains(diag, "no private guard") {
		t.Fatal(code, out, diag)
	}
	testkit.Wants(t, "public preview", out, "import hive_internal\n+    reverse_proxy 127.0.0.1:20100")
	testkit.Wants(t, "public setup", diag, "(hive_internal) snippet", "order abort first", "hive help routes")
	out, diag, code = runEnv(t, env, append(args, "--private")...)
	if code != 0 || strings.Contains(out+diag, "hive apply --app") || strings.Contains(out+diag, "--require-new-volume") {
		t.Fatal(code, out, diag)
	}
	testkit.Wants(t, "first rollout", out, "Creating zone board", "hive apply --zone board --dry-run", "hive list --zone board")
	testkit.Wants(t, "draft warnings", diag, "provisional port 20100", "hive ports --zone board --next", "PublishPort and reverse_proxy", "order abort first")
	check := func(want bool) {
		t.Helper()
		out, diag, code := runEnv(t, env, "validate", "--config", dir, "--offline", "--json")
		var v validation
		if code != 0 || diag != "" || json.Unmarshal([]byte(out), &v) != nil || !v.Valid || !v.Offline ||
			strings.Contains(out, "zones/board/notes/proxy.caddy uses import private") != want || strings.Contains(out, "hidden-token") || !strings.Contains(out, "unchecked") {
			t.Fatal(code, out, diag)
		}
	}
	check(true)
	if err := os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte("{\n order   abort first  # comment\n}\n(private)   {\n# hidden-token\n}\nimport sites/*.caddy\n"), 0644); err != nil {
		t.Fatal(err)
	}
	// The literal cues are present, though this site is still unsafe.
	// Only the target can check the adapted route and private policy.
	check(false)
}

func TestOfflineListDeclarations(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": "import sites/*.caddy\n",
		"zones/shared/ordinary/ordinary.container": "[Container]\nAutoUpdate=local\nAutoUpdate=registry\n",
		"zones/shared/preview/preview.container":   "[Container]\nAutoUpdate=local\n",
		"zones/shared/spoof/spoof.container":       "[Container]\nAutoUpdate=guarded\n",
		"zones/shared/invalid/invalid.container":   "[Container]\nAutoUpdate=private_payload\n",
		"zones/shared/worker/worker.container":     "[Container]\nEnvironment=TOKEN=private_payload\n",
	})
	env := Env{SettingsPath: t.TempDir(), Adapt: func(proxy.Set) ([]byte, error) {
		t.Error("offline list called Caddy")
		return nil, nil
	}}
	run := func(args ...string) string {
		t.Helper()
		out, stderr, status := runEnv(t, env, append(args, "--offline", "--config", dir)...)
		if status != 0 || strings.Contains(out+stderr, "private_payload") {
			t.Fatalf("%v: %d %s %s", args, status, out, stderr)
		}
		return out
	}
	run("new", "--app", "notes", "--zone", "shared", "--image", "registry.example/notes:main", "--port", "8080", "--updates", "automatic", "--host", "notes.home.example.com", "--private")
	out := run("list", "--json")
	var l look.Listing
	if json.Unmarshal([]byte(out), &l) != nil || l.Source != "declared" || !l.Offline || !l.PortsProvisional || l.HostnamesComplete || len(l.Zones) != 1 || len(l.Notes) == 0 || strings.Contains(out, "notes.home.example.com") {
		t.Fatal(out)
	}
	testkit.Wants(t, "coverage", out, `"hostnamesComplete": false`, `"portsProvisional": true`)
	plans := map[string]string{"notes": "automatic", "ordinary": "registry", "preview": "local", "spoof": "unknown", "invalid": "unknown", "worker": ""}
	for _, app := range l.Zones[0].Apps {
		if policy, ok := plans[app.Name]; !ok || app.AutoUpdate != policy || app.HasProxyFile != (app.Name == "notes") || app.Hostnames == nil || len(app.Hostnames)+len(app.PrivateHostnames) != 0 {
			t.Fatal(app)
		}
		delete(plans, app.Name)
	}
	if len(plans) != 0 {
		t.Fatal(plans)
	}
	testkit.Wants(t, "human table", strings.Join(strings.Fields(run("list")), " "), "notes registry.example/notes:main 20000 ?", "worker - - -", "Ports are provisional", "Hostnames are unknown")
	testkit.Wants(t, "update preview", strings.Join(strings.Fields(run("release", "update", "--zone", "shared", "--dry-run")), " "), "notes check for new images automatically", "spoof skip, native AutoUpdate= is outside Hive")
}

func TestDraftArgument(t *testing.T) {
	if got := draftArgument("/tmp/Ada's $WORK"); got != `'/tmp/Ada'\''s $WORK'` {
		t.Fatal(got)
	}
}
