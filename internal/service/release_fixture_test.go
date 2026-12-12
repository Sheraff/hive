package service

import (
	"fmt"
	"path"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// readyReleases models already verified images. Lifecycle tests in recovery
// and the guest suite cover actual trials, leases and durable writes.
type readyReleases struct {
	recovery.Store
	mu      sync.Mutex
	records map[recovery.Key]recovery.Record
}

func (s *readyReleases) Read(k recovery.Key) (recovery.Record, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.records[k]; ok {
		return r, nil
	}
	return recovery.Record{Key: k, Version: 1, Current: id(k.App), CurrentDigest: "sha256:" + id(k.App)}, nil
}

func (s *readyReleases) Save(r recovery.Record) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = make(map[recovery.Key]recovery.Record)
	}
	s.records[r.Key] = r
	return nil
}

// releaseWorld has the same app names and zone IDs as the basic fixture.
// All four have an installed automatic policy unless listed as manual.
func releaseWorld(t *testing.T, manual ...string) *world {
	t.Helper()
	files := map[string]string{"Caddyfile": askingConfig["Caddyfile"]}
	for z, apps := range map[string][]string{"shared": {"demo-clock", "demo-graph"}, "sso": {"sso", "worker"}} {
		for _, name := range apps {
			prefix := "zones/" + z + "/" + name + "/"
			files[prefix+name+".container"] = config.DraftContainer{Name: name, Image: "registry.example/" + name + ":main", Check: "true"}.Render()
			files[prefix+"hive.conf"] = "[updates]\npolicy = automatic\n"
			for _, m := range manual {
				if name == m {
					files[prefix+"hive.conf"] = "[updates]\npolicy = manual\n"
				}
			}
		}
	}
	dir := testkit.Config(t, files)
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	w.set(func(s *Server) { s.Releases = new(readyReleases) })
	return w
}

// answerRelease handles only a normal, unchanged image check. A missing
// container or failed health check fails the same checks as on a machine.
func (z *fakeZones) answerRelease(c []string) (string, int) {
	z.mu.Lock()
	defer z.mu.Unlock()
	app := c[len(c)-1]
	switch c[0] + " " + c[1] {
	case "systemctl --user":
		if c[2] == "is-active" && z.apps[strings.TrimSuffix(app, ".service")].active == "active" {
			return "", 0
		}
	case "podman healthcheck":
		if z.apps[app].health == "healthy" {
			return "", 0
		}
	case "podman container":
		if z.apps[app].health != "" {
			return fmt.Sprintf("true %s %s\n", id(app), recovery.Key{App: app}.Tag("boot")), 0
		}
	case "podman pull", "podman tag":
		return "", 0
	case "podman image":
		if c[2] == "prune" && len(c) == 4 && c[3] == "-f" {
			return "", 0
		}
		if c[2] == "inspect" && strings.HasPrefix(app, "registry.example/") {
			name := strings.TrimSuffix(path.Base(app), ":main")
			return id(name) + " sha256:" + id(name) + "\n", 0
		}
	}
	return "", 1
}

func (w *world) pulls() []string {
	var result []string
	for _, cmd := range w.zones.commands() {
		if _, image, ok := strings.Cut(cmd, ": podman pull --quiet registry.example/"); ok {
			result = append(result, strings.TrimSuffix(image, ":main"))
		}
	}
	return result
}

// Wait for a precise number of connections to join a queued check.
// Seeing the response headers alone is too early to release a blocked pull.
func (w *world) queued(uid int, app string, want int) {
	w.t.Helper()
	u := &w.server.updates
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		count := 0
		u.mu.Lock()
		if z := u.zones[uid]; z != nil {
			for _, job := range z.queue {
				if job.app == app {
					count += job.askers
				}
			}
		}
		u.mu.Unlock()
		if count == want {
			return
		}
		if time.Now().After(deadline) {
			w.t.Fatalf("%s: %d queued callers, want %d", app, count, want)
		}
	}
}
