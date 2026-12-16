package diff_test

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func compareHeld(t *testing.T, d *plan.Desired, f *state.Fake) *diff.Result {
	t.Helper()
	result, err := diff.CompareHeld(d, f)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

// A held recovery makes the zones with their accounts, settings and user
// managers, and nothing of their apps: no Quadlet file, no start, no site.
// Once it is done, a user manager that starts again, as at boot, has no app
// to start, and the ordinary comparison then plans exactly the apps.
func TestHeldZonesHaveNoApps(t *testing.T) {
	d := desired(t)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	result := compareHeld(t, d, f)
	testkit.Lines(t, "refusals", result.Refusals, nil)
	kinds := map[diff.Kind]int{}
	for _, c := range result.Changes {
		kinds[c.Kind]++
		switch {
		case c.Kind == diff.ZoneStart || c.Kind == diff.ZoneRestart:
			t.Errorf("a held recovery starts an app: %s", c)
		case c.OfProxy():
			t.Errorf("a held recovery changes the proxy: %s", c)
		case c.Kind == diff.InstallFile && (strings.HasPrefix(c.File.Path, plan.QuadletsDir+"/") || strings.HasPrefix(c.File.Path, plan.CaddyDir+"/")):
			t.Errorf("a held recovery installs %s", c.File.Path)
		}
		statetest.Apply(f, d, c)
	}
	if kinds[diff.CreateUser] != 2 || kinds[diff.StartUnit] != 3 || kinds[diff.StoreSecret] != 2 {
		t.Errorf("the zones are not all made, with their managers and secrets: %v", kinds)
	}
	for key, active := range f.ZoneUnits {
		if active {
			t.Errorf("%s runs while held", key)
		}
	}
	// As at boot: each user manager starts again, and finds no app.
	for i := range d.Zones {
		z := &d.Zones[i]
		statetest.Apply(f, d, diff.Change{Kind: diff.RestartUnit, Zone: z, Unit: z.Manager})
	}
	if len(f.ZoneUnits) != 0 {
		t.Errorf("a restarted user manager started %v", f.ZoneUnits)
	}
	again := compareHeld(t, d, f)
	testkit.Lines(t, "changes once held", lines(again.Changes), nil)
	testkit.Lines(t, "refusals once held", again.Refusals, nil)

	// The release is an ordinary apply: it installs and starts every app.
	release := compare(t, d, f)
	var started []string
	for _, c := range release.Changes {
		if c.Kind == diff.ZoneStart || c.Kind == diff.ZoneRestart {
			started = append(started, c.Zone.Name+"/"+c.Unit)
		}
		statetest.Apply(f, d, c)
	}
	testkit.Lines(t, "started at the release", started, []string{"shared/demo-clock.service", "shared/demo-graph.service", "sso/sso.service", "sso/worker.service"})
	testkit.Lines(t, "changes after the release", lines(compare(t, d, f).Changes), nil)
}

// What a held recovery finds of an app on the machine, it refuses: an
// installed Quadlet file of a zone, and an app that runs.
func TestHeldRefusesApps(t *testing.T) {
	d := desired(t)
	f := converged(t, d)
	result := compareHeld(t, d, f)
	want := []string{
		"shared: /etc/containers/systemd/users/2000 holds demo-clock.container, demo-graph.container. A held recovery installs no unit of an app: it restores to a machine without any.",
		"shared: demo-clock.service runs during a held recovery. Nothing may start an app before the release.",
		"shared: demo-graph.service runs during a held recovery. Nothing may start an app before the release.",
		"sso: /etc/containers/systemd/users/2001 holds sso.container, worker.container. A held recovery installs no unit of an app: it restores to a machine without any.",
		"sso: sso.service runs during a held recovery. Nothing may start an app before the release.",
		"sso: worker.service runs during a held recovery. Nothing may start an app before the release.",
	}
	testkit.Lines(t, "refusals", result.Refusals, want)
	for _, c := range result.Changes {
		if c.Kind == diff.ZoneStop || c.Kind == diff.Remove {
			t.Errorf("a held comparison removes what it refuses: %s", c)
		}
	}

	// A file alone, and a unit alone, are each refused.
	f = converged(t, d)
	f.ZoneUnits = map[string]bool{}
	testkit.Lines(t, "refusals with files only", compareHeld(t, d, f).Refusals, []string{want[0], want[3]})
	f = converged(t, d)
	f.Remove(plan.QuadletsDir)
	testkit.Lines(t, "refusals with units only", compareHeld(t, d, f).Refusals, []string{want[1], want[2], want[4], want[5]})
}
