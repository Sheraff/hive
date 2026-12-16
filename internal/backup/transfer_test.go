package backup

import (
	"slices"
	"testing"
)

func TestOnlyExpectedZoneRestartsAreAccepted(t *testing.T) {
	a := App{Name: "recipes", Zone: "main", ImageID: "image", ContainerID: "first", StartedAt: 100, State: "running"}
	b := App{Name: "db", Zone: "main", ImageID: "other", ContainerID: "second", StartedAt: 110, State: "running"}
	c := App{Name: "extra", Zone: "side", ImageID: "image", ContainerID: "third", StartedAt: 90, State: "running"}
	p := Plan{Apps: []App{a, b, c}, Stops: []Stop{{Zone: "main", Apps: []string{"db", "recipes"}}}}
	a.ContainerID, a.StartedAt = "new", 140
	b.ContainerID, b.StartedAt = "new-db", 141
	got, err := AfterCapture(p, CaptureReport{Restarted: []App{b, a}})
	if err != nil || p.Apps[0].ContainerID != "first" || p.Apps[1].StartedAt != 110 || got.Apps[0].ContainerID != "new" || got.Apps[1].StartedAt != 141 || got.Apps[2].ContainerID != "third" {
		t.Fatalf("before %+v -> after %+v: %v", p, got, err)
	}
	for name, change := range map[string]func(*App){
		"wrong zone":    func(a *App) { a.Zone = "side" },
		"old instance":  func(a *App) { a.ContainerID = "first" },
		"missing ID":    func(a *App) { a.ContainerID = "" },
		"missing start": func(a *App) { a.StartedAt = 0 },
		"old start":     func(a *App) { a.StartedAt = 89 },
		"wrong image":   func(a *App) { a.ImageID = "wrong" },
		"unstarted":     func(a *App) { a.State = "stopped" },
	} {
		t.Run(name, func(t *testing.T) {
			wrong := a
			change(&wrong)
			if _, err := AfterCapture(p, CaptureReport{Restarted: []App{wrong, b}}); err == nil {
				t.Fatal("bad replacement accepted")
			}
		})
	}
	for _, apps := range [][]App{{a}, {a, b, b}, {a, b, c}, nil} {
		if _, err := AfterCapture(p, CaptureReport{Restarted: apps}); err == nil {
			t.Errorf("wrong set accepted: %+v", apps)
		}
	}
	// The fresh comparison is still strict for any other drift.
	next := got
	next.Apps = slices.Clone(got.Apps)
	next.Apps[2].ContainerID = "different"
	if got.SameInputs(next) {
		t.Error("unrelated restart went unnoticed")
	}
	for _, apps := range [][]App{nil, {}, {c}} {
		noStops := Plan{Apps: apps}
		after, err := AfterCapture(noStops, CaptureReport{})
		if err != nil || !after.SameInputs(noStops) {
			t.Errorf("no-op changed the plan: %v", err)
		}
	}
}
