package service

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/wire"
)

func TestZoneHistory(t *testing.T) {
	w := start(t)
	line := func(zone, app string, second int64) string {
		var journal bytes.Buffer
		when := time.Unix(second, 0)
		s := Server{Now: func() time.Time { return when }, Log: log.New(&journal, "", 0)}
		s.recordRelease(recovery.Result{Record: recovery.Record{Key: recovery.Key{Zone: zone, App: app}}, Outcome: recovery.Failed}, look.App{}, when)
		return journal.String()
	}
	moved := line("shared", "sso", 4)
	current := line("shared", "demo-clock", 3)
	other := line("shared-two", "demo-clock", 5)
	w.set(func(s *Server) {
		s.ReadHistory = func(pattern string, limit int) (string, error) {
			match := regexp.MustCompile("^" + pattern).MatchString
			if limit != 2 || !match(moved) || !match(current) || match(other) || match("other "+current) {
				t.Errorf("history query %q, limit %d", pattern, limit)
			}
			// Recheck the journal response as well as filtering at source.
			return other + strings.Replace(moved, "sso ", "forged ", 1) + moved + current + line("shared", "older", 2), nil
		}
	})
	out, diag, code := w.hive("history", "--zone", "shared", "-n2", "--json")
	var got struct {
		OK        bool
		Zone, App string
		Entries   []look.Deployment
	}
	if code != 0 || diag != "" || json.Unmarshal([]byte(out), &got) != nil || !got.OK || got.Zone != "shared" ||
		got.App != "" || len(got.Entries) != 2 || got.Entries[0].App != "sso" || got.Entries[1].App != "demo-clock" ||
		strings.Contains(out, "--app") || strings.Contains(out, "shared-two") {
		t.Fatal(code, out, diag)
	}
	out, diag, code = w.hive("history", "--zone", "shared", "-n2")
	text := strings.Join(strings.Fields(out), " ")
	if code != 0 || diag != "" || !strings.Contains(text, "HISTORY zone shared") ||
		!strings.Contains(text, "LOCAL TIME APP RESULT") || !strings.Contains(text, "00:00:04 sso failed") ||
		!strings.Contains(text, "00:00:03 demo-clock failed") || !strings.Contains(text, "hive status --zone shared") {
		t.Fatal(code, out, diag)
	}
}

func TestZoneJournalSelectorsAndRights(t *testing.T) {
	w := start(t)
	w.set(func(s *Server) {
		s.ReadHistory = func(string, int) (string, error) {
			t.Error("refused request read the update journal")
			return "", nil
		}
	})
	for _, path := range []string{wire.HistoryZone, wire.LogsZone} {
		for _, query := range []string{"", "zone=", "zone=.*", "app=sso", "app=&zone=shared", "zone=shared&zone=sso", "zone=shared&all=1", "zone=shared&lines=-1"} {
			w.dial().send(get(path + "?" + query)).head(400)
		}
	}
	for _, path := range []string{wire.History, wire.Logs} {
		w.dial().send(get(path + "?app=sso&zone=shared")).head(400)
	}
	for _, uid := range []int{otherID, sharedID} {
		w.caller.Store(int64(uid))
		for _, path := range []string{wire.HistoryZone, wire.LogsZone} {
			w.dial().send(get(path + "?zone=shared")).head(403)
		}
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Fatal(ran)
	}
}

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
