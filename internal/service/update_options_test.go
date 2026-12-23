package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
)

func TestNoImplicitUpdateFallback(t *testing.T) {
	w := start(t)
	w.grant("sso")
	for _, uid := range []int64{ownerID, ssoID} {
		w.caller.Store(uid)
		for _, path := range []string{wire.UpdateZone, wire.UpdateZoneResult} {
			for _, selector := range []string{"", "?", "?zone=", "?zone=BAD", "?zone=shared&zone=sso", "?zone=shared&app=worker", "?zone=shared&preview=1", "?zone=shared&x=%zz"} {
				conn := w.dial()
				expected := 400
				if uid == ssoID {
					expected = 403
				}
				conn.send(post(path + selector)).head(expected)
				conn.Close()
			}
		}
		for _, path := range []string{wire.Signal, wire.SignalResult, wire.UpdateZone, wire.UpdateZoneResult} {
			for _, query := range []string{"only=1", "ap=demo-clock", "dry-run=1", "app=demo-clock&only=1", "app=demo-clock&digest=sha256:wrong", "app=demo-clock&revision=abc", "app=demo-clock&app=demo-graph"} {
				conn := w.dial()
				expected := 400
				if uid == ssoID && (path == wire.UpdateZone || path == wire.UpdateZoneResult) {
					expected = 403
				}
				conn.send(post(path + "?" + query)).head(expected)
				conn.Close()
			}
		}
	}
	if commands := w.zones.commands(); len(commands) != 0 {
		t.Fatalf("invalid update requests ran %v", commands)
	}
}

func TestNoImplicitMutations(t *testing.T) {
	w := start(t)
	w.caller.Store(ownerID)
	for _, pair := range []struct{ path, query string }{
		{wire.Restart, "app=demo-clock&dry-run=1"},
		{wire.RestartResult, "app=demo-clock&app=demo-graph"},
		{wire.Restart, "zone=shared&app=demo-clock"},
		{wire.RestartResult, "zone=shared&zone=sso"},
		{wire.Restart, "zone="},
		{wire.Restart, "zone=shared&all=1"},
		{wire.RestartResult, "zone=../shared"},
		{wire.Shell, "app=demo-clock&app=demo-graph&arg=id"},
		{wire.Shell, "app=demo-clock&args=id"},
		{wire.Prune, "zone=old&dry-run=1"},
		{wire.Prune, "zone=old&keep-volumes=1"},
	} {
		w.dial().send(post(pair.path + "?" + pair.query)).head(400)
	}
	if commands := w.zones.commands(); len(commands) != 0 {
		t.Fatal(commands)
	}
}

func TestZoneUpdateOnlyChecksSelectedZone(t *testing.T) {
	w := releaseWorld(t)
	w.zones.set("demo-graph", stopped_)
	out, diag, code := w.hive("release", "update", "--zone=shared", "--json")
	var result look.OperationResult
	if code != 1 || !strings.Contains(diag+out, "demo-graph") || json.Unmarshal([]byte(out), &result) != nil || result.OK == nil || *result.OK || result.Zone != "shared" || len(result.Zones) != 1 || result.Zones[0].Outcome != "failed" || len(result.Zones[0].Apps) != 2 {
		t.Fatalf("%d: %s %s", code, out, diag)
	}
	out, diag, code = w.hive("release", "update", "--zone", "missing")
	if code != 1 || out != "" || !strings.Contains(diag, "No zone missing") {
		t.Fatalf("missing zone %d: %s %s", code, out, diag)
	}
	checks := 0
	for _, cmd := range w.zones.commands() {
		if !strings.HasPrefix(cmd, "2000: ") {
			t.Fatal(cmd)
		}
		if cmd == "2000: podman pull --quiet registry.example/demo-clock:main" {
			checks++
		}
	}
	if checks != 1 {
		t.Fatal(w.zones.commands())
	}
}

func TestRetiredUpdateRoutes(t *testing.T) {
	w := releaseWorld(t)
	w.grant("sso")
	for _, uid := range []int64{ownerID, rootID, ssoID} {
		w.caller.Store(uid)
		for _, path := range []string{"/v1/update", "/v1/update/result"} {
			w.dial().send(post(path + "?app=demo-clock")).head(404)
		}
	}
	if got := w.zones.commands(); len(got) != 0 {
		t.Fatalf("retired update routes ran %v", got)
	}
}

func TestReceiverSignal(t *testing.T) {
	w := releaseWorld(t)
	w.grant("sso")
	for _, path := range []string{wire.Signal, wire.SignalResult} {
		for _, uid := range []int64{ownerID, rootID} {
			w.caller.Store(uid)
			w.dial().send(post(path + "?app=demo-clock")).head(400)
		}
	}
	w.caller.Store(ssoID)
	for _, path := range []string{wire.UpdateZone, wire.UpdateZoneResult} {
		w.dial().send(post(path + "?zone=shared")).head(403)
	}
	if got := w.zones.commands(); len(got) != 0 {
		t.Fatal(got)
	}
	for _, path := range []string{wire.Signal, wire.SignalResult} {
		var out, diag bytes.Buffer
		code, err := client.New(w.socket).Stream(context.Background(), "POST", path, url.Values{"app": {"demo-clock"}}, &out, &diag)
		if code != 0 || err != nil || diag.Len() != 0 || strings.Contains(out.String(), "demo-graph") || strings.Contains(out.String(), "shared") {
			t.Fatal(code, err, out.String(), diag.String())
		}
		if path == wire.Signal && out.String() != "demo-clock: up to date\n" {
			t.Fatal(out.String())
		}
		if path == wire.SignalResult {
			var r map[string]any
			if json.Unmarshal(out.Bytes(), &r) != nil || len(r) != 3 || r["app"] != "demo-clock" || r["ok"] != true || r["outcome"] != "up_to_date" {
				t.Fatal(out.String())
			}
		}
	}
}
