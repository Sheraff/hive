package service

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

func TestHistory(t *testing.T) {
	var journal bytes.Buffer
	s := Server{Now: func() time.Time { return time.Unix(100, 0) }, Log: log.New(&journal, "", 0)}
	seen := look.App{State: look.Running, Health: "healthy", ImageID: strings.Repeat("a", 64), Container: &look.Container{State: "running", Labels: map[string]string{"org.opencontainers.image.revision": "arbitrary\nlabel"}}}
	result := recovery.Result{Record: recovery.Record{Key: recovery.Key{Zone: "test", App: "web"}}, Outcome: recovery.Restored}
	s.recordRelease(result, seen, time.Unix(98, 0))
	raw := journal.String()
	if strings.Contains(raw, "arbitrary") || strings.Contains(raw, "db") || strings.Count(raw, "\n") != 1 {
		t.Fatal(raw)
	}
	s.ReadHistory = func(prefix string, n int) (string, error) {
		if prefix != historyPrefix("web") || n != 3 {
			t.Fatal(prefix, n)
		}
		return "junk\n" + prefix + "{broken\n" + strings.Replace(raw, `"app":"web"`, `"app":"other"`, 1) + raw, nil
	}
	w := httptest.NewRecorder()
	s.history(w, httptest.NewRequest("GET", "/v1/history?app=web&lines=3", nil))
	var entries []look.Deployment
	if err := json.Unmarshal(w.Body.Bytes(), &entries); err != nil || len(entries) != 1 || entries[0].Outcome != "rolled_back" || entries[0].DurationMS != 2000 || entries[0].State != "running" || entries[0].ImageID != seen.ImageID {
		t.Error(err, w.Body.String())
	}
	for _, q := range []string{"app=.*", "app=web&lines=-1", "app=web&lines=101", "app=web&lines=x"} {
		w = httptest.NewRecorder()
		s.history(w, httptest.NewRequest("GET", "/v1/history?"+q, nil))
		if w.Code != 400 {
			t.Errorf("%s: %d", q, w.Code)
		}
	}
}

// /v1/history returns an array. The CLI wraps it in its usual result
// object, even when the journal has no entries for this app.
func TestHistoryCLI(t *testing.T) {
	w := start(t)
	for _, raw := range []string{"", historyPrefix("sso") + `{"time":"2026-12-10T00:36:40Z","app":"sso","outcome":"updated"}`} {
		w.set(func(s *Server) {
			s.ReadHistory = func(prefix string, limit int) (string, error) {
				if prefix != historyPrefix("sso") || limit != 3 {
					t.Errorf("history query %q, limit %d", prefix, limit)
				}
				return raw, nil
			}
		})
		out, diag, code := w.hive("history", "--app", "sso", "-n", "3", "--json")
		var result struct {
			OK           bool
			App, Outcome string
			Entries      []look.Deployment
		}
		if code != 0 || diag != "" || json.Unmarshal([]byte(out), &result) != nil ||
			!result.OK || result.App != "sso" || result.Outcome != "completed" || result.Entries == nil {
			t.Fatalf("history: %d %q %q", code, out, diag)
		}
		if raw == "" {
			if len(result.Entries) != 0 {
				t.Fatal(out)
			}
		} else if len(result.Entries) != 1 || result.Entries[0].App != "sso" || result.Entries[0].Outcome != "updated" {
			t.Fatal(out)
		}
	}
}

func TestGuardedHistoryIdentity(t *testing.T) {
	good, bad := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	app := recovery.Key{Zone: "test", App: "web"}
	for _, tc := range []struct{ outcome, attempted, verified string }{
		{recovery.Restored, bad, good},
		{recovery.Promoted, good, good},
		{recovery.Reverted, good, good},
		{recovery.Recovered, "", good},
		{recovery.Failed, "", ""},
	} {
		var journal bytes.Buffer
		s := Server{Now: func() time.Time { return time.Unix(100, 0) }, Log: log.New(&journal, "", 0)}
		r := recovery.Result{Outcome: tc.outcome, AttemptedDigest: tc.attempted, Record: recovery.Record{Key: app, Current: "verified", CurrentDigest: good}}
		if tc.outcome == recovery.Failed {
			r.Pending = "unknown"
		}
		s.recordRelease(r, look.App{ImageID: "verified"}, time.Unix(98, 0))
		var d look.Deployment
		if err := json.Unmarshal([]byte(strings.TrimPrefix(journal.String(), historyPrefix("web"))), &d); err != nil || d.AttemptedDigest != tc.attempted || d.VerifiedDigest != tc.verified || d.ContainerRevision != "" || d.ImageID != "" {
			t.Errorf("%s: %v %s", tc.outcome, err, journal.String())
		}
	}
	// Even a malformed stored observation must not smuggle a journal line.
	var journal bytes.Buffer
	s := Server{Now: time.Now, Log: log.New(&journal, "", 0)}
	s.recordRelease(recovery.Result{Record: recovery.Record{Key: app}, AttemptedDigest: "not a digest\n"}, look.App{}, time.Now())
	if strings.Contains(journal.String(), "attemptedDigest") {
		t.Fatal(journal.String())
	}
}
