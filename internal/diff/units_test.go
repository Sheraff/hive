package diff_test

import (
	"errors"
	"slices"
	"testing"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/testkit"
)

// askedUnits records each lookup and can return an error for a given unit.
type askedUnits struct {
	state.Reader
	names []string
	fails map[string]error
}

func (a *askedUnits) SystemUnit(name string) (state.Unit, error) {
	a.names = append(a.names, name)
	if err := a.fails[name]; err != nil {
		// What comes with an error is not an answer.
		return state.Unit{Enabled: true, Active: true}, err
	}
	return a.Reader.SystemUnit(name)
}

// One comparison asks about each unit once. The next one asks again.
func TestEachSystemUnitIsAskedOncePerComparison(t *testing.T) {
	d := desired(t)
	f := converged(t, d)
	a := &askedUnits{Reader: f}
	manager := d.Zones[0].Manager
	every := []string{plan.FirewallUnit, plan.ProxyUnit, d.Zones[0].Manager, d.Zones[1].Manager}
	slices.Sort(every)
	for _, active := range []bool{true, false, true} {
		setUnit(f, manager, true, active)
		a.names = nil
		result, err := diff.Compare(d, a)
		if err != nil {
			t.Fatal(err)
		}
		slices.Sort(a.names)
		testkit.Lines(t, "the units asked about", a.names, every)
		starts := slices.ContainsFunc(result.Changes, func(c diff.Change) bool { return c.Kind == diff.StartUnit && c.Unit == manager })
		if starts == active {
			t.Errorf("the manager is active: %t, and the changes start it: %t", active, starts)
		}
	}
}

// The first unit that cannot be read ends the questions, and its error is
// the one returned. A later comparison is not bound by it.
func TestFirstSystemUnitErrorIsReturned(t *testing.T) {
	d := desired(t)
	f := converged(t, d)
	first, second := errors.New("first"), errors.New("second")
	a := &askedUnits{Reader: f, fails: map[string]error{d.Zones[0].Manager: first, d.Zones[1].Manager: second}}
	if result, err := diff.Compare(d, a); result != nil || err != first {
		t.Fatalf("got %v, %v, want the first error alone", result, err)
	}
	testkit.Lines(t, "the units asked about", a.names, []string{plan.FirewallUnit, d.Zones[0].Manager})
	clear(a.fails)
	if result, err := diff.Compare(d, a); err != nil || len(result.Changes) != 0 {
		t.Fatalf("after the error: %v, %v", result, err)
	}
}
