package cli

import (
	"io"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestTerminalReports(t *testing.T) {
	record := pendingFixture()
	release := describeRelease(record, "status", "")
	wait := observation{App: "notes", Zone: "apps", RequestedReleaseDigest: release.PendingDigest,
		VerifiedDigest: release.CurrentDigest, State: "running", Health: "starting"}
	check := diagnosis{App: "notes", Zone: "apps", State: "running", RouteState: "skipped"}
	check.Add("config", "The installed files match.", "")
	check.Add("health", "No container health check is configured.", "")
	check.finish()
	info, err := buildinfo.Current()
	if err != nil {
		t.Fatal(err)
	}
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	for _, tt := range []struct {
		name  string
		write func(io.Writer)
		want  []string
	}{
		{"diagnose", check.print, []string{"RUNNING apps/notes", "No container health check is configured.", "Checks", "config The installed files match.", "route Local HTTPS check skipped."}},
		{"release", release.print, []string{"PENDING apps/notes", "Saved images", "Verified " + release.CurrentDigest, "Pending " + release.PendingDigest,
			"Restore " + release.RestoreDigest, "Next steps", "hive release restore --app notes"}},
		{"timeout", func(w io.Writer) {
			if code := wait.finish(Env{Stdout: io.Discard, Stderr: w}, false, time.Minute); code != exitRefused {
				t.Fatal(code)
			}
		}, []string{"TIMEOUT apps/notes", "Expected Release " + release.PendingDigest,
			"Last observation State running Health starting Release " + release.CurrentDigest, "Next steps"}},
		{"version", func(w io.Writer) {
			if code := version(Env{Stdout: w}, options{}, nil); code != exitDone {
				t.Fatal(code)
			}
		}, []string{"Client SHA-256 " + info.SHA256}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, width := range []int{36, 110} {
				var color, mono strings.Builder
				tt.write(look.Terminal{Writer: &color, Width: width, Color: true})
				tt.write(look.Terminal{Writer: &mono, Width: width})
				if got := mono.String(); got == color.String() || got != sgr.ReplaceAllString(color.String(), "") {
					t.Fatalf("width %d: %q vs %q", width, got, color.String())
				}
				testkit.Wants(t, "report", strings.Join(strings.Fields(mono.String()), " "), tt.want...)
				if strings.Contains(color.String(), "32m") {
					t.Fatal("unconfirmed or skipped checks shown as successful", color.String())
				}
				if tt.name == "release" {
					for _, step := range release.Next {
						testkit.Wants(t, "copyable command", mono.String(), "  "+step.Command+"\n")
					}
				}
			}
		})
	}
}

func TestLatestProbeWarning(t *testing.T) {
	// Podman still reports healthy until enough consecutive probes have failed.
	app := look.App{Name: "web", State: look.Running, Quadlet: look.QuadletMatching, Health: "healthy",
		ImageID: "image", Container: &look.Container{State: "running"},
		Detail: &look.Detail{InspectedState: "running", Revision: strings.Repeat("a", 40),
			HealthCheck: &look.HealthCheck{Status: "healthy", LastAt: 1, LastExitCode: 1}}}
	p := look.Status{App: "web", Zones: []look.Zone{{Name: "apps", State: look.ZoneRunning, Apps: []look.App{app}}}}
	d := diagnosis{App: "web"}
	d.inspect(p, nil)
	d.finish()
	o := observation{App: "web", Requested: "aaaaaaa"}
	if err := o.observe(p); err != nil || !o.Matched || !d.OK {
		t.Fatal(err, o, d)
	}
	var plain, color strings.Builder
	term := look.Terminal{Writer: &color, Width: 100, Color: true}
	d.print(&plain)
	d.print(term)
	o.finish(Env{Stdout: &plain}, false, time.Second)
	o.finish(Env{Stdout: term}, false, time.Second)
	testkit.Wants(t, "plain reports", plain.String(), "passed its health check", "Its health check passed.")
	testkit.Wants(t, "latest probe", color.String(), "33mRUNNING", "33mREADY")
	if strings.Count(color.String(), latestCheckWarning) != 2 || strings.Contains(color.String(), "passed") {
		t.Fatal(color.String())
	}
	color.Reset()
	d.Add("proxy", "Installed routes match", "The proxy configuration differs.")
	d.finish()
	d.print(term)
	testkit.Wants(t, "proxy failure", color.String(), "31mRUNNING", "could not verify the installed routes", latestCheckWarning)
}
