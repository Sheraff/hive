package cli

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// Read just the fields that confirm the request and its result. Forward the
// original document only after checking it against the final stream event.
type streamResult struct {
	OK                                *bool
	Outcome, App, Zone, State, Health string
	Action, Intent, Scope, Target     string
	Apps                              []struct{ App, Outcome, State, Health string }
	Zones                             []struct {
		Zone, Outcome, Error string
		Apps                 []struct{ App, Outcome string }
	}
	Guard *struct {
		Target, NewVolume, VolumeApp string
		NewVolumes                   []string
		Allowed, Refresh             bool
	}
	Checks, Config, Preflight string
	Changed                   bool
	Refusals                  []string
	Changes                   []json.RawMessage
}

func validStreamResult(path string, q url.Values, code int, data []byte) bool {
	var r streamResult
	if code != exitDone && code != exitRefused || json.Unmarshal(data, &r) != nil {
		return false
	}
	ok := code == exitDone
	// A preview reports refusals. The CLI supplies its ok and outcome.
	if r.OK == nil && path != wire.PreviewApply || r.OK != nil && *r.OK != ok {
		return false
	}
	if r.App != q.Get("app") {
		return false
	}
	switch path {
	case wire.RestartResult:
		if !zone.ValidName(r.Zone) || r.Zones != nil {
			return false
		}
		if q.Has("zone") {
			return r.Zone == q.Get("zone") && r.matchesZoneRestart(ok)
		}
		if r.Apps != nil {
			return false
		}
		if ok {
			return r.Outcome == "restarted" && r.State == look.Running && r.Health != "unhealthy"
		}
		return r.Outcome == "refused" || r.Outcome == "failed" || r.Outcome == "unknown"
	case wire.SignalResult:
		if r.Zone != "" || r.Zones != nil {
			return false
		}
		switch r.Outcome {
		case recovery.Promoted, recovery.Current:
			return ok
		case recovery.Held, recovery.Rejected, recovery.Restored, recovery.Skipped, recovery.Failed, "unmanaged", "busy":
			return !ok
		}
	case wire.UpdateZoneResult:
		return r.Scope == "zone" && zone.ValidName(q.Get("zone")) && r.matchesUpdate(q.Get("zone"), ok)
	case wire.UpdateAllResult:
		return r.Scope == "all" && r.matchesUpdate("", ok)
	case wire.Apply, wire.PreviewApply:
		return r.matchesApply(q, path == wire.PreviewApply, ok)
	}
	return false
}

func (r streamResult) matchesZoneRestart(ok bool) bool {
	if !ok && (r.Outcome == "refused" || r.Outcome == "unknown") {
		return len(r.Apps) == 0
	}
	if len(r.Apps) == 0 || ok && r.Outcome != "restarted" || !ok && r.Outcome != "failed" {
		return false
	}
	seen := map[string]bool{}
	for _, a := range r.Apps {
		if !zone.ValidName(a.App) || seen[a.App] {
			return false
		}
		seen[a.App] = true
		switch a.Outcome {
		case "restarted":
			if a.State != look.Running || a.Health != "" && a.Health != "healthy" {
				return false
			}
		case "failed", "unknown":
			if ok {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (r streamResult) matchesUpdate(selected string, ok bool) bool {
	if r.Action != "update" || r.Intent != "automatic_check" || r.Zone != selected || r.Zones == nil {
		return false
	}
	if selected != "" && (len(r.Zones) != 1 || r.Zones[0].Zone != selected) {
		return false
	}
	failed := false
	for _, z := range r.Zones {
		if !zone.ValidName(z.Zone) || z.Apps == nil {
			return false
		}
		want := "completed"
		if len(z.Apps) == 0 {
			want = "skipped"
		}
		if z.Error != "" {
			want = "failed"
		}
		for _, a := range z.Apps {
			if !zone.ValidName(a.App) {
				return false
			}
			switch a.Outcome {
			case recovery.Failed, recovery.Restored:
				want = "failed"
			case recovery.Promoted, recovery.Current, recovery.Held, recovery.Rejected, recovery.Skipped, "unmanaged":
			default:
				return false
			}
		}
		if z.Outcome != want {
			return false
		}
		failed = failed || want == "failed"
	}
	return ok && !failed && r.Outcome == "completed" || !ok && failed && r.Outcome == "failed"
}

func (r streamResult) matchesApply(q url.Values, preview, ok bool) bool {
	scope := q.Get("scope")
	want := reconcile.Request{Scope: scope}.Target()
	if r.Scope != want.Scope || r.Target != want.Target || r.Zone != "" || r.Zones != nil {
		return false
	}
	// A refusal before planning can lack a guard. A successful scoped
	// request must confirm all safeguards, including a fresh volume.
	refused := !ok && (preview || r.Outcome == "refused")
	if g := r.Guard; g != nil {
		volumes := g.NewVolumes
		if g.NewVolume != "" {
			if len(volumes) != 0 {
				return false
			}
			volumes = []string{g.NewVolume}
		}
		if scope == "" || g.Target != scope || g.Refresh != (q.Get("intent") == string(wire.ApplyRefresh)) ||
			!slices.Equal(volumes, q["new-volume"]) || !g.Allowed && !refused {
			return false
		}
		app, _, _ := strings.Cut(want.Target, "/")
		if len(volumes) == 0 {
			app = ""
		}
		if g.VolumeApp != app && !(refused && g.VolumeApp == "") {
			return false
		}
	} else if scope != "" && !refused {
		return false
	}
	if preview {
		if r.Changed || r.Refusals == nil || r.Changes == nil || ok != (len(r.Refusals) == 0) {
			return false
		}
		if !ok {
			return r.Outcome == "" || r.Outcome == "refused"
		}
		if r.Outcome != "" && r.Outcome != "preview" {
			return false
		}
		if folder := q.Get("config"); folder != "" {
			return r.Config == folder && r.Preflight == "skipped"
		}
		return r.Preflight == "passed"
	}
	switch r.Outcome {
	case "applied", "unchanged":
		// The files may match even when a final host check fails.
		return ok && r.Checks == "passed" || !ok && (r.Checks == "failed" || r.Checks == "unavailable")
	case "partial", "failed", "refused":
		return !ok
	}
	return false
}
