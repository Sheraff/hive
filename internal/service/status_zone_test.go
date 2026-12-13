package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
)

func TestStatusZoneSelection(t *testing.T) {
	w := start(t)
	for _, query := range []string{"zone=", "zone=bad/name", "zone=shared&app=demo-clock", "zone=shared&zone=sso", "app=", "app=sso&app=worker"} {
		w.dial().send(get(wire.Status + "?" + query)).head(400)
	}
	if out, diag, code := w.hive("status", "--zone", "absent"); code != 1 || out != "" || !strings.Contains(diag, "no zone absent") {
		t.Fatal(code, out, diag)
	}
	w.caller.Store(sharedID)
	w.dial().send(get(wire.Status + "?zone=shared")).head(403)
	w.caller.Store(ownerID)
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Fatal("entered zones on refused requests", ran)
	}
	w.zones.set("demo-clock", fakeApp{active: "failed", sub: "failed", result: "oom-kill"})
	out, diag, code := w.hive("status", "--zone", "shared", "--plain")
	if code != 0 || diag != "" || !strings.Contains(out, "demo-clock") || !strings.Contains(out, "demo-graph") ||
		!strings.Contains(out, "too much memory") || strings.Contains(out, "worker") {
		t.Fatal(code, out, diag)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	done := errors.New("two samples")
	count := 0
	err := client.New(w.socket).Watch(ctx, wire.Status, url.Values{"zone": {"sso"}, "watch": {"1"}, "interval": {"0.5"}}, func(data []byte) error {
		var p look.Status
		if json.Unmarshal(data, &p) != nil || p.Zone != "sso" || p.App != "" || len(p.Zones) != 1 || p.Zones[0].Name != p.Zone || len(p.Zones[0].Apps) != 2 {
			t.Fatal(string(data))
		}
		count++
		if count == 2 {
			return done
		}
		return nil
	})
	if err != done || !slices.Equal(w.zones.commands(), []string{
		"2000: hive-status 0.4 demo-clock.service demo-graph.service",
		"2001: hive-status 0.4 sso.service worker.service",
		"2001: hive-status 0 sso.service worker.service",
	}) {
		t.Fatal(err, w.zones.commands())
	}
}

func TestStatusZoneAnswerLimit(t *testing.T) {
	w := start(t)
	var printed atomic.Int64
	printsWithoutEnd(w, withoutEnd["with no line break"], &printed)
	if p := w.statusJSON("--zone", "sso"); printed.Load() != 0 || p.Zones[0].State != look.ZoneRunning {
		t.Fatal("entered an unrelated zone", printed.Load(), p)
	}
	p := w.statusJSON("--zone", "shared")
	if printed.Load() > 16*askLimit || p.Zones[0].State != look.ZoneUnknown || !strings.Contains(p.Zones[0].Note, "stopped there") {
		t.Fatal(printed.Load(), p)
	}
}

func TestStatusZoneWithBrokenConfig(t *testing.T) {
	w := diagnosisWorld(t)
	if err := os.Rename(w.folder, w.folder+".away"); err != nil {
		t.Fatal(err)
	}
	p := w.statusJSON("--zone", "folio")
	if p.ConfigError == "" || p.Zone != "folio" || len(p.Zones) != 1 || len(p.Zones[0].Apps) != 2 || p.Zones[0].Apps[0].Quadlet != look.QuadletUnverified {
		t.Fatal(p)
	}
	if out, diag, code := w.hive("wait", "--zone", "folio", "--timeout", "2s"); code != 1 || out != "" || !strings.Contains(diag, "hive validate") {
		t.Fatal(code, out, diag)
	}
}

func TestWaitZone(t *testing.T) {
	w := start(t)
	out, diag, code := w.hive("wait", "--zone", "sso", "--timeout", "2s")
	if code != 0 || diag != "" || !strings.Contains(out, "READY   sso") {
		t.Fatal(code, out, diag)
	}
	// No counters, Podman inspect or user journal on a zone wait.
	if ran := w.zones.commands(); !slices.Equal(ran, []string{"2001: hive-status none sso.service worker.service"}) {
		t.Fatal(ran)
	}
	w.zones.set("worker", stopped_)
	out, diag, code = w.hive("wait", "--zone", "sso", "--timeout", "500ms", "--json")
	var got struct {
		Zone, Outcome string
		OK, Matched   bool
		Apps          []struct {
			App, State, Problem string
			Matched             bool
		}
	}
	if code != 1 || diag != "" || json.Unmarshal([]byte(out), &got) != nil || got.OK || got.Matched ||
		got.Zone != "sso" || got.Outcome != "timeout" || len(got.Apps) != 2 || !got.Apps[0].Matched || got.Apps[1].Matched ||
		got.Apps[1].App != "worker" || got.Apps[1].State != "stopped" || got.Apps[1].Problem == "" ||
		!strings.Contains(out, "hive status --zone sso") || strings.Contains(out, "demo-clock") {
		t.Fatal(code, out, diag)
	}
}
