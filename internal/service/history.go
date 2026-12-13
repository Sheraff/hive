package service

import (
	"encoding/json"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

const historyTag = "hive-update-v1 "

func historyPrefix(name string) string { return historyTag + name + " " }

// Each journal route takes exactly one selector. The separate zone paths
// also let older services refuse these requests before reading the journal.
func journalTarget(w http.ResponseWriter, path string, q url.Values) bool {
	selector := "app"
	if path == wire.LogsZone || path == wire.HistoryZone {
		selector = "zone"
	}
	if !zone.ValidName(q.Get(selector)) {
		fail(w, http.StatusBadRequest, "Choose one valid "+selector+" name.")
		return false
	}
	logs := path == wire.Logs || path == wire.LogsZone
	for key, values := range q {
		allowed := key == selector || key == "lines" || logs && (key == "since" || key == "follow")
		if !allowed || len(values) != 1 || values[0] == "" || key == "follow" && values[0] != "1" {
			fail(w, http.StatusBadRequest, "Unknown, invalid or repeated journal option.")
			return false
		}
	}
	return true
}

var objectID = regexp.MustCompile("^(?:[0-9a-fA-F]{40}|[0-9a-fA-F]{64})$")

var manifestDigest = regexp.MustCompile("^sha256:[0-9a-f]{64}$")

// Keep only bounded build identities. An attempted digest is not evidence
// that the image was healthy. Never publish raw labels or app logs.
func (s *Server) recordRelease(r recovery.Result, a look.App, began time.Time) {
	now := s.Now().UTC()
	d := look.Deployment{Time: now, Zone: r.Zone, App: r.App, Outcome: r.Outcome, DurationMS: now.Sub(began).Milliseconds(), State: a.State, Health: a.Health}
	if manifestDigest.MatchString(r.AttemptedDigest) {
		d.AttemptedDigest = r.AttemptedDigest
	}
	if r.Pending == "" && manifestDigest.MatchString(r.CurrentDigest) && r.Current == a.ImageID {
		d.VerifiedDigest = r.CurrentDigest
	}
	if a.Container != nil && a.Container.State == "running" {
		if objectID.MatchString(a.ImageID) {
			d.ImageID = a.ImageID
		}
		if rev := a.Container.Labels["org.opencontainers.image.revision"]; objectID.MatchString(rev) {
			d.ContainerRevision = rev
		}
	}
	if data, err := json.Marshal(d); err == nil {
		s.Log.Printf("%s%s", historyPrefix(r.App), data)
	}
}

func (s *Server) history(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !journalTarget(w, r.URL.Path, q) {
		return
	}
	app, selected := q.Get("app"), q.Get("zone")
	limit, err := strconv.Atoi(q.Get("lines"))
	if !q.Has("lines") {
		limit, err = 20, nil
	}
	if err != nil || limit < 1 || limit > 100 {
		fail(w, http.StatusBadRequest, "history needs 1 to 100 entries")
		return
	}
	if s.ReadHistory == nil {
		fail(w, http.StatusServiceUnavailable, "The update journal is unavailable.")
		return
	}
	// Match the recorded zone before journalctl applies the limit. The
	// app may since have moved to another zone or been removed entirely.
	pattern := regexp.QuoteMeta(historyPrefix(app))
	if selected != "" {
		pattern = historyTag + `[a-z][a-z0-9-]* \{.*"zone":"` + regexp.QuoteMeta(selected) + `"`
	}
	raw, err := s.ReadHistory(pattern, limit)
	if err != nil {
		answer(w, err)
		return
	}
	entries := []look.Deployment{}
	for line := range strings.SplitSeq(raw, "\n") {
		record, ok := strings.CutPrefix(line, historyTag)
		name, text, _ := strings.Cut(record, " ")
		var d look.Deployment
		if !ok || !zone.ValidName(name) || json.Unmarshal([]byte(text), &d) != nil || d.App != name || d.Time.IsZero() {
			continue
		}
		if app != "" && d.App != app || selected != "" && d.Zone != selected {
			continue
		}
		entries = append(entries, d)
		if len(entries) == limit {
			break
		}
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(entries)
}
