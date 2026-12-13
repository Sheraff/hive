package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

func TestHistoryInputs(t *testing.T) {
	for _, n := range []string{"0", "-1", "101", "abc"} {
		out, diag, code := runEnv(t, Env{}, "history", "--app", "web", "-n", n)
		if code != exitUsage || out != "" || !strings.Contains(diag, "1 to 100") {
			t.Fatalf("history -n %q returned %d, %q, %q", n, code, out, diag)
		}
	}
}

func TestHistoryRejectsUnrelatedResults(t *testing.T) {
	for _, body := range []string{
		"null",
		`[{"app":"other","time":"2026-12-11T00:00:00Z"}]`,
		`[{"app":"web","zone":"other"}]`,
	} {
		out, diag, code := runEnv(t, getReply(t, wire.History, 200, body), "history", "--app", "web", "--json")
		if code != exitRefused || diag != "" || !strings.Contains(out, "Unexpected deployment history") || strings.Contains(out, "other") {
			t.Fatal(code, out, diag)
		}
	}
}

func TestHistoryAfterRollback(t *testing.T) {
	var out, diag bytes.Buffer
	env := Env{Stdout: &out, Stderr: &diag}
	now := time.Date(2026, 12, 12, 12, 1, 0, 0, time.Local)
	entries := []look.Deployment{
		{Time: now, Zone: "apps", App: "web", Outcome: recovery.Restored, State: look.Running,
			AttemptedDigest: "sha256:" + strings.Repeat("a", 64), VerifiedDigest: "sha256:" + strings.Repeat("b", 64),
			ContainerRevision: strings.Repeat("c", 40), Health: "healthy", DurationMS: 2000},
		{Time: now.Add(-time.Hour), Zone: "apps", App: "web", Outcome: recovery.Failed, DurationMS: 5},
	}
	if code := historyResult(env, false, "app", "web", entries); code != exitDone || diag.Len() != 0 {
		t.Fatal(code, out.String(), diag.String())
	}
	testkit.Wants(t, "history", strings.Join(strings.Fields(out.String()), " "),
		"HISTORY web Newest first.", "2026-12-12 12:01:00 apps rolled back (tried aaaaaaaaaaaa) cccccccccccc running healthy 2s",
		"2026-12-12 11:01:00 apps failed - - - 5ms", "hive release status --app web")
	out.Reset()
	narrow := Env{Stdout: look.Terminal{Writer: &out, Width: 66}, Stderr: &diag}
	if code := historyResult(narrow, false, "app", "web", entries); code != exitDone || diag.Len() != 0 {
		t.Fatal(code, out.String(), diag.String())
	}
	testkit.Wants(t, "folded history", out.String(), "rolled back (tried aaaaaaaaaaaa)\n  REVISION cccccccccccc", "STATE running", "HEALTH healthy", "DURATION 2s", "DURATION 5ms")
	out.Reset()
	var result struct {
		Entries []look.Deployment
		Next    []suggestion
	}
	if code := historyResult(env, true, "app", "web", entries); code != exitDone || diag.Len() != 0 ||
		json.Unmarshal(out.Bytes(), &result) != nil || len(result.Entries) != 2 || result.Entries[0].Outcome != recovery.Restored ||
		result.Entries[0].AttemptedDigest != entries[0].AttemptedDigest || result.Entries[0].VerifiedDigest != entries[0].VerifiedDigest ||
		result.Entries[0].ContainerRevision != entries[0].ContainerRevision || len(result.Next) != 1 || result.Next[0] != inspectRelease("web") {
		t.Fatal(code, out.String(), diag.String())
	}
}

func TestHistorySuggestions(t *testing.T) {
	for _, tc := range []struct {
		entries []look.Deployment
		command string
	}{
		{nil, "hive status --app web"},
		{[]look.Deployment{{Outcome: recovery.Failed}}, "hive diagnose --app web"},
	} {
		var out, diag bytes.Buffer
		if code := historyResult(Env{Stdout: &out, Stderr: &diag}, false, "app", "web", tc.entries); code != exitDone || diag.Len() != 0 ||
			!strings.Contains(out.String(), ".\n  "+tc.command+"\n") {
			t.Fatal(code, out.String(), diag.String())
		}
	}
}
