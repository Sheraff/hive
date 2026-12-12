package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// How long a command that waits for an app may take: a start waits for the
// health check.
const longTimeout = 20 * time.Minute

const updateLimit = 20 * time.Minute

// askLong runs a command in a zone that may take long, and returns what it
// printed, as far as the service reads (askFor).
func (s *Server) askLong(ctx context.Context, uid int, command ...string) (stdout, stderr string, status int, err error) {
	return s.askFor(ctx, longTimeout, uid, false, command...)
}

// Only a deployment signal uses the receiver endpoints. Owner sweeps
// have separate paths so an older server cannot widen a request.
func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	switch r.URL.Path {
	case wire.Update, wire.UpdateResult, wire.Signal, wire.SignalResult:
		if len(q) != 1 || len(q["app"]) != 1 || !zone.ValidName(q.Get("app")) {
			fail(w, http.StatusBadRequest, "A deployment signal must name exactly one app.")
			return
		}
		s.signal(w, r, q.Get("app"))
	case wire.UpdateZone, wire.UpdateZoneResult:
		if len(q) != 1 || len(q["zone"]) != 1 || !zone.ValidName(q.Get("zone")) {
			fail(w, http.StatusBadRequest, "Choose exactly one zone.")
			return
		}
		s.updateZones(w, r, q.Get("zone"))
	default:
		if r.URL.RawQuery != "" || r.URL.ForceQuery {
			fail(w, http.StatusBadRequest, "The all-zones check accepts no target.")
			return
		}
		s.updateZones(w, r, "")
	}
}

// Signals have no owner privileges. Never disclose a sibling, image,
// systemd output, file path or other detail to a receiver.
func (s *Server) signal(w http.ResponseWriter, r *http.Request, name string) {
	_, z, a, err := s.ready(name)
	if err != nil {
		answer(w, briefly(name, err))
		return
	}
	if s.gate.busy() {
		fail(w, http.StatusConflict, busy)
		return
	}
	caller := peerOf(r).who(s)
	if caller.Kind != rights.Zone {
		fail(w, http.StatusBadRequest, "Use hive release update --app APP as the owner.")
		return
	}
	out := newStream(w)
	result := s.automatic(r.Context(), z, a, caller)
	contact := result.release
	if result.err != nil {
		contact = recovery.Result{Outcome: recovery.Failed}
		// Once headers have gone out, an apply taking priority over a
		// queued check must still be distinguishable from a failed trial.
		if issue, ok := errors.AsType[*problem](result.err); ok && issue.status == http.StatusConflict && issue.message == busy {
			contact.Outcome = "busy"
		}
	}
	if r.URL.Path == wire.UpdateResult || r.URL.Path == wire.SignalResult {
		out.result = &operationResult{App: name, Outcome: contact.Outcome}
	} else if contact.Outcome == "busy" {
		fmt.Fprintln(out.Err(), busy)
	} else {
		words := releaseWords(contact.Outcome)
		if r.URL.Path == wire.Update {
			// The deployed signal receiver interprets these prefixes.
			// Keep them on its stream until it adopts structured results.
			switch contact.Outcome {
			case recovery.Current:
				words = "no newer image"
			case recovery.Restored:
				words = "rolled back, verified image restored"
			}
		}
		fmt.Fprintf(out.Out(), "%s: %s\n", name, words)
	}
	if contact.OK {
		out.Exit(0)
	} else {
		out.Exit(1)
	}
}

// briefly is what a zone is told when the app it named cannot be updated:
// that there is no such app, or that it cannot be done now. The owner's
// answer names the config folder, lists the apps of the machine or the
// problems of the config; none of that is for a zone.
func briefly(name string, err error) error {
	p, ok := errors.AsType[*problem](err)
	switch {
	case ok && p.status == http.StatusBadRequest:
		return err // the name cannot be an app's: the rule for names
	case ok && p.status == http.StatusNotFound:
		return &problem{http.StatusNotFound, fmt.Sprintf("There is no app %s.", name)}
	}
	return &problem{http.StatusConflict, fmt.Sprintf("hive cannot update %s now. The owner of this machine sees why, with: hive apply --all --dry-run", name)}
}

// Each queued job represents a single automatic check. A disconnected
// caller can withdraw only while the job is waiting. The running job
// completes verification and, where appropriate, the fallback.
func (s *Server) automatic(ctx context.Context, z *plan.Zone, a *plan.App, caller rights.Caller) updateResult {
	if a.Policy != recovery.Automatic {
		outcome := recovery.Skipped
		if a.Policy == "" {
			outcome = "unmanaged"
		}
		return updateResult{release: recovery.Result{Outcome: outcome}}
	}
	run, leave := s.updates.join(z.UID, a.Name, func() updateResult {
		end, ok := s.gate.begin("the automatic check of " + a.Name)
		if !ok {
			return updateResult{err: &problem{http.StatusConflict, busy}}
		}
		defer end()
		if caller.Kind == rights.Zone {
			now := s.caller(caller.UID)
			if allowed, _ := rights.May(now, rights.Update, s.zoneRights()); !allowed || now != caller {
				return updateResult{err: &problem{http.StatusForbidden, "Deployment permission changed."}}
			}
		}
		// Reload under the gate. A delayed request cannot follow a move
		// to another zone or a new image source.
		_, live, app, err := s.ready(a.Name)
		if err != nil {
			return updateResult{err: err}
		}
		if live.UID != z.UID || live.Name != z.Name || app.ReleaseSource != a.ReleaseSource || app.Policy != recovery.Automatic {
			return updateResult{err: &problem{http.StatusConflict, "Update policy or source changed. Check the installed app."}}
		}
		return s.changeRelease(live, app, "automatic", "")
	})
	select {
	case <-run.done:
	case <-ctx.Done():
		if leave() {
			return updateResult{err: ctx.Err()}
		}
		<-run.done
	}
	return run.result
}

func (s *Server) updateZones(w http.ResponseWriter, r *http.Request, selected string) {
	m, err := s.load()
	if err != nil {
		answer(w, err)
		return
	}
	if s.gate.busy() {
		fail(w, http.StatusConflict, busy)
		return
	}
	targets := m.desired.Zones
	if selected != "" {
		i := slices.IndexFunc(targets, func(z plan.Zone) bool { return z.Name == selected })
		if i < 0 {
			fail(w, http.StatusNotFound, "No zone "+selected+". Find declared zones with hive list.")
			return
		}
		if !m.created[selected] {
			fail(w, http.StatusConflict, "Zone "+selected+" has no account yet. Preview the changes needed to create it with hive apply --all --dry-run.")
			return
		}
		targets = targets[i : i+1]
	}
	out := newStream(w)
	scope, label := "all", "HOST"
	if selected != "" {
		scope, label = "zone", "Zone "+selected
	}
	summary := operationResult{Action: "update", Intent: "automatic_check", Scope: scope, Zone: selected, Outcome: "completed", Zones: []zoneResult{}}
	if r.URL.Path == wire.UpdateAllResult || r.URL.Path == wire.UpdateZoneResult {
		out.result = &summary
	} else if selected != "" {
		fmt.Fprintf(out.Out(), "CHECKING   %s   Automatic updates in this zone only.\n", label)
	} else {
		fmt.Fprintln(out.Out(), "CHECKING   HOST   Automatic updates across all zones.")
	}
	results := make([][]updateResult, len(targets))
	cleanup := make([]error, len(targets))
	var zones sync.WaitGroup
	for i := range targets {
		z := &targets[i]
		if !m.created[z.Name] {
			continue
		}
		zones.Go(func() {
			for j := range z.Apps {
				if r.Context().Err() != nil {
					return
				}
				a := &z.Apps[j]
				results[i] = append(results[i], s.automatic(r.Context(), z, a, rights.Caller{}))
			}
			if selected == "" {
				cleanup[i] = s.collectImages(r.Context(), z, results[i])
			}
		})
	}
	zones.Wait()
	exit := 0
	for i, rs := range results {
		z := &targets[i]
		zr := zoneResult{Zone: z.Name, Outcome: "completed", Apps: []appResult{}}
		if len(rs) == 0 {
			zr.Outcome = "skipped"
			switch {
			case !m.created[z.Name]:
				zr.Reason = "The zone account does not exist yet."
				zr.Next = []look.Suggestion{{Purpose: "Preview the changes needed to create the zone.", Command: "hive apply --all --dry-run"}}
			case len(z.Apps) == 0:
				zr.Reason = "No apps declared."
			default:
				zr.Reason = "The request ended before checks began."
			}
		}
		for j, res := range rs {
			a := automaticResult(z.Apps[j].Name, res)
			zr.Apps = append(zr.Apps, a)
			if a.Outcome == recovery.Failed || a.Outcome == recovery.Restored {
				zr.Outcome, exit = "failed", 1
			}
		}
		if err := cleanup[i]; err != nil {
			zr.Error, zr.Outcome, exit = err.Error(), "failed", 1
			zr.Next = []look.Suggestion{{Purpose: "Check free space on the host's filesystems.", Command: "df -h"}}
		}
		summary.Zones = append(summary.Zones, zr)
	}
	if exit != 0 {
		summary.Outcome = "failed"
	}
	if out.result == nil {
		summary.printUpdates(out.Out(), out.Err(), label)
	}
	out.Exit(exit)
}

// Only a successful machine-wide pass may clean up dangling images.
// Leave busy zones and unsettled records alone. The verified and previous
// tags protect the two retained slots even when the upstream tag moves.
// No broad prune, no volume operations, no cleanup on a named request.
func (s *Server) collectImages(ctx context.Context, z *plan.Zone, results []updateResult) error {
	if s.Releases == nil || ctx.Err() != nil || s.base.Err() != nil ||
		!slices.ContainsFunc(z.Apps, func(a plan.App) bool { return a.ReleaseSource != "" }) {
		return nil
	}
	for _, res := range results {
		if res.err != nil || res.release.Outcome == recovery.Failed || res.release.Outcome == recovery.Restored {
			return nil
		}
	}
	done, ok := s.gate.begin("image cleanup in zone " + z.Name)
	if !ok {
		return nil
	}
	defer done()
	unlock, ok := s.updates.reserve(z.UID, "")
	if !ok {
		return nil
	}
	defer unlock()
	m, err := s.load()
	if err != nil || !m.created[z.Name] || !slices.ContainsFunc(m.desired.Zones, func(current plan.Zone) bool {
		return current.UID == z.UID && current.Name == z.Name
	}) {
		return nil
	}
	for _, a := range z.Apps {
		if a.ReleaseSource == "" {
			continue
		}
		k := recovery.Key{Zone: z.Name, UID: z.UID, App: a.Name, Source: a.ReleaseSource}
		r, err := s.Releases.Read(k)
		if err != nil || r.Version == 0 || r.Pending != "" || !s.hasReleaseUnit(&a) {
			return nil
		}
	}
	if _, _, status, err := s.askFor(ctx, updateLimit, z.UID, false, "podman", "image", "prune", "-f"); err != nil || status != 0 {
		return errors.New("could not remove unused, untagged images. Check storage and the zone's journal")
	}
	return nil
}

func releaseWords(outcome string) string {
	switch outcome {
	case recovery.Promoted:
		return "updated"
	case recovery.Current:
		return "up to date"
	case recovery.Held:
		return "held, automatic updates paused"
	case recovery.Skipped:
		return "skipped, manual updates"
	case recovery.Restored:
		return "startup failed, verified image restored"
	case recovery.Rejected:
		return "skipped, rejected build"
	case "unmanaged":
		return "skipped, no Hive update policy"
	default:
		return "update failed"
	}
}

// printable is a word of a zone as the service passes it on: plain
// characters only, and no longer than most.
func printable(word string, most int) string {
	out := []byte(word)
	if len(out) > most {
		out = out[:most]
	}
	for i, b := range out {
		if b < 0x20 || b > 0x7e {
			out[i] = '?'
		}
	}
	return string(out)
}

// appsOf is every app of a zone as "hive status" shows it now, by its name:
// one question to the zone, read as the status picture is (look.Build).
func (s *Server) appsOf(ctx context.Context, l *looker, z *plan.Zone) map[string]look.App {
	of := look.ZoneOf{Name: z.Name, User: z.User, UID: z.UID}
	for _, a := range z.Apps {
		of.Apps = append(of.Apps, look.AppOf{Name: a.Name, Unit: a.Unit, Ports: a.Ports, Start: a.Start})
	}
	picture := look.Build(s.Now(), "", []look.ZoneOf{of}, map[string]look.ZoneAnswers{z.Name: l.zone(ctx, z)})
	apps := map[string]look.App{}
	for _, app := range picture.Zones[0].Apps {
		apps[app.Name] = app
	}
	return apps
}

// stayWait is the time between the two looks at an app that counts as
// running and whose unit does not wait for its health check (stays).
const stayWait = 3 * time.Second

// stays looks a second time, a moment later, at an app that counts as
// running after a restart, when its file has no wait for its
// health check (config.Start.WaitsHealthy). The unit of such an app counts
// as started as soon as Podman has made the container: an app that starts
// and fails again and again is "active" for most of each turn, and one
// look calls it running. systemd counts the starts that it makes by itself
// after a failure, so a count that rose between the two looks says that it
// does not stay up. An app with the wait is "starting" for most of each
// turn instead, which hive waits for anyway: it is not looked at twice.
//
// It returns the app at the second look, and how many times systemd
// started it again in between. look makes the second look; it is not
// called when the caller goes away meanwhile.
func (s *Server) stays(ctx context.Context, app *plan.App, first look.App, again func() (look.App, bool)) (now look.App, looped int, within time.Duration) {
	if app.Start.WaitsHealthy || !first.Up() {
		return first, 0, 0
	}
	within = s.stayWait
	if within == 0 {
		within = stayWait
	}
	select {
	case <-ctx.Done():
		return first, 0, 0
	case <-time.After(within):
	}
	second, ok := again()
	if !ok {
		return first, 0, 0
	}
	return second, max(second.Restarts-first.Restarts, 0), within
}

// times and seconds write a count and a short time for a sentence.
func times(n int) string {
	if n == 1 {
		return "once"
	}
	return fmt.Sprintf("%d times", n)
}

func seconds(d time.Duration) string {
	if d == time.Second {
		return "second"
	}
	if d%time.Second != 0 {
		return d.String()
	}
	return fmt.Sprintf("%d seconds", int(d.Seconds()))
}
