package cli

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestNewPublicRoute(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":             "# order abort first\n# (hive_internal) {\nimport sites/*.caddy\n",
		"zones/shared/.gitkeep": "",
	})
	env := listEnv(t, statetest.Debian())
	args := []string{"new", "--app", "notes", "--zone", "shared", "--config", dir, "--port", "3100", "--image", "registry.example/notes:main", "--host", "notes.example.org"}
	out, diag, code := runEnv(t, env, args...)
	if code != 0 || strings.Contains(out, "import private") || strings.Contains(diag, "wildcard TLS") {
		t.Fatal(code, diag, out)
	}
	testkit.Wants(t, "public route", out, "http://127.0.0.1:3100/internal/health", "import hive_internal\n+    reverse_proxy 127.0.0.1:20000")
	testkit.Wants(t, "draft cue", diag, "(hive_internal) snippet", "order abort first", "hive help routes")
	out, diag, code = runEnv(t, env, "validate", "--config", dir, "--offline", "--json")
	if code != 0 || diag != "" {
		t.Fatal(code, diag, out)
	}
	testkit.Wants(t, "offline validation", out, "unchecked", "zones/shared/notes/proxy.caddy uses import hive_internal")
	if err := os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte(publicCaddyfile), 0644); err != nil {
		t.Fatal(err)
	}
	if out, diag, code = runEnv(t, env, "validate", "--config", dir); code != 0 || diag != "" {
		t.Fatal(code, diag, out)
	}
}

func TestNewPrivateApp(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                      "import sites/*.caddy\nhttp://, https:// {\n    respond 403\n}\n",
		"zones/shared/web/web.container": "[Container]\nImage=registry.example/web:main\nPublishPort=127.0.0.1:20000:9090\n",
	})
	env := listEnv(t, statetest.Debian())
	settings, err := os.ReadFile(env.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(env.SettingsPath, append(settings, "private = home.example.com\n"...), 0644); err != nil {
		t.Fatal(err)
	}
	args := []string{"new", "--app", "notes", "--zone", "shared", "--config", dir, "--port", "3100", "--image", "registry.example/notes:main", "--host", "notes.home.example.com", "--health", "/ready"}
	app := filepath.Join(dir, "zones/shared/notes")
	preview, stderr, code := runEnv(t, env, append(args, "--dry-run")...)
	if code != 0 || strings.Count(stderr, "No literal match") != 1 || strings.Contains(preview+stderr, "hive_internal") {
		t.Fatal(code, stderr, preview)
	}
	testkit.Wants(t, "private route cue", stderr, "(private) snippet", "order abort first", "Check imports", "hive validate")
	jsonPreview, diag, code := runEnv(t, env, append(args, "--private", "--dry-run", "--json")...)
	var declaration struct{ Notes []string }
	if code != 0 || diag != "" || json.Unmarshal([]byte(jsonPreview), &declaration) != nil || len(declaration.Notes) != 1 || declaration.Notes[0] != strings.TrimSpace(stderr) {
		t.Fatal(code, diag, jsonPreview)
	}
	if _, err := os.Stat(app); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("dry run wrote files: %v", err)
	}
	for _, part := range []string{"policy = automatic", "PublishPort=127.0.0.1:20001:3100", "import private\n+    reverse_proxy 127.0.0.1:20001", "http://127.0.0.1:3100/ready", "podman wait --condition=healthy %N", "ReadOnly=true"} {
		if !strings.Contains(preview, part) {
			t.Errorf("missing %q in %s", part, preview)
		}
	}
	written, stderr, code := runEnv(t, env, args...)
	if code != 0 || strings.Count(stderr, "No literal match") != 1 || !strings.Contains(written, "validate") || !strings.Contains(written, "hive apply --app notes --dry-run") {
		t.Fatal(code, stderr, written)
	}
	if _, stderr, code := runEnv(t, env, args...); code == 0 || !strings.Contains(stderr, "already exists") {
		t.Fatal(code, stderr)
	}
	for _, file := range []string{"notes.container", "proxy.caddy"} {
		data, err := os.ReadFile(filepath.Join(app, file))
		if err != nil || len(data) == 0 || !strings.Contains(preview, addedLines(data)) || !strings.Contains(written, addedLines(data)) {
			t.Errorf("%s differs from preview: %v", file, err)
		}
	}
	out, stderr, code := runEnv(t, env, "ports", "--config", dir, "--json", "--zone", "shared")
	var blocks struct{ Zones []portBlock }
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &blocks) != nil || len(blocks.Zones) != 1 || blocks.Zones[0].Next == nil || *blocks.Zones[0].Next != 20002 || len(blocks.Zones[0].Used) != 2 {
		t.Fatal(code, stderr, out)
	}
	env.Adapt = func(proxy.Set) ([]byte, error) { return nil, errors.New("missing private snippet") }
	out, stderr, code = runEnv(t, env, "validate", "--config", dir, "--json")
	var result validation
	if code != 1 || stderr != "" || json.Unmarshal([]byte(out), &result) != nil || result.Valid || len(result.Problems) == 0 || !strings.Contains(out, "missing private snippet") {
		t.Fatal(code, stderr, out)
	}
}

func TestNewPinnedAppWithoutIngress(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"zones/base/.gitkeep": "", "Caddyfile": "import sites/*.caddy\nhttp://, https:// {\n    respond 403\n}\n"})
	env := listEnv(t, statetest.Debian())
	image := "registry.example:5000/org/worker@sha256:" + strings.Repeat("a", 64)
	out, stderr, code := runEnv(t, env, "new", "--app", "worker", "--zone=jobs", "--image="+image, "--port=9090", "--config="+dir)
	if code != 0 || stderr != "" {
		t.Fatal(code, stderr, out)
	}
	path := filepath.Join(dir, "zones/jobs/worker")
	data, err := os.ReadFile(filepath.Join(path, "worker.container"))
	if err != nil || strings.Contains(string(data), "AutoUpdate") || strings.Contains(string(data), "PublishPort") || !strings.Contains(string(data), "Image="+image) {
		t.Fatal(err, string(data))
	}
	if _, err = os.Stat(filepath.Join(path, "proxy.caddy")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	out, stderr, code = runEnv(t, env, "validate", "--config", dir, "--json")
	var result validation
	if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &result) != nil || !result.Valid || len(result.Problems) > 0 {
		t.Fatal(code, stderr, out)
	}
}

func TestNewRejectsUnsafeInput(t *testing.T) {
	env := listEnv(t, statetest.Debian())
	dir := testkit.Config(t, map[string]string{"zones/base/.gitkeep": "", "Caddyfile": "import sites/*.caddy\nhttp://, https:// {\n    respond 403\n}\n"})
	for _, extra := range [][]string{{"--private"}, {"--host", "x.example.com\n}"}, {"--host", "-invalid.test"}, {"--health", "/\nUser=root"}, {"--zone", "a"}, {"--dry-run=false"}, {"--config="}, {"--host", "--help"}} {
		args := []string{"new", "--app", "notes", "--image", "registry.example/notes:main", "--port", "3100", "--zone", "shared", "--config", dir}
		if out, stderr, code := runEnv(t, env, append(args, extra...)...); code != 2 {
			t.Errorf("%q: %d %q %q", extra, code, out, stderr)
		}
	}
	for _, image := range []string{"untagged", "registry.example/web:main\nUser=root", "registry.example/web:%N", "registry.example/web@sha256:abc"} {
		if out, stderr, code := runEnv(t, env, "new", "--app", "notes", "--image", image, "--port", "8080", "--zone", "shared", "--config", dir); code != 2 {
			t.Errorf("%s: %d %q %q", image, code, out, stderr)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "zones/shared/notes")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
}

func TestNewPrivateNeedsInstalledPolicy(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"zones/shared/.gitkeep": "", "Caddyfile": "import sites/*.caddy\n"})
	env := listEnv(t, statetest.Debian())
	env.SettingsPath = settingsFor(t, dir)
	args := []string{"new", "--app", "notes", "--image", "registry.example/notes:main", "--port", "3100", "--zone", "shared", "--host", "notes.home.example.com", "--private"}
	for _, extra := range [][]string{nil, {"--config", dir}} {
		if out, stderr, code := runEnv(t, env, append(args, extra...)...); code != 1 || !strings.Contains(stderr, "private suffix") {
			t.Fatal(code, stderr, out)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "zones/shared/notes")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	env.SettingsPath = filepath.Join(t.TempDir(), "missing")
	if out, stderr, code := runEnv(t, env, append(args, "--config", dir)...); code != 0 || !strings.Contains(stderr, "Draft only") {
		t.Fatal(code, stderr, out)
	}
}

func TestConcurrentNew(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"zones/z/.gitkeep": "", "Caddyfile": "import sites/*.caddy\n"})
	const count = 8
	results := make(chan int, count)
	start := make(chan struct{})
	for _, name := range []string{"aa", "bb", "cc", "dd", "ee", "ff", "gg", "hh"} {
		env := listEnv(t, statetest.Debian())
		go func() {
			<-start
			out, err, code := runEnv(t, env, "new", "--app", name, "--image", "registry.example/web:main", "--port", "3100", "--zone", "alpha", "--config", dir, "--host", name+".example.com")
			if code != 0 {
				t.Errorf("%s: %d %s %s", name, code, out, err)
			}
			results <- code
		}()
	}
	close(start)
	for range count {
		<-results
	}
	out, stderr, code := runEnv(t, listEnv(t, statetest.Debian()), "ports", "--zone", "alpha", "--next", "--config", dir)
	if code != 0 || out != "20008\n" {
		t.Fatal(code, stderr, out)
	}
}

func TestNewPrivateWildcardCoverage(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"zones/shared/.gitkeep": "", "Caddyfile": "import sites/*.caddy\n"})
	env := listEnv(t, statetest.Debian())
	env.SettingsPath = settingsFor(t, dir)
	settings, err := os.ReadFile(env.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(env.SettingsPath, append(settings, "private = home.example.com lab.example.net\n"...), 0644); err != nil {
		t.Fatal(err)
	}
	for _, host := range []string{"home.example.com", "api.notes.home.example.com", "lab.example.net", "deep.notes.lab.example.net"} {
		for _, flags := range [][]string{nil, {"--private"}} {
			args := []string{"new", "--app", "notes", "--image", "registry.example/notes:main", "--port", "3100", "--zone", "shared", "--host", host}
			if out, stderr, code := runEnv(t, env, append(args, flags...)...); code != 2 || !strings.Contains(stderr, "one label") {
				t.Fatal(host, flags, code, stderr, out)
			}
		}
	}
	for _, host := range []string{"notes.home.example.com", "notes.lab.example.net", "notes.notlab.example.net"} {
		args := []string{"new", "--app", "notes", "--image", "registry.example/notes:main", "--port", "3100", "--zone", "shared", "--host", host, "--dry-run", "--json"}
		for _, flags := range [][]string{nil, {"--private"}} {
			out, stderr, code := runEnv(t, env, append(args, flags...)...)
			want := host != "notes.notlab.example.net"
			if !want && len(flags) != 0 {
				if code != exitUsage || stderr != "" || !strings.Contains(out, "under home.example.com or lab.example.net") {
					t.Errorf("lookalike %s accepted as private: %d %s %s", host, code, stderr, out)
				}
				continue
			}
			var draft struct{ PrivateGuard bool }
			if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &draft) != nil || draft.PrivateGuard != want || strings.Contains(out, "import private") != want {
				t.Errorf("draft for %s %v: %d %s %s", host, flags, code, stderr, out)
			}
		}
	}
}

func TestWorker(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/shared/web/web.container": "[Container]\nImage=registry.example/web:main\n"})
	args := []string{"new", "--app", "jobs", "--zone", "shared", "--config", dir, "--offline", "--image", "registry.example/jobs:main", "--volume", "/data", "--dry-run", "--health-command"}
	out, diag, status := runEnv(t, Env{}, append(args, "node cli.mjs health")...)
	if status != 0 || strings.Contains(out, "wget") || strings.Contains(out, "PublishPort") || strings.Contains(out, "proxy.caddy") {
		t.Fatal(out, diag, status)
	}
	testkit.Wants(t, "worker template", out, "HealthCmd=node cli.mjs health", "HealthStartupCmd=node cli.mjs health", "Volume=jobs-data:/data", "--condition=healthy %N", "policy = automatic")
	for _, bad := range [][]string{{"none"}, {"NONE"}, {"check", "--port", "80"}, {"check", "--host", "foo.example.com"}, {"check", "--health", "/ready"}, {"ok\nUser=root"}, {"ok; echo no"}, {"ok $TOKEN"}, {"ok %N"}, {"ok | grep ready"}} {
		if _, _, code := runEnv(t, Env{}, append(args, bad...)...); code != exitUsage {
			t.Errorf("%q: got %d", bad, code)
		}
	}
}

func TestNewRetainedAccount(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"zones/base/.gitkeep": "", "Caddyfile": "import sites/*.caddy\n"})
	machine := statetest.Debian()
	machine.UserList = append(machine.UserList, state.User{Name: "hive-saved", UID: 2001, GID: 2001})
	out, diag, code := runEnv(t, listEnv(t, machine), "new", "--app", "notes", "--zone", "saved", "--image", "registry.example/notes:main", "--port", "8080", "--host", "notes.example.com", "--config", dir)
	if code != 0 || !strings.Contains(diag, "already has an account") || !strings.Contains(diag, "storage --live") || !strings.Contains(out, "existing zone") || strings.Contains(out+diag, "prune") {
		t.Fatal(code, out, diag)
	}
}

func TestNewUpdatePolicy(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                      "import sites/*.caddy\n",
		"zones/shared/web/web.container": "[Container]\nImage=registry.example/web:main\n",
	})
	env := listEnv(t, statetest.Debian())
	const image = "registry.example/notes:main"
	base := []string{"new", "--app", "notes", "--image", image, "--zone", "shared", "--config", dir, "--offline", "--port", "8080", "--updates", "manual"}
	for _, extra := range [][]string{{"--local"}, {"--updates=1"}, {"--updates", "automatic"}} {
		if _, _, code := runEnv(t, env, append(base, extra...)...); code == 0 {
			t.Errorf("accepted %v", extra)
		}
	}
	for _, other := range []string{"registry.example/web:main", "registry.example/app@sha256:" + strings.Repeat("a", 64)} {
		args := append([]string{}, base...)
		args[3] = other
		if _, _, code := runEnv(t, env, args...); code == 0 {
			t.Errorf("accepted %v", other)
		}
	}
	args := base
	preview, errs, code := runEnv(t, env, append(args, "--dry-run")...)
	if code != 0 {
		t.Fatal(preview, errs)
	}
	out, errs, code := runEnv(t, env, args...)
	if code != 0 || !strings.Contains(out, "Updates: manual") || !strings.Contains(out, "hive apply --app notes --dry-run") {
		t.Fatal(out, errs)
	}
	data, err := os.ReadFile(filepath.Join(dir, "zones/shared/notes/hive.conf"))
	if err != nil || string(data) != "[updates]\npolicy = manual\n" || !strings.Contains(preview, addedLines(data)) {
		t.Fatal(err, string(data), preview)
	}
	args = []string{"release", "update", "--app", "notes", "--dry-run", "--offline", "--config", dir}
	if out, errs, code := runEnv(t, env, args...); code != 0 || !strings.Contains(out, "shared/notes   Owner trial for this app only (manual policy)") {
		t.Fatal(out, errs)
	}
	args = []string{"new", "--app", "ordinary", "--image", image, "--zone", "shared", "--config", dir, "--offline", "--port", "8080"}
	// A managed sibling uses an independent boot tag even on the same upstream.
	if out, errs, code := runEnv(t, env, args...); code != 0 {
		t.Fatal(out, errs)
	}
	if data, err := os.ReadFile(filepath.Join(dir, "zones/shared/ordinary/hive.conf")); err != nil || string(data) != "[updates]\npolicy = automatic\n" {
		t.Fatal(err, string(data))
	}
}

func TestNewJSON(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                      "import sites/*.caddy\n",
		"zones/shared/web/web.container": "[Container]\nImage=registry.example/web:main\nPublishPort=127.0.0.1:20000:9090\n",
	})
	env := Env{SettingsPath: t.TempDir()}
	args := []string{"new", "--app", "notes", "--json", "--offline", "--config", dir, "--zone", "shared", "--zone-network", "--image", "registry.example/team/notes:main", "--port", "3100", "--host", "notes.home.example.com", "--private", "--updates", "automatic", "--volume", "/data"}
	type result struct {
		Outcome, Config, Zone, App, Host                        string
		Volumes                                                 []config.DraftVolume
		Updates                                                 string
		Offline, PrivateGuard, PortsProvisional, CreatesNetwork bool
		HostPort                                                *int
		Files                                                   []draftFile
		Notes                                                   []string
	}
	run := func(args ...string) result {
		t.Helper()
		out, stderr, code := runEnv(t, env, args...)
		var got result
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &got) != nil {
			t.Fatal(code, stderr, out)
		}
		return got
	}
	got := run(append(args, "--dry-run")...)
	if got.Outcome != "preview" || got.Config != dir || got.Zone != "shared" || got.App != "notes" || !got.Offline || got.Updates != "automatic" || !got.PrivateGuard || !got.PortsProvisional || !got.CreatesNetwork || got.Host != "notes.home.example.com" || got.HostPort == nil || *got.HostPort != 20001 || len(got.Volumes) != 1 || got.Volumes[0].Name != "notes-data" || len(got.Files) != 4 || len(got.Notes) == 0 {
		t.Fatalf("wrong preview: %+v", got)
	}
	for _, f := range got.Files {
		if _, err := os.Stat(filepath.Join(dir, f.Path)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("preview changed %q: %v", f.Path, err)
		}
	}
	written := run(args...)
	if written.Outcome != "written" || len(written.Files) != len(got.Files) {
		t.Fatalf("wrong result: %+v", written)
	}
	for i, f := range got.Files {
		data, err := os.ReadFile(filepath.Join(dir, f.Path))
		if err != nil || f.Content == "" || f.Content != string(data) || written.Files[i] != (draftFile{Path: f.Path}) {
			t.Errorf("preview/write disagree for %s: %v", f.Path, err)
		}
	}
	if out, stderr, code := runEnv(t, env, args...); code != exitRefused || stderr != "" || !json.Valid([]byte(out)) || !strings.Contains(out, `"code": "app_exists"`) || !strings.Contains(out, "already exists") || !strings.Contains(out, "hive list --zone shared") {
		t.Fatal(code, stderr, out)
	}
	worker := run("new", "--app", "worker", "--json", "--offline", "--config", dir, "--zone", "shared", "--after", "notes", "--zone-network", "--health-command", "node check.mjs", "--image", "registry.example/team/worker:main", "--dry-run")
	if worker.Zone != "shared" || worker.CreatesNetwork || worker.HostPort != nil || worker.PrivateGuard || len(worker.Files) != 2 || worker.Updates != "automatic" || !strings.Contains(worker.Files[1].Content, "After=notes.service") || worker.Volumes == nil || len(worker.Volumes) != 0 {
		t.Fatalf("wrong worker: %+v", worker)
	}
}

// Reconstruct the expected addition from the bytes that were installed.
func addedLines(content []byte) string {
	var lines strings.Builder
	for line := range strings.Lines(string(content)) {
		lines.WriteString("+" + line)
	}
	return lines.String()
}

func TestNewPrivateLiteralSetup(t *testing.T) {
	env, dir, base := localFixture(t)
	settings, err := os.ReadFile(env.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(env.SettingsPath, append(settings, "private = home.example.com\n"...), 0644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "Caddyfile"), []byte("{\n order abort first\n}\n(private) {\n}\nimport sites/*.caddy\n"), 0644); err != nil {
		t.Fatal(err)
	}
	env.Adapt = func(proxy.Set) ([]byte, error) {
		t.Fatal("new should leave the route check to validate")
		return nil, nil
	}
	args := append(base, "--port", "3100", "--host", "notes.home.example.com", "--private")
	for _, extra := range [][]string{{"--dry-run"}, {"--json"}} {
		out, diag, code := runEnv(t, env, append(args, extra...)...)
		if code != 0 || diag != "" || strings.Contains(out, "No literal match") {
			t.Fatal(code, diag, out)
		}
	}
}
