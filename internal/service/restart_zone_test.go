package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

func restartShared(t *testing.T, w *world, want string) look.OperationResult {
	t.Helper()
	out, diag, code := w.hive("restart", "--zone", "shared", "--json")
	var got look.OperationResult
	if json.Unmarshal([]byte(out), &got) != nil || diag != "" || got.Outcome != want ||
		got.App != "" || got.Zone != "shared" || got.OK == nil || *got.OK != (want == "restarted") || (code == 0) != *got.OK {
		t.Fatalf("want %s, got exit %d: %s %s", want, code, out, diag)
	}
	return got
}

func TestRestartZone(t *testing.T) {
	w := start(t)
	a := up
	a.start = "4567"
	w.zones.set("demo-graph", stopped_)
	w.zones.restart = func() (int, string) {
		w.zones.set("demo-clock", a)
		w.zones.set("demo-graph", a)
		return 0, ""
	}
	got := restartShared(t, w, "restarted")
	if len(got.Apps) != 2 || got.Apps[0].App != "demo-clock" || got.Apps[1].App != "demo-graph" {
		t.Fatal(got)
	}
	for _, app := range got.Apps {
		if app.Outcome != "restarted" || app.State != "running" || app.Health != "healthy" {
			t.Fatal(app)
		}
	}
	const sample = "2000: hive-status none demo-clock.service demo-graph.service"
	want := []string{sample, "2000: hive-restart-zone demo-clock.service demo-graph.service", sample, sample}
	if ran := w.zones.commands(); !slices.Equal(ran, want) {
		t.Errorf("want %v, got %v", want, ran)
	}
}

func TestRestartZoneChecksAllMembersBeforeActing(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		prepare      func(*testing.T, *world)
	}{
		{"missing unit", "demo-graph", func(t *testing.T, w *world) {
			delete(w.zones.apps, "demo-graph")
		}},
		{"manager down", "No restart requested", func(t *testing.T, w *world) {
			w.zones.down[sharedID] = true
		}},
		{"unreadable file", "demo-graph", func(t *testing.T, w *world) {
			countQuadletReads(w).broken = "2000/demo-graph.container"
		}},
		{"untrusted file", "demo-graph", func(t *testing.T, w *world) {
			w.state.Nodes[plan.QuadletsDir+"/2000/demo-graph.container"].Info.UID = sharedID
		}},
		{"changed managed unit", "demo-graph", func(t *testing.T, w *world) {
			path := filepath.Join(w.folder, "zones/shared/demo-graph/hive.conf")
			if err := os.WriteFile(path, []byte("[updates]\npolicy=manual\n"), 0644); err != nil {
				t.Fatal(err)
			}
		}},
		{"unfinished release", "demo-graph", func(t *testing.T, w *world) {
			k := recovery.Key{Zone: "shared", UID: sharedID, App: "demo-graph", Source: "registry.example/demo-graph:main"}
			r := recovery.Record{Key: k, Version: 1, Held: true, Pending: strings.Repeat("a", 64), Attempt: strings.Repeat("b", 32)}
			r.Rejected = []recovery.Image{{ID: r.Pending, Digest: "sha256:" + r.Pending}}
			if err := r.Check(k); err != nil {
				t.Fatal(err)
			}
			w.set(func(s *Server) { s.Releases = &readyReleases{records: map[recovery.Key]recovery.Record{k: r}} })
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := releaseWorld(t)
			tc.prepare(t, w)
			r := restartShared(t, w, "refused")
			if !strings.Contains(r.Error, tc.reason) || len(r.Apps) != 0 {
				t.Fatal(r)
			}
			for _, cmd := range w.zones.commands() {
				if !strings.Contains(cmd, "hive-status") {
					t.Fatal(cmd)
				}
			}
		})
	}
}

func TestRestartZonePartialAndStaleResults(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		other  fakeApp
		want   string
	}{
		{"partial", 1, stopped_, "failed"},
		{"old instance still up", 0, up, "unknown"},
		{"automatic retry", 0, fakeApp{active: "active", sub: "running", health: "healthy", start: "4567", restarts: 1}, "failed"},
		{"unhealthy", 0, fakeApp{active: "active", sub: "running", health: "unhealthy", start: "4567"}, "failed"},
		{"never healthy", 0, fakeApp{active: "active", sub: "running", health: "starting", start: "4567"}, "failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := start(t)
			w.set(func(s *Server) { s.startWait, s.startStep = 50*time.Millisecond, time.Millisecond })
			w.zones.restart = func() (int, string) {
				a := up
				a.start = "4567"
				w.zones.set("demo-clock", a)
				w.zones.set("demo-graph", tc.other)
				return tc.status, "private systemd diagnostic"
			}
			r := restartShared(t, w, "failed")
			if len(r.Apps) != 2 || r.Apps[0].Outcome != "restarted" || r.Apps[1].Outcome != tc.want ||
				r.Apps[1].Error == "" || len(r.Apps[1].Next) != 1 || r.Apps[1].Next[0].Command != "hive diagnose --app demo-graph" ||
				strings.Contains(r.Error+r.Apps[1].Error, "private") {
				t.Fatal(r)
			}
		})
	}
}

func TestRestartZoneWaitsForOneReadySample(t *testing.T) {
	w := start(t)
	w.set(func(s *Server) { s.startWait, s.startStep = time.Second, time.Millisecond })
	var samples atomic.Int32
	w.zones.looked = func(uid int) {
		n := samples.Add(1)
		if n == 1 {
			return
		}
		clock, graph := up, up
		clock.start, graph.start = "4567", "4567"
		if n == 2 {
			graph.health = "starting"
		}
		if n == 3 {
			clock.health = "starting"
		}
		w.zones.set("demo-clock", clock)
		w.zones.set("demo-graph", graph)
	}
	out, diag, code := w.hive("restart", "--zone", "shared")
	if code != 0 || diag != "" || samples.Load() != 5 {
		t.Fatal(code, samples.Load(), out, diag)
	}
	testkit.Wants(t, "whole zone", out, "RESTARTED   shared/demo-clock", "RESTARTED   shared/demo-graph")
}

func TestRestartZoneSerializes(t *testing.T) {
	w := start(t)
	release, ok := w.server.updates.reserve(sharedID, "demo-clock")
	if !ok {
		t.Fatal("cannot make the zone busy")
	}
	defer release()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	said := sees("The zone shared is updating right now.")
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		client.New(w.socket).Stream(ctx, "POST", wire.Restart, url.Values{"zone": {"shared"}}, said, said)
	}()
	await(t, "waiting for this zone", said.passed)
	if status := ending(t, "an unrelated restart", w.hiveTo(&bytes.Buffer{}, "restart", "--app", "sso")); status != 0 {
		t.Fatal("restart in another zone refused")
	}
	cancel()
	await(t, "client exit", ended)
	// Wait for the handler to exit before allowing the update to finish.
	_, idle, ok := w.server.gate.change()
	if !ok {
		t.Fatal("cannot check gate")
	}
	defer w.server.gate.changed()
	await(t, "abandoned reservation", idle)
	restartShared(t, w, "refused")
	for _, cmd := range w.zones.commands() {
		if strings.HasPrefix(cmd, "2000:") {
			t.Fatal(cmd)
		}
	}
}

// Once the restart is in flight, a disconnected caller cannot release
// the reservation while systemd is still replacing the containers.
func TestRestartZoneKeepsReservationAfterDisconnect(t *testing.T) {
	w := start(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, finish := make(chan struct{}), make(chan struct{})
	w.set(func(s *Server) {
		s.Machine = machineFunc{w.zones, func(call context.Context, uid int, r Run) (int, error) {
			if r.Command[0] == "sh" && r.Command[3] == "hive-restart-zone" {
				close(started)
				select {
				case <-finish:
				case <-call.Done():
					t.Error("lost the restart with the caller")
					return -1, call.Err()
				}
			}
			return w.zones.InZone(call, uid, r)
		}}
	})
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		client.New(w.socket).Stream(ctx, "POST", wire.Restart, url.Values{"zone": {"shared"}}, &bytes.Buffer{}, &bytes.Buffer{})
	}()
	await(t, "restart to begin", started)
	cancel()
	await(t, "client exit", ended)
	reserved := w.server.updates.going(sharedID)
	close(finish)
	if reserved == nil {
		t.Fatal("released while the restart was still running")
	}
	await(t, "restart to finish", reserved)
	if cmds := w.zones.commands(); len(cmds) != 4 || !strings.Contains(cmds[3], "hive-status") {
		t.Fatalf("missing final verification: %v", cmds)
	}
}

func TestRestartZoneOnlyOwnerOrRoot(t *testing.T) {
	w := start(t)
	w.grant("sso")
	w.caller.Store(ssoID)
	r := restartShared(t, w, "refused")
	if len(r.Apps) > 0 || len(w.zones.commands()) > 0 {
		t.Fatal(r)
	}
}

func TestRestartMemberDoesNotTrustOneChangedID(t *testing.T) {
	before := look.App{Name: "web", State: look.Running, ImageID: "image", Container: &look.Container{ID: "first", State: "running"}, Systemd: look.Unit{Invocation: "first"}}
	now := before
	now.Systemd.Invocation = "next"
	if a := restartedMember(before, now); a.Outcome != "unknown" {
		t.Fatal(a)
	}
	now = before
	now.Container = &look.Container{ID: "next", State: "running"}
	if a := restartedMember(before, now); a.Outcome != "unknown" {
		t.Fatal(a)
	}
}
