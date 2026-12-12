package service

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

func TestRecoveryRights(t *testing.T) {
	w := start(t)
	w.grant("sso")
	w.caller.Store(ssoID)
	for _, action := range []string{
		"hold", "resume", "retry", "rollback", "status", "restore", "replace", "retire",
		"rollback --release-digest sha256:" + strings.Repeat("1", 64),
		"retry --release-digest sha256:" + strings.Repeat("2", 64),
	} {
		args := append([]string{"release"}, strings.Fields(action)...)
		args = append(args, "--app", "demo-clock")
		out, errOut, status := w.hive(args...)
		if status != 1 || out != "" || !strings.Contains(errOut, `the zone sso may not ask for "recovery"`) {
			t.Errorf("%v: %d %q %q", args, status, out, errOut)
		}
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Fatal(ran)
	}
}

func TestFirstInstallProgress(t *testing.T) {
	w := releaseWorld(t)
	k := recovery.Key{Zone: "shared", UID: 2000, App: "demo-clock", Source: "registry.example/demo-clock:main"}
	r := recovery.Record{Key: k, Version: 1, Held: true, Pending: id(k.App), Attempt: strings.Repeat("a", 32)}
	r.Rejected = []recovery.Image{{ID: r.Pending, Digest: "sha256:" + r.Pending}}
	if err := r.Check(k); err != nil {
		t.Fatal(err)
	}
	w.set(func(s *Server) { s.Releases = &readyReleases{records: map[recovery.Key]recovery.Record{k: r}} })
	check := func(want bool) {
		t.Helper()
		g := w.statusJSON("--app", k.App).Zones[0].Apps[0].Release
		if g == nil || !g.Pending || g.InProgress != want || g.RecoveryRequired == want {
			t.Fatalf("status: %+v", g)
		}
		out, stderr, code := w.hive("release", "status", "--app", k.App, "--json")
		var got recovery.Result
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &got) != nil || !got.Record.Equal(r) || got.InProgress != want {
			t.Fatal(code, out, stderr)
		}
	}
	u := &w.server.updates
	sibling := u.installing(k.UID, "demo-graph")
	install := u.installing(k.UID, k.App)
	check(true)
	install() // Still pending after apply ended, even while a sibling starts.
	check(false)
	if !u.active(k.UID, "demo-graph") || u.active(k.UID+1, "demo-graph") {
		t.Fatal("lost track of the sibling or reported it in another zone")
	}
	sibling()
	retry, ok := u.reserve(k.UID, k.App)
	if !ok {
		t.Fatal("cannot reserve retry")
	}
	check(true)
	retry()
	check(false)
}

func TestRecoveryRequest(t *testing.T) {
	for _, test := range []struct{ method, query string }{
		{"GET", "app=one&action=hold"},
		{"GET", "app=one&app=two"},
		{"POST", "app=one&action=hold&action=retry"},
		{"POST", "app=one&action=status"},
		{"POST", "app=one&action=hold&other=%ZZ"},
		{"POST", "app=one&action=hold&tag=external"},
		{"POST", "app=one&action=update"},
		{"POST", "app=one&action=rollback-to"},
		{"POST", "app=one&action=rollback-to&digest="},
		{"POST", "app=one&action=rollback-to&digest=sha256:0123"},
		{"POST", "app=one&action=rollback-to&digest=sha256:" + strings.Repeat("a", 64) + "&digest=sha256:" + strings.Repeat("a", 64)},
		{"POST", "app=one&action=rollback&digest=sha256:" + strings.Repeat("a", 64)},
		{"POST", "app=one&action=hold&digest=sha256:" + strings.Repeat("a", 64)},
	} {
		r := httptest.NewRequest(test.method, "/v2/recovery", nil)
		r.URL.RawQuery = test.query
		w := httptest.NewRecorder()
		new(Server).recovery(w, r)
		if w.Code != 400 {
			t.Fatalf("%v: %d", test, w.Code)
		}
	}
}

func TestRecoveryReservation(t *testing.T) {
	var u updates
	const zone = 2000
	done, ok := u.reserve(zone, "web")
	if !ok || !u.any() || u.going(zone) == nil {
		t.Fatal("missing reservation")
	}
	if _, ok := u.reserve(zone, "web"); ok {
		t.Fatal("overlapping owner actions")
	}
	idle := u.going(zone)
	run, leave := u.join(zone, "web", func() updateResult { return updateResult{release: recovery.Result{Outcome: "web"}} })
	peer, _ := u.join(zone, "peer", func() updateResult { return updateResult{release: recovery.Result{Outcome: "peer"}} })
	if run == peer || ended(run) || ended(peer) || !u.active(zone, "web") {
		t.Fatal("overlapped reservation or folded different targets")
	}
	other, _ := u.join(zone+1, "web", func() updateResult { return updateResult{} })
	<-other.done
	done()
	<-idle
	<-run.done
	<-peer.done
	if leave() || run.result.release.Outcome != "web" || peer.result.release.Outcome != "peer" {
		t.Fatal("wrong automatic results")
	}
	u.wait()
	if u.any() {
		t.Fatal("leaked reservation")
	}
	finish := make(chan struct{})
	run, _ = u.join(zone, "web", func() updateResult { <-finish; return updateResult{} })
	if _, ok := u.reserve(zone, "web"); ok {
		t.Error("control admitted during timer")
	}
	close(finish)
	<-run.done
}

func TestDescribeGuardedRelease(t *testing.T) {
	key := recovery.Key{App: "notes"}
	a := look.App{Name: key.App, Container: &look.Container{State: "running", Image: key.Tag("boot")}, ImageID: "current"}
	r := recovery.Result{OK: true, Outcome: recovery.Status, Record: recovery.Record{Key: key, Version: 1, Current: "current", CurrentDigest: "verified", Held: true, Rejected: []recovery.Image{{Digest: "bad"}}}}
	if g := describeRelease(r, a); g.Problem != "" || !g.Held || g.VerifiedDigest != "verified" || len(g.Rejected) != 1 || g.Rejected[0] != "bad" {
		t.Errorf("healthy held release: %+v", g)
	}
	a.Container.Labels = map[string]string{"io.containers.autoupdate": "registry"}
	if g := describeRelease(r, a); !strings.Contains(g.Problem, "--refresh") {
		t.Errorf("missed native updates on the boot tag: %+v", g)
	}
	a.Container.Labels = nil
	a.ImageID = "different"
	if g := describeRelease(r, a); !strings.Contains(g.Problem, "differs") {
		t.Errorf("missed image drift: %+v", g)
	}
	r.Pending = "different"
	if g := describeRelease(r, a); !g.Pending || !g.RecoveryRequired || !strings.Contains(g.Problem, "Recovery required") {
		t.Errorf("missed pending trial: %+v", g)
	}
	for _, bad := range []recovery.Result{{}, {OK: true, Outcome: recovery.Status}} {
		if g := describeRelease(bad, a); g.Problem == "" {
			t.Errorf("missing record presented as verified: %+v", g)
		}
	}
}
