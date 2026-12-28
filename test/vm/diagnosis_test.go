//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/testkit"
)

// Break a different zone, then take the config away altogether. The owner
// can still see and enter web. Neither bad edit can restart the container.
func TestDiagnosis(t *testing.T) {
	chain(t,
		step{"a machine with its apps", installed},
		step{"preview during a live Hive call in another zone", previewDuringCall},
		step{"restrict shell access without restarting either app", rootOnlyShell},
		step{"diagnose through a broken edit", diagnose},
		step{"native preview catches bad Quadlet options", previewQuadlet},
		step{"owner diagnostic route checks", diagnoseRoutes},
	)
}

// A followed log holds a real transient unit open for the entire scan.
// The same overlap with a status sample depends on sub-second timing.
func previewDuringCall(t *testing.T, m *machine) {
	out := m.must(t, asOwner+`set -eu
setpriv --reuid owner --regid owner --init-groups -- hive logs --app web -f </dev/null >/dev/null 2>&1 &
client=$!
trap 'kill "$client" 2>/dev/null || true; wait "$client" 2>/dev/null || true' EXIT
for attempt in {1..50}; do
	set -- /run/user/2000/systemd/transient/hive-call-*.service
	[ -f "$1" ] && break
	sleep 0.1
done
test -f "$1"
owner hive apply --zone beta --dry-run --json
test -f "$1"
`)
	var preview struct{ Notes []string }
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatal(err, out)
	}
	if strings.Contains(strings.Join(preview.Notes, "\n"), "hive-call-") {
		t.Fatal("preview warned about the running log request", out)
	}
}

func rootOnlyShell(t *testing.T, m *machine) {
	const policy = configDir + "/zones/alpha/zone.conf"
	web, api := m.started(t, "alpha", "web"), m.started(t, "alpha", "api")
	m.must(t, "echo shell = root-only >"+policy)
	checkPolicy := func(declared, installed bool) {
		t.Helper()
		for cmd, want := range map[string]bool{"list": declared, "status": installed} {
			out := m.must(t, asOwner+"owner hive "+cmd+" --zone alpha")
			if strings.Contains(out, "Root-only shell access in alpha.") != want {
				t.Fatalf("hive %s expected root-only %t: %s", cmd, want, out)
			}
		}
	}
	checkPolicy(true, false)
	m.must(t, asOwner+"owner hive apply --zone alpha")
	refuse := func(cmd, reason string) {
		t.Helper()
		out, code := m.sh(asOwner + cmd + " </dev/null")
		if code != 1 || !strings.Contains(out, reason) {
			t.Fatalf("%s: expected refusal %q, got %d: %s", cmd, reason, code, out)
		}
	}
	const denied = "Shell access to this zone requires root."
	refuse("owner hive shell --app web -- id", denied)
	refuse("script -qec 'setpriv --reuid owner --regid owner --init-groups -- hive shell --app api' /dev/null", denied)
	m.must(t, asOwner+"owner hive shell --app site -- id </dev/null && hive shell --app web -- id </dev/null")

	m.must(t, "rm "+policy)
	checkPolicy(false, true)
	refuse("owner hive apply --all", "Only root can remove shell = root-only")
	refuse("owner hive shell --app api", denied)
	m.must(t, asOwner+"hive apply --zone alpha && owner hive shell --app web -- id </dev/null")
	checkPolicy(false, false)
	if m.started(t, "alpha", "web") != web || m.started(t, "alpha", "api") != api {
		t.Error("changing shell access restarted an app")
	}
}

func diagnose(t *testing.T, m *machine) {
	started := m.started(t, "alpha", "web")
	for _, edit := range []struct{ script, problem string }{
		{"printf '[Container]\nPublishPort=invalid\n' >" + configDir + "/zones/beta/site/site.container", "site.container"},
		{"mv " + configDir + " " + configDir + ".away", "does not exist"},
	} {
		m.must(t, edit.script)
		out := m.must(t, asOwner+"owner hive status --app web --json")
		var picture look.Status
		if err := json.Unmarshal([]byte(out), &picture); err != nil {
			t.Fatal(err)
		}
		testkit.Wants(t, "the config error", picture.ConfigError, edit.problem)
		if len(picture.Zones) != 1 || len(picture.Zones[0].Apps) != 1 {
			t.Fatalf("wanted web alone, got %s", out)
		}
		app := picture.Zones[0].Apps[0]
		if app.Name != "web" || app.Zone != "alpha" || !app.Up() || app.Quadlet != look.QuadletUnverified ||
			app.Detail == nil || app.Detail.Source != "" || app.Detail.Installed == "" || len(app.Ports)+len(app.Hostnames) > 0 {
			t.Errorf("web with no usable config: %s", out)
		}
		diagnoseJSON(t, m, "web --path /hostname", 1, edit.problem, `"state": "running"`, `"health": "healthy"`, "Skipped")
		if out, code := m.sh(asOwner + "owner hive restart --app web"); code == 0 {
			t.Errorf("restart succeeded with no usable config: %s", out)
		}
	}
	out := m.must(t, asOwner+`owner hive shell --app web -- sh -c 'echo diagnostic-line >/proc/1/fd/1' </dev/null &&
owner hive logs --app web -n 50`)
	testkit.Wants(t, "the journal after shell", out, "diagnostic-line")
	testkit.Wants(t, "zone journal with a broken draft", m.must(t, asOwner+"owner hive logs --zone alpha --since=-15m"), "[web] diagnostic-line")
	m.sendConfig(t)
	testkit.Wants(t, "restored config", m.must(t, asOwner+"owner hive status --app web --json"), `"quadlet": "matching"`)
	if m.started(t, "alpha", "web") != started {
		t.Error("web restarted during diagnosis")
	}
}

// Hive passes unknown Quadlet keys through. Native preflight should reject
// a bad key while the healthy installed version continues to run.
func previewQuadlet(t *testing.T, m *machine) {
	started := m.started(t, "alpha", "web")
	const preview = asOwner + "owner hive apply --all --dry-run --json"
	m.must(t, `sed -i '/^\[Container\]$/a InvalidHiveTestKey=yes' `+configDir+"/zones/alpha/web/web.container")
	out, status := m.sh(preview)
	if status != 1 || !json.Valid([]byte(out)) {
		t.Fatalf("expected a refusal as JSON, got %d: %s", status, out)
	}
	testkit.Wants(t, "native preflight", out, `"preflight": "failed"`, "Quadlet", `"changes": []`)
	m.sendConfig(t)
	out = m.must(t, preview)
	if !json.Valid([]byte(out)) {
		t.Fatal(out)
	}
	testkit.Wants(t, "clean preview", out, `"preflight": "passed"`, `"changes": []`)
	if m.started(t, "alpha", "web") != started {
		t.Error("dry run restarted web")
	}
}

func diagnoseJSON(t *testing.T, m *machine, args string, want int, parts ...string) {
	t.Helper()
	out, code := m.sh(asOwner + "owner hive diagnose --app " + args + " --json")
	if code != want || !json.Valid([]byte(out)) {
		t.Fatalf("diagnose %s exited %d: %s", args, code, out)
	}
	testkit.Wants(t, "diagnose "+args, out, parts...)
	wantsNot(t, "diagnosis omits response bodies", out, "response-body-marker")
}

func diagnoseRoutes(t *testing.T, m *machine) {
	const web = "zones/alpha/web/web.container"
	const site = "zones/beta/site/proxy.caddy"
	diagnoseJSON(t, m, "web --path /hostname", 0, `"status": 200`, `"host": "web.hive.test"`)
	diagnoseJSON(t, m, "web --host site.hive.test --path /hostname", 1, "Choose a concrete --host")
	m.must(t, "echo '# pending change' >>"+configDir+"/"+web)
	diagnoseJSON(t, m, "web --path /hostname", 1, `"quadlet": "changed"`, "Skipped")
	m.sendConfig(t)
	m.must(t, "echo '# pending route' >>"+configDir+"/zones/alpha/web/proxy.caddy")
	diagnoseJSON(t, m, "web --path /hostname", 1, "web.caddy", "Skipped")
	m.sendConfig(t)

	// Give the healthy app a failing CGI endpoint. Its health check stays on
	// /hostname. Exercise private ingress on a separate, multi-host app.
	m.edit(t, web, func(s string) string {
		return strings.Replace(s, "Exec=httpd -f -p 8080 -h /etc", `Exec=sh -c 'mkdir -p /tmp/www/cgi-bin; cp /etc/hostname /tmp/www/hostname; echo "#!/bin/sh" >/tmp/www/cgi-bin/report; echo "echo Status: 500 Failed; echo Content-Type: text/plain; echo; echo response-body-marker" >>/tmp/www/cgi-bin/report; chmod +x /tmp/www/cgi-bin/report; exec httpd -f -p 8080 -h /tmp/www'`, 1)
	})
	m.must(t, `ip link add tailscale0 type dummy && ip link set tailscale0 up
ip addr add 100.64.0.2/32 dev tailscale0 && ip -6 addr add fd7a:115c:a1e0::2/128 dev tailscale0 nodad
echo 'private = home.example.com' >>/etc/hive/hive.conf`)
	m.edit(t, "Caddyfile", func(s string) string {
		return strings.Replace(s, "import sites/*.caddy", privateBlocks+"import sites/*.caddy", 1)
	})
	m.edit(t, "zones/alpha/web/proxy.caddy", func(s string) string {
		return strings.Replace(s, "import site", "import site\n\tredir /login /hostname 302\n\trewrite /internal* /hostname", 1)
	})
	m.edit(t, site, func(s string) string { return s + privateSite })
	m.sendConfig(t)
	m.applyOK(t)
	// All three paths would reach /hostname. Only the peer address changes,
	// and a forwarded header claiming loopback must not grant access.
	for _, path := range []string{"/internal", "/internal/example", "/internalized"} {
		for _, peer := range []string{"127.0.0.1", "100.64.0.2", m.address} {
			got, code := m.sh("curl -s -m 5 --http1.1 -o /dev/null -w '%{http_code}' --interface " + peer +
				" -H 'X-Forwarded-For: 127.0.0.1' --resolve web.hive.test:443:127.0.0.1 https://web.hive.test" + path)
			if peer == m.address && path != "/internalized" {
				if got != "000" || code != 52 {
					t.Errorf("%s from %s: expected a closed connection, got %q (curl %d)", path, peer, got, code)
				}
			} else if got != "200" || code != 0 {
				t.Errorf("%s from %s: expected HTTP 200, got %q (curl %d)", path, peer, got, code)
			}
		}
	}
	started := m.started(t, "alpha", "web")
	diagnoseJSON(t, m, "web", 0, `"health": "healthy"`)
	diagnoseJSON(t, m, "web --path /cgi-bin/report", 1, `"status": 500`, `"health": "healthy"`, "hive logs --app web")
	diagnoseJSON(t, m, "web --path /login --expect 302", 0, `"status": 302`)
	diagnoseJSON(t, m, "web --path /absent --expect 404", 0, `"status": 404`)
	diagnoseJSON(t, m, "site --path /hostname", 1, "--host")
	diagnoseJSON(t, m, "site --host site.home.example.com --path /hostname", 0, `"private": true`, `"status": 200`)
	if m.started(t, "alpha", "web") != started {
		t.Error("diagnosis restarted web")
	}
}
