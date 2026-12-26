package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func diagnosisWorld(t *testing.T) *world {
	t.Helper()
	dir := testkit.Config(t, volumesConfig)
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	w.zones.apps = map[string]fakeApp{"portfolio": up, "plain": up}
	w.zones.exec = func(_ context.Context, r Run) (int, error) {
		fmt.Fprintln(r.Stdout, "entered", r.Command[4])
		return 0, nil
	}
	return w
}

func (w *world) statusJSON(args ...string) look.Status {
	w.t.Helper()
	out, stderr, status := w.hive(append([]string{"status", "--json"}, args...)...)
	var picture look.Status
	if err := json.Unmarshal([]byte(out), &picture); status != 0 || stderr != "" || err != nil {
		w.t.Fatalf("status %d, stderr %q, JSON error %v, output %s", status, stderr, err, out)
	}
	return picture
}

func TestStatusInstalledShell(t *testing.T) {
	w := diagnosisWorld(t)
	conf := filepath.Join(w.folder, "zones/folio/zone.conf")
	if err := os.WriteFile(conf, []byte("shell = root-only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A draft alone grants no protection. A damaged installed marker
	// still blocks shell access, even if the whole draft disappears.
	if out, _, code := w.hive("status", "--json"); code != 0 || strings.Contains(out, `"shell"`) {
		t.Fatal(code, out)
	}
	w.state.PutFile(plan.QuadletsDir+"/2000/"+plan.RootOnlyShellFile, 0o644, 0, 0, nil)
	if err := os.Remove(conf); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{nil, {"--zone", "folio"}, {"--app", "portfolio"}} {
		p := w.statusJSON(args...)
		if len(p.Zones) != 1 || p.Zones[0].Shell != "root-only" {
			t.Fatal(args, p)
		}
	}
	if err := os.Rename(w.folder, w.folder+".away"); err != nil {
		t.Fatal(err)
	}
	if p := w.statusJSON("--app", "plain"); p.ConfigError == "" || p.Zones[0].Shell != "root-only" {
		t.Fatal(p)
	}
}

// Removing the last app leaves the installed zone policy in place.
// The marker alone must never make this a target for logs or restart.
func TestShellPolicyWithoutInstalledApps(t *testing.T) {
	w := start(t)
	const dir = plan.QuadletsDir + "/2000/"
	w.state.Remove(dir + "demo-clock.container")
	w.state.Remove(dir + "demo-graph.container")
	w.state.PutFile(dir+plan.RootOnlyShellFile, 0o644, 0, 0, nil)
	if p := w.statusJSON("--zone", "shared"); p.Zones[0].Shell != "root-only" {
		t.Fatal(p)
	}
	before := len(w.zones.commands())
	for _, cmd := range []string{"logs", "restart"} {
		if _, _, code := w.hive(cmd, "--zone", "shared"); code != 1 || len(w.zones.commands()) != before {
			t.Fatalf("%s reached an empty zone", cmd)
		}
	}
}

func TestDiagnoseWithBrokenConfig(t *testing.T) {
	w := diagnosisWorld(t)
	bad := filepath.Join(w.folder, "zones/folio/plain/plain.container")
	if err := os.WriteFile(bad, []byte("[Container]\nPublishPort=invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	picture := w.statusJSON("--app", "portfolio")
	testkit.Wants(t, "the config error", picture.ConfigError, "plain.container", "PublishPort=invalid")
	a := picture.Zones[0].Apps[0]
	if !a.Up() || a.Quadlet != look.QuadletUnverified || a.Detail == nil || a.Detail.Source != "" ||
		a.Detail.Installed != plan.QuadletsDir+"/2000/portfolio.container" || len(a.Detail.Volumes)+len(a.Ports) != 0 {
		t.Fatalf("status mixed the broken config with the installed app: %+v", a)
	}
	out, _, _ := w.hive("status", "--app", "portfolio")
	testkit.Wants(t, "the status", out, "UNKNOWN   folio/portfolio   Running at the first sample.", "Showing installed apps only", "plain.container", a.Detail.Installed)
	if out, _, status := w.hive("shell", "--app", "portfolio", "--", "id"); status != 0 || out != "entered portfolio\n" {
		t.Fatalf("shell: status %d, stdout %q", status, out)
	}
	if err := os.Rename(w.folder, w.folder+".away"); err != nil {
		t.Fatal(err)
	}
	picture = w.statusJSON()
	if len(picture.Zones) != 1 || len(picture.Zones[0].Apps) != 2 || !strings.Contains(picture.ConfigError, "does not exist") {
		t.Errorf("missing folder: %+v", picture)
	}
	if _, _, status := w.hive("logs", "--app", "plain"); status != 0 {
		t.Error("logs required the config")
	}
	calls := len(w.zones.commands())
	for _, args := range [][]string{{"restart", "--app", "plain"}, {"release", "update", "--app", "plain"}, {"check"}, {"apply", "--all", "--dry-run"}} {
		if _, _, status := w.hive(args...); status != 1 {
			t.Errorf("%v with no config returned %d, want 1", args, status)
		}
	}
	w.caller.Store(folioID)
	for _, cmd := range []string{"status", "logs", "shell"} {
		if _, _, status := w.hive(cmd, "--app", "plain"); status != 1 {
			t.Errorf("zone gained permission for %s", cmd)
		}
	}
	if more := w.zones.commands()[calls:]; len(more) != 0 {
		t.Errorf("asked the zone on a refused action: %q", more)
	}
}

func TestReleaseVisibleWithBrokenOrEditedConfig(t *testing.T) {
	w := releaseWorld(t)
	k := recovery.Key{Zone: "shared", UID: 2000, App: "demo-clock", Source: "registry.example/demo-clock:main"}
	r := recovery.Record{Key: k, Version: 1, Held: true, Current: id("demo-clock"), CurrentDigest: "sha256:" + id("demo-clock"),
		Pending: strings.Repeat("c", 64), Attempt: strings.Repeat("d", 32)}
	r.Rejected = []recovery.Image{{ID: r.Pending, Digest: "sha256:" + r.Pending}}
	if err := r.Check(k); err != nil {
		t.Fatal(err)
	}
	w.set(func(s *Server) { s.Releases = &readyReleases{records: map[recovery.Key]recovery.Record{k: r}} })
	for _, draft := range []string{"[updates]\npolicy = manual\n", "[broken\n"} {
		if err := os.WriteFile(filepath.Join(w.folder, "zones/shared/demo-clock/hive.conf"), []byte(draft), 0644); err != nil {
			t.Fatal(err)
		}
		a := w.statusJSON("--app", "demo-clock").Zones[0].Apps[0]
		g := a.Release
		if a.Quadlet == look.QuadletMatching || g == nil || g.Policy != recovery.Automatic || !g.RecoveryRequired || !g.Held || g.RestoreDigest != r.CurrentDigest {
			t.Fatalf("%s: %+v", draft, a)
		}
		out, stderr, code := w.hive("release", "status", "--app", "demo-clock", "--json")
		var got recovery.Result
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &got) != nil || !got.Record.Equal(r) || got.Policy != recovery.Automatic {
			t.Fatal(code, out, stderr)
		}
		before := len(w.zones.commands())
		if _, _, code := w.hive("release", "restore", "--app", "demo-clock"); code != 1 || len(w.zones.commands()) != before {
			t.Fatal("diagnosis authorized a change")
		}
	}
}

func TestDiagnoseAcrossAnEdit(t *testing.T) {
	w := diagnosisWorld(t)
	path := "zones/folio/plain/plain.container"
	changed := strings.Replace(volumesConfig[path], "20001", "20002", 1)
	if err := os.WriteFile(filepath.Join(w.folder, path), []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
	a := w.statusJSON("--app", "plain").Zones[0].Apps[0]
	if a.Quadlet != look.QuadletChanged || !a.Up() || a.Ports[0].Host != 20002 {
		t.Errorf("a port was edited: %+v", a)
	}
	out, _, _ := w.hive("status", "--app", "plain")
	testkit.Wants(t, "changed file", out, "differs from the config", "come from the config", "20002")

	// Move the declaration to another zone. No port can follow it there.
	next := filepath.Join(w.folder, "zones/elsewhere/plain")
	if err := os.MkdirAll(filepath.Dir(next), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(w.folder, "zones/folio/plain"), next); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(next, "plain.container"), []byte(strings.Replace(changed, "20002", "20100", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	picture := w.statusJSON()
	if len(picture.Zones) != 2 || picture.Zones[0].Apps[0].Quadlet != look.QuadletDesired ||
		picture.Zones[1].Apps[0].Quadlet != look.QuadletMatching || picture.Zones[1].Apps[1].Quadlet != look.QuadletInstalled {
		t.Fatalf("moved app: %+v", picture)
	}
	a = w.statusJSON("--app", "plain").Zones[0].Apps[0]
	if a.Zone != "folio" || !a.Up() || a.Detail.Source != "" || len(a.Ports) > 0 {
		t.Errorf("the installed app inherited its replacement's config: %+v", a)
	}
	if _, _, status := w.hive("shell", "--app", "plain", "--", "id"); status != 0 {
		t.Error("shell did not follow the installation")
	}
}

func TestDiagnoseRefusesAmbiguousOrUntrustedApps(t *testing.T) {
	w := start(t)
	path := plan.QuadletsDir + "/2000/sso.container"
	w.state.PutFile(path, 0o644, 0, 0, nil)
	for _, cmd := range []string{"status", "logs", "shell"} {
		if _, stderr, status := w.hive(cmd, "--app", "sso"); status != 1 || !strings.Contains(stderr, "installed in both") {
			t.Errorf("%s with two installations: status %d, stderr %q", cmd, status, stderr)
		}
	}
	w.state.Remove(path)
	dir := plan.QuadletsDir + "/2001"
	path = dir + "/sso.container"
	for _, change := range []func(){
		func() { w.state.PutLink(path, "/some/other/file") },
		func() { w.state.PutFile(path, 0o666, 0, 0, nil) },
		func() { w.state.PutFile(path, 0o644, ssoID, ssoID, nil) },
		func() { w.state.PutFile(path, 0o644, 0, 0, nil); w.state.PutDir(dir, 0o777, 0, 0) },
	} {
		change()
		if _, stderr, status := w.hive("shell", "--app", "sso", "--", "id"); status != 1 || !strings.Contains(stderr, "no app sso installed") {
			t.Errorf("untrusted installation: status %d, stderr %q", status, stderr)
		}
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("asked in a zone after refusal: %q", ran)
	}
}

func TestPendingProxyBlocksRouteEvidence(t *testing.T) {
	w := startPrivate(t, privateConfig)
	w.state.PutFile(plan.CaddyPending, 0600, 0, 0, []byte(plan.CaddyInstalling))
	if msg := w.server.proxyProblem(w.desired.Proxy, "notes"); !strings.Contains(msg, "Cannot confirm the last Caddy reload") {
		t.Fatal(msg)
	}
	for _, args := range [][]string{{"check"}, {"apply", "--dry-run", "--app", "notes"}, {"apply", "--app", "notes", "--refresh"}} {
		out, stderr, code := w.hive(args...)
		if code != 1 {
			t.Fatalf("%v: %d %s %s", args, code, out, stderr)
		}
	}
	if out, stderr, code := w.hive("apply", "--all"); code != 0 || !strings.Contains(out, "unconfirmed reload") {
		t.Fatal(code, out, stderr)
	}
	if msg := w.server.proxyProblem(w.desired.Proxy, "notes"); msg != "" {
		t.Fatal(msg)
	}
}
