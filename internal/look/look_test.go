package look

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

// The files in testdata are what systemd 257 and Podman 5.4 answered in the
// test machine (test/vm), as they were: one zone with the apps api (stopped
// with "systemctl stop"), upd (its container healthy, its unit still
// starting for systemd) and web (running).
func sample(t *testing.T, name string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestParseUnits(t *testing.T) {
	units := ParseUnits(sample(t, "units.txt"))
	want := map[string]Unit{
		"api.service": {Load: "loaded", Active: "failed", Sub: "failed", Result: "exit-code", ActiveSince: 1796862808, StartedAt: 1796862808,
			ExitStatus: 143, TimeoutStartSec: 60, Invocation: "b2bdeae962bd40f0823fcf16714e9335", MemoryPeak: 46198784},
		"upd.service": {Load: "loaded", Active: "activating", Sub: "start", Result: "success", ActiveSince: 1796862958, StartedAt: 1796862958,
			MainPID: 14504, TimeoutStartSec: 15, Invocation: "c00033e42e594fcb89f343407342539a", MemoryPeak: 45924352},
		"web.service": {Load: "loaded", Active: "active", Sub: "running", Result: "success", ActiveSince: 1796862877, StartedAt: 1796862877,
			MainPID: 13435, TimeoutStartSec: 60, Invocation: "dd9a81792ad04f7f9e256bdc6e267185", MemoryPeak: 41484288},
		// A unit that is not installed: "[not set]" and empty times are 0.
		"nosuch.service": {Load: "not-found", Active: "inactive", Sub: "dead", Result: "success", TimeoutStartSec: 90},
	}
	if !reflect.DeepEqual(units, want) {
		t.Errorf("got %+v", units)
	}
	if got := ParseUnits(""); len(got) != 0 {
		t.Errorf("no answer gave %v", got)
	}
}

func TestSpan(t *testing.T) {
	for text, want := range map[string]int64{
		"1min 30s": 90, "15s": 15, "1min": 60, "2h 5min": 7500, "infinity": 0, "": 0, "500ms": 0, "1d": 86400, "soon": 0,
		// What a zone's systemd can be made to say, and no systemd prints.
		"1000000000s": 1000000000, "1e30s": 0, "-5s": 0, "NaNs": 0, "Infs": 0, "99999999999999999999y": 0,
	} {
		if got := Span(text); got != want {
			t.Errorf("Span(%q) = %d, want %d", text, got, want)
		}
	}
}

func TestParseContainers(t *testing.T) {
	containers, err := ParseContainers(sample(t, "ps.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(containers) != 2 {
		t.Fatalf("got %d containers", len(containers))
	}
	web := containers[0]
	if host, ok := publishedPort(web.published, 8080, 2000); !ok || host != 20000 {
		t.Errorf("web port 8080: got host port %d, want 20000", host)
	}
	web.Labels = nil
	web.published = nil
	want := Container{Name: "web", Networks: []string{}, ID: "21fa5eaaff968b4d2b020106ec70f4a48f2ed822a266691d76bc7fb205d33c43", State: "running", Health: "healthy",
		Status: "Up About a minute (healthy)", StartedAt: 1796862877, Image: "quay.io/prometheus/busybox:latest",
		ImageID: "ce5c482be367dacc6ddcc7eacc7b09a2aeb5f1aaf8517f3032667446e096d97b"}
	if !reflect.DeepEqual(web, want) {
		t.Errorf("got %+v", web)
	}
	if upd := containers[1]; upd.Name != "upd" || upd.Health != "healthy" || upd.Image != "localhost/upd:latest" {
		t.Errorf("got %+v", upd)
	}
	// A zone that runs nothing, and an answer that is not JSON.
	if got, err := ParseContainers("[]\n"); err != nil || len(got) != 0 {
		t.Errorf("an empty list gave %v, %v", got, err)
	}
	for _, text := range []string{"", "\n", "null", "{}", "SECRET: no such thing", `[{"Names":["SECRET"]`, `[{"Names":"SECRET"}]`, `[{"Id":"SECRET"}]`, `[{"Names":[""]}]`} {
		if got, err := ParseContainers(text); err == nil || got != nil || strings.Contains(err.Error(), "SECRET") {
			t.Errorf("the answer %q gave %v, %v", text, got, err)
		}
	}
	// The health is read from Podman's sentence, whatever stands before.
	for status, want := range map[string]string{
		"Up 4 hours (healthy)": "healthy", "Up 2 seconds (starting)": "starting", "Up 3 days (unhealthy)": "unhealthy",
		"Up 3 days": "", "Exited (1) 2 minutes ago": "", "Created": "",
	} {
		got, err := ParseContainers(`[{"Names":["x"],"Status":"` + status + `"}]`)
		if err != nil || len(got) != 1 || got[0].Health != want {
			t.Errorf("the status %q gave %+v, %v", status, got, err)
		}
	}
}

func TestParseSamples(t *testing.T) {
	samples := ParseSamples(sample(t, "stats.txt") + "not a line of numbers\nweb|x|1|2|3\n")
	want := map[string]Sample{
		"web": {Name: "web", ContainerID: "21fa5eaaff968b4d2b020106ec70f4a48f2ed822a266691d76bc7fb205d33c43", CPUNano: 11746000,
			MemoryBytes: 94208, MemoryLimit: 2069430272, Processes: 2, AtNano: 1796862963893662032},
		"upd": {Name: "upd", ContainerID: "cce61ecbb555e5abe9f43908a6675337b638054b4bde908ebac5834f5800af5c", CPUNano: 7196000,
			MemoryBytes: 192512, MemoryLimit: 2069430272, Processes: 2, AtNano: 1796862963893939117},
	}
	if !reflect.DeepEqual(samples, want) {
		t.Errorf("got %+v", samples)
	}
}

func TestCPUPercent(t *testing.T) {
	before := Sample{ContainerID: "a", CPUNano: 1_000_000_000, AtNano: 10_000_000_000}
	// Half a processor for two seconds.
	if got := CPUPercent(before, Sample{ContainerID: "a", CPUNano: 2_000_000_000, AtNano: 12_000_000_000}); got == nil || *got != 50 {
		t.Errorf("got %v", got)
	}
	for name, after := range map[string]Sample{
		"another container (the app was restarted)": {ContainerID: "b", CPUNano: 2_000_000_000, AtNano: 12_000_000_000},
		"no time between the two":                   {ContainerID: "a", CPUNano: 2_000_000_000, AtNano: 10_000_000_000},
		"less used than before":                     {ContainerID: "a", CPUNano: 500, AtNano: 12_000_000_000},
	} {
		if got := CPUPercent(before, after); got != nil {
			t.Errorf("%s: got %v, want nothing", name, *got)
		}
	}
}

func TestReleaseSummary(t *testing.T) {
	for _, tc := range []struct {
		release Release
		want    string
	}{
		{Release{Policy: "automatic"}, "Automatic updates enabled"},
		{Release{Policy: "manual"}, "Manual updates only"},
		{Release{Policy: "automatic", Held: true}, "on hold"},
		{Release{Policy: "automatic", Rejected: []string{"one"}}, "1 rejected build."},
		{Release{Policy: "automatic", Rejected: []string{"one", "two"}}, "2 rejected builds."},
		{Release{Problem: "Recovery required", RecoveryRequired: true}, "interrupted deployment"},
		{Release{Problem: "Recovery required"}, "Recovery required"},
	} {
		if got := tc.release.Summary("web"); !strings.Contains(got, tc.want) || strings.Count(got, "hive release status --app web") != 1 {
			t.Fatal(got)
		}
	}
}

func TestParseInspect(t *testing.T) {
	var d Detail
	if err := ParseInspect(sample(t, "inspect.json"), &d); err != nil {
		t.Fatal(err)
	}
	if err := ParseImage(sample(t, "image.json"), &d); err != nil {
		t.Fatal(err)
	}
	h := d.HealthCheck
	if h == nil || h.Status != "healthy" || h.FailingStreak != 0 || h.LastExitCode != 0 || h.LastAt < 1796862877 || h.LastMillis <= 0 || h.LastMillis > 5000 {
		t.Errorf("health check: %+v", h)
	}
	if d.ContainerCreated != 1796862877 || !strings.HasPrefix(d.ImageDigest, "sha256:") || d.ImageCreated < 1700000000 {
		t.Errorf("got %+v", d)
	}
	// No such container: Podman's list is empty, and nothing is filled in.
	var none Detail
	if err := ParseInspect("[]", &none); err != nil || none.HealthCheck != nil {
		t.Errorf("an empty list gave %+v, %v", none, err)
	}
	if err := ParseImage("[]", &none); err != nil {
		t.Error(err)
	}
}

func logLines(t *testing.T, file string) []LogLine {
	t.Helper()
	var out []LogLine
	for line := range strings.SplitSeq(strings.TrimSpace(sample(t, file)), "\n") {
		entry, err := ParseLogLine(line)
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, entry)
	}
	return out
}

func TestParseLogLine(t *testing.T) {
	lines := logLines(t, "journal-app.ndjson")
	want := []LogLine{
		{Time: 1796861154946222, Text: "hello-from-web", Container: "2fe30eff1a09"},
		{Time: 1796861154947320, Text: "err-from-web", Container: "2fe30eff1a09", Err: true},
		{Time: 1796862877202862, Text: "before-restart", Container: "ae0d762dfb0e"},
	}
	if len(lines) < 3 || !reflect.DeepEqual(lines[:3], want) {
		t.Errorf("got %+v", lines)
	}
	utc := time.UTC
	if got := lines[1].Format(utc); got != "2026-12-10 00:05:54 err-from-web" {
		t.Errorf("formatted as %q", got)
	}
	// What systemd wrote about the unit is marked as its own.
	unit := logLines(t, "journal-unit.ndjson")
	if got := unit[2].Format(utc); got != "2026-12-10 00:35:58 [systemd] Stopped upd.service - upd, a test app." {
		t.Errorf("formatted as %q", got)
	}
	// A message that is not valid text comes as a list of bytes, and one
	// of several lines keeps them.
	odd, err := ParseLogLine(`{"MESSAGE":[104,105,255],"PRIORITY":"6","CONTAINER_ID":"0123456789ab","__REALTIME_TIMESTAMP":"1000000"}`)
	if err != nil || odd.Text != "hi\uFFFD" {
		t.Errorf("got %+v, %v", odd, err)
	}
	two := LogLine{Time: 0, Text: "first\nsecond"}
	if got := two.Format(utc); got != "1970-01-01 00:00:00 first\n                    second" {
		t.Errorf("formatted as %q", got)
	}
	if _, err := ParseLogLine("-- No entries --"); err == nil {
		t.Error("a line that is not JSON was read")
	}
}

// The journal of a unit whose "ready" message was lost, as recorded: Podman
// printed the container's ID (it does once the container is healthy), and
// systemd still ran out of time.
func TestLostReady(t *testing.T) {
	recorded := logLines(t, "journal-unit.ndjson")
	if !LostReady(recorded) {
		t.Error("the recorded loss was not recognised")
	}
	systemd := func(text string) LogLine { return LogLine{By: "systemd", Text: text} }
	id := LogLine{By: "web", Text: strings.Repeat("0123456789abcdef", 4)}
	for name, tt := range map[string]struct {
		lines []LogLine
		want  bool
	}{
		"an app that never became healthy": {[]LogLine{systemd("Starting web.service..."), systemd("web.service: start operation timed out. Terminating.")}, false},
		"a good start":                     {[]LogLine{systemd("Starting web.service..."), id, systemd("Started web.service.")}, false},
		"healthy, then out of time":        {[]LogLine{systemd("Starting web.service..."), id, systemd("web.service: start operation timed out. Terminating.")}, true},
		"a good start, then one that never became healthy": {[]LogLine{systemd("Starting web.service..."), id, systemd("Started web.service."),
			systemd("Starting web.service..."), systemd("web.service: start operation timed out. Terminating.")}, false},
		// What the app itself writes is not Podman's line.
		"the app prints 64 hex digits": {[]LogLine{systemd("Starting web.service..."), {Container: "0123456789ab", Text: id.Text},
			systemd("web.service: start operation timed out. Terminating.")}, false},
		"nothing": {nil, false},
	} {
		if got := LostReady(tt.lines); got != tt.want {
			t.Errorf("%s: got %v", name, got)
		}
	}
}

func TestVerdict(t *testing.T) {
	now := time.Unix(1796862963, 0).UTC()
	running := func(health string) *Container { return &Container{Name: "web", State: "running", Health: health} }
	tests := []struct {
		name      string
		unit      Unit
		container *Container
		state     string
		note      string // a part of the one note; "" for none
	}{
		{"running and healthy", Unit{Load: "loaded", Active: "active", Sub: "running"}, running("healthy"), Running, ""},
		{"running, no health check", Unit{Load: "loaded", Active: "active", Sub: "running"}, running(""), Running, ""},
		{"running, unhealthy", Unit{Load: "loaded", Active: "active", Sub: "running"}, running("unhealthy"), Running, "its health check fails"},
		{"running for systemd, no container", Unit{Load: "loaded", Active: "active", Sub: "running"}, nil, Unknown, "Podman has no running container"},
		{"starting", Unit{Load: "loaded", Active: "activating", Sub: "start"}, running("starting"), Starting, ""},
		{"starting, no container yet", Unit{Load: "loaded", Active: "activating", Sub: "start"}, nil, Starting, ""},
		// The normal end of every start: the container is healthy, and the
		// unit waits five more seconds before it counts as started.
		{"healthy, in the last seconds of its start", Unit{Load: "loaded", Active: "activating", Sub: "start-post", StartedAt: 1796862958, TimeoutStartSec: 60},
			running("healthy"), Starting, ""},
		{"between two tries", Unit{Load: "loaded", Active: "activating", Sub: "auto-restart", Result: "exit-code"}, nil, Restarting, "it failed (exit-code)"},
		{"stopping", Unit{Load: "loaded", Active: "deactivating", Sub: "stop"}, running("healthy"), Stopping, ""},
		{"stopped", Unit{Load: "loaded", Active: "inactive", Sub: "dead"}, nil, Stopped, ""},
		{"stopped, a container runs all the same", Unit{Load: "loaded", Active: "inactive", Sub: "dead"}, running(""), Stopped, "a container of that name runs"},
		// "systemctl stop" of a program that ends with 143 on the signal.
		{"stopped by hand, failed for systemd", Unit{Load: "loaded", Active: "failed", Sub: "failed", Result: "exit-code", ExitStatus: 143}, nil, Stopped, "it was stopped"},
		{"failed", Unit{Load: "loaded", Active: "failed", Sub: "failed", Result: "exit-code", ExitStatus: 1}, nil, Failed, "ended with status 1"},
		{"did not start in time", Unit{Load: "loaded", Active: "failed", Sub: "failed", Result: "timeout"}, nil, Failed, "did not start within its time"},
		{"started too often", Unit{Load: "loaded", Active: "failed", Sub: "failed", Result: "start-limit-hit"}, nil, Failed, "systemd gave up"},
		{"out of memory", Unit{Load: "loaded", Active: "failed", Sub: "failed", Result: "oom-kill"}, nil, Failed, "too much memory"},
		{"not installed", Unit{Load: "not-found", Active: "inactive", Sub: "dead"}, nil, Missing, "its unit is not installed"},
		{"not installed, a container runs", Unit{Load: "not-found", Active: "inactive", Sub: "dead"}, running(""), Missing, "a container of that name runs"},
		{"a word hive does not know", Unit{Load: "loaded", Active: "reloading", Sub: "reload"}, nil, Unknown, `systemd says "reloading"`},
	}
	for _, tt := range tests {
		state, notes := Verdict(now, config.Start{HealthTimeout: 5}, tt.unit, tt.container)
		if state != tt.state {
			t.Errorf("%s: %s, want %s", tt.name, state, tt.state)
		}
		switch {
		case tt.note == "" && len(notes) > 0:
			t.Errorf("%s: an unexpected note: %q", tt.name, notes)
		case tt.note != "" && (len(notes) != 1 || !strings.Contains(notes[0], tt.note)):
			t.Errorf("%s: the notes are %q, want one with %q", tt.name, notes, tt.note)
		}
	}
}

// An app whose file still has Notify=healthy: Podman's message to systemd
// can get lost, and the unit then stays "activating" over a healthy
// container. That is said once the container is older than one health check
// and a margin, and it is said of no other app.
func TestVerdictWithNotifyHealthy(t *testing.T) {
	now := time.Unix(1796862963, 0).UTC()
	old := config.Start{NotifyHealthy: true, HealthTimeout: 5}
	waiting := Unit{Load: "loaded", Active: "activating", Sub: "start", StartedAt: 1796862948, TimeoutStartSec: 60}
	container := func(health string, age int64) *Container {
		return &Container{Name: "web", State: "running", Health: health, StartedAt: now.Unix() - age}
	}
	const lost = `The container is healthy. With Notify=healthy, systemd may miss Podman's startup notification.`
	tests := []struct {
		name      string
		start     config.Start
		unit      Unit
		container *Container
		note      string // the whole note; "" for none
	}{
		{"healthy for a moment: the message may be on its way", old, waiting, container("healthy", 1), ""},
		{"as old as a health check and the margin", old, waiting, container("healthy", 10), ""},
		{"older than that", old, waiting, container("healthy", 11),
			lost + ` Startup times out at 00:36:48.`},
		{"older than that, and systemd has no limit", old, Unit{Load: "loaded", Active: "activating", Sub: "start", StartedAt: 1796862948}, container("healthy", 11),
			lost},
		{"a longer health check gets longer", config.Start{NotifyHealthy: true, HealthTimeout: 30}, waiting, container("healthy", 35), ""},
		{"not healthy yet", old, waiting, container("starting", 40), ""},
		{"no container yet", old, waiting, nil, ""},
		// The lines apps use now: systemd itself ends the wait, hive has
		// nothing to add, however long it lasts.
		{"without Notify=healthy", config.Start{HealthTimeout: 5}, waiting, container("healthy", 40), ""},
	}
	for _, tt := range tests {
		state, notes := Verdict(now, tt.start, tt.unit, tt.container)
		if state != Starting {
			t.Errorf("%s: %s, want %s", tt.name, state, Starting)
		}
		switch {
		case tt.note == "" && len(notes) > 0:
			t.Errorf("%s: an unexpected note: %q", tt.name, notes)
		case tt.note != "" && (len(notes) != 1 || notes[0] != tt.note):
			t.Errorf("%s: the notes are\n%q\nwant\n%q", tt.name, notes, tt.note)
		}
	}
}

// picture builds the status from the recorded answers of the zone alpha,
// and adds a zone that is stopped and one that is not created.
func picture(t *testing.T) Status {
	t.Helper()
	containers, err := ParseContainers(sample(t, "ps.json"))
	if err != nil {
		t.Fatal(err)
	}
	after := ParseSamples(sample(t, "stats.txt"))
	// A first measurement, one second before: web used 2% of a processor.
	before := map[string]Sample{}
	for name, s := range after {
		s.AtNano -= 1_000_000_000
		if name == "web" {
			s.CPUNano -= 20_000_000
		}
		before[name] = s
	}
	port := func(host int) []config.Port {
		return []config.Port{{Address: "127.0.0.1", Host: host, Container: 8080}}
	}
	zones := []ZoneOf{
		{Name: "alpha", User: "hive-alpha", UID: 2000, Apps: []AppOf{
			{Name: "api", Unit: "api.service", Ports: port(20001)},
			{Name: "new", Unit: "new.service"},
			// Its unit is still starting over a healthy container, and its
			// file has Notify=healthy.
			{Name: "upd", Unit: "upd.service", Ports: port(20050), Start: config.Start{NotifyHealthy: true, HealthTimeout: 5}},
			{Name: "web", Unit: "web.service", Ports: port(20000), Hostnames: []string{"web.example.com", "www.example.com"}},
		}},
		{Name: "beta", User: "hive-beta", UID: 2001, Apps: []AppOf{{Name: "site", Unit: "site.service", Ports: port(20100)}}},
		{Name: "gamma", User: "hive-gamma", UID: 2002, Apps: []AppOf{{Name: "later", Unit: "later.service", Ports: port(20200)}}},
	}
	units := ParseUnits(sample(t, "units.txt"))
	units["new.service"] = Unit{Load: "not-found", Active: "inactive", Sub: "dead"}
	answers := map[string]ZoneAnswers{
		"alpha": {State: ZoneRunning, Units: units, Containers: containers, Before: before, After: after},
		"beta":  {State: ZoneStopped, Note: `The user manager user@2001.service is not running.`},
		"gamma": {State: ZoneMissing},
	}
	// Twelve seconds after upd's container started, three before systemd
	// gives its unit up.
	return Build(time.Unix(1796862970, 0).UTC(), "/srv/hive-config", zones, answers)
}

func TestTable(t *testing.T) {
	s := picture(t)
	var out bytes.Buffer
	Table(&out, s)
	testkit.Golden(t, "table", out.String())

	// What the picture says, beyond how it is printed.
	alpha := s.Zones[0]
	byName := map[string]App{}
	for _, a := range alpha.Apps {
		byName[a.Name] = a
	}
	if a := byName["upd"]; a.State != Starting || a.Health != "healthy" || a.Since != 0 || len(a.Notes) != 1 {
		t.Errorf("the app whose ready message was lost: %+v", a)
	}
	if a := byName["web"]; a.CPUPercent == nil || *a.CPUPercent != 2 || a.MemoryBytes == nil || *a.MemoryBytes != 94208 {
		t.Errorf("web: %+v", a)
	}
	if a := byName["api"]; a.State != Stopped || a.Container != nil || a.MemoryBytes != nil {
		t.Errorf("api: %+v", a)
	}
	if a := byName["new"]; a.State != Missing {
		t.Errorf("new: %+v", a)
	}
	if s.Zones[1].Apps[0].State != Stopped || s.Zones[2].Apps[0].State != Missing {
		t.Errorf("the apps of zones that do not run: %+v, %+v", s.Zones[1].Apps[0], s.Zones[2].Apps[0])
	}

	out.Reset()
	Table(&out, Status{Config: "/srv/hive-config"})
	if got := out.String(); got != "There are no zones: /srv/hive-config/zones is empty.\n" {
		t.Errorf("an empty config gave %q", got)
	}
}

// oneApp is the picture of the app web alone, with its detail: what
// "hive status --app web" prints.
func oneApp(t *testing.T) Status {
	t.Helper()
	s := picture(t)
	s.Zones = s.Zones[:1]
	for _, a := range s.Zones[0].Apps {
		if a.Name == "web" {
			s.Zones[0].Apps = []App{a}
		}
	}
	s.App = "web"
	d := &Detail{Source: "/srv/hive-config/zones/alpha/web/web.container", Installed: "/etc/containers/systemd/users/2000/web.container",
		MemoryLimit: 2069430272, Processes: 2, Recent: logLines(t, "journal-app.ndjson")[:3],
		Secrets: []string{".env", "signing.key"}, SecretsFrom: "/etc/hive/secrets/web"}
	if err := ParseInspect(sample(t, "inspect.json"), d); err != nil {
		t.Fatal(err)
	}
	if err := ParseImage(sample(t, "image.json"), d); err != nil {
		t.Fatal(err)
	}
	s.Zones[0].Apps[0].Detail = d
	return s
}

func TestOne(t *testing.T) {
	var out bytes.Buffer
	One(&out, oneApp(t))
	testkit.Golden(t, "one", out.String())
}

// An app with several ports, some of them open to the network: its site
// behind the web proxy, and three ports that its file publishes on every
// address of the machine.
//
// The table names the open ports in the app's own row, after the word
// "open:", and adds no column and no line. So the row of every other app holds what it held, cell for
// cell: only the width of the PORT column follows the widest cell, as every
// column's does. For one app, each port is a line that says where it is
// open.
func TestOpenPorts(t *testing.T) {
	ports := []config.Port{
		{Address: "127.0.0.1", Host: 20000, Container: 8080},
		{Address: "0.0.0.0", Host: 20002, Container: 2222},
		{Address: "0.0.0.0", Host: 20003, Container: 79},
		{Address: "0.0.0.0", Host: 20004, Container: 9418},
	}
	open := func(s Status) Status {
		for i, a := range s.Zones[0].Apps {
			if a.Name == "web" {
				s.Zones[0].Apps[i].Ports = ports
			}
		}
		return s
	}
	var before, after bytes.Buffer
	Table(&before, picture(t))
	Table(&after, open(picture(t)))
	testkit.Golden(t, "table-open", after.String())

	cells := func(line string) []string {
		var out []string
		for cell := range strings.SplitSeq(line, "  ") {
			if cell = strings.TrimSpace(cell); cell != "" {
				out = append(out, cell)
			}
		}
		return out
	}
	was, is := strings.Split(before.String(), "\n"), strings.Split(after.String(), "\n")
	if len(was) != len(is) {
		t.Fatalf("the table has %d lines with the open ports and %d without", len(is), len(was))
	}
	for i := range was {
		a, b := cells(was[i]), cells(is[i])
		if len(a) > 1 && a[1] == "web" {
			if a[9] != "20000" || b[9] != "20000 open:20002,20003,20004" {
				t.Errorf("the PORT cell of web was %q and is %q", a[9], b[9])
			}
			a[9], b[9] = "", ""
		}
		if !reflect.DeepEqual(a, b) {
			t.Errorf("line %d changed beyond the width of a column:\n%s\n%s", i+1, was[i], is[i])
		}
	}

	// An app whose only port is open to the network.
	only := picture(t)
	only.Zones = only.Zones[1:2]
	only.Zones[0].Apps[0].Ports = ports[1:2]
	var row bytes.Buffer
	Table(&row, only)
	if got := cells(strings.Split(row.String(), "\n")[1]); got[9] != "open:20002" {
		t.Errorf("the PORT cell of an app with one open port is %q:\n%s", got[9], row.String())
	}

	var one bytes.Buffer
	One(&one, open(oneApp(t)))
	testkit.Golden(t, "one-open", one.String())
	for _, want := range []string{
		"  ports      127.0.0.1:20000 on this machine -> 8080 in the container\n",
		"             0.0.0.0:20002 on this machine -> 2222 in the container, declared open on all IPv4 and IPv6 addresses\n",
		"             0.0.0.0:20004 on this machine -> 9418 in the container, declared open on all IPv4 and IPv6 addresses\n",
	} {
		if !strings.Contains(one.String(), want) {
			t.Errorf("hive status --app web does not say %q:\n%s", want, one.String())
		}
	}
}

// "hive list" is the status table without what the machine says. Its rows
// are those of "hive status", in the same order, and the PORT and HOSTNAME
// cells of every app are the same in both, open ports included. IMAGE is
// what the app's file names, or "-" for a file that names none.
func TestList(t *testing.T) {
	s := picture(t)
	for i, a := range s.Zones[0].Apps {
		if a.Name == "web" {
			s.Zones[0].Apps[i].Ports = []config.Port{
				{Address: "127.0.0.1", Host: 20000, Container: 8080},
				{Address: "0.0.0.0", Host: 20002, Container: 2222},
				{Address: "0.0.0.0", Host: 20003, Container: 79},
			}
		}
	}
	// A zone with no app is one row, in both tables.
	s.Zones = append(s.Zones, Zone{Name: "none", User: "hive-none", UID: 2003, State: ZoneMissing, Apps: []App{}})
	l := Listing{Config: s.Config}
	for _, z := range s.Zones {
		listed := ListedZone{Name: z.Name, Apps: []ListedApp{}}
		for _, a := range z.Apps {
			image := "registry.example/" + a.Name + ":main"
			if a.Name == "new" {
				image = ""
			}
			listed.Apps = append(listed.Apps, ListedApp{Name: a.Name, Zone: a.Zone, Image: image, Ports: a.Ports, Hostnames: a.Hostnames})
		}
		l.Zones = append(l.Zones, listed)
	}
	var status, list bytes.Buffer
	Table(&status, s)
	List(&list, l)
	testkit.Golden(t, "list", list.String())

	cells := func(line string) []string {
		var out []string
		for cell := range strings.SplitSeq(line, "  ") {
			if cell = strings.TrimSpace(cell); cell != "" {
				out = append(out, cell)
			}
		}
		return out
	}
	// The status table goes on under its rows, with what does not fit in
	// one; the list has nothing to say there.
	rows, _, _ := strings.Cut(status.String(), "\n\n")
	was, is := strings.Split(rows, "\n"), strings.Split(strings.TrimSuffix(list.String(), "\n"), "\n")
	if len(was) != len(is) {
		t.Fatalf("hive status has %d rows and hive list %d:\n%s", len(was), len(is), list.String())
	}
	for i := range was {
		a, b := cells(was[i]), cells(is[i])
		if len(a) != 11 || len(b) != 5 {
			t.Fatalf("row %d has %d cells in hive status and %d in hive list", i+1, len(a), len(b))
		}
		if a[0] != b[0] || a[1] != b[1] || a[9] != b[3] || a[10] != b[4] {
			t.Errorf("row %d differs between hive status and hive list:\n%s\n%s", i+1, was[i], is[i])
		}
	}
	for _, want := range []string{
		"alpha  new    -                            -                       -\n",
		"alpha  web    registry.example/web:main    20000 open:20002,20003  web.example.com,www.example.com\n",
		"none   -      -                            -                       -\n",
	} {
		if !strings.Contains(list.String(), want) {
			t.Errorf("hive list does not have the row %q:\n%s", want, list.String())
		}
	}

	// What could not be shown is said under the table, as in hive status.
	l.Notes = []string{"The hostnames are not shown."}
	var noted bytes.Buffer
	List(&noted, l)
	if got := noted.String(); got != list.String()+"\nThe hostnames are not shown.\n" {
		t.Errorf("a listing with a note:\n%s", got)
	}

	var empty bytes.Buffer
	List(&empty, Listing{Config: "/srv/hive-config"})
	if got := empty.String(); got != "There are no zones: /srv/hive-config/zones is empty.\n" {
		t.Errorf("an empty config gave %q", got)
	}
}

// An app that has two things mounted: a volume of its zone, with where its
// files are on the machine, and a folder of the machine that it may only
// read. They are lines of their own between the secrets and the config
// file. An app with nothing mounted has no such line (TestOne): its
// picture is what it was, to the byte.
func TestVolumes(t *testing.T) {
	s := oneApp(t)
	s.Zones[0].Apps[0].Detail.Volumes = []Volume{
		{Kind: config.VolumeNamed, Name: "web-state", Target: "/state", Line: "Volume=web-state:/state",
			Path: "/var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/web-state/_data"},
		{Kind: config.VolumeBind, Path: "/srv/music", Target: "/music", Options: "ro", Line: "Volume=/srv/music:/music:ro"},
	}
	var with, without bytes.Buffer
	One(&with, s)
	testkit.Golden(t, "one-volumes", with.String())
	One(&without, oneApp(t))
	const lines = `  volumes    web-state -> /state in the container
               on this machine: /var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/web-state/_data
             /srv/music on this machine -> /music in the container (ro)
`
	if got := strings.Replace(with.String(), lines, "", 1); got != without.String() {
		t.Errorf("the volumes change more than their own lines:\n%s", with.String())
	}

	// Every other form of a line, each as the first of its app.
	for want, v := range map[string]Volume{
		"  volumes    web-state -> /state in the container (Z,U)\n               on this machine: /home/x/_data\n": {
			Kind: config.VolumeNamed, Name: "web-state", Target: "/state", Options: "Z,U", Path: "/home/x/_data"},
		"  volumes    /etc/localtime on this machine -> /etc/localtime in the container\n": {
			Kind: config.VolumeBind, Path: "/etc/localtime", Target: "/etc/localtime"},
		"  volumes    a volume without a name -> /cache in the container\n": {
			Kind: config.VolumeAnonymous, Target: "/cache"},
		"  volumes    data.volume -> /data in the container (ro): the volume of a file data.volume, and hive installs no such file\n": {
			Kind: config.VolumeUnit, Name: "data.volume", Target: "/data", Options: "ro"},
		// A folder of the machine that the app shares: the folder itself,
		// whose it is, and the view through which the app has it.
		"  volumes    /home/ada/Music on this machine, a folder of ada's that the app shares -> /music in the container (ro)\n" +
			"               through its view, /var/lib/hive/folders/web/music, where ada's user and own group appear as 131072999:131072999, the app's\n": {
			Kind: VolumeShared, Path: "/home/ada/Music", View: "/var/lib/hive/folders/web/music", Owner: "ada", As: "131072999:131072999",
			Target: "/music", Options: "ro", Line: "Volume=/var/lib/hive/folders/web/music:/music:ro"},
		"  volumes    Volume=%h/data:/data (as its file says)\n": {
			Kind: config.VolumeOther, Line: "Volume=%h/data:/data"},
		"  volumes    Mount=type=bind,source=/srv/photos,destination=/photos,ro (as its file says)\n": {
			Kind: config.VolumeMount, Line: "Mount=type=bind,source=/srv/photos,destination=/photos,ro"},
	} {
		s.Zones[0].Apps[0].Detail.Volumes = []Volume{v}
		var out bytes.Buffer
		One(&out, s)
		if !strings.Contains(out.String(), want+"  config     ") {
			t.Errorf("hive status --app web does not say %q:\n%s", want, out.String())
		}
	}
}

func TestUptimeAndBytes(t *testing.T) {
	for seconds, want := range map[int64]string{-5: "0s", 0: "0s", 42: "42s", 312: "5m 12s", 11040: "3h 04m", 1047600: "12d 3h"} {
		if got := Uptime(seconds); got != want {
			t.Errorf("Uptime(%d) = %q, want %q", seconds, got, want)
		}
	}
	for n, want := range map[int64]string{0: "0 B", 512: "512 B", 94208: "92.0 KiB", 24536678: "23.4 MiB", 2069430272: "1.9 GiB"} {
		if got := Bytes(n); got != want {
			t.Errorf("Bytes(%d) = %q, want %q", n, got, want)
		}
	}
}

// The kernel's lists of sockets, as recorded in the test machine: three
// apps of the zone alpha and one of beta on 127.0.0.1, and sshd on every
// address.
func TestParseListeners(t *testing.T) {
	tcp := ParseListeners(sample(t, "proc-net-tcp.txt"), false)
	var got []string
	for _, l := range tcp {
		got = append(got, fmt.Sprintf("%s %d %d", l.Address, l.Port, l.UID))
		if local := l.OnlyLocal(); local != (l.UID != 0) {
			t.Errorf("%v: only local is %v", l, local)
		}
	}
	// Only sshd waits on every address of the machine, as a port that is
	// open to the network does.
	for _, l := range tcp {
		if everywhere := l.Everywhere(); everywhere != (l.Address.String() == "0.0.0.0") {
			t.Errorf("%v: everywhere is %v", l, everywhere)
		}
	}
	// The connection of the SSH session (state 01) is not a listener.
	want := []string{"127.0.0.1 20050 2000", "127.0.0.1 20001 2000", "127.0.0.1 20000 2000", "127.0.0.1 20100 2001", "0.0.0.0 22 0"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %q", got)
	}
	tcp6 := ParseListeners(sample(t, "proc-net-tcp6.txt"), false)
	// "::" is every address too: one socket for IPv4 and IPv6 together is
	// listed like that, and Podman's helper opens such a one for a port
	// that is published on 0.0.0.0.
	if len(tcp6) != 1 || tcp6[0].Address.String() != "::" || tcp6[0].Port != 22 || tcp6[0].OnlyLocal() || !tcp6[0].Everywhere() {
		t.Errorf("got %+v", tcp6)
	}
	for _, file := range []string{"proc-net-udp.txt", "proc-net-udp6.txt"} {
		for _, l := range ParseListeners(sample(t, file), true) {
			if !l.UDP || l.UID >= 2000 {
				t.Errorf("%s: %+v", file, l)
			}
		}
	}
	// An address of the machine in IPv6, and the loopback.
	six := ParseListeners("header\n   0: 00000000000000000000000001000000:1F90 00000000000000000000000000000000:0000 0A 0 0 0 2000 0 0\n", false)
	if len(six) != 1 || six[0].Address.String() != "::1" || six[0].Port != 8080 || !six[0].OnlyLocal() || six[0].Everywhere() {
		t.Errorf("got %+v", six)
	}
}

func TestParseGateway(t *testing.T) {
	if got := ParseGateway(sample(t, "proc-net-route.txt")); got != "10.0.2.2" {
		t.Errorf("got %q", got)
	}
	if got := ParseGateway("Iface\tDestination\tGateway\tFlags\nlo\t0000007F\t00000000\t0001\n"); got != "" {
		t.Errorf("a machine without a way out gave %q", got)
	}
}

func TestReport(t *testing.T) {
	var r Report
	r.Add("firewall", "the table is loaded", "")
	r.Add("alpha/web", "it runs and is healthy", "It is stopped.\nsecond line")
	r.Close()
	if r.OK {
		t.Error("a report with a failed check is OK")
	}
	var out bytes.Buffer
	r.Print(&out)
	want := "ok    firewall: the table is loaded\nFAIL  alpha/web: it runs and is healthy\n      It is stopped.\n      second line\n2 checks, 1 FAILED.\n"
	if out.String() != want {
		t.Errorf("got:\n%s", out.String())
	}
	good := Report{}
	good.Add("config", "it can be read", "")
	good.Close()
	out.Reset()
	good.Print(&out)
	if !good.OK || out.String() != "ok    config: it can be read\n1 checks, all hold.\n" {
		t.Errorf("got %v:\n%s", good.OK, out.String())
	}
}

func TestSavedManifest(t *testing.T) {
	s := oneApp(t)
	a := &s.Zones[0].Apps[0]
	a.Detail.ImageDigest = "sha256:" + strings.Repeat("a", 64)
	a.Release = &Release{VerifiedDigest: "sha256:" + strings.Repeat("b", 64)}
	var out bytes.Buffer
	One(&out, s)
	testkit.Wants(t, "index and release", out.String(), a.Detail.ImageDigest, "saved release digest "+a.Release.VerifiedDigest, "--release-digest")
	a.Release.VerifiedDigest = a.Detail.ImageDigest
	out.Reset()
	One(&out, s)
	if strings.Count(out.String(), a.Detail.ImageDigest) != 1 || strings.Contains(out.String(), "--release-digest") {
		t.Fatal(out.String())
	}
}
