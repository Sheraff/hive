package service

import (
	"context"
	"io"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/wire"
)

// These tests are about "hive apply" and "hive prune" next to updates and
// restarts (gate, updates), through the service. Nothing in them waits for
// a time: every step is told by a channel, by a sentence that a caller
// reads, or by a line of the service's log. The times in them are only how
// long a step may take before the test gives up.

// slowPodman is Podman in the zones of a test: every run of a zone's update
// unit says that it has begun, and ends when the test lets it.
type slowPodman struct {
	began   chan int // the zone's user ID
	release chan struct{}
	// runs is how many runs have begun.
	runs atomic.Int64
}

func (w *world) slowUpdates() *slowPodman {
	p := &slowPodman{began: make(chan int, 16), release: make(chan struct{})}
	inner := w.server.Machine
	w.server.Machine = machineFunc{inner, func(ctx context.Context, uid int, r Run) (int, error) {
		if isUpdate(r) {
			p.runs.Add(1)
			p.began <- uid
			select {
			case <-p.release:
			case <-ctx.Done():
			}
		}
		return inner.InZone(ctx, uid, r)
	}}
	return p
}

// begins waits for a run to begin.
func (p *slowPodman) begins(t *testing.T, what string) {
	t.Helper()
	select {
	case <-p.began:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not begin", what)
	}
}

// none says that no run has begun that the test did not wait for.
func (p *slowPodman) none(t *testing.T, when string) {
	t.Helper()
	select {
	case uid := <-p.began:
		t.Fatalf("%s: an update began in the zone with ID %d", when, uid)
	default:
	}
}

// ends lets the run that is going end.
func (p *slowPodman) ends(t *testing.T) {
	t.Helper()
	select {
	case p.release <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("no run of Podman was going")
	}
}

// heldChanges is what changes the machine for "hive apply" and "hive
// prune", made to wait: a change says that it has got to work, and goes on
// when the test lets it.
type heldChanges struct {
	execute.Machine
	reached chan struct{}
	goOn    chan struct{}
}

func (w *world) holdChanges() *heldChanges {
	h := &heldChanges{Machine: w.server.Changer, reached: make(chan struct{}, 64), goOn: make(chan struct{})}
	w.server.Changer = h
	return h
}

func (h *heldChanges) Check(d *plan.Desired, o execute.Options) (execute.Verdict, error) {
	h.reached <- struct{}{}
	<-h.goOn
	return h.Machine.Check(d, o)
}

func (h *heldChanges) DeleteZone(user state.User) error {
	h.reached <- struct{}{}
	<-h.goOn
	return h.Machine.DeleteZone(user)
}

func await(t *testing.T, what string, c <-chan struct{}) {
	t.Helper()
	select {
	case <-c:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: it did not come", what)
	}
}

func ending(t *testing.T, what string, c <-chan int) int {
	t.Helper()
	select {
	case status := <-c:
		return status
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not end", what)
		return -1
	}
}

const changingNow = "is changing this machine right now"

// The zone that "hive prune --zone old" deletes in these tests.
var oldZone = state.User{Name: "hive-old", UID: 2005, GID: 2005, Home: "/var/lib/hive/zones/old", Shell: "/usr/sbin/nologin"}

// The two commands that change the setup, and how each ends well.
var changes = []struct {
	args []string
	done string
}{
	{[]string{"apply", "--all"}, "Nothing to change."},
	{[]string{"prune", "--zone", "old"}, "Deleted the zone old"},
}

// A change of the setup that arrives during an update waits for that one
// run, says so with the zone, and begins when the run has ended. While it
// waits and while it works, no update and no restart begins, in any zone:
// who asks is told that the machine is being changed.
func TestAChangeWaitsForTheUpdateThatIsGoing(t *testing.T) {
	for _, change := range changes {
		t.Run(change.args[0], func(t *testing.T) {
			w := releaseWorld(t)
			goodVerdicts(w.zones, w.desired)
			w.state.UserList = append(w.state.UserList, oldZone)
			podman, held := w.slowUpdates(), w.holdChanges()
			name := "hive " + change.args[0]

			first := w.hiveTo(io.Discard, "release", "update", "--app", "sso")
			podman.begins(t, "the update")

			said := sees(name + " waits for the update of sso to end, and begins then. No other update and no restart begins meanwhile.")
			changed := w.hiveTo(said, change.args...)
			await(t, "what "+name+" says while it waits", said.passed)

			meanwhile := func(when string) {
				t.Helper()
				for _, args := range [][]string{{"release", "update", "--app", "sso"}, {"release", "update", "--app", "worker"}, {"release", "update", "--app", "demo-clock"}, {"restart", "--app", "demo-clock"}, {"apply", "--all"}, {"prune", "--zone", "old"}} {
					if out, errOut, status := w.hive(args...); status != 1 || !strings.Contains(errOut, changingNow) {
						t.Errorf("%s, hive %v: status %d, stdout %q, stderr %q", when, args, status, out, errOut)
					}
				}
				podman.none(t, when)
				if ran := podman.runs.Load(); ran != 1 {
					t.Errorf("%s: Podman was run %d times", when, ran)
				}
				for _, command := range w.zones.commands() {
					if strings.Contains(command, "restart") {
						t.Errorf("%s: %q was run in a zone", when, command)
					}
				}
			}
			meanwhile("while " + name + " waits")
			if len(w.changer.Done) != 0 || len(w.changer.Deleted) != 0 || w.changer.Checked != 0 {
				t.Fatalf("%s changed the machine before the update had ended: %+v", name, w.changer)
			}
			select {
			case <-held.reached:
				t.Fatalf("%s began its work before the update had ended", name)
			default:
			}

			// The update ends: its caller has its answer, and the change
			// begins.
			podman.ends(t)
			if status := ending(t, "the update", first); status != 0 {
				t.Errorf("the update that was going ended with status %d", status)
			}
			await(t, "the work of "+name, held.reached)
			meanwhile("while " + name + " works")

			close(held.goOn)
			if status := ending(t, name, changed); status != 0 || !strings.Contains(said.String(), change.done) {
				t.Errorf("%s: status %d\n%s", name, status, said.String())
			}
			if at := strings.Index(said.String(), change.done); at < strings.Index(said.String(), "waits for the update") {
				t.Errorf("%s said what it did before it said that it waits:\n%s", name, said.String())
			}

			// Afterwards an update begins at once again.
			after := sees("no newer image")
			again := w.hiveTo(after, "release", "update", "--app", "sso")
			podman.begins(t, "an update after "+name)
			podman.ends(t)
			if status := ending(t, "the update after "+name, again); status != 0 || strings.Contains(after.String(), "Another update") {
				t.Errorf("an update after %s: status %d\n%s", name, status, after.String())
			}
		})
	}
}

// Asks that wait for the next run of their zone hold nothing that a change
// needs: the change waits for the one run that is going, and the asks that
// waited are told that the machine is being changed when their turn comes.
// However many ask, the change waits for one run.
func TestAChangeDoesNotWaitForUpdatesThatWait(t *testing.T) {
	for _, change := range changes {
		t.Run(change.args[0], func(t *testing.T) {
			w := releaseWorld(t)
			goodVerdicts(w.zones, w.desired)
			w.state.UserList = append(w.state.UserList, oldZone)
			w.grant("sso")
			podman, held := w.slowUpdates(), w.holdChanges()
			name := "hive " + change.args[0]

			first := w.hiveTo(io.Discard, "release", "update", "--app", "sso")
			podman.begins(t, "the update")
			// A second operator must try again after the release.
			if _, msg, code := w.hive("release", "update", "--app", "worker"); code != 1 || !strings.Contains(msg, recoveryBusy) {
				t.Fatal(code, msg)
			}
			w.caller.Store(ssoID)
			third, fourth := w.dial().send(updateOf("sso")), w.dial().send(post(wire.UpdateResult+"?app=worker"))
			third.head(200)
			fourth.head(200)
			w.queued(ssoID, "sso", 1)
			w.queued(ssoID, "worker", 1)
			w.caller.Store(ownerID)

			// One run is going, whatever waits behind it.
			said := sees(name + " waits for the update of sso to end, and begins then.")
			changed := w.hiveTo(said, change.args...)
			await(t, "what "+name+" says while it waits", said.passed)

			podman.ends(t)
			if status := ending(t, "the update", first); status != 0 {
				t.Errorf("the update that was going ended with status %d", status)
			}
			await(t, "the work of "+name, held.reached)
			// The turn of the asks that waited has come, with the machine
			// being changed.
			for c, want := range map[*call]string{third: "is changing this machine right now", fourth: `\"outcome\": \"busy\"`} {
				answer := c.until(`"exit":`)
				if !strings.Contains(answer, want) || !strings.Contains(answer, `"exit":1`) || strings.Contains(answer, `"out":`) != (c == fourth) {
					t.Errorf("a zone's ask that waited was answered:\n%s", answer)
				}
				c.Close()
			}
			podman.none(t, "while "+name+" works")

			close(held.goOn)
			if status := ending(t, name, changed); status != 0 || !strings.Contains(said.String(), change.done) {
				t.Errorf("%s: status %d\n%s", name, status, said.String())
			}
			if ran := podman.runs.Load(); ran != 1 {
				t.Errorf("Podman was run %d times: one run was going when %s came, and none may begin until it is done", ran, name)
			}
		})
	}
}

// A caller that leaves an ask that waits takes it back: the run that it
// waited for does not begin for nobody, and nothing of the ask is left
// when a change comes. (A zone with the right that asks and goes away, over
// and over, starts at most the one run that is going.)
func TestACallerLeavesAnAskThatWaits(t *testing.T) {
	w := releaseWorld(t)
	w.grant("sso")
	podman := w.slowUpdates()
	w.caller.Store(ssoID)
	first := w.dial().send(updateOf("sso"))
	first.head(200)
	podman.begins(t, "the update")
	for range 2 {
		pending := w.dial().send(updateOf("worker"))
		pending.head(200)
		w.queued(ssoID, "worker", 1)
		pending.Close()
		w.queued(ssoID, "worker", 0)
	}
	podman.ends(t)
	first.until(`"exit":0`)
	if podman.runs.Load() != 1 {
		t.Error("a disconnected request started a second check")
	}
}

// A change whose caller leaves while it waits does not begin, and nothing
// is kept out after it.
func TestTheCallerOfAChangeLeavesWhileItWaits(t *testing.T) {
	w := releaseWorld(t)
	goodVerdicts(w.zones, w.desired)
	podman := w.slowUpdates()

	first := w.hiveTo(io.Discard, "release", "update", "--app", "sso")
	podman.begins(t, "the update")

	said := sees("hive apply waits for the update of sso to end")
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	go client.New(w.socket).Stream(ctx, "POST", wire.Apply, url.Values{"intent": {"all"}, wire.JSON: {"1"}}, io.Discard, said)
	await(t, "what hive apply says while it waits", said.passed)
	leave()
	await(t, "the line of the log", w.log.when(`the caller of "hive apply" left while it waited for the update of sso: nothing was changed`, 1))

	// With the update still going, an app is restarted: nothing changes
	// the machine, and nothing waits to.
	if out, errOut, status := w.hive("restart", "--app", "demo-clock"); status != 0 {
		t.Errorf("a restart after the caller of hive apply left: status %d, stdout %q, stderr %q", status, out, errOut)
	}
	podman.ends(t)
	if status := ending(t, "the update", first); status != 0 {
		t.Errorf("the update ended with status %d", status)
	}
	if len(w.changer.Done) != 0 || w.changer.Checked != 0 {
		t.Errorf("the machine was changed for a caller who had left: %+v", w.changer)
	}
}

// A change waits for a restart that is going too, and names everything it
// waits for.
func TestAChangeWaitsForARestart(t *testing.T) {
	w := releaseWorld(t)
	goodVerdicts(w.zones, w.desired)
	podman := w.slowUpdates()
	restarting, restarted := make(chan struct{}), make(chan struct{})
	w.zones.restart = func() (int, string) {
		close(restarting)
		<-restarted
		return 0, ""
	}

	update := w.hiveTo(io.Discard, "release", "update", "--app", "sso")
	podman.begins(t, "the update")
	restart := w.hiveTo(io.Discard, "restart", "--app", "demo-clock")
	await(t, "the restart", restarting)

	said := sees("hive apply waits for the update of sso, and for the restart of demo-clock to end, and begins then.")
	changed := w.hiveTo(said, "apply", "--all")
	await(t, "what hive apply says while it waits", said.passed)

	podman.ends(t)
	if status := ending(t, "the update", update); status != 0 {
		t.Errorf("the update ended with status %d", status)
	}
	// The restart is still going.
	if strings.Contains(said.String(), "Nothing to change") || w.changer.Checked != 0 {
		t.Fatalf("hive apply began with a restart still going:\n%s", said.String())
	}
	close(restarted)
	if status := ending(t, "the restart", restart); status != 0 {
		t.Errorf("the restart ended with status %d", status)
	}
	if status := ending(t, "hive apply", changed); status != 0 || !strings.Contains(said.String(), "Nothing to change.") {
		t.Errorf("hive apply: status %d\n%s", status, said.String())
	}
}
