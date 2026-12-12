// Package execute carries out the changes that package diff lists. It is the
// only part of hive that changes the machine.
//
// Run decides what happens around each change: what is skipped, when to stop,
// what to wait for. Real does the changes themselves. Tests give Run a
// machine in memory.
package execute

import (
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// Machine is what hive may do to a machine.
type Machine interface {
	// Check lets the machine's own tools read the files of the plan that
	// they will run, before any is installed: nft for the firewall table,
	// Quadlet for the container files, Caddy for the proxy's files. It also
	// asks the DNS about hostnames that are new. err says that a tool could
	// not be asked.
	Check(d *plan.Desired, o Options) (Verdict, error)

	// Do carries out one change. It acts on the kind of the change and on
	// the fields that go with it, never on its text. Something that is
	// already done is not an error.
	Do(c diff.Change) error

	// Proxy carries out changes of the web proxy that follow each other in
	// the list, as one: the files, then the reload when Caddy runs.
	// A failed reload restores previous files and leaves a pending reload.
	// A process interruption can leave the files only partly installed.
	Proxy(changes []diff.Change) error

	// WaitForUnit waits until a unit of a zone has finished starting, and
	// returns an error if it does not run then.
	WaitForUnit(z *plan.Zone, unit string) error

	// DeleteZone deletes a zone user and everything it owns: its
	// containers, images and volumes, its settings, its home.
	DeleteZone(user state.User) error
}

// Options are what the owner said for one run.
type Options struct {
	// NoDNSCheck gives the proxy's files to Caddy without asking the DNS
	// about hostnames that are new.
	NoDNSCheck bool
	// Preview stops before looking up new names. NoDNSCheck on a real
	// apply still reports resolution failures as warnings.
	Preview bool
}

// Verdict is what Check found.
type Verdict struct {
	// Refusals are reasons why nothing may be changed, one entry per file,
	// zone or hostname.
	Refusals []string
	// Notes are for the owner to know, and change nothing.
	Notes []string
	// NewHostnames are the hostnames that the proxy does not serve yet: the
	// ones whose certificate Caddy will have to obtain.
	NewHostnames []string
}

// What happened to a change.
const (
	Making = "making" // it is about to be carried out
	Failed = "failed" // it was tried and did not work; Err says why
	NotUp  = "not-up" // a unit of a zone that was started did not come up
)

// Event is one thing Run tells its caller, as it happens.
type Event struct {
	What   string
	Change diff.Change // for NotUp: only Scope, Zone and Unit are set
	Err    error
}

// Outcome is what Run did.
type Outcome struct {
	Made int // changes carried out
	// Failures says what went wrong, one line each, as it was reported.
	Failures []string
	// NotMade are the changes that were not tried, because one before them
	// failed and they build on it.
	NotMade []diff.Change
}

// Run carries out the changes and tells each step to report.
//
// A unit of a zone that does not start, restart or stop is a failure that
// stops nothing: the other apps are still brought up. Any other failure
// stops the run: what follows builds on it (no zone without its firewall,
// no container without its user, no app stopped while its site is served).
//
// The proxy's changes that follow each other are carried out together
// (Machine.Proxy): they are one set of files for Caddy, taken or refused as
// a whole.
//
// When a zone's user manager is started or restarted, it starts the zone's
// units by itself, and the list has no change for them. Run then waits for
// each of them at the end of the zone's changes, and reports those that did
// not come up.
//
// The changes of no zone are carried out one after another, in the order
// given. The zones' changes that follow each other in the list are carried
// out zone by zone, the zones side by side (zones): a zone's changes stay in
// their order, and what Run reports is in the order of the list, zone after
// zone, whichever zone was faster.
func Run(changes []diff.Change, m Machine, report func(Event)) Outcome {
	r := &runner{m: m, report: report}
	for i := 0; i < len(changes); {
		c := changes[i]
		end := i + 1
		switch {
		case c.OfProxy():
			for end < len(changes) && changes[end].OfProxy() {
				end++
			}
			for _, c := range changes[i:end] {
				r.tell(Event{What: Making, Change: c})
			}
			if err := m.Proxy(changes[i:end]); err != nil {
				r.tell(Event{What: Failed, Change: diff.Change{Scope: diff.Proxy, Text: "the proxy step did not finish"}, Err: err})
				r.out.NotMade = append(r.out.NotMade, changes[end:]...)
				return r.out
			}
			r.out.Made += end - i
		case c.Zone == nil:
			r.tell(Event{What: Making, Change: c})
			if err := m.Do(c); err != nil {
				r.tell(Event{What: Failed, Change: c, Err: err})
				r.out.NotMade = append(r.out.NotMade, changes[end:]...)
				return r.out
			}
			r.out.Made++
		default:
			for end < len(changes) && changes[end].Zone != nil {
				end++
			}
			if notMade := r.zones(changes[i:end]); r.stopped.Load() {
				r.out.NotMade = append(append(r.out.NotMade, notMade...), changes[end:]...)
				return r.out
			}
		}
		i = end
	}
	return r.out
}

// runner is one run.
type runner struct {
	m      Machine
	report func(Event)

	// mu is held to report and to count: the zones run side by side.
	mu  sync.Mutex
	out Outcome

	// stopped says that a change failed which stops the run: no change is
	// begun after it, in any zone.
	stopped atomic.Bool
	// machine keeps apart what must not happen at the same time on one
	// machine. A change of the machine's own systemd or of a file that
	// every zone has a line in (a reload, a mount, a new user, its sub-IDs)
	// is made alone; what happens inside a zone, the start of its user
	// manager included, goes next to the same of other zones, and never
	// next to one of those.
	machine sync.RWMutex
}

// tell reports an event, and keeps a failure for the outcome. The caller
// holds mu, or is the only one running.
func (r *runner) tell(e Event) {
	if e.What == Failed || e.What == NotUp {
		r.out.Failures = append(r.out.Failures, fmt.Sprintf("%s: %v", e.Change, e.Err))
	}
	r.report(e)
}

// ofZoneOnly reports whether a change happens inside its zone and nowhere
// else: what the zone's own systemd and Podman do, and the start of its user
// manager. Lingering is one of them: enabling it starts the user manager.
func ofZoneOnly(c diff.Change) bool {
	switch c.Kind {
	case diff.EnableLinger, diff.ZoneReload, diff.ZoneStart, diff.ZoneRestart, diff.ZoneStop, diff.RemoveNetwork, diff.StoreSecret, diff.RemoveSecret, diff.RegistryLogin:
		return true
	case diff.StartUnit, diff.RestartUnit:
		return c.Zone != nil && c.Unit == c.Zone.Manager
	}
	return false
}

// ownPath reports whether a change writes a path of its zone and does
// nothing else: it needs no other change to wait.
func ownPath(c diff.Change) bool {
	switch c.Kind {
	case diff.InstallFile, diff.CreateDir, diff.SetOwnerMode, diff.MakeLink:
		return true
	}
	return false
}

// startsApp reports whether a change starts one app of a zone.
func startsApp(c diff.Change) bool {
	return c.Kind == diff.ZoneStart || c.Kind == diff.ZoneRestart
}

// do carries out one change, alone on the machine or next to what other
// zones do, as its kind allows.
func (r *runner) do(c diff.Change) error {
	switch {
	case ofZoneOnly(c):
		r.machine.RLock()
		defer r.machine.RUnlock()
	case !ownPath(c):
		r.machine.Lock()
		defer r.machine.Unlock()
	}
	return r.m.Do(c)
}

// zoneRun is the changes of one zone in a run, and how far they have come.
type zoneRun struct {
	changes []diff.Change
	next    int // the first change that was not begun

	// fresh is the zone when its user manager was started or restarted by
	// this run, and started its units that a change has waited for since.
	fresh   *plan.Zone
	started map[string]bool

	// What the zone has to report is kept until every zone before it in
	// the list has ended, and told from then on as it happens.
	kept []Event
	done bool
}

// zones carries out the changes of zones that follow each other in the
// list, and returns those that were not begun because a change failed that
// stops the run.
//
// First, zone after zone, what each zone begins with on the machine itself:
// its user, its sub-IDs, its files, the reload of systemd. Then the zones
// side by side, each from its first change inside the zone on (the start of
// its user manager, its secrets, its apps): that is what takes time, and no
// zone waits for another's apps. In a zone the changes keep their order;
// only apps that are started one after the other in the list are started
// together, as the zone's user manager starts them at boot, and the units
// that a manager starts by itself are waited for together.
//
// After a failure that stops the run no change is begun, in any zone; what
// a zone was doing at that moment is finished, and if it fails too, that is
// reported as well.
func (r *runner) zones(changes []diff.Change) (notMade []diff.Change) {
	var zones []*zoneRun
	for i, c := range changes {
		if i == 0 || c.Zone.Name != changes[i-1].Zone.Name {
			zones = append(zones, &zoneRun{started: map[string]bool{}})
		}
		z := zones[len(zones)-1]
		z.changes = append(z.changes, c)
	}
	live := 0
	tell := func(z *zoneRun, e Event) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if zones[live] == z {
			r.tell(e)
		} else {
			z.kept = append(z.kept, e)
		}
	}
	ended := func(z *zoneRun) {
		r.mu.Lock()
		defer r.mu.Unlock()
		z.done = true
		for live < len(zones)-1 && zones[live].done {
			live++
			for _, e := range zones[live].kept {
				r.tell(e)
			}
			zones[live].kept = nil
		}
	}
	made := func(n int) {
		r.mu.Lock()
		r.out.Made += n
		r.mu.Unlock()
	}
	// one carries out the next change of a zone, and reports whether the
	// zone goes on.
	one := func(z *zoneRun) bool {
		c := z.changes[z.next]
		z.next++
		tell(z, Event{What: Making, Change: c})
		err := r.do(c)
		switch {
		case err == nil:
			made(1)
			if c.Kind == diff.StartUnit || c.Kind == diff.RestartUnit {
				z.fresh, z.started = c.Zone, map[string]bool{}
			}
		case c.Kind == diff.ZoneStop:
			tell(z, Event{What: Failed, Change: c, Err: err})
		default:
			tell(z, Event{What: Failed, Change: c, Err: err})
			r.stopped.Store(true)
			return false
		}
		return true
	}
	// apps starts the apps that follow each other in the zone's list, at
	// the same time. A unit that does not start stops nothing.
	apps := func(z *zoneRun) {
		first := z.next
		for z.next < len(z.changes) && startsApp(z.changes[z.next]) {
			tell(z, Event{What: Making, Change: z.changes[z.next]})
			z.next++
		}
		batch := z.changes[first:z.next]
		errs := make([]error, len(batch))
		var wg sync.WaitGroup
		for i, c := range batch {
			wg.Go(func() { errs[i] = r.do(c) })
		}
		wg.Wait()
		for i, c := range batch {
			z.started[c.Unit] = true // it was waited for, and a failure is told
			if errs[i] != nil {
				tell(z, Event{What: Failed, Change: c, Err: errs[i]})
			} else {
				made(1)
			}
		}
	}
	// settle waits for the units that the zone's user manager started by
	// itself and that no change has waited for.
	settle := func(z *zoneRun) {
		if z.fresh == nil {
			return
		}
		var units []string
		for _, app := range z.fresh.Apps {
			if !z.started[app.Unit] {
				units = append(units, app.Unit)
			}
		}
		errs := make([]error, len(units))
		var wg sync.WaitGroup
		for i, unit := range units {
			wg.Go(func() {
				r.machine.RLock()
				defer r.machine.RUnlock()
				errs[i] = r.m.WaitForUnit(z.fresh, unit)
			})
		}
		wg.Wait()
		for i, unit := range units {
			if errs[i] != nil {
				c := diff.Change{Scope: z.fresh.Name, Zone: z.fresh, Unit: unit, Text: unit + " did not come up with its user manager"}
				tell(z, Event{What: NotUp, Change: c, Err: errs[i]})
			}
		}
	}

	// What each zone begins with on the machine itself.
	for _, z := range zones {
		for z.next < len(z.changes) && !ofZoneOnly(z.changes[z.next]) && !r.stopped.Load() {
			one(z)
		}
		if r.stopped.Load() {
			break
		}
	}
	// The zones side by side.
	var wg sync.WaitGroup
	for _, z := range zones {
		if r.stopped.Load() {
			break
		}
		wg.Go(func() {
			defer ended(z)
			for z.next < len(z.changes) && !r.stopped.Load() {
				if startsApp(z.changes[z.next]) {
					apps(z)
				} else if !one(z) {
					return
				}
			}
			if !r.stopped.Load() {
				settle(z)
			}
		})
	}
	wg.Wait()
	for _, z := range zones {
		ended(z)
		notMade = append(notMade, z.changes[z.next:]...)
	}
	return notMade
}
