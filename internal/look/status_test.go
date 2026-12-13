package look

import (
	"bytes"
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
	if got := s.Suggestions(); len(got) != 1 || got[0].Command != "hive apply --zone alpha --dry-run" {
		t.Fatal(got)
	}
	z.Name = "alpha --all"
	if got := s.Suggestions(); len(got) != 1 || got[0].Command != "hive list" {
		t.Fatal(got)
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
			s.Next = s.Suggestions()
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
				for _, step := range s.Next {
					if step.Purpose == "" || !strings.Contains(text, step.Purpose+"\n  "+step.Command+"\n") {
						t.Errorf("suggestion missing its purpose: %+v", step)
					}
				}
			}
		})
	}
}
