package service

import (
	"bytes"
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

type heldRelease struct{ recovery.Store }

func (heldRelease) Read(k recovery.Key) (recovery.Record, error) {
	image := strings.Repeat("a", 64)
	return recovery.Record{Key: k, Version: 1, Held: true, Current: image, CurrentDigest: "sha256:" + image}, nil
}

func TestGuardedSignal(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                   "import sites/*.caddy\n",
		"zones/sso/sso/sso.container": "[Container]\nImage=registry.example/sso:main\n",
		"zones/shared/demo-graph/demo-graph.container": "[Container]\nImage=registry.example/peer:main\nAutoUpdate=registry\n",
		"zones/shared/demo-local/hive.conf":            "[updates]\npolicy=manual\n",
		"zones/shared/demo-local/demo-local.container": `[Container]
ContainerName=demo-local
Image=localhost/notes:dev
HealthCmd=true
[Service]
Restart=on-failure
TimeoutStartSec=120
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5
`,
		"zones/shared/demo-clock/hive.conf": "[updates]\npolicy=automatic\n",
		"zones/shared/demo-clock/demo-clock.container": `[Container]
ContainerName=demo-clock
Image=registry.example/clock:main
HealthCmd=wget -q -O /dev/null http://127.0.0.1:8080/version
[Service]
Restart=on-failure
TimeoutStartSec=120
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5
`,
	})
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	w.server.Releases = heldRelease{}
	w.server.LocalImages = func(context.Context, *plan.Zone) recovery.LocalStore {
		t.Error("receiver opened the owner's image store")
		return nil
	}
	w.install("sso = update\n")
	// An owner can inspect a hold. A receiver can only signal a check.
	if out, diag, code := w.hive("release", "status", "--app", "demo-clock", "--json"); code != 0 || diag != "" || !strings.Contains(out, `"held": true`) || strings.Contains(out, "demo-graph") {
		t.Fatal(code, out, diag)
	}
	w.caller.Store(ssoID)
	for app, want := range map[string]string{"demo-clock": "held", "demo-graph": "unmanaged", "demo-local": "manual"} {
		out, _, code := w.hive("release", "update", "--signal", "--app", app, "--json")
		var got map[string]any
		if code != 1 || json.Unmarshal([]byte(out), &got) != nil || len(got) != 3 ||
			got["app"] != app || got["ok"] != false || got["outcome"] != want {
			t.Fatalf("%s: %d %q", app, code, out)
		}
	}
	if out, _, code := w.hive("release", "update", "--signal", "--app", "demo-clock"); code != 1 || out != "demo-clock: held, automatic updates paused\n" {
		t.Fatalf("signal reply: %d %q", code, out)
	}
	// A receiver learns only the requested app's outcome.
	for _, path := range []string{wire.Signal, wire.SignalResult} {
		var out, diag bytes.Buffer
		code, err := client.New(w.socket).Stream(context.Background(), "POST", path, url.Values{"app": {"demo-clock"}}, &out, &diag)
		if code != 1 || err != nil || diag.Len() != 0 || !strings.Contains(out.String(), "held") || strings.Contains(out.String(), "demo-graph") || strings.Contains(out.String(), "shared") {
			t.Fatal(code, err, out.String(), diag.String())
		}
		for _, query := range []string{"", "?app=demo-clock&app=demo-graph", "?app=demo-clock&action=retry", "?app=demo-clock&only=0"} {
			conn := w.dial().send(post(path + query))
			conn.head(400)
			conn.Close()
		}
	}
	w.dial().send(post(wire.UpdateOnly + "?app=demo-clock")).head(403)
	w.dial().send(post(wire.Recovery + "?app=demo-clock&action=resume")).head(403)
	w.dial().send(get(wire.Status + "?app=demo-clock")).head(403)
	for _, path := range []string{wire.UpdateZone, wire.UpdateZoneResult, wire.UpdateAll, wire.UpdateAllResult} {
		w.dial().send(post(path)).head(403)
	}
	for _, command := range w.zones.commands() {
		if !strings.Contains(command, "hive-status") {
			t.Errorf("unexpected mutation or zone pass: %s", command)
		}
	}
}
