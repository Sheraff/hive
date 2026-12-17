package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
)

func TestDiagnoseArguments(t *testing.T) {
	for _, args := range [][]string{
		{}, {"web"}, {"web", "api"}, {"--app", "web", "api"}, {"--app", "web", "--path", "https://foo.test"}, {"--app", "web", "--path", "//foo.test"},
		{"--app", "web", "--path", "/a/../b"}, {"--app", "web", "--path", "/a?secret=x"}, {"--app", "web", "--path", "/a#x"},
		{"--app", "web", "--path", "/\r\nHost: foo.test"}, {"--app", "web", "--path", "/%2e"}, {"--app", "web", "--path=/", "--path=/"},
		{"--app", "web", "--path=/", "--host=evil@example.org"}, {"--app", "web", "--path=/", "--host=web.test:8443"},
		{"--app", "web", "--expect=200"}, {"--app", "web", "--host=foo.test"}, {"--app", "web", "--path=/", "--expect=500"},
		{"--app", "web", "--path=/", "--expect=2xx"}, {"--app", "web", "--path=/", "--expect=0200"},
		{"--zone", "apps", "--path=/"}, {"--zone", "apps", "--host=web.test"}, {"--zone", "apps", "--expect=200"},
	} {
		if _, _, code := run(t, nil, append([]string{"diagnose"}, args...)...); code != exitUsage {
			t.Errorf("%v returned %d", args, code)
		}
	}
	out, _, code := run(t, nil, "diagnose", "--app", "web", "--json")
	var report diagnosis
	if code != exitRefused || json.Unmarshal([]byte(out), &report) != nil || report.OK || report.App != "web" || len(report.Checks) != 1 {
		t.Errorf("missing service response %d: %s", code, out)
	}
}

func TestDiagnoseZoneRequiresMembership(t *testing.T) {
	const member = `{"name":"web","zone":"apps","unit":"web.service","state":"failed","systemd":{"active":"failed"}}`
	for _, body := range []string{
		statusWeb,
		`{` + statusHeader + `,"zone":"apps","zones":[{"name":"apps","state":"running","apps":[]}]}`,
		`{` + statusHeader + `,"zone":"apps","zones":[{"name":"apps","state":"running","apps":[` + member + `,` + member + `]}]}`,
		`{` + statusHeader + `,"zone":"private","zones":[{"name":"private","state":"running","apps":[]}]}`,
	} {
		out, diag, code := runEnv(t, statusReply(t, 200, body), "diagnose", "--zone", "apps", "--json")
		if code != exitRefused || diag != "" || !strings.Contains(out, `"apps": []`) || !strings.Contains(out, `"ok": false`) ||
			strings.Contains(out, "private") || strings.Contains(out, "web") {
			t.Error(code, out, diag)
		}
	}
}

func TestDiagnoseZone(t *testing.T) {
	for _, tc := range []struct {
		name, problem string
	}{
		{"healthy", ""},
		{"proxy", "installed file changed"},
		{"replaced", "no longer confirmed running"},
		{"moved", "Could not confirm the app"},
		{"missing", "Could not confirm the app"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "status.sock")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != wire.Status {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
				}
				p := look.Status{Time: time.Now(), Config: "/config"}
				z := look.Zone{Name: "apps", State: look.ZoneRunning}
				app := func(name string) look.App {
					return look.App{Name: name, Zone: z.Name, Unit: name + ".service", Quadlet: look.QuadletMatching,
						State: look.Running, Systemd: look.Unit{Active: "active"}, Container: &look.Container{Name: name, State: "running"}}
				}
				switch r.URL.RawQuery {
				case "stats=0&zone=apps":
					p.Zone, z.Apps = z.Name, []look.App{app("web"), app("db")}
				case "app=web&recent=0&stats=0", "app=db&recent=0&stats=0":
					p.App = r.URL.Query().Get("app")
					a := app(p.App)
					a.Hostnames = []string{p.App + ".test"}
					a.Detail = &look.Detail{ProxyChecked: true, InspectedState: "running", Secrets: []string{"private-key"}}
					if p.App == "web" {
						switch tc.name {
						case "proxy":
							a.Detail.ProxyProblem = tc.problem
						case "replaced":
							a.Detail.InspectedState = "exited"
						case "moved":
							z.Name, a.Zone, a.Detail.ProxyProblem = "private", "private", "private detail"
						case "missing":
							w.WriteHeader(404)
							json.NewEncoder(w).Encode(wire.Error{Error: "private details"})
							return
						}
					}
					z.Apps = []look.App{a}
				default:
					t.Errorf("unexpected status request %s", r.URL)
				}
				p.Zones = []look.Zone{z}
				json.NewEncoder(w).Encode(p)
			})}
			go server.Serve(ln)
			t.Cleanup(func() { server.Close() })

			env := Env{Socket: socket}
			out, diag, code := runEnv(t, env, "diagnose", "--zone", "apps", "--json")
			var result struct {
				Action, Zone string
				Apps         []diagnosis
				OK           bool
			}
			wantOK := tc.problem == ""
			if (code == exitDone) != wantOK || diag != "" || json.Unmarshal([]byte(out), &result) != nil ||
				result.Action != "diagnose" || result.Zone != "apps" || result.OK != wantOK || len(result.Apps) != 2 ||
				result.Apps[0].App != "web" || result.Apps[0].OK != wantOK || result.Apps[1].App != "db" || !result.Apps[1].OK ||
				strings.Contains(out, "private") || !strings.Contains(out, tc.problem) {
				t.Fatal(code, out, diag)
			}
			for _, d := range result.Apps {
				if d.Zone != "apps" || d.RouteState != "skipped" || d.Route != nil {
					t.Fatal(d)
				}
			}
			out, diag, code = runEnv(t, env, "diagnose", "--zone", "apps")
			if (code == exitDone) != wantOK || diag != "" || strings.Count(out, "no HTTPS request") != 2 ||
				!strings.Contains(out, "apps/web") || !strings.Contains(out, "apps/db") || strings.Contains(out, "private") || !strings.Contains(out, tc.problem) {
				t.Fatal(code, out, diag)
			}
		})
	}
}

func TestDiagnoseScope(t *testing.T) {
	const name = "web.home.example.org"
	for _, test := range []struct {
		label   string
		change  func(*look.Status, *look.App, *diagnosis)
		get, ok bool
	}{
		{"healthy", nil, true, true},
		{"no route by default", func(_ *look.Status, _ *look.App, d *diagnosis) { d.Route = nil }, false, true},
		{"wrong snapshot", func(p *look.Status, _ *look.App, _ *diagnosis) { p.App = "other" }, false, false},
		{"broken config", func(p *look.Status, _ *look.App, _ *diagnosis) { p.ConfigError = "bad file" }, false, false},
		{"unreadable sites", func(p *look.Status, _ *look.App, _ *diagnosis) { p.Notes = []string{"Caddy failed"} }, false, false},
		{"unapplied", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Quadlet = look.QuadletDesired }, false, false},
		{"moved", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Quadlet = look.QuadletInstalled }, false, false},
		{"changed site", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Detail.ProxyProblem = "site changed" }, false, false},
		{"older service", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Detail.ProxyChecked = false }, false, false},
		{"no host", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Hostnames = nil }, false, false},
		{"ambiguous", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Hostnames = append(a.Hostnames, "two.example.org") }, false, false},
		{"health changed", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Health = "unhealthy" }, true, false},
		{"bad health", func(_ *look.Status, a *look.App, _ *diagnosis) {
			a.Health, a.Detail.HealthCheck.Status = "unhealthy", "unhealthy"
		}, true, false},
		{"no container", func(_ *look.Status, a *look.App, _ *diagnosis) { a.Container = nil }, true, false},
		{"wrong status", func(_ *look.Status, _ *look.App, d *diagnosis) { d.Route.Expected = 200 }, true, false},
	} {
		t.Run(test.label, func(t *testing.T) {
			a := look.App{Name: "web", Quadlet: look.QuadletMatching, State: look.Running, Health: "healthy", Container: &look.Container{State: "running"}, Detail: &look.Detail{ProxyChecked: true, InspectedState: "running", HealthCheck: &look.HealthCheck{Status: "healthy"}}, Hostnames: []string{name}, PrivateHostnames: []string{name}}
			p := look.Status{App: "web", Zones: []look.Zone{{Name: "apps", State: look.ZoneRunning, Apps: []look.App{a}}}}
			d := diagnosis{App: "web", RouteState: "skipped", Route: &routeCheck{Path: "/login", Expected: 302}}
			if test.change != nil {
				test.change(&p, &p.Zones[0].Apps[0], &d)
			}
			calls := 0
			d.inspect(p, func(host, path string, private bool) (int, string) {
				calls++
				if host != name || path != "/login" || !private {
					t.Fatal(host, path, private)
				}
				return 302, ""
			})
			d.finish()
			if (calls == 1) != test.get || calls > 1 || d.OK != test.ok {
				t.Errorf("GET calls %d, report %+v", calls, d)
			}
			var b strings.Builder
			d.print(&b)
			wantRoute := "skipped"
			if test.get {
				wantRoute = "passed"
				if d.Route.Expected != 302 {
					wantRoute = "failed"
				}
			}
			if d.RouteState != wantRoute || strings.Contains(b.String(), "all hold") {
				t.Errorf("Expected route %s, got %s: %s", wantRoute, d.RouteState, b.String())
			}
			if test.label == "wrong status" && (!strings.Contains(b.String(), "HTTP 302 instead of 200") || !strings.Contains(b.String(), "hive logs --app web -n 50")) {
				t.Errorf("Missing expected or observed status or log command: %s", b.String())
			}
			b.Reset()
			d.print(look.Terminal{Writer: &b, Width: 50, Color: true})
			want := "33m"
			switch test.label {
			case "healthy", "no route by default":
				want = "32mRUNNING"
			case "broken config", "unreadable sites", "unapplied", "moved", "changed site", "bad health", "wrong status":
				want = "31mRUNNING"
			}
			if first, _, _ := strings.Cut(b.String(), "\n"); !strings.Contains(first, want) {
				t.Errorf("unexpected headline for %s: %q", test.label, first)
			}
		})
	}
}

func TestDiagnoseReleaseAndHealth(t *testing.T) {
	healthy := look.App{
		Name: "notes", State: look.Running, Quadlet: look.QuadletMatching, Health: "healthy",
		Hostnames: []string{"notes.example.org"}, Container: &look.Container{State: "running"},
		Detail: &look.Detail{ProxyChecked: true, InspectedState: "running", HealthCheck: &look.HealthCheck{Status: "healthy"},
			Revision: "untrusted\nlabel", ImageDigest: "invalid\nlabel", Secrets: []string{"private-key"}},
		Release: &look.Release{Policy: "automatic", Rejected: []string{pendingFixture().LastRejectedDigest()}},
	}
	stopped := healthy
	stopped.State, stopped.Health, stopped.Container, stopped.Detail = look.Stopped, "", nil, nil
	stopped.Release = &look.Release{Policy: "automatic", Pending: true, Held: true, RecoveryRequired: true}
	local, interrupted := healthy, stopped
	local.Release = &look.Release{Policy: "manual", Local: true, Held: true}
	interrupted.Release = &look.Release{Policy: "manual", Local: true, Held: true, Pending: true, RecoveryRequired: true}
	pinned, drifted := healthy, healthy
	pinned.Release = &look.Release{Pinned: true, Held: true}
	drifted.Release = &look.Release{Pinned: true, Held: true, Problem: "The observed image differs."}
	for _, tc := range []struct {
		app  look.App
		ok   bool
		want []string
	}{
		{local, true, []string{"Manual updates only."}},
		{pinned, true, []string{"RUNNING   apps/notes   The container passed its health check.", pinned.Release.Description()}},
		{drifted, false, []string{"The observed image differs."}},
		{interrupted, false, []string{"Manual updates only.", "Recovery required."}},
		{healthy, true, []string{"RUNNING   apps/notes   The container passed its health check.", "one rejected image", "hive diagnose --help"}},
		{stopped, false, []string{"STOPPED   apps/notes   Recovery required.", "may have changed data", "paused", "hive logs --app notes -n 50"}},
	} {
		p := look.Status{App: "notes", Zones: []look.Zone{{Name: "apps", State: look.ZoneRunning, Apps: []look.App{tc.app}}}}
		d := diagnosis{App: "notes", Action: "diagnose", RouteState: "skipped"}
		d.inspect(p, func(string, string, bool) (int, string) {
			t.Fatal("sent a GET without --path")
			return 0, ""
		})
		d.finish()
		var buf strings.Builder
		d.print(&buf)
		out := buf.String()
		if d.OK != tc.ok || d.Route != nil || d.RouteState != "skipped" {
			t.Fatalf("diagnosis %#v", d)
		}
		for _, want := range append(tc.want, "hive release status --app notes", "Local HTTPS check skipped", "no HTTPS request") {
			if !strings.Contains(out, want) {
				t.Errorf("missing %q in %s", want, out)
			}
		}
		body, err := json.Marshal(d)
		if tc.app.Release.Local && (strings.Contains(out, "automatic updates") || !strings.Contains(string(body), `"held":true`) || !strings.Contains(string(body), `"local":true`)) {
			t.Errorf("local release reported incorrectly: %s %s", out, body)
		}
		if tc.app.Release.Held && !strings.Contains(string(body), `"held":true`) {
			t.Errorf("lost the saved hold: %s", body)
		}
		if tc.app.Release.Pinned && (strings.Contains(out, "policy is unknown") || strings.Contains(strings.ToLower(out), "automatic updates") || !strings.Contains(string(body), `"pinned":true`)) {
			t.Errorf("pinned release reported incorrectly: %s %s", out, body)
		}
		if err != nil || strings.Contains(out+string(body), "label") || strings.Contains(out+string(body), "private-key") {
			t.Errorf("unexpected label or secret: %s %s", out, body)
		}
	}
}
