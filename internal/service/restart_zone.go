package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/wire"
)

// The change gate is held from discovery through the last observation.
// Only installed, root-owned Quadlets can name a unit. A draft cannot add
// an argument, and a container reported by Podman cannot nominate itself.
func (s *Server) restartZone(w http.ResponseWriter, r *http.Request, name string) {
	zones, err := s.installed(name)
	if err != nil {
		answer(w, err)
		return
	}
	if len(zones) != 1 {
		fail(w, http.StatusConflict, "Cannot identify the installed apps of zone "+name+". See hive status.")
		return
	}
	z := &zones[0]
	out := newStream(w, r)
	if r.URL.Path == wire.RestartResult {
		out.result = &look.OperationResult{Zone: name}
	}
	ctx := r.Context()
	release := s.waitToRestart(ctx, out, z, "")
	if release == nil {
		out.zoneProblem(name, "refused", restartWaitFailed, "hive status --zone "+name)
		out.Exit(1)
		return
	}
	defer release()
	out.Exit(s.restartMembers(ctx, out, z))
}

func (out *stream) zoneProblem(name, outcome, problem, command string) {
	next := []look.Suggestion{{Purpose: "Inspect the zone before retrying.", Command: command}}
	if out.result != nil {
		out.result.Outcome, out.result.Error, out.result.Next = outcome, problem, next
		return
	}
	look.Headline(out.Err(), strings.ToUpper(outcome), "Zone "+name, problem)
	look.PrintSuggestions(out.Err(), next)
}

// systemctl restart a b submits two jobs separately. If a is stopped and
// ordered After=b it can start against the old b before b's restart is
// even queued. Ask the user manager for one transaction instead.
//
// The transient unit wants all the apps, propagates restart to them, and
// is ordered last. Its condition is always false, so it never runs or
// needs stopping (a stop would propagate to the apps). systemd collects
// it even if the caller disappears. Join its job without pulling in the
// members again. A fast transaction can already have been collected.
// The per-app observations determine success, including partial failures.
const restartZoneScript = `set -eu
group=hive-restart-${INVOCATION_ID:?}.service
busctl --user --quiet call org.freedesktop.systemd1 /org/freedesktop/systemd1 \
  org.freedesktop.systemd1.Manager StartTransientUnit 'ssa(sv)a(sa(sv))' \
  "$group" restart-dependencies 7 \
  Type s oneshot CollectMode s inactive-or-failed \
  Conditions 'a(sbbs)' 1 ConditionPathExists false true / \
  ExecStart 'a(sasb)' 1 /usr/bin/true 1 /usr/bin/true false \
  Wants as "$#" "$@" After as "$#" "$@" PropagatesStopTo as "$#" "$@" 0
systemctl --user --job-mode=ignore-requirements start "$group" ||
  [ "$(systemctl --user show --property=LoadState --value "$group")" = not-found ]`

func restartZoneCommand(z *plan.Zone) []string {
	cmd := []string{"sh", "-c", restartZoneScript, "hive-restart-zone"}
	for _, a := range z.Apps {
		cmd = append(cmd, a.Unit)
	}
	return cmd
}

// Check the whole set before issuing even one restart. An app may be
// stopped or unhealthy: those are good reasons to ask for a restart.
func (s *Server) restartMembers(ctx context.Context, out *stream, z *plan.Zone) int {
	refuse := func(reason, command string) int {
		out.zoneProblem(z.Name, "refused", reason+" No restart requested.", command)
		return 1
	}
	preview := "hive apply --zone " + z.Name + " --dry-run"
	m, err := s.load()
	if err != nil {
		return refuse("Hive could not load the configuration.", "hive validate")
	}
	releases := map[string]recovery.Result{}
	for i := range z.Apps {
		a := &z.Apps[i]
		body, err := s.State.ReadFile(a.Container.Path)
		if err != nil {
			return refuse("Cannot read the installed Quadlet of "+a.Name+".", preview)
		}
		// Look at the installed policy even if a draft removes it. A
		// managed restart needs the same file match as --app.
		rls := s.zoneReleaseStatus(z, a, body, nil)
		if !rls.OK || rls.Pending != "" || rls.Outcome == recovery.Status && rls.Version == 0 {
			return refuse(a.Name+" has no settled installed release.", "hive release status --app "+a.Name)
		}
		if rls.Outcome == recovery.Status {
			releases[a.Name] = rls
		}
		wanted, draft, _ := m.app(a.Name)
		if draft != nil && wanted.Name == z.Name && wanted.UID == z.UID && bytes.Equal(body, draft.Container.Content) {
			a.Start, a.Network = draft.Start, draft.Network
		} else {
			if rls.Source != "" || draft != nil && draft.ReleaseSource != "" {
				return refuse("The installed release unit of "+a.Name+" differs from the draft.", preview)
			}
			a.Start, a.Network = config.InstalledRuntime(a.Name, body)
		}
	}
	l := &looker{s: s, unmeasured: true}
	before := s.appsOf(ctx, l, z)
	for _, app := range z.Apps {
		if before[app.Name].Systemd.Load != "loaded" {
			return refuse("Hive could not confirm a loaded unit for "+app.Name+".", preview)
		}
	}
	if ctx.Err() != nil || s.base.Err() != nil {
		return refuse("The request was interrupted.", "hive status --zone "+z.Name)
	}

	// Once systemd has the jobs, a disconnect must not let an update
	// interleave with their startup and verification.
	began := s.Now()
	_, said, status, err := s.askLong(s.base, z.UID, restartZoneCommand(z)...)
	if errors.Is(err, ErrZoneStopped) {
		return refuse("The zone "+z.Name+" is stopped.", preview)
	}
	if err != nil {
		out.zoneProblem(z.Name, "unknown", "Hive stopped waiting. The restart may still be running.", "hive status --zone "+z.Name)
		return 1
	}

	after := s.observeRestart(s.base, l, z, status)
	return reportZoneRestart(out, z, before, after, releases, said, status, s.Now().Sub(began))
}

func reportZoneRestart(out *stream, z *plan.Zone, before, after map[string]look.App, releases map[string]recovery.Result, said string, status int, took time.Duration) int {
	failed := status != 0
	for _, a := range z.Apps {
		now := after[a.Name]
		if r, ok := releases[a.Name]; ok {
			now.Release = describeRelease(r, now)
		}
		result := restartedMember(before[a.Name], now)
		if result.Outcome != "restarted" {
			failed = true
		}
		if out.result != nil {
			out.result.Apps = append(out.result.Apps, result)
		} else if result.Outcome == "restarted" {
			printRestarted(out.Out(), z.Name+"/"+a.Name, now, took.Round(100*time.Millisecond))
		} else {
			look.Headline(out.Err(), strings.ToUpper(result.Outcome), z.Name+"/"+a.Name, result.Error)
			look.PrintSuggestions(out.Err(), result.Next)
		}
	}
	if failed {
		message := "Hive could not confirm a successful restart of every app."
		if status != 0 {
			message = fmt.Sprintf("The zone restart command returned status %d. Check each app before retrying.", status)
			if out.result == nil && strings.TrimSpace(said) != "" {
				fmt.Fprintln(out.Err(), strings.TrimSpace(said))
			}
		}
		out.zoneProblem(z.Name, "failed", message, "hive status --zone "+z.Name)
		return 1
	}
	if out.result != nil {
		out.result.Outcome = "restarted"
	}
	return 0
}

// Observe the whole set at once. Ungated apps get one shared stability
// interval, regardless of how many apps are in the zone.
func (s *Server) observeRestart(ctx context.Context, l *looker, z *plan.Zone, status int) map[string]look.App {
	wait, step := s.startWait, s.startStep
	if wait == 0 {
		wait, step = startWait, startStep
	}
	startup, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		apps := s.appsOf(startup, l, z)
		if status != 0 {
			return apps
		}
		var starting, ungated bool
		for _, a := range z.Apps {
			now := apps[a.Name]
			switch {
			case now.State == look.Starting || now.Health == "starting" || now.State == look.Unknown:
				starting = true
			case !now.Ready():
				return apps
			}
			ungated = ungated || !a.Start.WaitsHealthy
		}
		if !starting {
			if !ungated {
				return apps
			}
			select {
			case <-ctx.Done():
			case <-time.After(s.stabilityInterval()):
			}
			return s.appsOf(ctx, l, z)
		}
		select {
		case <-startup.Done():
			return apps
		case <-time.After(step):
		}
	}
}

func restartedMember(before, now look.App) look.AppResult {
	r := look.AppResult{App: now.Name, State: now.State, Health: now.Health, Outcome: "failed"}
	problem := now.ReadinessProblem()
	switch {
	case now.State == look.Unknown:
		r.Outcome, r.Error = "unknown", "Hive could not confirm the app's state."
	case now.Restarts > 0:
		r.Error = "systemd restarted the app again during startup."
	case problem != "":
		r.Error = problem
	case before.Systemd.Invocation != "" && before.Systemd.Invocation == now.Systemd.Invocation ||
		before.Container != nil && now.Container.ID == before.Container.ID:
		r.Outcome, r.Error = "unknown", "Hive still sees the previous instance."
	default:
		r.Outcome = "restarted"
		return r
	}
	r.Next = []look.Suggestion{{Purpose: "Check startup and container health.", Command: "hive diagnose --app " + now.Name}}
	return r
}
