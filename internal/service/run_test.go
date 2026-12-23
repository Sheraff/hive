package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/assets"
	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

// The service is given longer to stop than a run may last: it waits for a
// run that is going. And the unit that the timer starts has no time limit
// of its own, which would cut its wait for the answer.
func TestTheServiceOutlastsARun(t *testing.T) {
	unit := string(assets.Read(assets.ServiceUnit))
	found := regexp.MustCompile(`(?m)^TimeoutStopSec=(\d+)min$`).FindStringSubmatch(unit)
	if found == nil {
		t.Fatalf("%s has no TimeoutStopSec= in minutes", assets.ServiceUnit)
	}
	if minutes, _ := strconv.Atoi(found[1]); time.Duration(minutes)*time.Minute <= updateLimit {
		t.Errorf("%s gives the service %d minutes to stop, and a run that it waits for may last %s", assets.ServiceUnit, minutes, updateLimit)
	}
	if asked := string(assets.Read(assets.UpdateUnit)); strings.Contains(asked, "Timeout") || strings.Contains(asked, "RuntimeMaxSec") {
		t.Errorf("%s has a time limit:\n%s", assets.UpdateUnit, asked)
	}
}

// A failed app must not block a healthy sibling or another zone. Only
// automatic apps are eligible, and an operator hold also excludes pulls.
func TestEveryZoneIsUpdated(t *testing.T) {
	w := releaseWorld(t, "worker")
	if _, msg, code := w.hive("release", "hold", "--app", "demo-graph"); code != 0 {
		t.Fatal(msg)
	}
	w.caller.Store(rootID)
	w.zones.set("demo-clock", stopped_)
	out, diag, code := w.hive("release", "update", "--all", "--json")
	var result look.OperationResult
	if code != 1 || json.Unmarshal([]byte(out), &result) != nil || result.OK == nil || *result.OK || len(result.Zones) != 2 {
		t.Fatalf("%d: %s %s", code, out, diag)
	}
	got := map[string]string{}
	for _, z := range result.Zones {
		for _, a := range z.Apps {
			got[a.App] = a.Outcome
		}
	}
	want := map[string]string{"demo-clock": "failed", "demo-graph": "held", "worker": "manual", "sso": "up_to_date"}
	if !reflect.DeepEqual(got, want) || !slices.Equal(w.pulls(), []string{"sso"}) {
		t.Fatal(got, w.pulls())
	}
	w.zones.set("demo-clock", up)
	if _, msg, code := w.hive("release", "update", "--all"); code != 0 {
		t.Fatal(msg)
	}
	pulled := w.pulls()[1:]
	slices.Sort(pulled)
	if !slices.Equal(pulled, []string{"demo-clock", "sso"}) {
		t.Fatal(pulled)
	}
}

// A named request must never remove unrelated images. The timer only
// collects dangling images after the entire zone passes, including
// manual apps with a saved release. Never prune an unresolved trial.
func TestCollectionRequiresAnIdleSuccessfulMachinePass(t *testing.T) {
	w := releaseWorld(t, "worker")
	var got []string
	cleanups := func() []string {
		got = nil
		for _, cmd := range w.zones.commands() {
			if strings.Contains(cmd, "prune") {
				got = append(got, cmd)
			}
		}
		slices.Sort(got)
		return got
	}
	for _, args := range [][]string{{"release", "update", "--app", "sso"}, {"release", "update", "--zone", "sso"}} {
		if _, diag, code := w.hive(args...); code != 0 || len(cleanups()) != 0 {
			t.Fatal(args, code, diag, got)
		}
	}
	w.zones.set("demo-clock", stopped_)
	if _, diag, code := w.hive("release", "update", "--all"); code != 1 || !slices.Equal(cleanups(), []string{"2001: podman image prune -f"}) {
		t.Fatal(code, diag, cleanups())
	}
	w.zones.set("demo-clock", up)
	k := recovery.Key{Zone: "sso", UID: 2001, App: "worker", Source: "registry.example/worker:main"}
	r := recovery.Record{Key: k, Version: 1, Held: true, Pending: strings.Repeat("a", 64), Attempt: strings.Repeat("b", 32)}
	r.Rejected = []recovery.Image{{ID: r.Pending, Digest: "sha256:" + r.Pending}}
	if err := r.Check(k); err != nil {
		t.Fatal(err)
	}
	w.set(func(s *Server) { s.Releases = &readyReleases{records: map[recovery.Key]recovery.Record{k: r}} })
	if _, diag, code := w.hive("release", "update", "--all"); code != 0 || !slices.Equal(cleanups(), []string{"2000: podman image prune -f", "2001: podman image prune -f"}) {
		t.Fatal(code, diag, cleanups())
	}
}

// "hive restart" waits for the update of its zone that is going, whoever
// asked for it, says so, and restarts when it has ended. A restart in
// another zone does not wait, and a caller who leaves meanwhile has nothing
// restarted.
func TestARestartWaitsForAnUpdateOfItsZone(t *testing.T) {
	const restarted = "2001: systemctl --user restart sso.service"

	t.Run("the update ends", func(t *testing.T) {
		w := releaseWorld(t)
		podman := w.slowUpdates()
		update := w.hiveTo(&bytes.Buffer{}, "release", "update", "--app", "worker")
		podman.begins(t, "the update")
		if _, _, status := w.hive("restart", "--app", "demo-clock"); status != 0 {
			t.Errorf("a restart in another zone: status %d", status)
		}
		said := sees("The zone sso is updating right now. The restart of sso begins when that update has ended.\n")
		restart := w.hiveTo(said, "restart", "--app", "sso")
		await(t, "what hive restart says while it waits", said.passed)
		select {
		case status := <-restart:
			t.Fatalf("hive restart ended with status %d while the update was going", status)
		case <-time.After(100 * time.Millisecond):
		}
		if slices.Contains(w.zones.commands(), restarted) {
			t.Fatal("the app was restarted while the update was going")
		}
		podman.ends(t)
		ending(t, "the update", update)
		if status := ending(t, "hive restart", restart); status != 0 || !slices.Contains(w.zones.commands(), restarted) {
			t.Errorf("status %d\n%s", status, said.String())
		}
		testkit.Wants(t, "hive restart", said.String(), "RESTARTED   sso/sso   Running and healthy")
	})

	t.Run("the caller leaves", func(t *testing.T) {
		w := releaseWorld(t)
		podman := w.slowUpdates()
		update := w.hiveTo(&bytes.Buffer{}, "release", "update", "--app", "worker")
		podman.begins(t, "the update")
		ctx, leave := context.WithCancel(context.Background())
		said := sees("The zone sso is updating right now.")
		ended := make(chan struct{})
		go func() {
			defer close(ended)
			client.New(w.socket).Stream(ctx, "POST", wire.Restart, url.Values{"app": {"sso"}}, said, said)
		}()
		await(t, "what hive restart says while it waits", said.passed)
		leave()
		await(t, "the end of the call", ended)
		// The service has seen the caller leave when the restart has given
		// the gate back. The update ends after that.
		waits := func() bool {
			g := &w.server.gate
			g.mu.Lock()
			defer g.mu.Unlock()
			for _, what := range g.going {
				if strings.HasPrefix(what, "the restart of sso") {
					return true
				}
			}
			return false
		}
		for deadline := time.Now().Add(10 * time.Second); waits(); time.Sleep(time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the service did not see the caller of the restart leave")
			}
		}
		podman.ends(t)
		ending(t, "the update", update)
		// The restart is free again for the next caller: the gate is.
		before := len(w.zones.commands())
		if _, _, status := w.hive("restart", "--app", "worker"); status != 0 {
			t.Errorf("a restart after it: status %d", status)
		}
		for _, command := range w.zones.commands()[:before] {
			if command == restarted {
				t.Error("the app was restarted for a caller who had left")
			}
		}
	})
}

// The service that is told to stop waits for the run that is going, which
// is not told to stop, and begins none after it.
func TestTheServiceStopsAfterTheRunThatIsGoing(t *testing.T) {
	w := releaseWorld(t)
	began, release := make(chan struct{}, 4), make(chan struct{})
	var during error
	inner := w.zones
	w.server.Machine = machineFunc{inner, func(ctx context.Context, uid int, r Run) (int, error) {
		if isUpdate(r) {
			began <- struct{}{}
			<-release
			during = ctx.Err()
		}
		return inner.InZone(ctx, uid, r)
	}}
	first := w.hiveTo(&bytes.Buffer{}, "release", "update", "--app", "sso")
	await(t, "the run", began)
	// A waiting automatic check cannot begin after shutdown.
	w.grant("sso")
	w.caller.Store(ssoID)
	second := w.dial().send(updateOf("worker"))
	second.head(200)
	w.queued(ssoID, "worker", 1)
	w.stop()
	await(t, "what the service says of its stop", w.log.when("an update of a zone is going: hive's service stops when it has ended", 1))
	select {
	case err := <-w.done:
		t.Fatalf("the service stopped while a run was going: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-w.done:
		if err != nil {
			t.Errorf("the service: %v", err)
		}
		w.done <- err // for the end of the test
	case <-time.After(10 * time.Second):
		t.Fatal("the service did not stop after the run")
	}
	if during != nil {
		t.Errorf("the run was told to stop: %v", during)
	}
	ending(t, "the first ask", first)
	if len(w.pulls()) != 1 {
		t.Fatal(w.pulls())
	}
}

// "hive check" says whether the machine's timer runs: nothing else looks
// for an image that nobody announced.
func TestCheckLooksAtTheMachinesTimer(t *testing.T) {
	const what = "the machine's timer, hive-update.timer, which has hive look for newer images in every zone every half hour, is active and enabled"
	for name, tt := range map[string]struct {
		unit    state.Unit
		problem string
	}{
		"it runs":        {state.Unit{Active: true, Enabled: true}, ""},
		"it was stopped": {state.Unit{Enabled: true}, "hive-update.timer is not active: nothing looks for newer images when nobody asks. Run: sudo hive setup"},
		"it is not enabled": {state.Unit{Active: true},
			"hive-update.timer is not enabled: it would not run after the next boot. Run: sudo hive setup"},
		"it is not installed": {state.Unit{}, "hive-update.timer is not active: nothing looks for newer images when nobody asks. Run: sudo hive setup"},
	} {
		t.Run(name, func(t *testing.T) {
			w := releaseWorld(t)
			w.state.Units[plan.UpdateTimer] = tt.unit
			var report look.Report
			if err := w.server.checkTimer(&report); err != nil {
				t.Fatal(err)
			}
			if len(report.Checks) != 1 || report.Checks[0].Part != "updates" || report.Checks[0].What != what || report.Checks[0].Problem != tt.problem {
				t.Errorf("the checks: %+v", report.Checks)
			}
			// Through the service, among the other checks.
			out, _, _ := w.hive("check")
			if failed := tt.problem != ""; strings.Contains(out, "FAIL  updates: "+what+"\n      "+tt.problem) != failed || strings.Contains(out, "ok    updates: "+what) == failed {
				t.Errorf("hive check:\n%s", out)
			}
		})
	}
}
