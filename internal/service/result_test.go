package service

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestOperationResult(t *testing.T) {
	w := start(t)
	check := func(code int, want string, args ...string) look.OperationResult {
		t.Helper()
		out, diag, status := w.hive(append(args, "--json")...)
		var r look.OperationResult
		if err := json.Unmarshal([]byte(out), &r); err != nil || status != code || r.OK == nil || *r.OK != (code == 0) || r.Outcome != want {
			t.Fatalf("%v: %s (%d) stderr=%q err=%v", args, out, status, diag, err)
		}
		return r
	}
	for _, health := range []string{"healthy", "starting", "", "unhealthy"} {
		a := up
		a.health = health
		if health == "" {
			a.health = "none" // fake status includes a container without a health check
		}
		w.zones.set("sso", a)
		code, want := 0, "restarted"
		if health == "unhealthy" {
			code, want = 1, "failed"
		}
		r := check(code, want, "restart", "--app", "sso")
		if r.State != "running" || r.Health != health {
			t.Fatalf("health %q after restart: %+v", health, r)
		}
	}
	w.zones.set("sso", up)
	check(1, "refused", "restart", "--app", "unknown")
	w = releaseWorld(t, "worker")
	check(0, "up_to_date", "release", "update", "--app", "demo-clock")
	check(0, "up_to_date", "release", "update", "--app", "worker")
	r := check(0, "completed", "release", "update", "--all")
	if len(r.Zones) != 2 || len(r.Zones[0].Apps) != 2 || r.Zones[1].Apps[1].Outcome != "manual" {
		t.Fatal(r)
	}
	w.zones.set("demo-clock", stopped_)
	check(1, "failed", "release", "update", "--all")
	w.grant("sso")
	w.caller.Store(ssoID)
	out, diag, code := w.hive("release", "update", "--signal", "--app", "demo-clock", "--json")
	var brief map[string]any
	if code != 1 || diag != "" || json.Unmarshal([]byte(out), &brief) != nil || len(brief) != 3 || brief["outcome"] != "failed" || brief["app"] != "demo-clock" || brief["ok"] != false {
		t.Fatal(out, diag, code)
	}
	out, diag, code = w.hive("release", "update", "--all", "--json")
	var denied look.OperationResult
	if code != 1 || json.Unmarshal([]byte(out), &denied) != nil || denied.OK == nil || *denied.OK || denied.Outcome != "refused" ||
		strings.Contains(out+diag, "demo-graph") {
		t.Fatal(out, diag, code)
	}
	check(1, "refused", "restart", "--app", "demo-clock")
}

func TestActiveUnitWithoutContainer(t *testing.T) {
	w := releaseWorld(t)
	w.zones.set("demo-clock", fakeApp{active: "active", sub: "running", result: "success"})
	run := func(command ...string) {
		t.Helper()
		args := append(command, "--app", "demo-clock", "--json")
		out, diag, code := w.hive(args...)
		var r look.OperationResult
		if code != 1 || json.Unmarshal([]byte(out), &r) != nil || r.OK == nil || *r.OK || r.Outcome != "failed" {
			t.Error(args, out, diag, code)
		}
	}
	run("release", "update")
	run("restart")
	w.grant("sso")
	w.caller.Store(ssoID)
	run("release", "update", "--signal")
}

func TestRestartHealthAndDiagnostics(t *testing.T) {
	w := start(t)
	a := up
	a.health = "starting"
	w.zones.set("sso", a)
	out, diag, code := w.hive("restart", "--app", "sso")
	if code != 0 || diag != "" || !strings.Contains(out, "The health check has not passed yet") || strings.Contains(out, "and healthy") {
		t.Fatal(out, diag, code)
	}

	// Native diagnostics and recent log output belong to the human report.
	w.zones.restart = func() (int, string) { return 1, "raw systemd message" }
	w.zones.journal = `{"MESSAGE":"journal entry","SYSLOG_IDENTIFIER":"systemd","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862999000000"}`
	out, diag, code = w.hive("restart", "--app", "sso", "--json")
	var r look.OperationResult
	if code != 1 || diag != "" || json.Unmarshal([]byte(out), &r) != nil || r.OK == nil || *r.OK || r.Outcome != "failed" || r.Error == "" || len(r.Next) != 2 ||
		strings.Contains(out, "raw systemd message") || strings.Contains(out, "journal entry") {
		t.Fatal(out, diag, code)
	}
	for _, step := range r.Next {
		if step.Purpose == "" || !strings.Contains(step.Command, "--app sso") {
			t.Errorf("unexpected next step %+v", step)
		}
	}
	w.zones.down[ssoID] = true
	out, diag, code = w.hive("restart", "--app", "sso", "--json")
	if code != 1 || diag != "" || json.Unmarshal([]byte(out), &r) != nil || r.Outcome != "refused" || !strings.Contains(r.Error, "No restart requested") ||
		len(r.Next) != 1 || r.Next[0].Command != "hive apply --app sso --dry-run" {
		t.Fatal(out, diag, code)
	}
}

func TestAutomaticCheckResults(t *testing.T) {
	w := releaseWorld(t, "worker")
	if _, message, status := w.hive("release", "hold", "--app", "demo-graph"); status != 0 {
		t.Fatal(message)
	}
	out, diag, code := w.hive("release", "update", "--all")
	if code != 0 || diag != "" {
		t.Fatal(out, diag, code)
	}
	testkit.Wants(t, "host update", out,
		"CHECKING   HOST   Automatic updates across all zones.",
		"CURRENT   shared/demo-clock   Already running the latest image.",
		"SKIPPED   shared/demo-graph   Automatic updates are paused.",
		"SKIPPED   sso/worker   Manual updates only.",
		"COMPLETED   HOST   Apps   0 updated, 2 current, 2 skipped.")
	w.zones.set("demo-clock", stopped_)
	out, diag, code = w.hive("release", "update", "--zone", "shared")
	if code != 1 || strings.Contains(out+diag, "sso/") {
		t.Fatal(out, diag, code)
	}
	testkit.Wants(t, "zone update", out, "CHECKING   Zone shared   Automatic updates in this zone only.", "SKIPPED   shared/demo-graph")
	testkit.Wants(t, "zone failure", diag, "FAILED   shared/demo-clock   The service is not active",
		"Check the installed files and container health.\n  hive diagnose --app demo-clock",
		"FAILED   Zone shared   Apps   0 updated, 0 current, 1 skipped, 0 restored, 1 failed.")
	out, diag, code = w.hive("release", "update", "--zone", "shared", "--json")
	var r look.OperationResult
	if code != 1 || diag != "" || json.Unmarshal([]byte(out), &r) != nil || r.OK == nil || *r.OK || r.Outcome != "failed" || r.Action != "update" ||
		r.Scope != "zone" || r.Zone != "shared" || r.Intent != "automatic_check" || len(r.Zones) != 1 || len(r.Zones[0].Apps) != 2 {
		t.Fatal(out, diag, code)
	}
	broken, paused := r.Zones[0].Apps[0], r.Zones[0].Apps[1]
	if broken.Outcome != "failed" || broken.Error == "" || len(broken.Next) != 1 || broken.Next[0].Command != "hive diagnose --app demo-clock" ||
		paused.Outcome != "held" || paused.Message == "" || paused.Error != "" {
		t.Fatal(out)
	}
}

func TestAutomaticCheckEmptyScope(t *testing.T) {
	for _, path := range []string{"zones/.gitkeep", "zones/empty/.gitkeep"} {
		dir := testkit.Config(t, map[string]string{"Caddyfile": askingConfig["Caddyfile"], path: ""})
		d := desired(t, dir)
		f, err := statetest.Converged(d)
		if err != nil {
			t.Fatal(err)
		}
		w := startIn(t, dir, f, d)
		out, diag, code := w.hive("release", "update", "--all")
		if code != 0 || diag != "" || len(w.zones.commands()) != 0 {
			t.Fatal(out, diag, code)
		}
		if len(d.Zones) == 0 {
			testkit.Wants(t, "empty machine", out, "COMPLETED   HOST   No zones declared.")
		} else {
			testkit.Wants(t, "empty zone", out, "SKIPPED   Zone empty   No apps declared.", "Zones skipped   1")
		}
		out, diag, code = w.hive("release", "update", "--all", "--json")
		var r look.OperationResult
		if code != 0 || diag != "" || json.Unmarshal([]byte(out), &r) != nil || r.OK == nil || !*r.OK || r.Outcome != "completed" ||
			r.Scope != "all" || r.Zone != "" || r.Intent != "automatic_check" || r.Zones == nil || len(r.Zones) != len(d.Zones) {
			t.Fatal(out, diag, code)
		}
		if len(r.Zones) > 0 && (r.Zones[0].Outcome != "skipped" || r.Zones[0].Reason == "" || r.Zones[0].Apps == nil) {
			t.Fatal(out)
		}
	}
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	out, diag, code := w.hive("release", "update", "--all")
	if code != 0 || diag != "" || len(w.zones.commands()) != 0 {
		t.Fatal(out, diag, code)
	}
	testkit.Wants(t, "not yet installed", out, "SKIPPED   Zone shared   The zone account does not exist yet.", "hive apply --zone shared --dry-run", "hive apply --zone sso --dry-run", "Zones skipped   2")
	if out, diag, code := w.hive("release", "update", "--zone", "shared"); code != 1 || !strings.Contains(diag, "hive apply --zone shared --dry-run") {
		t.Fatal(out, diag, code)
	}
}

func TestAutomaticCheckRecovery(t *testing.T) {
	r := recovery.Result{Outcome: recovery.Failed}
	r.App, r.Pending = "notes", "image"
	r.Error = "an earlier deployment has no confirmed outcome. " + r.Guidance()
	a := automaticResult(r.App, updateResult{release: r})
	if !strings.Contains(a.Error, "Recovery required") || strings.Contains(a.Error, "hive release restore") || len(a.Next) != 1 ||
		a.Next[0].Command != "hive release status --app notes" || a.Next[0].Purpose == "" {
		t.Fatal(a)
	}
	a = automaticResult("notes", updateResult{release: recovery.Result{Outcome: recovery.Restored}})
	if !strings.Contains(a.Message, "restored the verified image") || len(a.Next) != 1 || a.Next[0].Command != "hive logs --app notes -n 50" {
		t.Fatal(a)
	}
}

func TestUpdateTerminalOutcomes(t *testing.T) {
	var out, diag strings.Builder
	stdout := look.Terminal{Writer: &out, Width: 48, Color: true}
	stderr := look.Terminal{Writer: &diag, Width: 48, Color: true}
	restored := automaticResult("notes", updateResult{release: recovery.Result{Outcome: recovery.Restored}})
	r := look.OperationResult{Outcome: "failed", Zones: []look.ZoneResult{{Zone: "apps", Apps: []look.AppResult{restored}}}}
	r.PrintUpdates(stdout, stderr, "HOST")
	testkit.Wants(t, "failed automatic update", strings.Join(strings.Fields(diag.String()), " "), "31mRESTORED", "Startup failed.", "Next steps",
		"hive logs --app notes -n 50", "31mFAILED", "1 restored")
	if out.Len() != 0 || strings.Contains(diag.String(), "32m") {
		t.Fatal(out.String(), diag.String())
	}
	diag.Reset()
	r.Outcome = "completed"
	r.Zones[0].Apps = []look.AppResult{automaticResult("notes", updateResult{release: recovery.Result{Outcome: recovery.Held}})}
	r.PrintUpdates(stdout, stderr, "HOST")
	testkit.Wants(t, "paused", out.String(), "33mSKIPPED", "1 skipped")
	if diag.Len() != 0 || strings.Contains(out.String(), "32m") {
		t.Fatal(out.String(), diag.String())
	}
}

func TestRestartTerminalOutput(t *testing.T) {
	w := start(t)
	a := up
	a.health = "starting"
	w.zones.set("sso", a)
	var out strings.Builder
	term := look.Terminal{Writer: &out, Width: 45, Color: true}
	if code := <-w.hiveTo(term, "restart", "--app", "sso"); code != 0 || !strings.Contains(out.String(), "33mRESTARTED") {
		t.Fatal(code, out.String())
	}
	out.Reset()
	w.zones.restart = func() (int, string) { return 1, "raw systemd message" }
	w.zones.journal = `{"MESSAGE":"journal entry","SYSLOG_IDENTIFIER":"systemd","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862999000000"}`
	if code := <-w.hiveTo(term, "restart", "--app", "sso"); code != 1 {
		t.Fatal(code, out.String())
	}
	testkit.Wants(t, "restart failure", out.String(), "31mFAILED", "36msystemd output", "\n  raw systemd message\n",
		"36mRecent output", "journal entry\n", "36mNext steps", "hive logs --app sso -n 50")
}

func TestRestartAfterFailedProbe(t *testing.T) {
	now := look.App{Health: "healthy", Detail: &look.Detail{HealthCheck: &look.HealthCheck{Status: "healthy", FailingStreak: 1}}}
	var plain, term strings.Builder
	printRestarted(&plain, "apps/web", now, time.Second)
	printRestarted(look.Terminal{Writer: &term, Width: 100, Color: true}, "apps/web", now, time.Second)
	if plain.String() != "RESTARTED   apps/web   Running and healthy after 1s.\n" || strings.Contains(term.String(), "and healthy") {
		t.Fatal(plain.String(), term.String())
	}
	testkit.Wants(t, "restart with a failed probe", term.String(), "33mRESTARTED", "most recent health check failed")
}
