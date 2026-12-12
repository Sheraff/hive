package service

import (
	"slices"
	"sync"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

// Each zone has its own Podman storage. Serialize changes within the zone
// but never give a request the result of a different app or a check that
// had begun before its signal arrived. Only automatic checks coalesce.
type updates struct {
	mu       sync.Mutex
	zones    map[int]*zoneUpdates
	installs map[installKey]bool
}

type installKey struct {
	uid int
	app string
}

type zoneUpdates struct {
	running *updateRun
	queue   []*updateRun
}

type updateRun struct {
	app           string
	done          chan struct{}
	do            func() updateResult
	waited, begun bool
	askers        int
	result        updateResult
}

type updateResult struct {
	release recovery.Result
	seen    look.App
	err     error
}

// An owner operation or restart must begin immediately or refuse. Signals
// can wait behind it and must check the policy and hold when they begin.
func (u *updates) reserve(uid int, app string) (func(), bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.zones[uid] != nil {
		return nil, false
	}
	run := u.start(uid, app, nil)
	return func() { u.finish(uid, run) }, true
}

func (u *updates) start(uid int, app string, do func() updateResult) *updateRun {
	if u.zones == nil {
		u.zones = map[int]*zoneUpdates{}
	}
	run := &updateRun{app: app, done: make(chan struct{}), begun: true, do: do}
	u.zones[uid] = &zoneUpdates{running: run}
	if do != nil {
		go u.carryOut(uid, run)
	}
	return run
}

func (u *updates) join(uid int, app string, do func() updateResult) (*updateRun, func() bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	z := u.zones[uid]
	if z == nil {
		return u.start(uid, app, do), func() bool { return false }
	}
	var run *updateRun
	for _, queued := range z.queue {
		if queued.app == app {
			run = queued
			break
		}
	}
	if run == nil {
		run = &updateRun{app: app, done: make(chan struct{}), waited: true, do: do}
		z.queue = append(z.queue, run)
	}
	run.askers++
	left := false
	return run, func() bool {
		u.mu.Lock()
		defer u.mu.Unlock()
		if run.begun || left {
			return left
		}
		left = true
		run.askers--
		if run.askers == 0 {
			i := slices.Index(z.queue, run)
			z.queue = slices.Delete(z.queue, i, i+1)
		}
		return true
	}
}

func (u *updates) carryOut(uid int, run *updateRun) {
	run.result = run.do()
	u.finish(uid, run)
}

func (u *updates) finish(uid int, run *updateRun) {
	u.mu.Lock()
	defer u.mu.Unlock()
	z := u.zones[uid]
	if len(z.queue) == 0 {
		delete(u.zones, uid)
	} else {
		next := z.queue[0]
		z.queue = z.queue[1:]
		z.running = next
		next.begun = true
		go u.carryOut(uid, next)
	}
	close(run.done)
}

func (u *updates) going(uid int) <-chan struct{} {
	u.mu.Lock()
	defer u.mu.Unlock()
	if z := u.zones[uid]; z != nil {
		return z.running.done
	}
	return nil
}

// Apply owns the change gate and can install siblings concurrently.
// Track them for status only, independently of the one-use startup lease.
func (u *updates) installing(uid int, app string) func() {
	key := installKey{uid, app}
	u.mu.Lock()
	if u.installs == nil {
		u.installs = make(map[installKey]bool)
	}
	u.installs[key] = true
	u.mu.Unlock()
	return func() {
		u.mu.Lock()
		delete(u.installs, key)
		u.mu.Unlock()
	}
}

func (u *updates) active(uid int, app string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.installs[installKey{uid, app}] || u.zones[uid] != nil && u.zones[uid].running.app == app
}

func (u *updates) any() bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.zones) > 0
}

func (u *updates) wait() {
	for {
		var going chan struct{}
		u.mu.Lock()
		for _, z := range u.zones {
			going = z.running.done
			break
		}
		u.mu.Unlock()
		if going == nil {
			return
		}
		<-going
	}
}
