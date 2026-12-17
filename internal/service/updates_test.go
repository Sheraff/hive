package service

import (
	"testing"
	"testing/synctest"

	"github.com/Sheraff/hive/internal/recovery"
)

// runs stands in for Podman: each run of a zone waits until the test lets
// it end, and says when it has begun.
type runs struct {
	began   chan int      // the number of the run that has begun
	release chan struct{} // one value lets one run end
	count   int
}

func newRuns() *runs {
	return &runs{began: make(chan int, 16), release: make(chan struct{})}
}

// do is one run. Only one goes at a time in a zone, so count is not shared
// between two of them; a test with two zones has two of these.
func (r *runs) do() updateResult {
	r.count++
	n := r.count
	r.began <- n
	<-r.release
	return updateResult{release: recovery.Result{Record: recovery.Record{Key: recovery.Key{UID: n}}}}
}

func ended(run *updateRun) bool {
	select {
	case <-run.done:
		return true
	default:
		return false
	}
}

// The folding of asks, with nothing that waits for a time: every step of
// the test is told by a channel.
func TestUpdatesOfAZoneAreFolded(t *testing.T) {
	var u updates
	podman := newRuns()
	const zone = 2000

	// The first ask begins a run at once.
	first, _ := u.join(zone, "notes", podman.do)
	if n := <-podman.began; n != 1 || first.waited {
		t.Fatalf("the first ask: run %d began, waited %v", n, first.waited)
	}

	// An ask during that run does not join it: it causes one more run.
	second, _ := u.join(zone, "notes", podman.do)
	if second == first || !second.waited {
		t.Fatal("an ask that came during a run was given that run")
	}
	// Further asks during that time join the one that waits.
	third, _ := u.join(zone, "notes", podman.do)
	fourth, _ := u.join(zone, "notes", podman.do)
	if third != second || fourth != second {
		t.Fatal("asks that came while a run waited were given runs of their own")
	}
	select {
	case n := <-podman.began:
		t.Fatalf("run %d began while another was going in the zone", n)
	default:
	}
	if ended(first) || ended(second) {
		t.Fatal("a run ended before Podman did")
	}

	// The first run ends: its asker has its answer, and the run that
	// waited begins, once, for the three who asked for it.
	podman.release <- struct{}{}
	<-first.done
	if first.result.release.UID != 1 {
		t.Errorf("the first asker was answered by run %d", first.result.release.UID)
	}
	if n := <-podman.began; n != 2 {
		t.Fatalf("run %d began after the first", n)
	}
	if ended(second) {
		t.Fatal("the second run ended before Podman did")
	}

	// An ask during the second run causes a third, and only that.
	fifth, _ := u.join(zone, "notes", podman.do)
	if fifth == second || fifth == first || !fifth.waited {
		t.Fatal("an ask that came during the second run was given a run that had begun")
	}
	podman.release <- struct{}{}
	<-second.done
	if second.result.release.UID != 2 {
		t.Errorf("the askers of the second run were answered by run %d", second.result.release.UID)
	}
	if n := <-podman.began; n != 3 {
		t.Fatalf("run %d began after the second", n)
	}
	podman.release <- struct{}{}
	<-fifth.done
	if fifth.result.release.UID != 3 {
		t.Errorf("the last asker was answered by run %d", fifth.result.release.UID)
	}

	// Five asks, three runs, and nothing is kept for a zone where nobody
	// waits. (The lock: the run takes itself off the list before it says
	// that it has ended.)
	u.mu.Lock()
	left := len(u.zones)
	u.mu.Unlock()
	if podman.count != 3 || left != 0 {
		t.Errorf("%d runs for five asks, and %d zones are still listed", podman.count, left)
	}

	// With nothing going, the next ask begins a run at once again.
	sixth, _ := u.join(zone, "notes", podman.do)
	if n := <-podman.began; n != 4 || sixth.waited {
		t.Fatalf("an ask after everything had ended: run %d began, waited %v", n, sixth.waited)
	}
	podman.release <- struct{}{}
	<-sixth.done
}

// Zones do not wait for each other.
func TestUpdatesOfTwoZonesGoAtOnce(t *testing.T) {
	var u updates
	one, two := newRuns(), newRuns()
	a, _ := u.join(2000, "notes", one.do)
	b, _ := u.join(2001, "notes", two.do)
	// Both have begun, and neither has ended.
	<-one.began
	<-two.began
	if a.waited || b.waited || ended(a) || ended(b) {
		t.Fatal("a zone waited for another")
	}
	// The second zone ends first.
	two.release <- struct{}{}
	<-b.done
	if ended(a) {
		t.Fatal("the run of one zone ended with the run of another")
	}
	one.release <- struct{}{}
	<-a.done
}

func (u *updates) waiting(uid int) *updateRun {
	u.mu.Lock()
	defer u.mu.Unlock()
	if z := u.zones[uid]; z != nil && len(z.queue) > 0 {
		return z.queue[0]
	}
	return nil
}

// An ask that waits for the next run can be taken back. A run that nobody
// waits for any more never begins.
func TestARunThatNobodyWaitsForDoesNotBegin(t *testing.T) {
	var u updates
	podman := newRuns()
	const zone = 2000
	first, leaveFirst := u.join(zone, "notes", podman.do)
	<-podman.began

	// A run that has begun goes to its end, whoever leaves.
	if leaveFirst() {
		t.Fatal("an ask was taken back from a run that had begun")
	}

	second, leaveSecond := u.join(zone, "notes", podman.do)
	third, leaveThird := u.join(zone, "notes", podman.do)
	if second != third || !second.waited {
		t.Fatal("two asks during a run did not join the run that waits")
	}
	// One of the two leaves: the run still waits, for the other.
	if !leaveSecond() {
		t.Fatal("an ask that waited could not be taken back")
	}
	if u.waiting(zone) != second {
		t.Fatal("the run was given up with one asker still there")
	}
	// Leaving twice counts once.
	if !leaveSecond() || u.waiting(zone) != second {
		t.Fatal("an ask that was taken back twice took the other asker's run away")
	}
	// The last one leaves: no run waits any more.
	if !leaveThird() {
		t.Fatal("the last ask that waited could not be taken back")
	}
	if u.waiting(zone) != nil {
		t.Fatal("a run still waits, and nobody waits for it")
	}

	// A new ask gets a run of its own, not the one that was given up.
	fourth, leaveFourth := u.join(zone, "notes", podman.do)
	if fourth == second || !fourth.waited {
		t.Fatal("an ask was given a run that had been given up")
	}
	if !leaveFourth() {
		t.Fatal("the ask could not be taken back")
	}

	// The first run ends, and nothing begins after it. (The run takes its
	// zone off the list before it says that it has ended.)
	podman.release <- struct{}{}
	<-first.done
	u.mu.Lock()
	left := len(u.zones)
	u.mu.Unlock()
	if podman.count != 1 || left != 0 {
		t.Errorf("%d runs, and %d zones are still listed: every ask that waited was taken back", podman.count, left)
	}
	select {
	case n := <-podman.began:
		t.Errorf("run %d began for nobody", n)
	default:
	}
	if ended(second) || ended(fourth) {
		t.Error("a run that was given up has ended")
	}
}

// Once its turn has come, a run that waited goes to its end too, for those
// who stayed.
func TestLeavingARunThatWaited(t *testing.T) {
	var u updates
	began, release := make(chan struct{}, 4), make(chan struct{})
	do := func() updateResult {
		began <- struct{}{}
		<-release
		return updateResult{}
	}
	const zone = 2000
	first, _ := u.join(zone, "notes", do)
	<-began
	second, leaveStayed := u.join(zone, "notes", do)
	_, leaveGone := u.join(zone, "notes", do)
	if !leaveGone() {
		t.Fatal("an ask that waited could not be taken back")
	}
	release <- struct{}{}
	<-first.done
	<-began
	// The turn of the second run has come.
	if leaveStayed() {
		t.Error("an ask was taken back from a run whose turn had come")
	}
	release <- struct{}{}
	<-second.done
}

// The run that is going in a zone can be waited for, and all of them at
// once: "hive restart" waits for the one of its zone, and the service for
// every one before it stops.
func TestWaitingForTheRunsThatAreGoing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var u updates
		one, two := newRuns(), newRuns()
		// No run may outlive the test, not even one that failed.
		t.Cleanup(func() { close(one.release); close(two.release) })
		if u.any() || u.going(2000) != nil {
			t.Fatal("a run is going before anybody asked")
		}
		u.wait() // returns at once
		a, _ := u.join(2000, "notes", one.do)
		b, _ := u.join(2001, "notes", two.do)
		<-one.began
		<-two.began
		// A run that waits behind the one that is going is waited for too.
		c, _ := u.join(2000, "notes", one.do)
		if going := u.going(2000); going == nil || !u.any() || u.going(2002) != nil {
			t.Fatal("the run of the zone is not said to be going")
		}
		waited := make(chan struct{})
		go func() { u.wait(); close(waited) }()
		one.release <- struct{}{}
		<-a.done
		<-one.began
		two.release <- struct{}{}
		<-b.done
		synctest.Wait()
		select {
		case <-waited:
			t.Fatal("the wait ended while a run was going")
		default:
		}
		one.release <- struct{}{}
		<-c.done
		synctest.Wait()
		select {
		case <-waited:
		default:
			t.Fatal("the wait did not end with the last run")
		}
		if u.any() || u.going(2000) != nil {
			t.Error("a run is said to be going after the last one ended")
		}
	})
}
