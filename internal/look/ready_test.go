package look

import (
	"testing"
	"time"
)

func TestReady(t *testing.T) {
	for _, tc := range []struct {
		name      string
		change    func(*App)
		up, ready bool
	}{
		{"no health check", func(*App) {}, true, true},
		{"healthy", func(a *App) { a.Health = "healthy" }, true, true},
		{"starting", func(a *App) { a.Health = "starting" }, true, false},
		{"unhealthy", func(a *App) { a.Health = "unhealthy" }, false, false},
		{"health unreadable", func(a *App) { a.Health = "other" }, true, false},
		{"no container ID", func(a *App) { a.Container.ID = "" }, true, false},
		{"no image ID", func(a *App) { a.ImageID = "" }, true, false},
		{"no container", func(a *App) { a.Container = nil }, false, false},
		{"exited container", func(a *App) { a.Container.State = "exited" }, false, false},
		{"unit starting", func(a *App) { a.State = Starting }, false, false},
		{"unknown", func(a *App) { a.State = Unknown }, false, false},
	} {
		a := App{State: Running, ImageID: "image", Container: &Container{ID: "container", State: "running"}}
		tc.change(&a)
		if a.Up() != tc.up || a.Ready() != tc.ready {
			t.Errorf("%s: up %v, ready %v", tc.name, a.Up(), a.Ready())
		}
	}
}

// Only systemd's own "not-found" makes an app missing.
func TestUnreportedUnitIsUnknown(t *testing.T) {
	s := Build(time.Time{}, "", []ZoneOf{{Name: "apps", Apps: []AppOf{{Name: "web", Unit: "web.service"}}}},
		map[string]ZoneAnswers{"apps": {State: ZoneRunning}})
	if a := s.Zones[0].Apps[0]; a.State != Unknown {
		t.Fatalf("%+v", a)
	}
}
