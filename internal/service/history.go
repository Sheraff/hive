package service

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
)

func historyPrefix(name string) string { return "hive-update-v1 " + name + " " }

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
	app := q.Get("app")
	if why := zone.NotAName("an app", app); why != "" {
		fail(w, http.StatusBadRequest, why)
		return
	}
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
	prefix := historyPrefix(app)
	raw, err := s.ReadHistory(prefix, limit)
	if err != nil {
		answer(w, err)
		return
	}
	entries := []look.Deployment{}
	for line := range strings.SplitSeq(raw, "\n") {
		text, ok := strings.CutPrefix(line, prefix)
		var d look.Deployment
		if !ok || json.Unmarshal([]byte(text), &d) != nil || d.App != app || d.Time.IsZero() {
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
