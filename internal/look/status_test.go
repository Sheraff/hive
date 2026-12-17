package look

import (
	"bytes"
	"slices"
	"strings"
	"testing"
)

func TestEmptyStatusWithInvalidConfig(t *testing.T) {
	var b bytes.Buffer
	Table(&b, Status{ConfigError: "Invalid configuration file."})
	if !strings.Contains(b.String(), "UNKNOWN   HOST") || !strings.Contains(b.String(), "Invalid configuration file.") || strings.Contains(b.String(), "is empty") {
		t.Fatal(b.String())
	}
}

func TestMissingZoneAdvice(t *testing.T) {
	s := Status{Zones: []Zone{{Name: "alpha", State: ZoneMissing, Apps: []App{{Name: "web", Quadlet: QuadletDesired}}}}}
	z := &s.Zones[0]
	if got, _ := s.Suggestions(); len(got) != 1 || got[0].Command != "hive apply --zone alpha --dry-run" {
		t.Fatal(got)
	}
	z.Name = "alpha --all"
	if got, _ := s.Suggestions(); len(got) != 1 || got[0].Command != "hive list" {
		t.Fatal(got)
	}
}

func TestStatusReleaseAdvice(t *testing.T) {
	const command = "hive release status --app web"
	for _, tt := range []struct {
		name        string
		release     Release
		description string
		optional    bool
	}{
		{"manual", Release{Policy: "manual"}, "Manual updates only.", true},
		{"local build", Release{Policy: "manual", Local: true, Held: true}, "Manual updates only.", true},
		{"automatic", Release{Policy: "automatic"}, "Automatic updates enabled.", true},
		{"pinned", Release{Pinned: true, Held: true}, "Image pinned. The saved release is still available.", true},
		{"paused", Release{Policy: "automatic", Held: true}, "Automatic updates on hold.", false},
		{"saved pause", Release{Policy: "manual", Held: true}, "A pause is saved", false},
		{"rejected", Release{Policy: "manual", Rejected: []string{"bad"}}, "skipping 1 rejected build", false},
		{"unreadable", Release{Problem: "Cannot read release record."}, "Cannot read release record.", false},
		{"unknown policy", Release{}, "Update policy unknown.", false},
		{"pending only", Release{Pending: true}, "Deployment pending.", false},
		{"deploying", Release{Pending: true, InProgress: true}, "Deployment in progress.", false},
		{"interrupted", Release{Policy: "manual", RecoveryRequired: true}, "Recovery required.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := oneApp(t)
			a := &s.Zones[0].Apps[0]
			a.Release = &tt.release
			s.Next, s.Explore = s.Suggestions()
			steps := s.Next
			if tt.optional {
				if len(s.Next) != 0 || len(s.Explore) != 2 || s.Explore[1].Command != "hive logs --app web -n 50" {
					t.Fatalf("healthy app advice: %+v, %+v", s.Next, s.Explore)
				}
				steps = s.Explore
			}
			if len(steps) == 0 || steps[0].Command != command || strings.Contains(steps[0].Purpose, "interrupted") != tt.release.RecoveryRequired {
				t.Fatal(steps)
			}
			var b bytes.Buffer
			One(Terminal{Writer: &b, Width: 140, Color: true}, s)
			text := sgr.ReplaceAllString(b.String(), "")
			if !strings.Contains(text, tt.description) || strings.Count(text, command) != 1 ||
				strings.Contains(text, "Next steps") == tt.optional ||
				strings.Contains(text, "Recovery required") != tt.release.RecoveryRequired ||
				tt.optional && !strings.Contains(text, "Explore\n  View saved images and update policy.\n  "+command) {
				t.Fatal(text)
			}
			if tt.optional && strings.Contains(b.String(), "\x1b[33mManual updates") {
				t.Fatal(b.String())
			}
		})
	}
}

func TestReleaseFacts(t *testing.T) {
	for _, tt := range []struct {
		name             string
		release          Release
		unsettled, holds bool
	}{
		{"settled", Release{Policy: "automatic"}, false, false},
		{"paused", Release{Policy: "automatic", Held: true}, false, true},
		{"older paused record", Release{Held: true}, false, true},
		{"manual", Release{Policy: "manual", Held: true}, false, false},
		{"local", Release{Policy: "manual", Local: true, Held: true}, false, false},
		{"pinned", Release{Pinned: true, Held: true}, false, false},
		{"rejected", Release{Policy: "automatic", Rejected: []string{"bad"}}, false, false},
		{"unknown policy", Release{}, false, false},
		{"problem", Release{Pinned: true, Problem: "observed image differs"}, true, false},
		{"pending", Release{Pending: true}, true, false},
		{"active", Release{InProgress: true}, true, false},
		{"interrupted", Release{Policy: "automatic", Held: true, RecoveryRequired: true}, true, true},
	} {
		if u, h := tt.release.Unsettled(), tt.release.HoldsUpdates(); u != tt.unsettled || h != tt.holds {
			t.Errorf("%s: unsettled %t, holds updates %t", tt.name, u, h)
		}
	}
}

func TestOneSeparatesStatusFromAdvice(t *testing.T) {
	for _, tt := range []struct {
		name       string
		change     func(*App)
		want, omit []string
	}{
		{"healthy", func(*App) {}, []string{"RUNNING   alpha/web   The container passed its health check."}, []string{"hive diagnose"}},
		{"no check", func(a *App) {
			a.Health, a.Container.Health, a.Container.Status, a.Detail.HealthCheck = "", "", "Up", nil
		}, []string{"RUNNING   alpha/web   No container health check is configured."}, []string{"healthy", "passed its health check"}},
		{"changed health", func(a *App) {
			a.Detail.HealthCheck.Status = "unhealthy"
		}, []string{"RUNNING   alpha/web   Container health changed", "hive diagnose --app web"}, []string{"passed its health check"}},
		{"latest probe failed", func(a *App) {
			a.Detail.HealthCheck.LastExitCode = 1
		}, []string{"The most recent health check failed.", "failed with status 1"}, []string{"passed its health check"}},
		{"unknown process start", func(a *App) {
			a.Systemd.StartedAt = 0
		}, []string{"startup timeout"}, []string{"1970-01-01"}},
		{"container gone", func(a *App) {
			a.Detail.InspectedState = "exited"
		}, []string{"UNKNOWN   alpha/web", "hive diagnose --app web"}, []string{"passed its health check"}},
		{"container gone during recovery", func(a *App) {
			a.Detail.InspectedState = "exited"
			a.Release = &Release{Pending: true, RecoveryRequired: true}
		}, []string{"UNKNOWN   alpha/web", "Recovery required.", "changed data"}, []string{"passed its health check"}},
		{"interrupted", func(a *App) {
			a.Release = &Release{Policy: "automatic", Held: true, Pending: true, RecoveryRequired: true}
		}, []string{"RUNNING   alpha/web   Recovery required.", "Automatic updates on hold", "changed data", "hive release status --app web"}, []string{"hive release restore", "hive release retry"}},
		{"active", func(a *App) {
			a.Release = &Release{Policy: "automatic", Held: true, Pending: true, InProgress: true}
		}, []string{"Deployment in progress", "hive release status --app web"}, []string{"Recovery required", "hive release retry"}},
		{"drift", func(a *App) {
			a.Quadlet = QuadletChanged
			a.Detail.ProxyProblem = "The proxy configuration differs."
		}, []string{"differs from the config", "The proxy configuration differs.", "hive apply --app web --dry-run"}, []string{"hive apply --all"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			s := oneApp(t)
			tt.change(&s.Zones[0].Apps[0])
			s.Next, s.Explore = s.Suggestions()
			var plain, interactive bytes.Buffer
			One(&plain, s)
			One(Terminal{Writer: &interactive, Width: 140}, s)
			for _, text := range []string{plain.String(), interactive.String()} {
				for _, want := range tt.want {
					if strings.Count(text, want) != 1 {
						t.Errorf("wanted %q exactly once: %s", want, text)
					}
				}
				for _, omit := range append(tt.omit, "ZONE   APP") {
					if strings.Contains(text, omit) {
						t.Errorf("unexpected %q in %s", omit, text)
					}
				}
				for _, step := range slices.Concat(s.Next, s.Explore) {
					if step.Purpose == "" || !strings.Contains(text, step.Purpose+"\n  "+step.Command+"\n") {
						t.Errorf("suggestion missing its purpose: %+v", step)
					}
				}
			}
		})
	}
}
