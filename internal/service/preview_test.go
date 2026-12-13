package service

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/wire"
)

func TestApplyPreview(t *testing.T) {
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	run := func(code int, flight string, more ...string) string {
		t.Helper()
		out, stderr, got := w.hive(append([]string{"apply", "--all", "--dry-run", "--json"}, more...)...)
		var doc struct {
			Preflight       string
			Changes         []map[string]any
			Notes, Refusals []string
			Next            []struct{ Purpose, Command string }
		}
		if err := json.Unmarshal([]byte(out), &doc); err != nil || got != code || stderr != "" || doc.Preflight != flight || doc.Changes == nil || doc.Notes == nil || doc.Refusals == nil {
			t.Fatalf("status %d: %s %s: %v", got, stderr, out, err)
		}
		if (code == 0) != (len(doc.Refusals) == 0) || (code != 0 && len(doc.Changes) != 0) {
			t.Fatalf("ambiguous preview: %s", out)
		}
		if flight == "passed" && len(doc.Changes) > 0 {
			if len(doc.Next) != 1 || doc.Next[0].Purpose == "" || doc.Next[0].Command != "hive apply --all" {
				t.Fatalf("missing reviewed apply command: %s", out)
			}
		} else if len(doc.Next) != 0 {
			t.Fatalf("offered to apply an unchecked plan: %s", out)
		}
		for _, change := range doc.Changes {
			for key := range change {
				switch key {
				case "kind", "scope", "zone", "text":
				default:
					t.Fatalf("unexpected field %q", key)
				}
			}
		}
		return out
	}
	out := run(0, "passed")
	if !strings.Contains(out, "create-user") || !strings.Contains(out, "shared") || !w.changer.Options.Preview || w.changer.Checked != 1 {
		t.Errorf("missing native preflight or changes: %s", out)
	}
	w.changer.Refusals = []string{"invalid Quadlet"}
	if out = run(1, "failed"); !strings.Contains(out, "invalid Quadlet") {
		t.Error(out)
	}
	if _, stderr, status := w.hive("apply", "--all", "--dry-run"); status != 1 || !strings.Contains(stderr, "invalid Quadlet") {
		t.Fatal(status, stderr)
	}
	run(0, "skipped", "--config", fixture)
	run(1, "blocked", "--config", t.TempDir()+"/missing")
	if _, _, code := w.hive("apply", "--all", "--json", "--config", fixture); code != 2 {
		t.Error("accepted alternate config for a real apply")
	}
	if w.changer.Checked != 3 || len(w.changer.Done) != 0 {
		t.Errorf("%d checks, %d writes", w.changer.Checked, len(w.changer.Done))
	}
}

func TestApplyJSONRefusal(t *testing.T) {
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	w.changer.Refusals = []string{"invalid Quadlet"}
	out, diag, status := w.hive("apply", "--all", "--json")
	var result struct {
		OK              bool
		Outcome, Checks string
		Made, Planned   int
	}
	if status != 1 || json.Unmarshal([]byte(out), &result) != nil || result.OK || result.Outcome != "refused" || result.Made != 0 || result.Planned == 0 || result.Checks != "skipped" || !strings.Contains(diag, "invalid Quadlet") || len(w.changer.Done) != 0 {
		t.Fatal(status, out, diag)
	}
}

func TestScopedApply(t *testing.T) {
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	for _, dry := range []bool{true, false} {
		args := []string{"apply", "--app", "demo-clock", "--json"}
		if dry {
			args = append(args, "--dry-run")
		}
		out, diag, code := w.hive(args...)
		var r struct {
			Scope, Target, Outcome, Code string
			Next                         []struct{ Purpose, Command string }
			Guard                        struct {
				Allowed bool
				Target  string
			}
			Changes []struct{ Effect string }
		}
		if code != 1 || json.Unmarshal([]byte(out), &r) != nil || r.Guard.Allowed || r.Guard.Target != "demo-clock" || len(w.changer.Done) != 0 {
			t.Fatal(out, diag, code)
		}
		if r.Outcome != "refused" || r.Scope != "app" || r.Target != "demo-clock" ||
			len(r.Next) != 1 || r.Next[0].Purpose == "" || r.Next[0].Command != "hive apply --app demo-clock --dry-run" ||
			r.Code != "outside_target" {
			t.Fatal(out)
		}
		if dry && (!strings.Contains(out, `"effect": "outside"`) || !strings.Contains(out, `"effect": "target"`)) {
			t.Fatal(out)
		}
	}
	w.usageError("--app needs a value", "apply", "--app=")
	w.usageError("--app was given twice", "apply", "--app", "a", "--app", "b")
	w.usageError("Invalid --app name", "apply", "--app=../app")
	w.usageError("Invalid --app name", "apply", "--app", "group:apps", "--refresh")
	w.usageError("Choose exactly one target", "apply", "--refresh")
	w.usageError("Choose exactly one target", "apply", "--require-new-volume", "data")
	w.usageError("--require-new-volume needs --app", "apply", "--all", "--require-new-volume", "data")
	w.usageError("--share needs APP/NAME", "apply", "--share", "demo-clock/", "--require-new-volume", "data")
	w.usageError("--require-new-volume needs one", "apply", "--app", "demo-clock", "--require-new-volume", "../data")
	w.usageError("--require-new-volume was given twice", "apply", "--app", "demo-clock", "--require-new-volume", "v", "--require-new-volume", "v")
	w.usageError("--refresh was given twice", "apply", "--app", "demo-clock", "--refresh", "--refresh")
	w.usageError("--refresh takes no value", "apply", "--app", "demo-clock", "--refresh=false")
	for _, args := range [][]string{
		{"--all", "--refresh"},
		{"--share", "demo-clock/data", "--refresh"},
		{"--app", "demo-clock", "--refresh", "--config", fixture, "--dry-run"},
		{"--app", "demo-clock", "--refresh", "--require-new-volume", "data"},
		{"--app", "demo-clock", "--refresh", "--no-dns-check"},
	} {
		w.usageError("hive apply --app APP --refresh", append([]string{"apply"}, args...)...)
	}
	if len(w.changer.Done) > 0 {
		t.Fatal("guard wrote changes")
	}
}

func TestRefreshApply(t *testing.T) {
	w := start(t)
	goodVerdicts(w.zones, w.desired)
	out, diag, status := w.hive("apply", "--app", "demo-clock", "--dry-run")
	if status != 0 || !strings.Contains(out, "--refresh") {
		t.Fatal(out, diag, status)
	}
	args := []string{"apply", "--app", "demo-clock", "--refresh"}
	out, diag, status = w.hive(append(args, "--dry-run")...)
	if status != 0 || !strings.Contains(out, "[shared-reload]") || !strings.Contains(out, "[target]") || !strings.Contains(out, "hive apply --app demo-clock --refresh\n") || !w.changer.Options.Preview || len(w.changer.Done) != 0 {
		t.Fatal(out, diag, status)
	}
	w.changer.Refusals = []string{"invalid Quadlet"}
	out, diag, status = w.hive(args...)
	if status != 1 || !strings.Contains(diag, "invalid Quadlet") || w.changer.Options.Preview || len(w.changer.Done) != 0 {
		t.Fatal(out, diag, status)
	}
	w.changer.Refusals = nil
	out, diag, status = w.hive(args...)
	done := w.changer.Done
	if status != 0 || len(done) != 2 || !strings.Contains(done[0], "systemd") || !strings.Contains(done[1], "demo-clock.service") {
		t.Fatal(out, diag, status, done)
	}
}

// Incomplete guard options must never widen the scope.
func TestApplyIntent(t *testing.T) {
	w := start(t)
	for _, path := range []string{wire.Apply, wire.PreviewApply} {
		for _, query := range []string{
			"", "scope=sso", "json=1", "intent=", "intent=ALL", "intent=all&intent=all",
			"intent=all&%69ntent=scoped", "intent=all&scope=sso", "intent=all&new-volume=v",
			"intent=all&dryrun=1", "intent=all&dry-run=1", "intent=all&dry-run=1&dry-run=0",
			"intent=all&config=", "intent=all&config=/a&config=/b", "intent=all&config=relative",
			"intent=all&config=/bad%00path", "intent=all&scop=other", "intent=all&scope=%zz",
			"intent=all&scope=x;y", "intent=all&json=0", "intent=all&json=1&json=1",
			"intent=all&no-dns-check=0", "intent=all&no-dns-check=1&no-dns-check=1",
			"intent=scoped", "intent=scoped&scope=", "intent=scoped&scope=sso&scope=sso",
			"intent=scoped&scope=zone:", "intent=scoped&scope=zone:sso/other", "intent=scoped&scope=zone:zone:sso",
			"intent=scoped&scope=zone:sso&scope=sso", "intent=all&scope=zone:sso",
			"intent=fresh&scope=zone:sso&new-volume=v", "intent=refresh&scope=zone:sso",
			"intent=scoped&scope=sso&dryrun=1", "intent=scoped&scope=sso&refresh=1",
			"intent=scoped&scope=sso&require-new-volume=v", "intent=scoped&scope=sso&new-volume=v",
			"intent=fresh&new-volume=v", "intent=fresh&scope=sso", "intent=fresh&scope=sso&new-volume=",
			"intent=fresh&scope=sso&new-volume=bad:name", "intent=fresh&scope=sso&new-volume=v&new-volume=v",
			"intent=fresh&scope=sso&new-volume=v&new-volume=", "intent=fresh&scope=sso&new-volume=v&new-volume=bad:name",
			"intent=scoped&scope=sso&new-volume=v&new-volume=other",
			"intent=fresh&scope=share:sso/&new-volume=v", "intent=fresh&scope=sso&new-volume=v&dry-run=true",
			"intent=refresh", "intent=refresh&scope=group:apps", "intent=refresh&scope=share:sso/data",
			"intent=refresh&scope=sso&scope=sso", "intent=refresh&scope=sso&config=/tmp/draft",
			"intent=refresh&scope=sso&no-dns-check=1", "intent=refresh&scope=sso&new-volume=v",
			"intent=refresh&scope=sso&dryrun=1", "intent=refresh&scope=sso&dry-run=0",
		} {
			w.dial().send(post(path + "?" + query)).head(400)
		}
	}
	w.dial().send(post(wire.Apply + "?intent=scoped&scope=sso&config=/tmp/draft")).head(400)
	w.dial().send(post(wire.PreviewApply + "?intent=all&no-dns-check=1")).head(400)
	for _, path := range []string{"/v1/apply", "/v1/apply?dry-run=1", "/v1/apply/result",
		"/v1/apply/scoped?scope=sso", "/v1/apply/fresh?scope=sso&new-volume=v", "/v1/apply/refresh?scope=sso"} {
		w.dial().send(post(path)).head(404)
	}
	w.grant("sso")
	w.caller.Store(ssoID)
	for _, path := range []string{wire.Apply, wire.PreviewApply} {
		w.dial().send(post(path + "?intent=all")).head(403)
	}
	if w.changer.Checked != 0 || len(w.changer.Done) != 0 || len(w.zones.commands()) != 0 {
		t.Fatal("invalid request reached the machine")
	}
}

func TestFreshApplyIntent(t *testing.T) {
	w := start(t)
	for _, preview := range []bool{false, true} {
		args := []string{"apply", "--json", "--app", "demo-clock", "--require-new-volume", "undeclared"}
		if preview {
			args = append(args, "--dry-run")
		}
		out, diag, code := w.hive(args...)
		if code != 1 || !json.Valid([]byte(out)) || !strings.Contains(out+diag, "must declare named volume undeclared") || len(w.changer.Done) != 0 {
			t.Fatal(args, out, diag, code)
		}
	}
}
