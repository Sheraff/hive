package service

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/testkit"
)

// An app whose file has no wait for its health check counts as started as
// soon as Podman has made its container. One that starts and fails again
// and again is "active" for most of each turn, so it is looked at a second
// time a moment later: when systemd has started it again in between, it
// does not run, whatever it is at that moment. The apps of this machine
// have no wait.
func TestAnAppThatStartsAgainAndAgainDoesNotRun(t *testing.T) {
	// looping makes an app's unit count one more start by systemd at each
	// look at its zone after the first.
	looping := func(w *world, name string, uid int) {
		var looks atomic.Int32
		w.zones.looked = func(asked int) {
			if asked != uid {
				return
			}
			app := up
			app.restarts = 4 + 2*int(looks.Add(1)-1)
			app.started = 1
			w.zones.set(name, app)
		}
	}

	t.Run("hive restart", func(t *testing.T) {
		w := start(t)
		looping(w, "sso", ssoID)
		out, errOut, status := w.hive("restart", "--app", "sso")
		if status != 1 || out != "" {
			t.Errorf("status %d, stdout %q", status, out)
		}
		testkit.Wants(t, "the report", errOut, "FAILED   sso/sso   systemd restarted the app 2 times in 1ms. Its current state is running.", "hive status --app sso", "hive logs --app sso -n 50")
	})

	// A count that was there before and does not rise is an app that
	// failed some time ago and runs.
	t.Run("an app that failed before and runs", func(t *testing.T) {
		w := start(t)
		app := up
		app.restarts = 7
		w.zones.set("sso", app)
		if out, _, status := w.hive("restart", "--app", "sso"); status != 0 || !strings.Contains(out, "RESTARTED   sso/sso   Running and healthy") {
			t.Errorf("status %d\n%s", status, out)
		}
	})

	// Which apps are looked at twice, and after how long.
	t.Run("who is looked at twice", func(t *testing.T) {
		s := &Server{stayWait: time.Millisecond}
		running := look.App{State: look.Running, Container: &look.Container{State: "running"}, Health: "healthy", Restarts: 1}
		for _, tt := range []struct {
			name  string
			app   plan.App
			first look.App
			twice bool
		}{
			{"no wait for its health check, and it runs", plan.App{}, running, true},
			{"Notify=healthy, and it runs", plan.App{Start: config.Start{NotifyHealthy: true}}, running, true},
			{"the wait for its health check", plan.App{Start: config.Start{WaitsHealthy: true}}, running, false},
			{"no wait, and it does not run", plan.App{}, look.App{State: look.Failed}, false},
			{"no wait, and its health check fails", plan.App{}, look.App{State: look.Running, Container: &look.Container{State: "running"}, Health: "unhealthy"}, false},
		} {
			looked := false
			now, looped, within := s.stays(context.Background(), &tt.app, tt.first, func() (look.App, bool) {
				looked = true
				return look.App{State: look.Running, Restarts: 3}, true
			})
			if looked != tt.twice {
				t.Errorf("%s: looked at twice: %v, want %v", tt.name, looked, tt.twice)
			}
			if tt.twice && (looped != 2 || within != time.Millisecond || now.Restarts != 3) {
				t.Errorf("%s: %d starts within %s, the app %+v", tt.name, looped, within, now)
			}
			if !tt.twice && (looped != 0 || now.State != tt.first.State) {
				t.Errorf("%s: %d starts, the app %+v", tt.name, looped, now)
			}
		}
		// The second look could not be made, or the caller left: the first
		// one stands.
		if now, looped, _ := s.stays(context.Background(), &plan.App{}, running, func() (look.App, bool) { return look.App{}, false }); looped != 0 || now.Restarts != 1 {
			t.Errorf("without a second look: %d starts, %+v", looped, now)
		}
		gone, leave := context.WithCancel(context.Background())
		leave()
		if _, looped, _ := (&Server{stayWait: time.Hour}).stays(gone, &plan.App{}, running, func() (look.App, bool) {
			t.Error("the zone was asked for a caller who had left")
			return look.App{}, false
		}); looped != 0 {
			t.Errorf("for a caller who left: %d starts", looped)
		}
		if stayWait != 3*time.Second {
			t.Errorf("the two looks are %s apart", stayWait)
		}
	})
}
