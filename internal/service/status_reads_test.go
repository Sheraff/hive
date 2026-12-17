package service

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// quadletReads counts the reads of each installed container file. A read of
// the file named broken fails.
type quadletReads struct {
	state.Reader
	broken string
	mu     sync.Mutex
	counts map[string]int
}

func (r *quadletReads) ReadFile(path string) ([]byte, error) {
	if name, ok := strings.CutPrefix(path, plan.QuadletsDir+"/"); ok {
		r.mu.Lock()
		r.counts[name]++
		r.mu.Unlock()
		if name == r.broken {
			return nil, errors.New("read failed")
		}
	}
	return r.Reader.ReadFile(path)
}

// take returns the reads since the last call.
func (r *quadletReads) take() map[string]int {
	r.mu.Lock()
	defer r.mu.Unlock()
	counts := r.counts
	r.counts = map[string]int{}
	return counts
}

func countQuadletReads(w *world) *quadletReads {
	r := &quadletReads{Reader: w.state, counts: map[string]int{}}
	w.set(func(s *Server) { s.State = r })
	return r
}

// The comparison with the config and the release share one read of each
// file. The files of apps that are not shown are not read.
func TestStatusReadsEachShownQuadletOnce(t *testing.T) {
	const clock, graph, sso, worker = "2000/demo-clock.container", "2000/demo-graph.container", "2001/sso.container", "2001/worker.container"
	for draft, tc := range map[string]struct{ conf, clock, others string }{
		"same":   {"[updates]\npolicy = automatic\n", look.QuadletMatching, look.QuadletMatching},
		"edited": {"[updates]\npolicy = manual\n", look.QuadletChanged, look.QuadletMatching},
		"broken": {"[broken\n", look.QuadletUnverified, look.QuadletUnverified},
	} {
		t.Run(draft, func(t *testing.T) {
			w := releaseWorld(t)
			if err := os.WriteFile(filepath.Join(w.folder, "zones/shared/demo-clock/hive.conf"), []byte(tc.conf), 0o644); err != nil {
				t.Fatal(err)
			}
			r := countQuadletReads(w)
			for _, q := range []struct {
				args []string
				want map[string]int
			}{
				{nil, map[string]int{clock: 1, graph: 1, sso: 1, worker: 1}},
				{[]string{"--zone", "shared"}, map[string]int{clock: 1, graph: 1}},
				{[]string{"--app", "worker"}, map[string]int{worker: 1}},
				{[]string{"--app", "demo-clock"}, map[string]int{clock: 1}},
			} {
				p := w.statusJSON(q.args...)
				if got := r.take(); !maps.Equal(got, q.want) {
					t.Errorf("status %v read %v, want %v", q.args, got, q.want)
				}
				shown := 0
				for _, z := range p.Zones {
					for _, a := range z.Apps {
						shown++
						want := tc.others
						if a.Name == "demo-clock" {
							want = tc.clock
						}
						if a.Quadlet != want || a.Release == nil || a.Release.Policy != "automatic" {
							t.Errorf("status %v: %s is %q with release %+v, want %q", q.args, a.Name, a.Quadlet, a.Release, want)
						}
					}
				}
				if shown != len(q.want) {
					t.Errorf("status %v shows %d apps, want %d", q.args, shown, len(q.want))
				}
			}
		})
	}
}

// A second copy is found by its name, whatever the file holds.
func TestStatusFindsASecondCopyWithoutReading(t *testing.T) {
	w := releaseWorld(t)
	w.state.PutFile(plan.QuadletsDir+"/2000/sso.container", 0o644, 0, 0, nil)
	r := countQuadletReads(w)
	if _, stderr, code := w.hive("status", "--app", "sso"); code != 1 || !strings.Contains(stderr, "installed in both") {
		t.Errorf("status %d, stderr %q", code, stderr)
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("read %v before the refusal", got)
	}
	p := w.statusJSON("--zone", "shared")
	if len(p.Zones) != 1 || len(p.Zones[0].Apps) != 3 || p.Zones[0].Apps[2].Name != "sso" || p.Zones[0].Apps[2].Quadlet != look.QuadletInstalled {
		t.Errorf("the undeclared copy: %+v", p.Zones)
	}
	if got := r.take(); len(got) != 3 || got["2000/sso.container"] != 1 {
		t.Errorf("read %v, want the three files of the zone once", got)
	}
}

// Every sample of a watch reads the file again, after a failed read too.
func TestStatusKeepsNoQuadletBetweenSamples(t *testing.T) {
	w := releaseWorld(t)
	r := countQuadletReads(w)
	const name = "2000/demo-clock.container"
	path := plan.QuadletsDir + "/" + name
	installed := w.state.Nodes[path].Content
	l := &looker{s: w.server, diagnose: true, unmeasured: true}
	for i, step := range []struct {
		content []byte
		broken  string
		quadlet string
		release bool
	}{
		{installed, "", look.QuadletMatching, true},
		{[]byte("[Container]\nImage=registry.example/other:main\n"), "", look.QuadletChanged, false},
		{installed, name, look.QuadletUnverified, false},
		{installed, "", look.QuadletMatching, true},
	} {
		w.state.PutFile(path, 0o644, 0, 0, step.content)
		r.broken = step.broken
		p, err := l.look(t.Context(), "demo-clock")
		if err != nil {
			t.Fatal(err)
		}
		if a := p.Zones[0].Apps[0]; a.Quadlet != step.quadlet || (a.Release != nil) != step.release {
			t.Errorf("sample %d: %q with release %+v, want %q", i, a.Quadlet, a.Release, step.quadlet)
		}
		if got := r.take(); !maps.Equal(got, map[string]int{name: 1}) {
			t.Errorf("sample %d read %v", i, got)
		}
	}
}
