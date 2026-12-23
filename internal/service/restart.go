package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

func restartCommand(unit string) []string {
	return []string{"systemctl", "--user", "restart", unit}
}

// Both endpoints accept exactly one target. The zone's units always
// come from the host, never from an argument supplied by the caller.
func (s *Server) restart(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if len(q) != 1 || len(q["app"])+len(q["zone"]) != 1 {
		fail(w, http.StatusBadRequest, "Restart accepts exactly one app or one zone.")
		return
	}
	name, kind, target := q.Get("app"), "an app", q.Get("app")
	if q.Has("zone") {
		name, kind, target = q.Get("zone"), "a zone", "zone "+q.Get("zone")
	}
	if msg := zone.NotAName(kind, name); msg != "" {
		fail(w, http.StatusBadRequest, msg)
		return
	}
	// Resolve the zone under the same gate as the restart itself. An
	// apply cannot move this app between lookup and systemctl.
	end, ok := s.gate.begin("the restart of " + target)
	if !ok {
		fail(w, http.StatusConflict, busy)
		return
	}
	defer end()
	if q.Has("zone") {
		s.restartZone(w, r, name)
		return
	}
	_, z, app, err := s.ready(name)
	if err != nil {
		answer(w, err)
		return
	}
	out := newStream(w, r)
	if r.URL.Path == wire.RestartResult {
		out.result = &look.OperationResult{App: app.Name, Zone: z.Name, Outcome: "failed"}
	}
	release := s.waitToRestart(r.Context(), out, z, app.Name)
	if release == nil {
		restartProblem(out.Err(), out.result, z, app, "refused", restartWaitFailed, restartStatus(app))
		out.Exit(1)
		return
	}
	defer release()
	if app.ReleaseSource != "" {
		rls := s.release(r.Context(), z, app, "status", "")
		if !rls.OK || rls.Pending != "" || rls.Version == 0 {
			restartProblem(out.Err(), out.result, z, app, "refused", "This app has no settled installed release. No restart requested.",
				look.Suggestion{Purpose: "Review the saved images and any unfinished deployment.", Command: "hive release status --app " + app.Name})
			out.Exit(1)
			return
		}
	}
	code := s.restartApp(r.Context(), out.Out(), out.Err(), z, app, out.result)
	if code == 0 && out.result != nil {
		out.result.Outcome = "restarted"
	}
	out.Exit(code)
}

const restartWaitFailed = "Stopped waiting for the update. No restart requested."

// A timer can move on to another app while a restart waits. Get the
// reservation atomically before proceeding, even for an unmanaged app
// that might have systemd dependencies on a managed sibling.
func (s *Server) waitToRestart(ctx context.Context, out *stream, z *plan.Zone, app string) func() {
	wait, cancel := context.WithTimeout(ctx, updateLimit)
	defer cancel()
	said := false
	for wait.Err() == nil {
		if release, ok := s.updates.reserve(z.UID, app); ok {
			return release
		}
		if !said {
			target := app
			if target == "" {
				target = "the zone"
			}
			message := fmt.Sprintf("The zone %s is updating right now. The restart of %s begins when that update has ended.", z.Name, target)
			fmt.Fprintln(out.Out(), look.Muted(out.Out(), look.Prose(out.Out(), message, 0)))
			said = true
		}
		if going := s.updates.going(z.UID); going != nil {
			select {
			case <-going:
			case <-wait.Done():
			}
		}
	}
	return nil
}

func restartStatus(app *plan.App) look.Suggestion {
	return look.Suggestion{Purpose: "Check the current service and container state.", Command: "hive status --app " + app.Name}
}

// Keep native error text and journal excerpts out of machine-readable results.
func restartProblem(w io.Writer, result *look.OperationResult, z *plan.Zone, app *plan.App, outcome, problem string, next ...look.Suggestion) {
	if result != nil {
		result.Outcome, result.Error, result.Next = outcome, problem, next
		return
	}
	look.Headline(w, strings.ToUpper(outcome), z.Name+"/"+app.Name, problem)
	look.PrintSuggestions(w, next)
}

func printRestarted(w io.Writer, target string, now look.App, took time.Duration) {
	meaning := "UNKNOWN"
	message := fmt.Sprintf("Running after %s. Health is unconfirmed.", took)
	switch now.Health {
	case "healthy":
		if _, ok := w.(look.Terminal); ok && now.LatestCheckFailed() {
			message = fmt.Sprintf("Running after %s. The most recent health check failed.", took)
		} else {
			message, meaning = fmt.Sprintf("Running and healthy after %s.", took), "HEALTHY"
		}
	case "":
		message = fmt.Sprintf("Running after %s. No health check is configured.", took)
	case "starting":
		message = fmt.Sprintf("Running after %s. The health check has not passed yet.", took)
	}
	look.HeadlineAs(w, "RESTARTED", target, message, meaning)
}

// busy is what a restart, an update and a second change of the setup are
// told while "hive apply" or "hive prune" works, or waits for its turn.
const busy = "\"hive apply\" or \"hive prune\" is changing this machine right now. Try again when it is done."

// restartApp restarts one app and reports. It returns the exit status.
//
// "systemctl restart" returns when the unit has started or systemd gave
// up. For an app whose file waits for its health check (ExecStartPost=podman
// wait --condition=healthy, then five seconds), started is: healthy, and
// still up five seconds later. hive asks the zone nothing while it waits:
// every question to a zone gives the zone's systemd work, and an app whose
// file still has Notify=healthy loses Podman's message when that systemd is
// busy at the wrong moment (README, "When an app counts as started").
func (s *Server) restartApp(ctx context.Context, stdout, stderr io.Writer, z *plan.Zone, app *plan.App, result *look.OperationResult) int {
	began := s.Now()
	_, said, status, err := s.askLong(ctx, z.UID, restartCommand(app.Unit)...)
	if errors.Is(err, ErrZoneStopped) {
		restartProblem(stderr, result, z, app, "refused", "The zone "+z.Name+" is stopped. No restart requested.",
			look.Suggestion{Purpose: "Preview the changes needed to start the zone.", Command: "hive apply --app " + app.Name + " --dry-run"})
		return 1
	}
	if err != nil {
		restartProblem(stderr, result, z, app, "unknown", "Hive stopped waiting. The restart may still be running.", restartStatus(app))
		if result == nil {
			fmt.Fprintln(stderr, err)
		}
		return 1
	}
	return s.afterRestart(ctx, stdout, stderr, &looker{s: s, unmeasured: true}, z, app, said, status, began, result)
}

// afterRestart looks at the app once "systemctl restart" has returned, and
// says what it sees.
func (s *Server) afterRestart(ctx context.Context, stdout, stderr io.Writer, l *looker, z *plan.Zone, app *plan.App, said string, status int, began time.Time, result *look.OperationResult) int {
	picture, err := l.look(ctx, app.Name)
	if err != nil || len(picture.Zones) != 1 || len(picture.Zones[0].Apps) != 1 {
		outcome := "unknown"
		if status != 0 {
			outcome = "failed"
		}
		restartProblem(stderr, result, z, app, outcome, fmt.Sprintf("systemctl returned status %d. Hive could not verify the app afterwards.", status), restartStatus(app))
		if err != nil && result == nil {
			fmt.Fprintln(stderr, err)
		}
		return 1
	}
	now := picture.Zones[0].Apps[0]
	// An app whose unit does not wait for its health check counts as
	// started at once: it is looked at again a moment later (stays).
	looped, within := 0, time.Duration(0)
	if status == 0 {
		detail := now.Detail
		now, looped, within = s.stays(ctx, app, now, func() (look.App, bool) {
			again, ok := s.appsOf(ctx, &looker{s: s, unmeasured: true}, z)[app.Name]
			// The last lines of its journal are those of the first look.
			again.Detail = detail
			return again, ok && ctx.Err() == nil
		})
	}
	if result != nil {
		result.State, result.Health = now.State, now.Health
	}
	if status == 0 && now.Up() && looped == 0 {
		took := s.Now().Sub(began).Round(100 * time.Millisecond)
		printRestarted(stdout, z.Name+"/"+app.Name, now, took)
		return 0
	}
	var problem string
	outcome := "failed"
	switch {
	case looped > 0:
		problem = fmt.Sprintf("systemd restarted the app %s in %s. Its current state is %s.", times(looped), within, now.State)
	case status != 0:
		problem = fmt.Sprintf("systemctl returned status %d. The app's current state is %s.", status, now.State)
	case now.State == look.Running && now.Health == "unhealthy":
		problem = "The container is running but failed its health check."
	case now.State == look.Unknown:
		problem = "Hive could not confirm a running app after the restart."
		if picture.Zones[0].State == look.ZoneUnknown {
			outcome = "unknown"
		}
	default:
		problem = fmt.Sprintf("The restart did not finish in a running state. The app is %s.", now.State)
	}
	next := []look.Suggestion{restartStatus(app), {Purpose: "Read the last 50 log lines for startup errors.", Command: "hive logs --app " + app.Name + " -n 50"}}
	// Only with Notify=healthy does this journal sequence indicate a
	// successful health probe followed by a missed notification.
	if app.Start.NotifyHealthy && now.Detail != nil && look.LostReady(now.Detail.Recent) {
		problem += " With Notify=healthy, systemd appears to have missed Podman's startup notification."
		next = append(next, look.Suggestion{Purpose: "Review the recommended startup checks.", Command: "hive help quadlet"})
	}
	if result != nil {
		restartProblem(stderr, result, z, app, outcome, problem, next...)
		return 1
	}
	restartProblem(stderr, nil, z, app, outcome, problem)
	for _, note := range now.Notes {
		fmt.Fprintf(stderr, "  %s\n", look.Warning(stderr, look.Prose(stderr, note, 2)))
	}
	if said = strings.TrimSpace(said); said != "" {
		fmt.Fprintf(stderr, "\n%s\n  %s\n", look.Heading(stderr, "systemd output"), strings.ReplaceAll(said, "\n", "\n  "))
	}
	if now.Detail != nil && len(now.Detail.Recent) > 0 {
		if _, ok := stderr.(look.Terminal); ok {
			look.Section(stderr, "Recent output", app.Unit)
		} else {
			fmt.Fprintf(stderr, "\nRecent output from %s\n", app.Unit)
		}
		for _, line := range now.Detail.Recent {
			fmt.Fprintf(stderr, "  %s\n", line.Format(picture.Time.Location()))
		}
	}
	look.PrintSuggestions(stderr, next)
	return 1
}
