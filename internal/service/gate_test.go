package service

import (
	"reflect"
	"testing"
)

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// A change of the setup waits for what is going when it arrives, and for
// nothing that comes later: nothing begins while it waits or works.
func TestAChangeIsAlone(t *testing.T) {
	var g gate
	// Completed work can leave gaps between the active operations.
	finished, _ := g.begin("an earlier update")
	finished()
	endUpdate, ok := g.begin("the update of the zone beta")
	if !ok {
		t.Fatal("nothing changes the setup, and an update could not begin")
	}
	finished, _ = g.begin("a short restart")
	finished()
	endRestart, ok := g.begin("the restart of sso (zone sso)")
	if !ok {
		t.Fatal("a restart could not begin next to an update")
	}
	if g.busy() {
		t.Fatal("the setup is said to be changing")
	}

	going, idle, ok := g.change()
	if !ok || !reflect.DeepEqual(going, []string{"the update of the zone beta", "the restart of sso (zone sso)"}) {
		t.Fatalf("a change with two things going: ok %v, going %q", ok, going)
	}
	if closed(idle) || !g.busy() {
		t.Fatal("the change did not wait for what was going")
	}
	// Meanwhile nothing begins, and no second change.
	if _, ok := g.begin("the update of the zone beta"); ok {
		t.Error("an update began while a change waited")
	}
	if _, _, ok := g.change(); ok {
		t.Error("a second change was taken while one waited")
	}

	endRestart()
	if closed(idle) {
		t.Fatal("the change went on with an update still going")
	}
	endUpdate()
	if !closed(idle) {
		t.Fatal("everything had ended, and the change was not told")
	}
	// The change works now: still nothing begins.
	if _, ok := g.begin("the restart of sso (zone sso)"); ok {
		t.Error("a restart began while a change worked")
	}
	g.changed()
	if g.busy() {
		t.Error("the change has ended, and the setup is still said to be changing")
	}
	end, ok := g.begin("the restart of sso (zone sso)")
	if !ok {
		t.Fatal("nothing could begin after the change")
	}
	end()
}

// With nothing going, a change begins at once.
func TestAChangeWithNothingGoing(t *testing.T) {
	var g gate
	going, idle, ok := g.change()
	if !ok || len(going) != 0 || !closed(idle) {
		t.Errorf("ok %v, going %q, told to go on: %v", ok, going, closed(idle))
	}
	g.changed()
	// And so does the one after it.
	if _, idle, ok := g.change(); !ok || !closed(idle) {
		t.Error("a change after another did not begin at once")
	}
}

// A change that gives up waiting (its caller left) leaves nothing behind:
// what was going ends as it would have, and the next change waits for what
// is going then.
func TestAChangeThatGivesUp(t *testing.T) {
	var g gate
	endFirst, _ := g.begin("the update of the zone beta")
	_, idle, _ := g.change()
	g.changed()
	endSecond, ok := g.begin("the update of the zone gamma")
	if !ok {
		t.Fatal("nothing could begin after a change gave up")
	}
	endFirst()
	if closed(idle) {
		t.Error("a change that had given up was told to go on")
	}
	going, idle, ok := g.change()
	if !ok || !reflect.DeepEqual(going, []string{"the update of the zone gamma"}) || closed(idle) {
		t.Fatalf("the next change: ok %v, going %q", ok, going)
	}
	endSecond()
	if !closed(idle) {
		t.Error("the next change was not told to go on")
	}
	g.changed()
}
