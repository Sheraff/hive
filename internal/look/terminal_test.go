package look

import (
	"bytes"
	"io"
	"regexp"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

var sgr = regexp.MustCompile("\x1b\\[[0-9;]*m")

func TestTableWidths(t *testing.T) {
	rows := [][]string{
		{"ZONE", "APP", "STATE", "HEALTH", "CPU", "MEMORY", "PORT", "HOSTNAME", "NETWORK"},
		{"shared", "notes", "running", "healthy", "4.5%", "8.9 MiB", "open:2345", "notes.home.test (private)", "zone.network"},
		{"shared", "worker", "failed", "-", "-", "-", "-", "-", "zone.network"},
	}
	var plain bytes.Buffer
	if err := Columns(&plain, rows); err != nil {
		t.Fatal(err)
	}
	for _, width := range []int{12, 38, 64, 80, 160} {
		var output, noColor bytes.Buffer
		if err := Columns(Terminal{Writer: &output, Width: width, Color: true}, rows); err != nil {
			t.Fatal(err)
		}
		if err := Columns(Terminal{Writer: &noColor, Width: width}, rows); err != nil {
			t.Fatal(err)
		}
		got := noColor.String()
		if strings.Contains(got, "\x1b") || got != sgr.ReplaceAllString(output.String(), "") || !strings.Contains(output.String(), "\x1b[32mhealthy") {
			t.Fatalf("width %d affects content or alignment: %q, %q", width, got, output.String())
		}
		if width == 160 && got != plain.String() {
			t.Fatalf("wide output differs from plain: %q", got)
		}
		for _, line := range strings.Split(got, "\n") {
			if width >= 38 && len(line) > width {
				t.Fatalf("line overflows width %d: %q", width, line)
			}
		}
		for _, row := range rows {
			for _, value := range row {
				if !strings.Contains(got, value) {
					t.Fatalf("width %d lost %q in %q", width, value, got)
				}
			}
		}
	}
}

func TestOneTerminal(t *testing.T) {
	s := oneApp(t)
	a := &s.Zones[0].Apps[0]
	a.Release = &Release{Policy: "automatic", VerifiedDigest: "sha256:" + strings.Repeat("b", 64)}
	a.Detail.Revision = strings.Repeat("a", 40)
	a.Quadlet = QuadletChanged
	a.Detail.ProxyProblem = "The proxy configuration differs."
	a.Network, a.NetworkAliases = config.NetworkFile, []string{"frontend"}
	a.Container.Networks = []string{"systemd-zone"}
	a.PrivateHostnames = a.Hostnames[:1]
	a.Ports = append(a.Ports, config.Port{Address: "0.0.0.0", Host: 20002, Container: 2222})
	a.Detail.Volumes = []Volume{{Kind: config.VolumeNamed, Name: "web-data", Target: "/data",
		Path: "/var/lib/hive/zones/alpha/volumes/web-data/_data"}}
	s.Next, s.Explore = s.Suggestions()

	for _, width := range []int{32, 80, 140} {
		var output, noColor bytes.Buffer
		One(Terminal{Writer: &output, Width: width, Color: true}, s)
		One(Terminal{Writer: &noColor, Width: width}, s)
		got := noColor.String()
		if strings.Contains(got, "\x1b") || got != sgr.ReplaceAllString(output.String(), "") {
			t.Fatalf("width %d: styling changes layout: %q, %q", width, got, output.String())
		}
		testkit.Wants(t, "styled output", output.String(), "32mRUNNING", "32mhealthy\x1b[0m", "36mRuntime\x1b[0m", "hello-from-web\n")
		rest := got
		for _, part := range []string{"alpha/web", "Runtime", "systemd-zone", "Image & updates", a.Container.Image,
			"Configuration", "zone.network", "Recent output", "hello-from-web", "Next steps"} {
			_, tail, ok := strings.Cut(rest, part)
			if !ok {
				t.Fatalf("width %d: missing or misplaced %q:\n%s", width, part, got)
			}
			rest = tail
		}
		testkit.Wants(t, "app details", got, a.Detail.Revision,
			a.Detail.Source, a.Detail.Installed, a.Detail.Volumes[0].Path, a.Detail.ImageDigest,
			a.Release.VerifiedDigest, "--release-digest", "signing.key", "frontend", "host -> container",
			"0.0.0.0:20002", "(private)", "2.0%", "92.0 KiB")
		for _, id := range []string{a.Container.ID, a.Container.ImageID} {
			if !strings.Contains(got, id[:12]) || strings.Contains(got, id) {
				t.Errorf("width %d: wanted a short ID for %s", width, id)
			}
		}
		for line := range strings.SplitSeq(got, "\n") {
			if strings.Contains(line, a.Detail.Source) && len(line) > width && strings.TrimSpace(line) != a.Detail.Source {
				t.Errorf("width %d: long path should have its own line: %q", width, line)
			}
		}
		words := strings.Join(strings.Fields(got), " ")
		testkit.Wants(t, "warnings", words, "differs from the config", a.Detail.ProxyProblem, "IPv4 and IPv6")
		for _, step := range s.Next {
			testkit.Wants(t, "next step", words, step.Purpose+" "+step.Command)
			testkit.Wants(t, "copyable command", output.String(), "\x1b[36m"+step.Command+"\x1b[0m\n")
		}
	}
}

func TestOneTerminalRelease(t *testing.T) {
	s := oneApp(t)
	a := &s.Zones[0].Apps[0]
	// A later inspection can fail independently of an interrupted deployment.
	a.Detail.InspectedState = "exited"
	for _, tt := range []struct {
		release Release
		want    string
	}{
		{Release{Pending: true, InProgress: true}, "33mDeployment in progress."},
		{Release{Pending: true, RecoveryRequired: true}, "31mRecovery required."},
		{Release{Problem: "Cannot read release record."}, "31mCannot read release record."},
	} {
		a.Release = &tt.release
		var b bytes.Buffer
		One(Terminal{Writer: &b, Width: 100, Color: true}, s)
		testkit.Wants(t, "release and inspection", b.String(), "33mUNKNOWN", tt.want, "hive release status --app web")
	}
}

func TestOneTerminalHealth(t *testing.T) {
	s := oneApp(t)
	a := &s.Zones[0].Apps[0]
	h := a.Detail.HealthCheck
	h.LastExitCode, h.LastOutput = 1, "probe failed"
	var b bytes.Buffer
	term := Terminal{Writer: &b, Width: 100, Color: true}
	// A single failed probe can precede a change in Podman's health status.
	One(term, s)
	testkit.Wants(t, "latest probe failed", b.String(), "33mRUNNING", "most recent health check failed", h.LastOutput)

	a.Health, a.Container.Health, h.Status, a.Container.Status = "unhealthy", "unhealthy", "unhealthy", "Up (unhealthy)"
	b.Reset()
	One(term, s)
	testkit.Wants(t, "failed probe", b.String(), "31mRUNNING", "31munhealthy\x1b[0m", h.LastOutput, "hive diagnose --app web")

	*a = App{Name: "web", Zone: "alpha", State: Failed, Unit: "web.service", Notes: []string{"Startup failed."}}
	s.ConfigError = "Invalid configuration file."
	b.Reset()
	One(term, s)
	testkit.Wants(t, "failed app", b.String(), "31mFAILED", a.Notes[0], s.ConfigError, "hive validate", "hive logs --app web")
	for _, heading := range []string{"Runtime", "Image & updates", "Configuration", "Recent output"} {
		if strings.Contains(b.String(), heading) {
			t.Errorf("empty section %q:\n%s", heading, b.String())
		}
	}
}

func TestTerminalFieldsAndSuggestions(t *testing.T) {
	const path = "/srv/hive apps/notes/config"
	const command = "hive release status --app notes"
	render := func(w io.Writer) {
		Headline(w, "READY", "shared/notes", "The requested image is running.")
		Section(w, "Release", "verified against the running image")
		Fields(w, [][2]string{
			{Bold(w, "name"), Bold(w, "café")},
			{"config", path},
			{"state", Warning(w, Prose(w, "The image changed during inspection.\nCheck again.", 10))},
		})
		Warn(w, "The running image may differ.")
		PrintSuggestions(w, []Suggestion{{"Check the saved release for this app.", command}})
		PrintSuggestions(w, nil)
	}
	var plain bytes.Buffer
	render(&plain)
	testkit.Wants(t, "plain", plain.String(), "READY   shared/notes   The requested image is running.",
		"  config  "+path, "\nThe running image may differ.\n\nCheck the saved release for this app.\n  "+command)
	if strings.Contains(plain.String(), "\x1b") {
		t.Fatal(plain.String())
	}
	for _, width := range []int{24, 40, 100} {
		var style, noColor bytes.Buffer
		render(Terminal{Writer: &style, Width: width, Color: true})
		render(Terminal{Writer: &noColor, Width: width})
		got := noColor.String()
		if got != sgr.ReplaceAllString(style.String(), "") || strings.Count(got, "Next steps") != 1 {
			t.Fatalf("width %d: %q, %q", width, got, style.String())
		}
		testkit.Wants(t, "interactive", got, "  name    café", path, "! The running image", "\n  "+command+"\n")
		testkit.Wants(t, "color", style.String(), "\x1b[1;32mREADY", "\x1b[1mshared/notes",
			"\x1b[2mconfig", "\x1b[33m! ", "\x1b[1;36mNext steps", "\x1b[36m"+command+"\x1b[0m")
		if width == 24 {
			testkit.Wants(t, "folded fields", got, "  config\n    "+path, "  state   The image\n          changed", "\n          Check again.")
		}
	}
}

func TestTerminalTableValues(t *testing.T) {
	for _, width := range []int{24, 48, 96} {
		render := func(color bool) string {
			var out bytes.Buffer
			w := Terminal{Writer: &out, Width: width, Color: color}
			rows := [][]string{
				{"LOCAL TIME", "ZONE", "RESULT", "STATE", "HEALTH"},
				{"2026-12-10 15:00:00", Bold(w, "apps"), "rolled back (tried aaaaaaaaaaaa)", "running", "unhealthy"},
				{"2026-12-09 15:00:00", "shared", Bad(w, "failed"), "failed", "-"},
			}
			if err := Columns(w, rows); err != nil {
				t.Fatal(err)
			}
			return out.String()
		}
		color, noColor := render(true), render(false)
		if noColor != sgr.ReplaceAllString(color, "") || strings.Contains(color, "32m") {
			t.Fatalf("width %d: %q, %q", width, color, noColor)
		}
		testkit.Wants(t, "history", color, "\x1b[2m2026-12-10 15:00:00", "\x1b[1mapps", "\x1b[33mrolled back", "\x1b[31munhealthy")
	}
}

func TestTerminalTableAdvice(t *testing.T) {
	s := oneApp(t)
	a := &s.Zones[0].Apps[0]
	a.Release = &Release{Policy: "manual"}
	a.Detail.HealthCheck.LastExitCode = 1
	s.Zones = append(s.Zones, Zone{Name: "new", State: ZoneMissing}, Zone{Name: "extra", State: ZoneMissing})
	var out bytes.Buffer
	Table(Terminal{Writer: &out, Width: 24, Color: true}, s)
	got := out.String()
	testkit.Wants(t, "status", got, "\x1b[33mhealthy", "\x1b[1;36mNotes", "\x1b[36mhive release status --app web\x1b[0m")
	testkit.Wants(t, "missing zones", got, "hive apply --zone new --dry-run", "hive apply --zone extra --dry-run")
	if strings.Contains(got, "32m") || strings.Count(got, "hive apply ") != 2 {
		t.Fatal(got)
	}
}

func TestRootOnlyShellDisplay(t *testing.T) {
	s := oneApp(t)
	s.Zones[0].Shell = ShellRootOnly
	zones := []Zone{s.Zones[0], {Name: "beta"}, {Name: "gamma", Shell: ShellRootOnly}}
	l := Listing{}
	for _, z := range zones {
		l.Zones = append(l.Zones, ListedZone{Name: z.Name, Shell: z.Shell})
	}
	for _, tty := range []bool{false, true} {
		var b bytes.Buffer
		var w io.Writer = &b
		if tty {
			w = Terminal{Writer: &b, Width: 32, Color: true}
		}
		check := func(want string) {
			t.Helper()
			got := strings.Join(strings.Fields(sgr.ReplaceAllString(b.String(), "")), " ")
			if strings.Count(got, want) != 1 || strings.Contains(got, "! Root-only") {
				t.Fatal(got)
			}
			b.Reset()
		}
		const summary = "Root-only shell access in alpha, gamma."
		List(w, l)
		check(summary)
		Table(w, Status{Zones: zones})
		check(summary)
		One(w, s)
		check("Shell access Root only")
	}
}

func TestTableGroupsManualUpdates(t *testing.T) {
	manual := &Release{Policy: "manual"}
	s := Status{Zones: []Zone{
		{Name: "alpha", Apps: []App{
			{Zone: "alpha", Name: "web", Release: manual},
			{Zone: "alpha", Name: "worker", Release: &Release{Policy: "manual", Local: true, Held: true}},
		}},
		{Name: "beta", Apps: []App{{Zone: "beta", Name: "reader", Release: manual}}},
	}}
	for _, scope := range []string{"host", "zone", "mixed"} {
		p := s
		switch scope {
		case "zone":
			p.Zone, p.Zones = "alpha", s.Zones[:1]
		case "mixed":
			p.Zones = append(p.Zones, Zone{Name: "gamma", Apps: []App{
				{Zone: "gamma", Name: "db", Release: &Release{Policy: "manual", Pending: true, RecoveryRequired: true}},
			}})
		}
		var plain, tty, color bytes.Buffer
		Table(&plain, p)
		Table(Terminal{Writer: &tty, Width: 32}, p)
		Table(Terminal{Writer: &color, Width: 32, Color: true}, p)
		if tty.String() != sgr.ReplaceAllString(color.String(), "") {
			t.Fatalf("%s: color changed the layout", scope)
		}
		for _, raw := range []string{plain.String(), tty.String()} {
			got := strings.Join(strings.Fields(raw), " ")
			testkit.Wants(t, scope, got, "Manual updates only for alpha/web, alpha/worker", "Explore View saved images and update policy. hive release status --zone alpha")
			if strings.Count(got, "View saved images") != 1 || strings.Contains(got, "unfinished") ||
				strings.Contains(got, "hive release status --app reader") != (scope != "zone") ||
				strings.Contains(got, "hive release status --app web") {
				t.Fatal(raw)
			}
			if scope == "mixed" {
				testkit.Wants(t, scope, got, "gamma/db", "Recovery required.", "hive release status --app db")
				if strings.Index(got, "hive release status --app db") > strings.Index(got, "Explore") {
					t.Fatal(raw)
				}
			} else if strings.Contains(got, "!") || strings.Contains(got, "Next steps") || strings.Contains(got, "Recovery") {
				t.Fatal(raw)
			}
		}
		if scope == "mixed" && strings.Count(color.String(), "\x1b[33m! ") != 1 {
			t.Fatal(color.String())
		}
	}
}

func TestProseKeepsInlineSafeguards(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, command := range []string{
		"hive apply --all --dry-run",
		"hive apply --zone apps --dry-run",
		"hive apply --app web --refresh --dry-run",
		"hive apply --share web/books --require-new-volume cache --dry-run",
		"hive release update --zone apps --dry-run",
		"hive release retry --app web --release-digest " + digest,
		"hive release rollback --app web --release-digest " + digest,
		"hive share --app web /home/ada/books --at /books --dry-run",
	} {
		line := "To review the changes, use " + command + ". Check the whole plan."
		if got := Prose(io.Discard, line, 2); got != line {
			t.Fatalf("plain output changed: %q", got)
		}
		for _, width := range []int{24, 44, 80} {
			var color, noColor bytes.Buffer
			Warn(Terminal{Writer: &color, Width: width, Color: true}, line)
			Warn(Terminal{Writer: &noColor, Width: width}, line)
			got := noColor.String()
			if got != sgr.ReplaceAllString(color.String(), "") || !strings.Contains(got, command+".") ||
				strings.Join(strings.Fields(got), " ") != "! "+line {
				t.Errorf("width %d split the command or changed its text: %q, %q", width, got, color.String())
			}
		}
	}
}

func TestHeadlineUsesObservedHealth(t *testing.T) {
	for _, test := range []struct{ meaning, want string }{
		{"healthy", "32mRUNNING"}, {"unhealthy", "31mRUNNING"}, {"unknown", "33mRUNNING"}, {"running", "1mRUNNING"},
	} {
		var out bytes.Buffer
		HeadlineAs(Terminal{Writer: &out, Width: 80, Color: true}, "RUNNING", "apps/web", "Observed.", test.meaning)
		if !strings.Contains(out.String(), test.want) || sgr.ReplaceAllString(out.String(), "") != "RUNNING   apps/web   Observed.\n" {
			t.Errorf("%s: %q", test.meaning, out.String())
		}
	}
}
