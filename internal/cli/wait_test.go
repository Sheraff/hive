package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
)

func TestWaitInputs(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{nil, "requires --app APP"},
		{[]string{"web", "--revision=1234567"}, "hive wait --app APP"},
		{[]string{"--app", "web"}, "needs --revision"},
		{[]string{"--zone", "apps", "--app", "web"}, "Choose one target"},
		{[]string{"--zone", "apps", "--timeout=0s"}, "positive duration"},
		{[]string{"--zone", "apps", "--revision=1234567"}, "require --app"},
		{[]string{"--zone", "apps", "--digest=sha256:" + strings.Repeat("b", 64)}, "require --app"},
		{[]string{"--zone", "apps", "--release-digest=sha256:" + strings.Repeat("b", 64)}, "require --app"},
		{[]string{"--app", "web", "--digest=sha256:0123"}, "--digest needs sha256:"},
		{[]string{"--app", "web", "--release-digest=sha256:0123"}, "hive release status --app web"},
		{[]string{"--group", "services", "--release-digest=sha256:" + strings.Repeat("b", 64)}, "Unknown option --group"},
		{[]string{"--app", "web", "--digest=" + strings.Repeat("a", 64)}, "--digest needs sha256:"},
		{[]string{"--app", "web", "--revision=1234567", "--digest=bad"}, "--digest needs sha256:"},
		{[]string{"--app", "web", "--revision=xyz1234"}, "7 to 64 hexadecimal digits"},
		{[]string{"--app", "web", "--revision=1234567", "--timeout=0s"}, "positive duration"},
		{[]string{"--app", "web", "--revision=1234567", "--timeout="}, "--timeout needs a value"},
		{[]string{"--app", "web", "--revision=1234567", "--revision=7654321"}, "--revision was given twice"},
	} {
		out, diag, code := runEnv(t, Env{}, append([]string{"wait"}, tc.args...)...)
		if code != exitUsage || out != "" || !strings.Contains(diag, tc.want) {
			t.Errorf("%v returned %d, %q, %q, want %q", tc.args, code, out, diag, tc.want)
		}
	}
}

func TestWaitZoneNeedsOneHealthySample(t *testing.T) {
	first := look.App{Name: "web", State: look.Running, Quadlet: look.QuadletMatching, ImageID: "image", Container: &look.Container{ID: "container", State: "running"}}
	second := first
	second.Name = "worker"
	old := look.App{Name: "removed", Quadlet: look.QuadletInstalled, State: look.Failed}
	w := zoneWait{Zone: "apps"}
	snapshot := func(apps ...look.App) look.Status {
		return look.Status{Zone: w.Zone, Zones: []look.Zone{{Name: w.Zone, State: look.ZoneRunning, Apps: apps}}}
	}
	for _, p := range []look.Status{snapshot(), snapshot(old)} {
		if err := w.observe(p); err == nil || w.Matched {
			t.Fatal("invalid zone passed", w)
		}
	}
	for _, checks := range [][2]string{{"healthy", "starting"}, {"unhealthy", "healthy"}, {"healthy", ""}} {
		first.Health, second.Health = checks[0], checks[1]
		if err := w.observe(snapshot(first, second, old)); err != nil || len(w.Apps) != 2 || w.Matched != (second.Health == "") {
			t.Fatal(w, err)
		}
	}
}

func TestWaitZoneReadiness(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*look.App)
		ready  bool
	}{
		{"healthy", func(a *look.App) { a.Health = "healthy" }, true},
		{"held", func(a *look.App) { a.Release = &look.Release{Held: true} }, true},
		{"pinned", func(a *look.App) { a.Release = &look.Release{Pinned: true, Held: true} }, true},
		{"rejected", func(a *look.App) { a.Release = &look.Release{Rejected: []string{"bad"}} }, true},
		{"pending", func(a *look.App) { a.Release = &look.Release{Pending: true} }, false},
		{"active", func(a *look.App) { a.Release = &look.Release{InProgress: true} }, false},
		{"recovery", func(a *look.App) { a.Release = &look.Release{RecoveryRequired: true} }, false},
		{"mismatch", func(a *look.App) { a.Release = &look.Release{Problem: "observed image differs"} }, false},
		{"missing image", func(a *look.App) { a.ImageID = "" }, false},
		{"container without ID", func(a *look.App) { a.Container.ID = "" }, false},
		{"unconfirmed container", func(a *look.App) { a.Container = nil }, false},
		{"changed file", func(a *look.App) { a.Quadlet = look.QuadletChanged }, false},
		{"unknown file", func(a *look.App) { a.Quadlet = look.QuadletUnverified }, false},
		{"unknown health", func(a *look.App) { a.Health = "unknown" }, false},
		{"stopped", func(a *look.App) { a.State = look.Stopped }, false},
		{"missing network", func(a *look.App) { a.Network = "zone.network" }, false},
		{"extra network", func(a *look.App) { a.Container.Networks = []string{"systemd-zone"} }, false},
		{"isolated", func(a *look.App) { a.Network = "none"; a.Container.Networks = []string{"extra"} }, false},
		{"member", func(a *look.App) { a.Network = "zone.network"; a.Container.Networks = []string{"systemd-zone"} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := look.App{State: look.Running, Quadlet: look.QuadletMatching, ImageID: "image", Container: &look.Container{ID: "container", State: "running"}}
			tc.change(&a)
			if problem := readinessProblem(a); (problem == "") != tc.ready {
				t.Fatal(a, problem)
			}
		})
	}
}

func TestWaitZoneBadFrames(t *testing.T) {
	for _, body := range []string{
		`{` + statusHeader + `,"zones":[{"name":"apps","state":"running","apps":[]}]}`,
		`{` + statusHeader + `,"zone":"apps","zones":[{"name":"apps","state":"running","apps":[]}]}`,
		`{` + statusHeader + `,"zone":"apps","configError":"private","zones":[{"name":"apps","state":"running","apps":[]}]}`,
	} {
		out, diag, code := runEnv(t, statusReply(t, 200, body), "wait", "--zone", "apps", "--json")
		if code != exitRefused || diag != "" || !strings.Contains(out, `"zone": "apps"`) || strings.Contains(out, "private") || !strings.Contains(out, `"outcome": "refused"`) {
			t.Fatal(code, out, diag)
		}
	}
}

func TestWaitBuildFromStatus(t *testing.T) {
	sha := strings.Repeat("a", 40)
	a := look.App{Name: "web", Unit: "web.service", Zone: "apps", State: look.Running, ImageID: "image",
		Systemd: look.Unit{Active: "active"}, Container: &look.Container{Name: "web", State: "running", ImageID: "image"},
		Detail: &look.Detail{InspectedState: "running", Revision: sha}}
	p := look.Status{App: a.Name, Time: time.Now(), Config: "/config", Zones: []look.Zone{{Name: a.Zone, State: look.ZoneRunning, Apps: []look.App{a}}}}
	data, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	out, diag, code := runEnv(t, statusReply(t, 200, string(data)), "wait", "--app", "web", "--revision", sha[:7], "--json")
	var got observation
	if code != 0 || diag != "" || json.Unmarshal([]byte(out), &got) != nil || !got.Matched || got.App != "web" || got.Zone != "apps" || got.Revision != sha {
		t.Fatal(code, out, diag)
	}
}

func TestWaitForHealthyRevision(t *testing.T) {
	sha := strings.Repeat("a", 40)
	p := look.Status{App: "web", Zones: []look.Zone{{Apps: []look.App{{Name: "web", State: look.Running, Container: &look.Container{State: "running"}, ImageID: "image", Detail: &look.Detail{InspectedState: "running"}}}}}}
	a := &p.Zones[0].Apps[0]
	for _, tt := range []struct {
		requested, label, health, state string
		match                           bool
	}{
		{sha, strings.ToUpper(sha), "healthy", look.Running, true},
		{sha[:7], sha, "", look.Running, true},
		{sha[:7], sha[:7], "healthy", look.Running, false},
		{sha, sha + strings.Repeat("0", 24), "healthy", look.Running, false},
		{sha, sha, "starting", look.Running, false},
		{sha, sha, "unhealthy", look.Running, false},
		{sha, sha, "healthy", look.Stopped, false},
		{sha, "", "healthy", look.Running, false},
		{sha, "b" + sha[1:], "healthy", look.Running, false},
	} {
		a.Detail.Revision, a.Health, a.State = tt.label, tt.health, tt.state
		a.Detail.HealthCheck = nil
		if tt.health != "" {
			a.Detail.HealthCheck = &look.HealthCheck{Status: tt.health}
		}
		o := observation{App: "web", Requested: tt.requested}
		if err := o.observe(p); err != nil || o.Matched != tt.match {
			t.Errorf("%+v => %+v %v", tt, o, err)
		}
	}
}

func TestChangedDuringInspection(t *testing.T) {
	sha := strings.Repeat("a", 40)
	for _, raw := range []string{"[]", `[{"State":{"Status":"exited"}}]`, `[{"State":{"Status":"running","Health":{"Status":"unhealthy"}}}]`} {
		a := look.App{Name: "web", State: look.Running, Quadlet: look.QuadletMatching, Health: "healthy", ImageID: "image", Container: &look.Container{State: "running"}, Detail: &look.Detail{Revision: sha, ProxyChecked: true}}
		if err := look.ParseInspect(raw, a.Detail); err != nil {
			t.Fatal(err)
		}
		p := look.Status{App: "web", Zones: []look.Zone{{Name: "z", State: look.ZoneRunning, Apps: []look.App{a}}}}
		o := observation{App: "web", Requested: sha}
		if err := o.observe(p); err != nil || o.Matched || o.Problem == "" {
			t.Error(raw, o, err)
		}
		if o.Health != "" {
			t.Errorf("wait repeated unconfirmed health %q", o.Health)
		}
		d := diagnosis{App: "web"}
		d.inspect(p, nil)
		d.Close()
		if d.OK || d.Health != "" {
			t.Fatal("diagnosis accepted stale health", raw)
		}
		for _, c := range d.Checks {
			if c.Part == "health" && c.OK {
				t.Fatal("diagnosis printed a passing health check", raw)
			}
		}
		p.Zones[0].Apps[0].State = look.Starting
		d = diagnosis{App: "web"}
		d.inspect(p, nil)
		if d.Health != "" {
			t.Fatal("diagnosis repeated stale health while starting", raw)
		}
	}
}

func TestWaitForExactImage(t *testing.T) {
	digest := "sha256:" + strings.Repeat("b", 64)
	sha := strings.Repeat("a", 40)
	a := look.App{Name: "web", State: look.Running, ImageID: "image", Container: &look.Container{State: "running"}, Detail: &look.Detail{InspectedState: "running", ImageDigest: digest}}
	p := look.Status{App: "web", Zones: []look.Zone{{Apps: []look.App{a}}}}
	o := observation{App: "web", RequestedDigest: digest}
	check := func(match bool) {
		t.Helper()
		if err := o.observe(p); err != nil || o.Matched != match {
			t.Fatalf("%+v %v", o, err)
		}
	}
	check(true) // unlabeled image
	p.Zones[0].Apps[0].Release = &look.Release{Pending: true, Problem: "interrupted"}
	check(false)
	if !strings.Contains(o.Problem, "interrupted") {
		t.Fatal(o)
	}
	p.Zones[0].Apps[0].Release = &look.Release{Held: true}
	check(true)
	o.Requested = sha
	check(false)
	a.Detail.Revision = sha
	check(true)
	a.Detail.ImageDigest = "sha256:" + strings.Repeat("c", 64)
	check(false)
	a.Detail.ImageDigest = ""
	check(false)
	a.Detail.ImageDigest = digest
	a.Detail.InspectedState = "exited"
	check(false)
}

func TestWaitMissingBuild(t *testing.T) {
	live, want := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	a := look.App{Name: "web", State: look.Running, ImageID: "image", Container: &look.Container{State: "running"}, Detail: &look.Detail{InspectedState: "running", ImageDigest: live}}
	p := look.Status{App: "web", Zones: []look.Zone{{Apps: []look.App{a}}}}
	o := observation{App: "web", RequestedDigest: want}
	for _, tc := range []struct {
		guard                 *look.Release
		config, hint, command string
	}{
		{&look.Release{Held: true}, "", "on hold", "hive release status --app web"},
		{&look.Release{Policy: "automatic", Held: true}, "", "on hold", "hive release status --app web"},
		// These holds stop nothing, so they do not explain the missing build.
		{&look.Release{Policy: "manual", Held: true}, "", "", ""},
		{&look.Release{Policy: "manual", Local: true, Held: true}, "", "", ""},
		{&look.Release{Pinned: true, Held: true}, "", "", ""},
		{&look.Release{Rejected: []string{want}}, "", "rejected the requested digest", "hive release status --app web"},
		{&look.Release{Rejected: []string{"sha256:" + strings.Repeat("c", 64)}}, "", "", ""},
		{nil, "invalid config", "cannot load the configuration", "hive validate"},
	} {
		p.ConfigError = tc.config
		p.Zones[0].Apps[0].Release = tc.guard
		a.Detail.ImageDigest = live
		if err := o.observe(p); err != nil || o.Matched || !strings.Contains(o.Problem, tc.hint) || (tc.hint == "" && o.Problem != "") {
			t.Fatal(tc, o, err)
		}
		if tc.command == "" && len(o.Next) != 0 || tc.command != "" && (len(o.Next) != 1 || o.Next[0].Command != tc.command || o.Next[0].Purpose == "") {
			t.Fatal("wrong advice for missing build", tc, o.Next)
		}
		// The requested digest is present. A missing label is a separate issue.
		a.Detail.ImageDigest = want
		o.Requested = "abcdef0"
		if err := o.observe(p); err != nil || o.Matched || o.Problem != "" || len(o.Next) != 0 {
			t.Fatal(tc, o, err)
		}
		o.Requested = ""
		if err := o.observe(p); err != nil || !o.Matched || o.Problem != "" || len(o.Next) != 0 {
			t.Fatal(tc, o, err)
		}
	}
}

func TestWaitGuardedManifest(t *testing.T) {
	index, manifest := "sha256:"+strings.Repeat("a", 64), "sha256:"+strings.Repeat("b", 64)
	a := look.App{Name: "web", State: look.Running, ImageID: "image", Container: &look.Container{State: "running"},
		Detail:  &look.Detail{InspectedState: "running", ImageDigest: index},
		Release: &look.Release{Held: true, VerifiedDigest: manifest},
	}
	o := observation{App: "web", RequestedReleaseDigest: manifest, RequestedDigest: index}
	check := func(want bool, hint string) {
		t.Helper()
		err := o.observe(look.Status{App: "web", Zones: []look.Zone{{Apps: []look.App{a}}}})
		if err != nil || o.Matched != want || !strings.Contains(o.Problem, hint) {
			t.Fatalf("want %t %q, got %+v %v", want, hint, o, err)
		}
	}
	check(true, "")
	o.RequestedDigest = manifest
	check(false, "saved release matches")
	if len(o.Next) != 1 || !strings.Contains(o.Next[0].Purpose, "--release-digest") || o.Next[0].Command != "hive wait --help" {
		t.Fatal(o.Next)
	}
	o.RequestedDigest = ""
	check(true, "")
	o.Requested = "1234567"
	check(false, "")
	o.Requested = ""
	a.Release.Problem = "The observed image differs"
	check(false, "differs")
	a.Release.Problem = ""
	a.Release.Pending = true
	check(false, "")
	a.Release = nil
	check(false, "No verified release")
	if o.VerifiedDigest != "" {
		t.Fatal("previous release leaked into new observation")
	}
}

func TestWaitResult(t *testing.T) {
	var out, diag bytes.Buffer
	env := Env{Stdout: &out, Stderr: &diag}
	sha := strings.Repeat("a", 40)
	o := observation{App: "web", Requested: sha[:7]}
	app := look.App{Name: "web", Zone: "apps", State: look.Running, Health: "starting", ImageID: "image", Container: &look.Container{State: "running"},
		Detail: &look.Detail{InspectedState: "running", Revision: sha, ImageDigest: "sha256:" + strings.Repeat("b", 64), HealthCheck: &look.HealthCheck{Status: "starting"}}}
	p := look.Status{App: "web", Zones: []look.Zone{{Name: "apps", Apps: []look.App{app}}}}
	if err := o.observe(p); err != nil || o.Matched || o.Zone != "apps" {
		t.Fatal(o, err)
	}
	if code := o.finish(env, false, 3*time.Second); code != exitRefused || out.Len() != 0 {
		t.Fatal(code, out.String(), diag.String())
	}
	for _, want := range []string{"TIMEOUT   apps/web", "3s", "Expected\nRevision " + sha[:7] + "\n", "Last observation\nState    running\nHealth   starting\nRevision " + sha, "health.\n  hive diagnose --app web", "rolled back.\n  hive history --app web"} {
		if !strings.Contains(diag.String(), want) || strings.Contains(diag.String(), o.ImageDigest) {
			t.Fatalf("want %q in timeout for revision only, got %q", want, diag.String())
		}
	}
	diag.Reset()
	var result observation
	if code := o.finish(env, true, time.Second); code != exitRefused || diag.Len() != 0 || json.Unmarshal(out.Bytes(), &result) != nil ||
		result.Matched || result.Zone != "apps" || result.App != "web" || result.Revision != sha || len(result.Next) != 2 || result.Next[0].Command != "hive diagnose --app web" || result.Next[1].Command != "hive history --app web" {
		t.Fatal(code, out.String(), diag.String())
	}
	out.Reset()
	observed := &p.Zones[0].Apps[0]
	observed.Health, observed.Detail.HealthCheck.Status = "healthy", "healthy"
	if err := o.observe(p); err != nil || !o.Matched {
		t.Fatal(o, err)
	}
	if code := o.finish(env, false, time.Second); code != exitDone || diag.Len() != 0 || !strings.Contains(out.String(), "READY   apps/web") ||
		!strings.Contains(out.String(), "health check passed") || !strings.Contains(out.String(), sha) || strings.Contains(out.String(), o.ImageDigest) {
		t.Fatal(code, out.String(), diag.String())
	}
	out.Reset()
	result = observation{}
	if code := o.finish(env, true, time.Second); code != exitDone || json.Unmarshal(out.Bytes(), &result) != nil || result.Zone != "apps" || !result.Matched {
		t.Fatal(code, out.String())
	}
	observed.Zone = "other"
	if err := o.observe(p); err == nil {
		t.Fatal("accepted conflicting zone names")
	}
}

func TestWaitBeforeFirstSample(t *testing.T) {
	var out, diag bytes.Buffer
	env := Env{Stdout: &out, Stderr: &diag}
	o := observation{App: "web", Requested: "1234567"}
	if code := o.finish(env, false, time.Second); code != exitRefused || !strings.HasPrefix(diag.String(), "TIMEOUT   web   ") ||
		!strings.Contains(diag.String(), "no status") {
		t.Fatal(code, diag.String())
	}
	if code := o.finish(env, true, time.Second); code != exitRefused || !json.Valid(out.Bytes()) || strings.Contains(out.String(), `"zone"`) {
		t.Fatal(code, out.String())
	}
}
