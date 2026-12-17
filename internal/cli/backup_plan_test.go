package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/testkit"
)

// plannedDigest runs hive backup plan and returns what it says to expect.
func plannedDigest(t *testing.T, h *backupHost, args ...string) string {
	t.Helper()
	out, diag, code := runEnv(t, h.env, append([]string{"backup", "plan", "--json"}, args...)...)
	digest, _ := decode(t, out)["planSHA256"].(string)
	if code != exitDone || diag != "" || !sha256Hex.MatchString(digest) {
		t.Fatal(code, out, diag)
	}
	return digest
}

// prepares counts the runs of the generation function, the first step with
// any effect.
func (h *backupHost) prepares() *int {
	n := new(int)
	h.env.backup.prepare = func(_ context.Context, p backup.Plan, out string, _ bool, _ backup.Remote, _ func(backup.Plan) error) (backup.Result, error) {
		*n++
		r := generationResult(filepath.Join(out, "20261215T030000Z-0123abcd"))
		r.External = nil
		for _, s := range p.Stores {
			if s.External {
				r.External = append(r.External, s.ID)
			}
		}
		return r, nil
	}
	return n
}

// untouched fails if a refused prepare had any effect.
func untouched(t *testing.T, h *backupHost, prepares *int, output string) {
	t.Helper()
	if _, err := os.Lstat(output); *prepares != 0 || h.remote.captures.Load() != 0 || !os.IsNotExist(err) {
		t.Fatalf("a refused prepare ran: %d prepares, %d captures, output %v", *prepares, h.remote.captures.Load(), err)
	}
}

func TestGuardedSuggestionKeepsTheOutputPath(t *testing.T) {
	p := readyPlan(backup.Scope{Zone: "media"})
	if got, want := prepareCommand(p, "/backup/owner's files/$data", p.SHA256()),
		`hive backup prepare --zone media --allow-stop --output '/backup/owner'\''s files/$data' --expect-plan-sha256 `+p.SHA256(); got != want {
		t.Fatal(got)
	}
}

func TestBackupPlanDigest(t *testing.T) {
	h := newBackupHost(t)
	ran := h.prepares()
	digest := plannedDigest(t, h, "--zone", "media")
	if digest != plannedDigest(t, h, "--zone", "media") || digest == plannedDigest(t, h) {
		t.Fatal("the digest is not that of the plan and its scope")
	}
	if digest != readyPlan(backup.Scope{Zone: "media"}).SHA256() {
		t.Fatal("the CLI changed the digest")
	}
	if out, _, code := runEnv(t, h.env, "backup", "plan", "--zone", "media"); code != exitDone || !strings.Contains(out, digest) || !strings.Contains(out, "plan sha256") {
		t.Fatal(code, out)
	}

	output := filepath.Join(t.TempDir(), "exports")
	args := []string{"backup", "prepare", "--zone", "media", "--output", output, "--expect-plan-sha256", digest}
	// The digest is no consent to stop apps.
	if out, _, code := runEnv(t, h.env, append(args, "--json")...); code != exitRefused || !strings.Contains(out, "Add --allow-stop") ||
		!strings.Contains(out, "--allow-stop --output "+output+" --expect-plan-sha256 "+digest) {
		t.Fatal(code, out)
	}
	untouched(t, h, ran, output)
	args = append(args, "--allow-stop")
	builds := h.builds.Load()
	out, diag, code := runEnv(t, h.env, append(args, "--json")...)
	if r := decode(t, out); code != exitDone || diag != "" || r["outcome"] != "prepared" || r["planSHA256"] != digest || *ran != 1 {
		t.Fatal(code, out, diag)
	}
	if h.builds.Load() == builds {
		t.Fatal("prepare did not plan again")
	}
	if out, _, code = runEnv(t, h.env, args...); code != exitDone || !strings.Contains(out, digest) {
		t.Fatal(code, out)
	}
	// Optional: without it, the result still names the plan.
	out, _, code = runEnv(t, h.env, "backup", "prepare", "--zone", "media", "--allow-stop", "--output", output, "--json")
	if code != exitDone || decode(t, out)["planSHA256"] != digest {
		t.Fatal(code, out)
	}
}

func TestBackupPrepareExpectsThePlan(t *testing.T) {
	for name, change := range map[string]func(*backup.Plan){
		"container":     func(p *backup.Plan) { p.Apps[0].ContainerID = strings.Repeat("6", 64) },
		"start":         func(p *backup.Plan) { p.Apps[0].StartedAt++ },
		"image":         func(p *backup.Plan) { p.Apps[0].ImageID = syncImage },
		"configuration": func(p *backup.Plan) { p.ConfigSHA256 = strings.Repeat("0", 64) },
		"more stops":    func(p *backup.Plan) { p.Stops[0].Apps = []string{"notes", "search"} },
		"policy":        func(p *backup.Plan) { p.Stores[0].Policy = backup.PolicyFiles },
	} {
		t.Run(name, func(t *testing.T) {
			h := newBackupHost(t)
			ran := h.prepares()
			digest := plannedDigest(t, h, "--app", "notes")
			h.env.backup.build = h.plan(change)
			output := filepath.Join(t.TempDir(), "exports")
			// With or without consent, the change is reported first.
			for _, consent := range [][]string{nil, {"--allow-stop"}} {
				args := append([]string{"backup", "prepare", "--app", "notes", "--output", output, "--expect-plan-sha256=" + digest}, consent...)
				out, diag, code := runEnv(t, h.env, append(args, "--json")...)
				r := decode(t, out)
				if code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "refused" || r["code"] != "plan_changed" || r["phase"] != "plan" ||
					r["planSHA256"] != nil || !strings.Contains(out, "hive backup plan --app notes") || !strings.Contains(r["error"].(string), "Nothing was stopped") {
					t.Fatal(code, out, diag)
				}
				if _, diag, code = runEnv(t, h.env, args...); code != exitRefused || !strings.Contains(diag, "--expect-plan-sha256") {
					t.Fatal(code, diag)
				}
				untouched(t, h, ran, output)
			}
		})
	}
	// The digest of one target does not approve another.
	h := newBackupHost(t)
	ran := h.prepares()
	output := filepath.Join(t.TempDir(), "exports")
	out, _, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--output", output, "--expect-plan-sha256", plannedDigest(t, h, "--app", "notes"), "--json")
	if code != exitRefused || decode(t, out)["code"] != "plan_changed" {
		t.Fatal(code, out)
	}
	untouched(t, h, ran, output)
}

func TestExpectPlanUsage(t *testing.T) {
	h := newBackupHost(t)
	ran := h.prepares()
	digest := plannedDigest(t, h, "--app", "notes")
	requests := h.requests.Load()
	output := filepath.Join(t.TempDir(), "exports")
	for name, extra := range map[string][]string{
		"missing":       {"--expect-plan-sha256"},
		"before option": {"--expect-plan-sha256", "--allow-stop"},
		"empty":         {"--expect-plan-sha256="},
		"empty word":    {"--expect-plan-sha256", ""},
		"short":         {"--expect-plan-sha256", digest[:63]},
		"long":          {"--expect-plan-sha256", digest + "0"},
		"prefixed":      {"--expect-plan-sha256", "sha256:" + digest},
		"uppercase":     {"--expect-plan-sha256", strings.Repeat("A", 64)},
		"not hex":       {"--expect-plan-sha256", strings.Repeat("g", 64)},
		"newline":       {"--expect-plan-sha256", digest + "\n"},
		"spaces":        {"--expect-plan-sha256", " " + digest},
		"twice":         {"--expect-plan-sha256", digest, "--expect-plan-sha256", digest},
		"empty first":   {"--expect-plan-sha256=", "--expect-plan-sha256", digest},
	} {
		args := append([]string{"backup", "prepare", "--app", "notes", "--output", output}, extra...)
		if out, diag, code := runEnv(t, h.env, args...); code != exitUsage || out != "" || !strings.Contains(diag, "--expect-plan-sha256") {
			t.Errorf("%s: %d %q %q", name, code, out, diag)
		}
		out, diag, code := runEnv(t, h.env, append(args, "--json")...)
		if r := decode(t, out); code != exitUsage || diag != "" || r["outcome"] != "usage" || r["code"] != "invalid_arguments" {
			t.Errorf("%s --json: %d %q %q", name, code, out, diag)
		}
	}
	for _, line := range []string{"backup plan", "backup verify --input dir", "backup restore --input dir --receipt r"} {
		if _, _, code := runEnv(t, h.env, append(strings.Fields(line), "--expect-plan-sha256", digest)...); code != exitUsage {
			t.Errorf("%s takes the option: %d", line, code)
		}
	}
	if h.requests.Load() != requests {
		t.Error("a usage error asked the service")
	}
	untouched(t, h, ran, output)
}

func refusedBy(code, zone, app string) func(*backup.Plan) {
	return func(p *backup.Plan) {
		p.Problems = []string{"Not ready."}
		p.Failure = &backup.Failure{Code: code, Phase: backup.PhasePlan, Zone: zone, App: app}
	}
}

func TestBackupReadinessRefusal(t *testing.T) {
	h := newBackupHost(t)
	ran := h.prepares()
	digest := plannedDigest(t, h, "--zone", "media")
	h.env.backup.build = h.plan(refusedBy(backup.CodeAppUnhealthy, "media", "notes"))
	output := filepath.Join(t.TempDir(), "exports")
	for verb, args := range map[string][]string{
		"plan":    {"backup", "plan", "--zone", "media"},
		"prepare": {"backup", "prepare", "--zone", "media", "--allow-stop", "--output", output, "--expect-plan-sha256", digest},
	} {
		builds := h.builds.Load()
		out, diag, code := runEnv(t, h.env, append(args, "--json")...)
		r := decode(t, out)
		if code != exitRefused || diag != "" || r["outcome"] != "refused" || r["code"] != "app_unhealthy" || r["phase"] != "plan" ||
			r["zone"] != "media" || r["app"] != "notes" || r["planSHA256"] != nil || len(r["problems"].([]any)) != 1 {
			t.Fatal(verb, code, out, diag)
		}
		next := r["next"].([]any)
		if next[0].(map[string]any)["command"] != "hive status --app notes" || next[1].(map[string]any)["command"] != "hive backup plan --zone media" {
			t.Fatal(verb, out)
		}
		// A fact is not read again in the hope of another one.
		if h.builds.Load() != builds+1 {
			t.Fatalf("%s: %d readings", verb, h.builds.Load()-builds)
		}
		out, diag, code = runEnv(t, h.env, args...)
		testkit.Wants(t, verb, out+diag, "Not ready.", "hive status --app notes")
		if code != exitRefused || strings.Contains(out+diag, "plan sha256") {
			t.Fatal(verb, code, out, diag)
		}
	}
	untouched(t, h, ran, output)
}

func TestBackupReadsAnInconclusivePlanAgain(t *testing.T) {
	h := newBackupHost(t)
	h.env.backup.settle = time.Millisecond
	output := filepath.Join(t.TempDir(), "exports")
	commands := map[string][]string{
		"plan":    {"backup", "plan", "--zone", "media", "--json"},
		"prepare": {"backup", "prepare", "--zone", "media", "--allow-stop", "--output", output, "--json"},
	}
	unread := refusedBy(backup.CodeObservationFailed, "media", "")
	for verb, args := range commands {
		for name, tc := range map[string]struct {
			second func(*backup.Plan)
			code   int
			want   any
		}{
			"settled":      {func(*backup.Plan) {}, exitDone, nil},
			"still unread": {unread, exitRefused, "observation_failed"},
			"unhealthy":    {refusedBy(backup.CodeAppUnhealthy, "media", "notes"), exitRefused, "app_unhealthy"},
		} {
			t.Run(verb+" "+name, func(t *testing.T) {
				ran := h.prepares()
				first, requests := h.builds.Load()+1, h.requests.Load()
				h.env.backup.build = h.plan(func(p *backup.Plan) {
					if h.builds.Load() == first {
						unread(p)
					} else {
						tc.second(p)
					}
				})
				out, diag, code := runEnv(t, h.env, args...)
				if r := decode(t, out); code != tc.code || diag != "" || r["code"] != tc.want {
					t.Fatal(code, out, diag)
				}
				// Once, and from fresh answers of the service.
				if builds := h.builds.Load() - first + 1; builds != 2 || h.requests.Load() != requests+4 {
					t.Fatalf("%d plans from %d requests", builds, h.requests.Load()-requests)
				}
				if code != exitDone {
					untouched(t, h, ran, output)
				}
			})
		}
	}

	// An interruption ends the pause.
	ctx, cancel := context.WithCancel(context.Background())
	h.env.backup.ctx, h.env.backup.settle = ctx, time.Hour
	h.env.backup.build = h.plan(func(p *backup.Plan) { unread(p); cancel() })
	ran, before := h.prepares(), h.builds.Load()
	out, _, code := runEnv(t, h.env, commands["prepare"]...)
	if r := decode(t, out); code != exitRefused || !strings.Contains(r["error"].(string), "Interrupted") || h.builds.Load() != before+1 {
		t.Fatal(code, out)
	}
	untouched(t, h, ran, output)
}

// The digest binds a run, not a generation: the plan that reaches the
// service and the manifest is as before.
func TestPlanDigestStaysOutOfThePlan(t *testing.T) {
	p := readyPlan(backup.Scope{})
	p.Failure = &backup.Failure{Code: backup.CodeAppStarting}
	data, err := json.Marshal(p)
	if err != nil || strings.Contains(string(data), "ailure") || strings.Contains(string(data), "planSHA256") || strings.Contains(string(data), "app_starting") {
		t.Fatal(err, string(data))
	}
}
