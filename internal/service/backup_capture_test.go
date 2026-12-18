package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/cli"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/recovery"
)

// captureWorld is a machine for captures, in memory: zones whose units stop
// and start as systemd would leave them, Podman containers and volumes,
// images and release records. Every action goes to one ordered log, the
// client's included.
type captureWorld struct {
	t       *testing.T
	mu      sync.Mutex
	zones   map[string]*worldZone
	records map[string]recovery.Record // by zone/app
	stores  []backup.Store
	mounts  []backup.Mount
	images  map[string]string // contents, by ID
	journal execute.CaptureJournal
	events  []string
	serial  int
	// startDown: the zone's manager cannot be asked to start anything.
	startDown bool
	movedTag  bool
	starts    int
	// unlisted: no image can be measured as more than nothing.
	unlisted bool
	// looked changes or refuses the nth look at a zone, with the lock.
	looked func(zone string, n int, z *look.Zone) error
	looks  map[string]int
	// Hooks, called without the lock.
	afterImage  func(id string)
	afterVolume func(zone, name string)
	planned     func(n int, p *backup.Plan)
	plans       int
}

type worldZone struct {
	name    string
	uid     int
	order   []string
	apps    map[string]*worldApp
	volumes map[string]string // contents, by name
	// users are other containers that reference a volume.
	users map[string][]look.VolumeUse
}

type worldApp struct {
	active     bool
	result     string
	exit       int
	container  string
	image      string
	started    int64
	health     string
	restarts   int
	stopResult string // what a stop leaves; success when empty
	stopExit   int
	refuseStop bool
	failStart  bool
}

func hexID(n int) string { return fmt.Sprintf("%064x", n) }

const (
	shelfImage    = "1111111111111111111111111111111111111111111111111111111111111111"
	journalImage  = "2222222222222222222222222222222222222222222222222222222222222222"
	syncImage     = "3333333333333333333333333333333333333333333333333333333333333333"
	clockImage    = "4444444444444444444444444444444444444444444444444444444444444444"
	journalBefore = "5555555555555555555555555555555555555555555555555555555555555555"
)

// newCaptureWorld is three zones. books has cold settings, media archived
// while it runs and a disposable cache; notes has a cold database, a cold
// shared vault that the owner copies, and an external attachments folder;
// web has no data and is never stopped.
func newCaptureWorld(t *testing.T) *captureWorld {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	w := &captureWorld{t: t, records: map[string]recovery.Record{}, journal: execute.CaptureJournal{Path: filepath.Join(dir, "capture.json")},
		images: map[string]string{shelfImage: "shelf image", journalImage: "journal image", syncImage: "sync image", clockImage: "clock image", journalBefore: "older journal image"}}
	up := func(image string) *worldApp {
		w.serial++
		return &worldApp{active: true, result: "success", container: hexID(w.serial), image: image, started: int64(1000 + w.serial), health: "healthy"}
	}
	w.zones = map[string]*worldZone{
		"books": {name: "books", uid: 2001, order: []string{"indexer", "shelf"}, apps: map[string]*worldApp{"indexer": up(shelfImage), "shelf": up(shelfImage)},
			volumes: map[string]string{"settings": "books settings", "media": "books media", "cache": "cache"}, users: map[string][]look.VolumeUse{}},
		"notes": {name: "notes", uid: 2002, order: []string{"ledger", "sync"}, apps: map[string]*worldApp{"ledger": up(journalImage), "sync": up(syncImage)},
			volumes: map[string]string{"journal": "the database"}, users: map[string][]look.VolumeUse{}},
		"web": {name: "web", uid: 2003, order: []string{"clock"}, apps: map[string]*worldApp{"clock": up(clockImage)}, users: map[string][]look.VolumeUse{}},
	}
	w.stores = []backup.Store{
		{ID: "books/volume/cache", Zone: "books", Kind: backup.StoreVolume, Name: "cache", Policy: backup.PolicyDisposable},
		{ID: "books/volume/media", Zone: "books", Kind: backup.StoreVolume, Name: "media", Policy: backup.PolicyFiles},
		{ID: "books/volume/settings", Zone: "books", Kind: backup.StoreVolume, Name: "settings", Policy: backup.PolicyCold},
		{ID: "notes/shared/attachments", Zone: "notes", Kind: backup.StoreShared, Name: "attachments", Path: "/home/owner/attachments", Policy: backup.PolicyFiles, External: true},
		{ID: "notes/shared/vault", Zone: "notes", Kind: backup.StoreShared, Name: "vault", Path: "/home/owner/vault", Policy: backup.PolicyCold},
		{ID: "notes/volume/journal", Zone: "notes", Kind: backup.StoreVolume, Name: "journal", Policy: backup.PolicyCold},
	}
	for _, st := range w.stores {
		app := map[string]string{"books": "shelf", "notes": "ledger"}[st.Zone]
		w.mounts = append(w.mounts, backup.Mount{Zone: st.Zone, App: app, Kind: st.Kind, Name: st.Name, Access: "rw", Policy: st.Policy, Store: st.ID})
	}
	w.records["notes/ledger"] = recovery.Record{Key: recovery.Key{Zone: "notes", App: "ledger", UID: 2002, Source: "registry.example/ledger:3"},
		Version: 1, Current: journalImage, CurrentDigest: "sha256:" + strings.Repeat("c", 64), Previous: journalBefore, PreviousDigest: "sha256:" + strings.Repeat("d", 64)}
	return w
}

func (w *captureWorld) log(format string, args ...any) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.events = append(w.events, fmt.Sprintf(format, args...))
}

func (w *captureWorld) logged() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.events)
}

func (w *captureWorld) byUID(uid int) *worldZone {
	for _, z := range w.zones {
		if z.uid == uid {
			return z
		}
	}
	w.t.Errorf("no zone with user %d", uid)
	return nil
}

func (w *captureWorld) app(zone, name string) *worldApp {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.zones[zone].apps[name]
}

func (w *captureWorld) plan(ctx context.Context, scope backup.Scope) (backup.Plan, error) {
	w.mu.Lock()
	p := backup.Plan{Scope: scope, ConfigSHA256: strings.Repeat("f", 64), Apps: []backup.App{}, Mounts: slices.Clone(w.mounts),
		Stores: slices.Clone(w.stores), Stops: []backup.Stop{}, Problems: []string{}}
	cold := map[string]bool{}
	for _, st := range w.stores {
		cold[st.Zone] = cold[st.Zone] || st.Policy == backup.PolicyCold
	}
	for _, name := range slices.Sorted(maps.Keys(w.zones)) {
		z := w.zones[name]
		var active []string
		for _, app := range z.order {
			a := z.apps[app]
			r := backup.App{Zone: name, Name: app, ZoneUser: "hive-" + name, ZoneUID: z.uid, Image: "registry.example/" + app + ":1", ImageID: a.image, State: look.Stopped}
			if a.active {
				r.ContainerID, r.StartedAt, r.State = a.container, a.started, look.Running
				active = append(active, app)
			}
			if rec, ok := w.records[name+"/"+app]; ok {
				r.Image, r.ReleaseDigest, r.PreviousImageID = rec.Source, rec.CurrentDigest, rec.Previous
			}
			p.Apps = append(p.Apps, r)
		}
		if cold[name] {
			p.Stops = append(p.Stops, backup.Stop{Zone: name, Apps: active})
		}
	}
	w.plans++
	n, hook := w.plans, w.planned
	w.mu.Unlock()
	if hook != nil {
		hook(n, &p)
	}
	return p, nil
}

func (w *captureWorld) zone(name string) (captureZone, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	z, ok := w.zones[name]
	if !ok {
		return captureZone{}, errors.New("no such zone")
	}
	cz := captureZone{Name: name, UID: z.uid}
	for _, app := range z.order {
		cz.Apps = append(cz.Apps, captureApp{Name: app, Unit: app + ".service"})
	}
	return cz, nil
}

func (w *captureWorld) checkStarts(ctx context.Context, z captureZone, apps []backup.App) error {
	if w.movedTag {
		return errors.New("tag moved")
	}
	return nil
}

func (w *captureWorld) account(name string) (int, bool, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if z, ok := w.zones[name]; ok {
		return z.uid, true, nil
	}
	return 0, false, nil
}

func (w *captureWorld) look(ctx context.Context, cz captureZone) (look.Zone, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	z := w.zones[cz.Name]
	out := look.Zone{Name: z.name, UID: z.uid, State: look.ZoneRunning, Apps: []look.App{}}
	for _, name := range z.order {
		a := z.apps[name]
		la := look.App{Name: name, Zone: z.name, Unit: name + ".service", State: look.Stopped,
			Systemd: look.Unit{Load: "loaded", Active: "inactive", Result: a.result, ExitStatus: a.exit, Restarts: a.restarts, StartedAt: a.started}}
		if a.result != "success" {
			la.State, la.Systemd.Active = look.Failed, "failed"
		}
		if a.active {
			la.State, la.Systemd.Active, la.Health, la.ImageID = look.Running, "active", a.health, a.image
			la.Container = &look.Container{Name: name, ID: a.container, State: "running", Health: a.health, StartedAt: a.started, ImageID: a.image}
		}
		out.Apps = append(out.Apps, la)
	}
	if w.looks == nil {
		w.looks = map[string]int{}
	}
	w.looks[z.name]++
	if w.looked != nil {
		if err := w.looked(z.name, w.looks[z.name], &out); err != nil {
			return look.Zone{}, err
		}
	}
	return out, nil
}

func (w *captureWorld) volumes(ctx context.Context, cz captureZone) (look.StorageZone, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	z := w.zones[cz.Name]
	out := look.StorageZone{Zone: z.name, Volumes: []look.LiveVolume{}}
	for _, name := range slices.Sorted(maps.Keys(z.volumes)) {
		v := look.LiveVolume{Name: name, Present: true, Comparison: "matching", References: slices.Clone(z.users[name])}
		for _, app := range z.order {
			if a := z.apps[app]; a.active {
				v.References = append(v.References, look.VolumeUse{Container: app, State: "running", Target: "/data", Access: "rw"})
			}
		}
		out.Volumes = append(out.Volumes, v)
	}
	return out, nil
}

func (w *captureWorld) systemctl(ctx context.Context, uid int, verb string, units []string) error {
	w.mu.Lock()
	z := w.byUID(uid)
	w.mu.Unlock()
	w.log("%s %s %s", verb, z.name, strings.Join(units, " "))
	switch verb {
	case "stop":
		// The original active set is durable before anything stops.
		entry, found, err := w.journal.Read()
		if err != nil || !found || entry.Zone != z.name || entry.UID != uid || !slices.Equal(entry.Units(), units) {
			w.t.Errorf("stopping %v in %s without its record: %+v %v %v", units, z.name, entry, found, err)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		refused := false
		for _, unit := range units {
			a := z.apps[strings.TrimSuffix(unit, ".service")]
			if a.refuseStop {
				refused = true
				continue
			}
			a.active, a.container, a.health = false, "", ""
			a.result, a.exit = "success", 0
			if a.stopResult != "" {
				a.result, a.exit = a.stopResult, a.stopExit
			}
		}
		if refused {
			return &systemctlFailed{status: 1}
		}
	case "start":
		w.mu.Lock()
		defer w.mu.Unlock()
		w.starts++
		if w.startDown {
			return ErrZoneStopped
		}
		failed := false
		for _, unit := range units {
			a := z.apps[strings.TrimSuffix(unit, ".service")]
			if a.active {
				continue
			}
			if a.failStart {
				a.result, a.exit, failed = "exit-code", 1, true
				continue
			}
			w.serial++
			a.active, a.result, a.exit, a.container, a.started, a.health = true, "success", 0, hexID(w.serial), int64(5000+w.serial), "healthy"
		}
		if failed {
			return &systemctlFailed{status: 1}
		}
	default:
		w.t.Errorf("unexpected systemctl %s", verb)
	}
	return nil
}

func (w *captureWorld) release(k recovery.Key) (recovery.Record, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.records[k.Zone+"/"+k.App], nil
}

func (w *captureWorld) volumeBytes(ctx context.Context, uid int, name string) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return int64(len(w.byUID(uid).volumes[name])), nil
}

func (w *captureWorld) imageBytes(ctx context.Context, uid int, id string) (int64, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.unlisted {
		return 0, nil
	}
	return int64(len(w.images[id])), nil
}

func (w *captureWorld) saveVolume(ctx context.Context, uid int, name string, cold bool, dst io.Writer) error {
	w.mu.Lock()
	z := w.byUID(uid)
	data := z.volumes[name]
	for _, app := range z.order {
		// A cold copy is made of a zone where nothing runs.
		if a := z.apps[app]; cold && a.active {
			w.t.Errorf("cold copy of %s/%s while %s runs", z.name, name, app)
		}
	}
	hook := w.afterVolume
	w.mu.Unlock()
	w.log("save volume %s/%s cold=%v", z.name, name, cold)
	if _, err := io.WriteString(dst, data); err != nil {
		return err
	}
	if hook != nil {
		hook(z.name, name)
	}
	return ctx.Err()
}

func (w *captureWorld) saveImage(ctx context.Context, uid int, id string, dst io.Writer) (string, error) {
	w.mu.Lock()
	data, hook := w.images[id], w.afterImage
	w.mu.Unlock()
	w.log("save image %s", id[:4])
	if _, err := io.WriteString(dst, data); err != nil {
		return "", err
	}
	if hook != nil {
		hook(id)
	}
	return "", nil
}

// captureClient is the owner's side of a capture.
type captureClient struct {
	w   *captureWorld
	mu  sync.Mutex
	got map[string]string
	// take, when set for an ID, replaces the ordinary handling.
	take map[string]func(produce func(io.Writer) error) error
}

func newCaptureClient(w *captureWorld) *captureClient {
	return &captureClient{w: w, got: map[string]string{}, take: map[string]func(func(io.Writer) error) error{}}
}

func (c *captureClient) sink(id string, produce func(io.Writer) error) error {
	c.mu.Lock()
	take := c.take[id]
	c.mu.Unlock()
	if take != nil {
		return take(produce)
	}
	if produce == nil {
		c.w.log("client copies %s", id)
		c.mu.Lock()
		c.got[id] = "owner copy"
		c.mu.Unlock()
		return nil
	}
	var buf bytes.Buffer
	if err := produce(&buf); err != nil {
		return err
	}
	c.mu.Lock()
	c.got[id] = buf.String()
	c.mu.Unlock()
	return nil
}

func testCapturer(w *captureWorld, logs io.Writer) *capturer {
	return &capturer{m: w, journal: w.journal, log: log.New(logs, "", 0), limits: captureLimits{
		reserve: 10, stall: 300 * time.Millisecond, grace: 100 * time.Millisecond,
		stop: time.Second, start: time.Second, retry: 200 * time.Millisecond,
		healthy: 500 * time.Millisecond, step: 5 * time.Millisecond, stay: 5 * time.Millisecond,
		windowBase: 2 * time.Second, windowMost: 2 * time.Second,
	}}
}

func (w *captureWorld) request(allow bool) backup.CaptureRequest {
	p, _ := w.plan(context.Background(), backup.Scope{})
	w.mu.Lock()
	w.plans = 0
	w.mu.Unlock()
	return backup.CaptureRequest{Plan: p, AllowStop: allow, Available: 1 << 30}
}

func (w *captureWorld) recorded() (execute.CaptureStop, bool) {
	entry, found, err := w.journal.Read()
	if err != nil {
		w.t.Fatal(err)
	}
	return entry, found
}

func indexOf(events []string, prefix string) int {
	return slices.IndexFunc(events, func(e string) bool { return strings.HasPrefix(e, prefix) })
}

func TestCaptureStopsEachZoneTogetherAndStartsItAgain(t *testing.T) {
	w := newCaptureWorld(t)
	client := newCaptureClient(w)
	before := map[string]string{"indexer": w.app("books", "indexer").container, "shelf": w.app("books", "shelf").container,
		"ledger": w.app("notes", "ledger").container, "sync": w.app("notes", "sync").container}
	clock := w.app("web", "clock").container
	var logs bytes.Buffer
	report, err := testCapturer(w, &logs).run(context.Background(), w.request(true), client.sink)
	if err != nil {
		t.Fatal(err, logs.String())
	}
	got := w.logged()
	want := []string{
		"save image 1111", "save image 2222", "save image 3333", "save image 4444", "save image 5555",
		"save volume books/media cold=false",
		"stop books indexer.service shelf.service",
		"save volume books/settings cold=true",
		"start books indexer.service shelf.service",
		"stop notes ledger.service sync.service",
		"client copies notes/shared/vault",
		"save volume notes/journal cold=true",
		"start notes ledger.service sync.service",
	}
	if !slices.Equal(got, want) {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	wantGot := map[string]string{
		backup.ImageKey(shelfImage): "shelf image", backup.ImageKey(journalImage): "journal image", backup.ImageKey(syncImage): "sync image",
		backup.ImageKey(clockImage): "clock image", backup.ImageKey(journalBefore): "older journal image",
		"books/volume/media": "books media", "books/volume/settings": "books settings",
		"notes/volume/journal": "the database", "notes/shared/vault": "owner copy",
	}
	if len(client.got) != len(wantGot) {
		t.Fatal(client.got)
	}
	for id, data := range wantGot {
		if client.got[id] != data {
			t.Fatalf("%s: %q", id, client.got[id])
		}
	}
	if len(report.Releases) != 1 || !report.Releases[0].Equal(w.records["notes/ledger"]) {
		t.Fatal(report.Releases)
	}
	if len(report.Restarted) != 4 {
		t.Fatal(report.Restarted)
	}
	for _, r := range report.Restarted {
		a := w.app(r.Zone, r.Name)
		if r.State != "running" || r.ContainerID != a.container || r.ContainerID == before[r.Name] || r.StartedAt != a.started || r.ImageID != a.image {
			t.Fatalf("%+v", r)
		}
	}
	if w.app("web", "clock").container != clock {
		t.Fatal("web was restarted")
	}
	if _, found := w.recorded(); found {
		t.Fatal("the interruption is still recorded")
	}
	// The plan before, at the start, and once more at the end.
	if w.plans != 2 {
		t.Fatal(w.plans)
	}
}

func TestCaptureNeedsPermissionAndTheReviewedPlan(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*backup.CaptureRequest)
		want   string
	}{
		"no permission":   {func(r *backup.CaptureRequest) { r.AllowStop = false }, "indexer, shelf in zone books; ledger, sync in zone notes while it copies their cold data, and needs explicit permission"},
		"other container": {func(r *backup.CaptureRequest) { r.Plan.Apps[0].ContainerID = hexID(99) }, "no longer matches the reviewed plan (differs in apps)"},
		"other stops":     {func(r *backup.CaptureRequest) { r.Plan.Stops = r.Plan.Stops[:1] }, "differs in stops"},
		"bad revision":    {func(r *backup.CaptureRequest) { r.Plan.ConfigRevision = "main" }, "invalid configuration revision"},
		"bad scope":       {func(r *backup.CaptureRequest) { r.Plan.Scope = backup.Scope{App: "shelf", Zone: "books"} }, "invalid backup scope"},
		"no space":        {func(r *backup.CaptureRequest) { r.Available = 3 << 20 }, "may need"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCaptureWorld(t)
			req := w.request(true)
			tc.change(&req)
			_, err := testCapturer(w, io.Discard).run(context.Background(), req, newCaptureClient(w).sink)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
			if events := w.logged(); len(events) != 0 {
				t.Fatal("acted on a refused capture", events)
			}
		})
	}
	t.Run("problems", func(t *testing.T) {
		w := newCaptureWorld(t)
		w.planned = func(_ int, p *backup.Plan) { p.Problems = []string{"Zone books is stopped."} }
		_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
		if err == nil || !strings.Contains(err.Error(), "1 problem(s)") || len(w.logged()) != 0 {
			t.Fatal(err, w.logged())
		}
	})
	t.Run("ConfigRevision is informational", func(t *testing.T) {
		w := newCaptureWorld(t)
		req := w.request(true)
		req.Plan.ConfigRevision = strings.Repeat("a", 40)
		if _, err := testCapturer(w, io.Discard).run(context.Background(), req, newCaptureClient(w).sink); err != nil {
			t.Fatal(err)
		}
	})
}

func TestCaptureRefusesWhatItCannotCopyConsistently(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(w *captureWorld)
		want   string
	}{
		"cold bind": {func(w *captureWorld) {
			w.stores = append(w.stores, backup.Store{ID: "books/bind/shelf/srv", Zone: "books", Kind: backup.StoreBind, Name: "shelf/srv", Path: "/srv/books", Policy: backup.PolicyCold})
		}, "cannot capture store books/bind/shelf/srv"},
		"external volume": {func(w *captureWorld) { w.stores[1].External = true }, "cannot capture store books/volume/media"},
		"shared across zones": {func(w *captureWorld) {
			w.mounts = append(w.mounts, backup.Mount{Zone: "web", App: "clock", Kind: backup.StoreShared, Name: "vault", Access: "ro", Policy: backup.PolicyCold, Store: "notes/shared/vault"})
		}, "also used by zone web"},
		"unsettled release": {func(w *captureWorld) {
			r := w.records["notes/ledger"]
			r.Pending, r.Attempt, r.Held = syncImage, strings.Repeat("e", 32), true
			w.records["notes/ledger"] = r
		}, "has not settled"},
		"missing release": {func(w *captureWorld) {
			r := w.records["notes/ledger"]
			delete(w.records, "notes/ledger")
			w.planned = func(_ int, p *backup.Plan) {
				for i := range p.Apps {
					if p.Apps[i].Name == "ledger" {
						p.Apps[i].ReleaseDigest = r.CurrentDigest
					}
				}
			}
		}, "has no saved release record"},
		"stop outside the plan": {func(w *captureWorld) {
			w.planned = func(_ int, p *backup.Plan) {
				p.Apps = slices.DeleteFunc(p.Apps, func(a backup.App) bool { return a.Name == "indexer" })
			}
		}, "Plan the whole zone books"},
		"stop without cold data": {func(w *captureWorld) {
			w.planned = func(_ int, p *backup.Plan) {
				p.Stops = append(p.Stops, backup.Stop{Zone: "web", Apps: []string{"clock"}})
			}
		}, "has no cold store"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCaptureWorld(t)
			tc.change(w)
			_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
			if events := w.logged(); len(events) != 0 {
				t.Fatal("acted on a refused capture", events)
			}
		})
	}
}

// checkRestarted requires every app to run again, and no record left.
func checkRestarted(t *testing.T, w *captureWorld) {
	t.Helper()
	for _, z := range w.zones {
		for name, a := range z.apps {
			if !a.active {
				t.Errorf("%s/%s does not run", z.name, name)
			}
		}
	}
	if entry, found := w.recorded(); found {
		t.Errorf("still recorded: %+v", entry)
	}
}

func TestCaptureSpaceRunsOutBeforeAnythingStops(t *testing.T) {
	for name, tc := range map[string]struct {
		image int
		want  string
	}{
		// The estimate of the volumes fits, the images do not.
		"while writing": {4 << 20, "would exceed the space"},
		// The images fit, but leave too little for the cold stores.
		"before the stop": {3 << 19, "beyond the space the client reported. Zone books was not stopped"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCaptureWorld(t)
			w.images[shelfImage], w.unlisted = strings.Repeat("x", tc.image), true
			req := w.request(true)
			req.Available = 3<<20 + 10 + 40
			_, err := testCapturer(w, io.Discard).run(context.Background(), req, newCaptureClient(w).sink)
			if err == nil || !strings.Contains(err.Error(), tc.want) || tc.image > 3<<20 && (!errors.Is(err, errNoSpace) || !strings.Contains(err.Error(), "Nothing was stopped")) {
				t.Fatal(err)
			}
			if indexOf(w.logged(), "stop") >= 0 {
				t.Fatal(w.logged())
			}
			checkRestarted(t, w)
		})
	}
}

func TestCaptureStartsTheZoneAgainWhenTheCopyFails(t *testing.T) {
	w := newCaptureWorld(t)
	client := newCaptureClient(w)
	disk := errors.New("no space left on device")
	client.take["books/volume/settings"] = func(produce func(io.Writer) error) error {
		produce(io.Discard)
		return disk
	}
	report, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), client.sink)
	if !errors.Is(err, disk) || !strings.Contains(err.Error(), "the client did not take books/volume/settings") {
		t.Fatal(err)
	}
	events := w.logged()
	if indexOf(events, "start books") < 0 || indexOf(events, "stop notes") >= 0 {
		t.Fatal("books must start again and notes never stop", events)
	}
	if len(report.Restarted) != 2 {
		t.Fatal(report.Restarted)
	}
	checkRestarted(t, w)
}

func TestCaptureDoesNotWaitForAClientThatStopsReading(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newCaptureWorld(t)
		client := newCaptureClient(w)
		unblock := make(chan struct{})
		t.Cleanup(func() { close(unblock) })
		blocked := make(chan struct{})
		client.take["books/volume/settings"] = func(produce func(io.Writer) error) error {
			return produce(stuckWriter(func(p []byte) (int, error) {
				close(blocked)
				<-unblock // a client whose socket is full
				return 0, io.ErrClosedPipe
			}))
		}
		c := testCapturer(w, io.Discard)
		began := time.Now()
		_, err := c.run(context.Background(), w.request(true), client.sink)
		if !errors.Is(err, errStalled) {
			t.Fatal(err)
		}
		select {
		case <-blocked:
		default:
			t.Fatal("the writer was never blocked")
		}
		// The first check past the stall limit, which is made every eighth of
		// it, the grace for the producer, and the restart.
		if took, want := time.Since(began), c.limits.stall+c.limits.stall/8+c.limits.grace+c.limits.stay; took != want {
			t.Fatalf("took %s, want %s", took, want)
		}
		if events := w.logged(); indexOf(events, "start books") < 0 {
			t.Fatal(events)
		}
		checkRestarted(t, w)
	})
}

type stuckWriter func([]byte) (int, error)

func (f stuckWriter) Write(p []byte) (int, error) { return f(p) }

func TestCaptureStartsTheZoneAgainWhenTheClientLeaves(t *testing.T) {
	w := newCaptureWorld(t)
	client := newCaptureClient(w)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client.take["books/volume/settings"] = func(produce func(io.Writer) error) error {
		cancel() // the connection drops
		return produce(io.Discard)
	}
	_, err := testCapturer(w, io.Discard).run(ctx, w.request(true), client.sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	events := w.logged()
	if indexOf(events, "start books") < 0 || indexOf(events, "stop notes") >= 0 {
		t.Fatal(events)
	}
	checkRestarted(t, w)
}

func TestColdCopyWindowIncludesOnlyTheZonesOwnSharedFolders(t *testing.T) {
	w := newCaptureWorld(t)
	work, err := testCapturer(w, io.Discard).prepare(t.Context(), w.request(true).Plan)
	if err != nil {
		t.Fatal(err)
	}
	books, notes := work.cold[0], work.cold[1]
	sizes := map[string]int64{
		"books/volume/settings": 1 << 32, "notes/shared/attachments": 1 << 33,
		"notes/shared/vault": 1 << 30, "notes/shared/other": 1 << 34,
	}
	if books.copyBytes(sizes) != books.estimate || notes.copyBytes(sizes) != notes.estimate+1<<30 {
		t.Fatalf("books %d notes %d", books.copyBytes(sizes), notes.copyBytes(sizes))
	}
	if defaultCaptureLimits.window(notes.copyBytes(sizes)) != 10*time.Minute+256*time.Second {
		t.Fatal("vault did not extend the deadline")
	}
	sizes["notes/shared/vault"] = math.MaxInt64
	if defaultCaptureLimits.window(notes.copyBytes(sizes)) != defaultCaptureLimits.windowMost {
		t.Fatal("unbounded or wrapped deadline")
	}
	sizes["notes/shared/vault"] = -1
	if notes.copyBytes(sizes) != notes.estimate {
		t.Fatal("negative hint")
	}
}

func TestCaptureBoundsTheTimeAZoneStaysStopped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newCaptureWorld(t)
		client := newCaptureClient(w)
		unblock := make(chan struct{})
		t.Cleanup(func() { close(unblock) })
		client.take["notes/shared/vault"] = func(produce func(io.Writer) error) error {
			if produce != nil {
				t.Error("the service copied an original shared folder")
			}
			<-unblock // a local copy that never ends
			return nil
		}
		c := testCapturer(w, io.Discard)
		c.limits.windowBase, c.limits.windowMost = 300*time.Millisecond, 300*time.Millisecond
		began := time.Now()
		_, err := c.run(context.Background(), w.request(true), client.sink)
		if !errors.Is(err, errWindow) {
			t.Fatal(err)
		}
		// The window of notes, the grace for the client, and both restarts.
		if took, want := time.Since(began), c.limits.windowMost+c.limits.grace+2*c.limits.stay; took != want {
			t.Fatalf("took %s, want %s", took, want)
		}
		if events := w.logged(); indexOf(events, "start notes") < 0 || indexOf(events, "save volume notes/journal") >= 0 {
			t.Fatal(events)
		}
		checkRestarted(t, w)
	})
}

func TestRefusedStopRestartsOnlyTheUnitsThatStopped(t *testing.T) {
	w := newCaptureWorld(t)
	z := w.zones["books"]
	z.apps["indexer"].refuseStop = true
	untouched := z.apps["indexer"].container
	other := z.apps["shelf"].container
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	var restart *captureRestartError
	if err == nil || !strings.Contains(err.Error(), "did not stop") || errors.As(err, &restart) {
		t.Fatal(err)
	}
	if z.apps["indexer"].container != untouched || z.apps["shelf"].container == other ||
		indexOf(w.logged(), "save volume books/settings") >= 0 {
		t.Fatal(w.logged())
	}
	checkRestarted(t, w)
}

type panicDuringStop struct{ *captureWorld }

func (panicDuringStop) volumes(context.Context, captureZone) (look.StorageZone, error) {
	panic("lost the volume inventory")
}

func TestCaptureRestartsBeforeTheHandlerRecoversAPanic(t *testing.T) {
	w := newCaptureWorld(t)
	c := testCapturer(w, io.Discard)
	c.m = panicDuringStop{w}
	defer func() {
		if got := recover(); got != "lost the volume inventory" {
			t.Fatalf("got panic %v", got)
		}
		if w.starts != 1 {
			t.Fatalf("starts %d", w.starts)
		}
		checkRestarted(t, w)
	}()
	c.run(context.Background(), w.request(true), newCaptureClient(w).sink)
}

func TestColdWriterAlreadyDownNeedsACleanExit(t *testing.T) {
	w := newCaptureWorld(t)
	a := w.app("books", "shelf")
	a.active, a.result, a.exit = false, "oom-kill", 9
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || !strings.Contains(err.Error(), "shelf did not shut down cleanly") ||
		a.active || !w.app("books", "indexer").active || indexOf(w.logged(), "save volume books/settings") >= 0 {
		t.Fatal(err, w.logged())
	}
}

func TestCaptureRefusesAUnitThatRanAndStoppedDuringTheCopy(t *testing.T) {
	w := newCaptureWorld(t)
	w.afterVolume = func(zone, name string) {
		if name == "settings" {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.zones[zone].apps["shelf"].started++
		}
	}
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || !strings.Contains(err.Error(), "changed during the cold copy") {
		t.Fatal(err, w.logged())
	}
	checkRestarted(t, w)
}

func TestCaptureRequiresEvidenceOfACleanStop(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(w *captureWorld)
		want   string
	}{
		"exit 143": {func(w *captureWorld) {
			w.zones["books"].apps["shelf"].stopResult, w.zones["books"].apps["shelf"].stopExit = "exit-code", 143
		},
			"shelf did not shut down cleanly (failed, exit-code, status 143)"},
		"killed": {func(w *captureWorld) {
			w.zones["books"].apps["indexer"].stopResult, w.zones["books"].apps["indexer"].stopExit = "signal", 9
		},
			"indexer did not shut down cleanly (failed, signal, status 9)"},
		"volume in use": {func(w *captureWorld) {
			w.zones["books"].users["settings"] = []look.VolumeUse{{Container: "intruder", State: "running", Target: "/x", Access: "rw"}}
		}, "volume settings is still used by container intruder (running)"},
		"volume gone": {func(w *captureWorld) { delete(w.zones["books"].volumes, "settings") }, "volume settings is missing"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCaptureWorld(t)
			tc.change(w)
			_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Nothing was copied") {
				t.Fatal(err)
			}
			events := w.logged()
			if indexOf(events, "save volume books/settings") >= 0 || indexOf(events, "start books indexer.service shelf.service") < 0 {
				t.Fatal(events)
			}
			checkRestarted(t, w)
		})
	}
}

func TestMovedTagBlocksStop(t *testing.T) {
	w := newCaptureWorld(t)
	w.movedTag = true
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || !strings.Contains(err.Error(), "tag moved") || indexOf(w.logged(), "stop ") >= 0 {
		t.Fatal(err, w.logged())
	}
	checkRestarted(t, w)
}

func TestCaptureChecksTheZoneRightBeforeItStops(t *testing.T) {
	w := newCaptureWorld(t)
	// Something restarts shelf while the images are saved.
	w.afterImage = func(string) {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.zones["books"].apps["shelf"].container = hexID(77)
	}
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || !strings.Contains(err.Error(), "zone books: shelf no longer runs the planned container. Nothing in it was stopped") {
		t.Fatal(err)
	}
	if events := w.logged(); indexOf(events, "stop") >= 0 {
		t.Fatal(events)
	}
	wantFailure(t, err, "container_changed", "before_stop", "books", "shelf")
	if _, found := w.recorded(); found {
		t.Fatal("recorded an interruption that never happened")
	}
}

func TestCaptureRechecksEverythingAfterwards(t *testing.T) {
	w := newCaptureWorld(t)
	// An app the capture never stopped is replaced meanwhile.
	w.afterVolume = func(zone, name string) {
		if name == "journal" {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.zones["web"].apps["clock"].container = hexID(88)
		}
	}
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || !strings.Contains(err.Error(), "the machine changed during the capture (differs in apps)") {
		t.Fatal(err)
	}
	wantFailure(t, err, "container_changed", "recheck", "web", "clock")
	checkRestarted(t, w)

	// A release record that changes is refused too.
	w = newCaptureWorld(t)
	w.afterVolume = func(zone, name string) {
		if name == "journal" {
			w.mu.Lock()
			defer w.mu.Unlock()
			r := w.records["notes/ledger"]
			r.Held = true
			w.records["notes/ledger"] = r
		}
	}
	_, err = testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || !strings.Contains(err.Error(), "the release of notes/ledger changed during the capture") {
		t.Fatal(err)
	}
}

func TestCaptureReportsAFailedRestartApart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newCaptureWorld(t)
		w.zones["books"].apps["shelf"].failStart = true
		var logs bytes.Buffer
		_, err := testCapturer(w, &logs).run(context.Background(), w.request(true), newCaptureClient(w).sink)
		var restart *captureRestartError
		if !errors.As(err, &restart) || restart.State != restartFailed || restart.Zone != "books" || !slices.Equal(restart.Apps, []string{"indexer", "shelf"}) ||
			restart.Cause != nil || !strings.Contains(restart.Problem, "shelf is failed") {
			t.Fatalf("%#v", err)
		}
		if !strings.Contains(logs.String(), "ALERT: RESTART FAILED") {
			t.Fatal(logs.String())
		}
		// The start was requested: nothing is left for a later service start.
		if _, found := w.recorded(); found {
			t.Fatal("still recorded")
		}
		if events := w.logged(); indexOf(events, "stop notes") >= 0 {
			t.Fatal("went on after a failed restart", events)
		}

		// With a failed copy too, both are said, the restart first.
		w = newCaptureWorld(t)
		w.zones["books"].apps["shelf"].failStart = true
		client := newCaptureClient(w)
		client.take["books/volume/settings"] = func(func(io.Writer) error) error { return errors.New("broken pipe") }
		_, err = testCapturer(w, io.Discard).run(context.Background(), w.request(true), client.sink)
		if !errors.As(err, &restart) || restart.Cause == nil || !strings.HasPrefix(err.Error(), "RESTART FAILED") || !strings.Contains(err.Error(), "The capture failed too") {
			t.Fatal(err)
		}
	})
}

func TestPendingRestartRetriesOnlyUntilSuccessOrShutdown(t *testing.T) {
	log := log.New(io.Discard, "", 0)
	w := newCaptureWorld(t)
	crashed(t, w, "books", false)
	c := testCapturer(w, io.Discard)
	c.limits.retry = 0
	w.startDown = true
	calls := 0
	retryRestart(t.Context(), time.Millisecond, log, func(ctx context.Context) error {
		calls++
		if calls == 2 {
			w.startDown = false
		} else if calls > 2 {
			t.Fatal("retry after successful start")
		}
		return c.resume(ctx)
	})
	if calls != 2 {
		t.Fatal(calls)
	}
	checkRestarted(t, w)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	retryRestart(ctx, time.Hour, log, func(context.Context) error {
		t.Fatal("attempt after shutdown")
		return nil
	})
}

func TestARecoveryHoldPreventsAPendingRestart(t *testing.T) {
	s := &Server{Hold: execute.RecoveryHold{Path: filepath.Join(t.TempDir(), "state", "restore.json")}}
	s.restartPending.Store(true)
	var status look.Status
	s.noteRecovery(&status)
	if len(status.Notes) != 1 || !strings.Contains(status.Notes[0], "pending restart") {
		t.Fatal(status)
	}
	if err := s.Hold.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := s.resumeCapture(t.Context()); err != nil || s.restartPending.Load() {
		t.Fatal(err, s.restartPending.Load())
	}
}

func TestAnUnrequestedStartIsKeptForTheNextServiceStart(t *testing.T) {
	w := newCaptureWorld(t)
	w.startDown = true
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	var restart *captureRestartError
	if !errors.As(err, &restart) || restart.State != restartPending || w.starts < 2 {
		t.Fatal(err, w.starts)
	}
	entry, found := w.recorded()
	if !found || entry.Zone != "books" || !slices.Equal(entry.Units(), []string{"indexer.service", "shelf.service"}) {
		t.Fatal(entry, found)
	}
	// Still unreachable when the service starts: the record stays, and the
	// error makes the service try again.
	if err := testCapturer(w, io.Discard).resume(context.Background()); !errors.As(err, &restart) || restart.State != restartPending {
		t.Fatal(err)
	}
	if _, found := w.recorded(); !found {
		t.Fatal("record lost")
	}
	// A capture asked for meanwhile brings them back first, and refuses.
	w.mu.Lock()
	w.startDown = false
	w.mu.Unlock()
	_, err = testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || !strings.Contains(err.Error(), "an earlier capture was interrupted while zone books was stopped") {
		t.Fatal(err)
	}
	checkRestarted(t, w)
}

// A crash of the service leaves the record that was written before the stop.
func crashed(t *testing.T, w *captureWorld, zone string, started bool) execute.CaptureStop {
	t.Helper()
	w.mu.Lock()
	z := w.zones[zone]
	entry := execute.CaptureStop{Schema: 1, ID: captureID(), Zone: zone, UID: z.uid}
	for _, name := range z.order {
		a := z.apps[name]
		entry.Apps = append(entry.Apps, execute.CaptureApp{Name: name, ImageID: a.image, ContainerID: a.container})
	}
	w.mu.Unlock()
	if err := w.journal.Begin(entry); err != nil {
		t.Fatal(err)
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, name := range z.order {
		a := z.apps[name]
		a.active, a.container, a.health = false, "", ""
		if started {
			w.serial++
			a.active, a.container, a.health, a.started = true, hexID(w.serial), "healthy", int64(9000+w.serial)
		}
	}
	return entry
}

func TestResumeAfterACrash(t *testing.T) {
	t.Run("stopped", func(t *testing.T) {
		w := newCaptureWorld(t)
		crashed(t, w, "notes", false)
		var logs bytes.Buffer
		if err := testCapturer(w, &logs).resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		if events := w.logged(); !slices.Equal(events, []string{"start notes ledger.service sync.service"}) {
			t.Fatal(events)
		}
		checkRestarted(t, w)
		if !strings.Contains(logs.String(), "ledger, sync in zone notes run again") {
			t.Fatal(logs.String())
		}
	})
	t.Run("already started", func(t *testing.T) {
		w := newCaptureWorld(t)
		crashed(t, w, "notes", true)
		if err := testCapturer(w, io.Discard).resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		checkRestarted(t, w)
	})
	t.Run("nothing recorded", func(t *testing.T) {
		w := newCaptureWorld(t)
		if err := testCapturer(w, io.Discard).resume(context.Background()); err != nil || len(w.logged()) != 0 {
			t.Fatal(err, w.logged())
		}
	})
	t.Run("does not come up", func(t *testing.T) {
		w := newCaptureWorld(t)
		crashed(t, w, "notes", false)
		w.zones["notes"].apps["sync"].failStart = true
		var logs bytes.Buffer
		// Logged as an alert: restarting the service would not help.
		if err := testCapturer(w, &logs).resume(context.Background()); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), "ALERT: RESTART FAILED: ledger, sync in zone notes") {
			t.Fatal(logs.String())
		}
		if _, found := w.recorded(); found {
			t.Fatal("still recorded")
		}
	})
	t.Run("zone deleted", func(t *testing.T) {
		w := newCaptureWorld(t)
		crashed(t, w, "notes", false)
		delete(w.zones, "notes")
		var logs bytes.Buffer
		if err := testCapturer(w, &logs).resume(context.Background()); err != nil || len(w.logged()) != 0 || !strings.Contains(logs.String(), "no longer has its account") {
			t.Fatal(err, w.logged(), logs.String())
		}
		if _, found := w.recorded(); found {
			t.Fatal("still recorded")
		}
	})
	t.Run("unreadable record", func(t *testing.T) {
		w := newCaptureWorld(t)
		if err := os.WriteFile(w.journal.Path, []byte("{}"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := testCapturer(w, io.Discard).resume(context.Background()); err == nil || len(w.logged()) != 0 {
			t.Fatal(err)
		}
		// And no capture begins over it.
		_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), newCaptureClient(w).sink)
		if err == nil || !strings.Contains(err.Error(), "cannot be read") || len(w.logged()) != 0 {
			t.Fatal(err, w.logged())
		}
	})
}

func TestCaptureRequiresTheClientToTakeEachArchive(t *testing.T) {
	w := newCaptureWorld(t)
	client := newCaptureClient(w)
	client.take["books/volume/media"] = func(func(io.Writer) error) error { return nil }
	_, err := testCapturer(w, io.Discard).run(context.Background(), w.request(true), client.sink)
	if err == nil || err.Error() != "the client did not take books/volume/media. Nothing was stopped" {
		t.Fatal(err)
	}
}

func TestCaptureKeepsProducerErrorsInTheLog(t *testing.T) {
	w := newCaptureWorld(t)
	w.images[shelfImage] = ""
	w.afterImage = func(string) {}
	m := &failingImages{captureWorld: w, err: errors.New("podman: /home/secret/path: permission denied")}
	var logs bytes.Buffer
	c := testCapturer(w, &logs)
	c.m = m
	_, err := c.run(context.Background(), w.request(true), newCaptureClient(w).sink)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "cannot archive image/"+shelfImage+". See hive's service log") {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "permission denied") {
		t.Fatal(logs.String())
	}
}

type failingImages struct {
	*captureWorld
	err error
}

func (f *failingImages) saveImage(ctx context.Context, uid int, id string, dst io.Writer) (string, error) {
	return "", f.err
}

func TestCaptureWaitsForTheGateAndRefusesASecondChange(t *testing.T) {
	s := &Server{}
	if _, _, ok := s.gate.change(); !ok {
		t.Fatal("gate")
	}
	_, err := s.capture(context.Background(), backup.CaptureRequest{}, func(string, func(io.Writer) error) error {
		t.Fatal("copied during another change")
		return nil
	})
	var p *problem
	if !errors.As(err, &p) || p.status != 409 || p.message != captureBusy {
		t.Fatal(err)
	}
	s.gate.changed()

	// What acts on an app is waited for, until the client leaves.
	end, ok := s.gate.begin("the restart of shelf")
	if !ok {
		t.Fatal("gate")
	}
	defer end()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := s.capture(ctx, backup.CaptureRequest{}, nil); err == nil || !strings.Contains(err.Error(), "waited for the restart of shelf") {
		t.Fatal(err)
	}
	if s.gate.busy() {
		t.Fatal("the gate is still taken")
	}
}

// The service builds the plan the owner reviewed from the same inputs as
// the owner's command, and gets the same plan.
func TestTheServiceRebuildsTheOwnersBackupPlan(t *testing.T) {
	w := releaseWorld(t)
	w.set(func(s *Server) {
		s.Machine = machineFunc{Machine: w.zones, inZone: func(ctx context.Context, uid int, r Run) (int, error) {
			if len(r.Command) == 4 && r.Command[3] == "hive-storage" {
				io.WriteString(r.Stdout, `{"name":"data","anonymous":false}`+"\n")
				return 0, nil
			}
			return w.zones.InZone(ctx, uid, r)
		}}
	})
	var stdout, diag bytes.Buffer
	w.turn.Lock()
	w.turn.Unlock()
	cli.Run([]string{"backup", "plan", "--all", "--json"}, cli.Env{Stdout: &stdout, Stderr: &diag, SettingsPath: w.server.SettingsPath,
		State: w.state, Socket: w.socket, Adapt: proxytest.Adapt})
	out := stdout.String()
	var owner backup.Plan
	if err := json.Unmarshal([]byte(out), &owner); err != nil || owner.ConfigSHA256 == "" || len(owner.Apps) != 4 {
		t.Fatal(err, out, diag.String())
	}
	got, err := w.server.backupPlan(context.Background(), backup.Scope{})
	if err != nil {
		t.Fatal(err)
	}
	got.ConfigRevision = owner.ConfigRevision
	if !got.SameInputs(owner) {
		mine, _ := json.MarshalIndent(got, "", " ")
		t.Fatalf("%s\n%s\nowner's:\n%s", planDifference(owner, got), mine, out)
	}
	// What a zone answers is what the capture acts on.
	m := liveCapture{w.server}
	z, err := m.zone("sso")
	if err != nil || z.UID != ssoID || len(z.Apps) != 2 || z.Apps[0] != (captureApp{Name: "sso", Unit: "sso.service"}) {
		t.Fatal(z, err)
	}
	lz, err := m.look(context.Background(), z)
	if err != nil || len(lz.Apps) != 2 || !lz.Apps[0].Up() || lz.Apps[0].Container.ID != id("sso") || lz.Apps[0].Container.ImageID != id("image of sso") {
		t.Fatal(lz, err)
	}
	if uid, found, err := m.account("sso"); uid != ssoID || !found || err != nil {
		t.Fatal(uid, found, err)
	}
	if _, found, err := m.account("gone"); found || err != nil {
		t.Fatal(found, err)
	}
	vz, err := m.volumes(context.Background(), z)
	if err != nil || len(vz.Volumes) != 1 || vz.Volumes[0].Name != "data" {
		t.Fatal(vz, err)
	}
}

func TestCaptureSystemctlRunsOneTransaction(t *testing.T) {
	var ran [][]string
	status := 0
	s := &Server{Log: log.New(io.Discard, "", 0), Machine: machineFunc{inZone: func(ctx context.Context, uid int, r Run) (int, error) {
		if uid != ssoID {
			t.Errorf("zone %d", uid)
		}
		ran = append(ran, r.Command)
		return status, nil
	}}}
	m := liveCapture{s}
	if err := m.systemctl(context.Background(), ssoID, "stop", []string{"sso.service", "worker.service"}); err != nil {
		t.Fatal(err)
	}
	status = 5
	err := m.systemctl(context.Background(), ssoID, "start", []string{"sso.service", "worker.service"})
	var failed *systemctlFailed
	if !errors.As(err, &failed) || failed.status != 5 {
		t.Fatal(err)
	}
	want := [][]string{
		{"systemctl", "--user", "stop", "--", "sso.service", "worker.service"},
		{"systemctl", "--user", "start", "--", "sso.service", "worker.service"},
	}
	if len(ran) != 2 || !slices.Equal(ran[0], want[0]) || !slices.Equal(ran[1], want[1]) {
		t.Fatal(ran)
	}
	for _, bad := range [][]string{{"--all"}, {"sso"}, {"../x.service"}, {}} {
		if err := m.systemctl(context.Background(), ssoID, "stop", bad); err == nil {
			t.Fatal("ran", bad)
		}
	}
	if err := m.systemctl(context.Background(), ssoID, "restart", []string{"sso.service"}); err == nil || len(ran) != 2 {
		t.Fatal("ran restart", err)
	}
}
