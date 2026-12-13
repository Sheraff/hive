package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

func releaseFixture() recovery.Result {
	current, previous := strings.Repeat("a", 64), strings.Repeat("b", 64)
	return recovery.Result{OK: true, Outcome: recovery.Status, Policy: recovery.Automatic, Record: recovery.Record{
		Key:     recovery.Key{Zone: "apps", App: "notes", UID: 2000, Source: "registry.example/notes:main"},
		Version: 1, Current: current, CurrentDigest: "sha256:" + current, Previous: previous, PreviousDigest: "sha256:" + previous,
	}}
}

func pendingFixture() recovery.Result {
	r := releaseFixture()
	r.Held, r.Pending, r.Attempt = true, strings.Repeat("c", 64), strings.Repeat("d", 32)
	r.Rejected = []recovery.Image{{ID: r.Pending, Digest: "sha256:" + r.Pending}}
	return r
}

func TestReleaseStatusChoices(t *testing.T) {
	saved, interrupted := releaseFixture(), pendingFixture()
	held, active, first, rollback, restore := saved, interrupted, interrupted, interrupted, interrupted
	held.Held, held.Rejected = true, interrupted.Rejected
	active.InProgress = true
	first.Current, first.CurrentDigest, first.Previous, first.PreviousDigest = "", "", "", ""
	rollback.RollingBack, rollback.Pending = true, saved.Previous
	rollback.Rejected = []recovery.Image{{ID: saved.Current, Digest: saved.CurrentDigest}}
	restore.Pending = saved.Current
	pin := saved
	pin.Policy, pin.Pinned, pin.PinImage = "", true, saved.Pin()
	const retry = "hive release retry --app notes --release-digest "
	const replace = "hive release replace --app notes"
	const restoreCmd = "hive release restore --app notes"
	for _, tt := range []struct {
		name, state string
		result      recovery.Result
		want, omit  []string
	}{
		{"verified", "settled", saved, []string{"Verified   " + saved.CurrentDigest, "Previous   " + saved.PreviousDigest, "hive status --app notes"}, []string{"is running.", restoreCmd, replace, retry}},
		{"held", "held", held, []string{"paused", "most recently rejected", retry + held.LastRejectedDigest()}, []string{restoreCmd, replace}},
		{"pending", "pending", interrupted, []string{"Recovery required", "data", "Restore    " + saved.CurrentDigest, restoreCmd, replace, "interrupted candidate", retry + interrupted.LastRejectedDigest()}, []string{"most recently rejected"}},
		{"in progress", "in_progress", active, []string{"Wait for it to finish"}, []string{restoreCmd, replace, retry, "Recovery required"}},
		{"first install", "pending", first, []string{"no verified image to restore", replace, retry + first.LastRejectedDigest()}, []string{restoreCmd}},
		{"interrupted rollback", "pending", rollback, []string{"Restore    " + saved.PreviousDigest, restoreCmd, replace}, []string{"Restore    " + saved.CurrentDigest, retry}},
		{"interrupted restore", "pending", restore, []string{restoreCmd, replace}, []string{retry}},
		{"pinned", "pinned", pin, []string{"PINNED", pin.PinImage, "hive release retire --help"}, []string{retry, "Automatic updates are enabled"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if !releaseAnswer(tt.result, "recovery", "notes") {
				t.Fatal("invalid fixture", tt.result)
			}
			d := describeRelease(tt.result, "status", "")
			if !d.OK || d.State != tt.state || d.Outcome != recovery.Status || d.Changed == nil || *d.Changed {
				t.Fatal(d)
			}
			var buf strings.Builder
			d.print(&buf)
			out := buf.String()
			testkit.Wants(t, "release status", out, append(tt.want, "   apps/notes   ")...)
			for _, unwanted := range tt.omit {
				if strings.Contains(out, unwanted) {
					t.Errorf("unexpected %q in %s", unwanted, out)
				}
			}
			for _, step := range d.Next {
				if step.Purpose == "" || !strings.Contains(out, step.Purpose+"\n  "+step.Command+"\n") {
					t.Errorf("command missing its purpose: %+v", step)
				}
			}
		})
	}
}

func TestReleaseZoneSelectors(t *testing.T) {
	for _, line := range []string{
		"status", "status apps", "status --all", "status --zone apps --app notes",
		"status --zone apps --zone second", "status --zone apps extra", "status --zone ../apps",
		"rollback --zone apps", "restore --zone apps", "replace --zone apps", "retire --zone apps",
		"resume --zone apps", "retry --zone apps", "hold --zone apps",
	} {
		args := append([]string{"release", "--json"}, strings.Fields(line)...)
		out, diag, code := runEnv(t, Env{}, args...)
		if code != exitUsage || diag != "" || !strings.Contains(out, "invalid_arguments") {
			t.Errorf("%s returned %d, %s %s", line, code, out, diag)
		}
	}
}

func TestReleaseZoneRefusesUnrelatedReplies(t *testing.T) {
	saved := releaseFixture()
	other, mismatched, invalid := saved, saved, saved
	other.Zone, other.App = "elsewhere", "hidden"
	mismatched.App, mismatched.UID = "hidden", saved.UID+1
	invalid.App, invalid.Outcome = "hidden", "unmanaged"
	for _, results := range [][]recovery.Result{
		nil, {}, {saved, other}, {saved, saved}, {saved, mismatched}, {invalid},
	} {
		body, err := json.Marshal(results)
		if err != nil {
			t.Fatal(err)
		}
		env := getReply(t, wire.Recovery, 200, string(body))
		out, diag, code := runEnv(t, env, "release", "status", "--zone", "apps", "--json")
		var got struct {
			OK                   bool
			Outcome, Scope, Zone string
			Changed              *bool
		}
		if code != exitRefused || diag != "" || json.Unmarshal([]byte(out), &got) != nil || got.OK ||
			got.Outcome != "unknown" || got.Scope != "zone" || got.Zone != "apps" || got.Changed == nil || *got.Changed ||
			strings.Contains(out, "hidden") || strings.Contains(out, saved.CurrentDigest) {
			t.Fatalf("%s returned %d, %s %s", body, code, out, diag)
		}
	}
}

func TestReleaseActionReports(t *testing.T) {
	r := releaseFixture()
	r.Held, r.Outcome = true, recovery.Reverted
	r.Rejected = []recovery.Image{{ID: r.Previous, Digest: r.PreviousDigest}}
	d := describeRelease(r, "rollback", r.CurrentDigest)
	var buf strings.Builder
	d.print(&buf)
	testkit.Wants(t, "rollback", buf.String(), "RESTORED   apps/notes", "paused", "skip the image you left", "did not undo writes", "hive wait --app notes --release-digest "+r.CurrentDigest)
	r.Outcome = recovery.Current
	buf.Reset()
	describeRelease(r, "rollback", r.CurrentDigest).print(&buf)
	testkit.Wants(t, "repeated rollback", buf.String(), "CURRENT", "No restart", "paused")
	r.OK, r.Outcome, r.AttemptedDigest = false, recovery.Rejected, r.PreviousDigest
	buf.Reset()
	describeRelease(r, "update", "").print(&buf)
	testkit.Wants(t, "rejected update", buf.String(), "SKIPPED", "No trial started", r.PreviousDigest, "hive release status --app notes")

	r = pendingFixture()
	r.OK, r.Outcome, r.AttemptedDigest = false, recovery.Failed, r.LastRejectedDigest()
	r.Error = "the service start could not be confirmed. " + r.Guidance()
	d = describeRelease(r, "update", "")
	buf.Reset()
	d.print(&buf)
	if d.Refused || d.Changed != nil || d.State != "pending" || strings.Contains(buf.String(), "no changes") {
		t.Fatalf("a started trial is not a preflight refusal: %s", buf.String())
	}
	testkit.Wants(t, "interrupted trial", buf.String(), "Recovery required", "changed data", "hive release status --app notes")
}

func TestReleaseResumeRefused(t *testing.T) {
	r := pendingFixture()
	r.OK, r.Outcome, r.Error = false, recovery.Failed, "an earlier deployment has no confirmed outcome. "+r.Guidance()
	socket := filepath.Join(t.TempDir(), "hive.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	s := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method != "POST" || req.URL.Path != wire.Recovery || req.URL.RawQuery != "action=resume&app=notes" {
			t.Errorf("unexpected request %s %s", req.Method, req.URL)
		}
		json.NewEncoder(w).Encode(r)
	})}
	go s.Serve(ln)
	defer s.Close()
	args := []string{"release", "resume", "--app", "notes"}
	env := Env{Socket: socket}
	out, diag, code := runEnv(t, env, args...)
	if code != exitRefused || out != "" || strings.Contains(diag, "FAILED") || strings.Contains(diag, "hive release retry") {
		t.Fatal(code, out, diag)
	}
	testkit.Wants(t, "resume refused", diag, "REFUSED   apps/notes", "paused", "made no changes", "hive release status --app notes", "hive status --app notes")
	out, diag, code = runEnv(t, env, append(args, "--json")...)
	var d releaseReport
	if code != exitRefused || diag != "" || json.Unmarshal([]byte(out), &d) != nil || d.OK || !d.Refused || d.Changed == nil || *d.Changed ||
		d.Outcome != r.Outcome || d.Action != "resume" || d.State != "pending" || d.RestoreDigest != r.CurrentDigest || d.PendingDigest != r.LastRejectedDigest() ||
		!d.Record.Equal(r.Record) || d.Error != r.Error || len(d.Next) != 2 {
		t.Fatalf("lost release or refusal information: %d %q %q", code, out, diag)
	}
}
