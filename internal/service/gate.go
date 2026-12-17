package service

import (
	"maps"
	"slices"
	"sync"
)

// gate keeps what changes the setup of the machine ("hive apply", "hive
// prune") apart from what acts on one app (a restart, a run of an update).
//
// What acts on an app goes on next to others of its kind. A change of the
// setup is alone: it waits for what is going when it arrives, and nothing
// new begins while it waits or works. So a change waits for one run of an
// update per zone at most, however many updates are asked for meanwhile,
// and nobody who asks for updates can keep it out.
//
// Nothing waits for a change: whoever asks for a restart or an update
// meanwhile is told to try again (busy), and so is a second change.
//
// Only what is in progress counts. An update that waits its turn in its
// zone (updates) holds nothing here.
type gate struct {
	mu sync.Mutex
	// changing says that a change of the setup works, or waits to.
	changing bool
	// going is what acts on an app now, by a number of its own, in words
	// for the person who waits for it ("the update of the zone beta").
	going map[int]string
	last  int
	// idle is closed when nothing is going any more. It is there only
	// while a change waits for it.
	idle chan struct{}
}

// begin says that something begins to act on an app. With false nothing may
// begin: a change of the setup works, or waits. end says that it has ended.
func (g *gate) begin(what string) (end func(), ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changing {
		return nil, false
	}
	if g.going == nil {
		g.going = map[int]string{}
	}
	g.last++
	n := g.last
	g.going[n] = what
	return func() {
		g.mu.Lock()
		defer g.mu.Unlock()
		delete(g.going, n)
		if len(g.going) == 0 && g.idle != nil {
			close(g.idle)
			g.idle = nil
		}
	}, true
}

// change says that a change of the setup begins. With false another one
// works or waits. From here on nothing begins to act on an app, until
// changed is called. going is what acts on one now, and idle is closed when
// all of that has ended: the change waits for it, and for nothing else.
func (g *gate) change() (going []string, idle <-chan struct{}, ok bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.changing {
		return nil, nil, false
	}
	g.changing = true
	ended := make(chan struct{})
	if len(g.going) == 0 {
		close(ended)
		return nil, ended, true
	}
	g.idle = ended
	// Only the operations still in progress, in the order they began.
	going = make([]string, 0, len(g.going))
	for _, n := range slices.Sorted(maps.Keys(g.going)) {
		going = append(going, g.going[n])
	}
	return going, ended, true
}

// changed says that the change of the setup has ended, or has given up
// waiting.
func (g *gate) changed() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.changing = false
	g.idle = nil
}

// busy reports whether a change of the setup works or waits.
func (g *gate) busy() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.changing
}
