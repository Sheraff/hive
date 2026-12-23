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

// Operations and applies share the stream's exit status. For an apply,
// also check the scope and safeguards against the original request.
type streamResult struct {
	look.OperationResult
	Target, Checks, Config, Preflight string
	Guard                             *reconcile.Guard
	Changed                           bool
	Refusals                          []string
	Changes                           []json.RawMessage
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
			return r.Outcome == "restarted" && r.State == look.Running && (r.Health == "" || r.Health == "healthy" || r.Health == "starting")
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
	zones, apps := map[string]bool{}, map[string]bool{}
	for _, z := range r.Zones {
		if !zone.ValidName(z.Zone) || zones[z.Zone] || z.Apps == nil ||
			z.Outcome == "" || z.Outcome != z.UpdateOutcome() {
			return false
		}
		zones[z.Zone] = true
		for _, a := range z.Apps {
			if !zone.ValidName(a.App) || apps[a.App] {
				return false
			}
			apps[a.App] = true
		}
	}
	return r.Outcome == r.UpdateOutcome() && ok == (r.Outcome == "completed")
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
