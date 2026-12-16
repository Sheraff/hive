package service

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
)

// The configuration of a restore: the zone notes keeps its database cold,
// a cache that starts empty and the owner's vault, which the owner's
// command imports; the zone media keeps a database cold and reads the
// owner's music, which the external backup restores.
var restoreConfig = map[string]string{
	"Caddyfile": "import sites/*.caddy\n",
	"zones/notes/notes/notes.container": `[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/notes/vault

[Container]
ContainerName=notes
Image=registry.example/notes:1
User=1000:1000
PublishPort=127.0.0.1:20000:5984
Volume=notes-data:/data
Volume=notes-cache:/cache
Volume=/var/lib/hive/folders/notes/vault:/vault
Secret=notes:token
HealthCmd=true

[Service]
` + config.WaitLine + "\n" + config.StayLine + `

[Install]
WantedBy=default.target
`,
	"zones/notes/notes/hive.conf": "[updates]\npolicy = manual\n\n[folders]\nvault = /home/ada/Vault\n\n[backup]\nnotes-cache = disposable\nfolder:vault = cold\n",
	"zones/media/tunes/tunes.container": `[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music

[Container]
ContainerName=tunes
Image=registry.example/tunes:main
User=1000:1000
PublishPort=127.0.0.1:20100:4533
Volume=tunes-db:/db
Volume=/var/lib/hive/folders/tunes/music:/music:ro

[Install]
WantedBy=default.target
`,
	"zones/media/tunes/hive.conf": "[folders]\nmusic = /home/ada/Music\n\n[backup]\nfolder:music = files\n",
}

// The zones on the target: their ports give them these IDs. The machine
// the generation was made on had others.
const (
	notesUID = 2000
	mediaUID = 2001
	vault    = "/home/ada/Vault"
	music    = "/home/ada/Music"
)

var (
	ada         = state.User{Name: "ada", UID: ownerID, GID: ownerID, Home: "/home/ada", Shell: "/bin/bash"}
	notesImage  = strings.Repeat("a1", 32)
	tunesImage  = strings.Repeat("b2", 32)
	formerImage = strings.Repeat("c3", 32)
)

func hexOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

// restoreWorld is a fresh, held target, the generation to restore and the
// owner's command that supplies it.
type restoreWorld struct {
	t        *testing.T
	folder   string
	settings string
	f        *state.Fake
	changer  *statetest.Machine
	hold     execute.RecoveryHold
	log      *syncBuffer

	manifest backup.Manifest
	receipt  backup.Receipt
	contents map[string][]byte

	mu      sync.Mutex
	served  []string
	loaded  []string
	volumes map[int]map[string]bool
	images  map[string]string // zone/app -> image ID it runs, once started
	health  map[string]string // zone/app -> its health, when not healthy
	failOn  map[string]error  // a load that fails, by "volume NAME" or "image ID"
}

func writeConfig(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func newRestoreWorld(t *testing.T) *restoreWorld {
	t.Helper()
	w := &restoreWorld{t: t, folder: t.TempDir(), log: &syncBuffer{}, contents: map[string][]byte{},
		volumes: map[int]map[string]bool{}, images: map[string]string{}, health: map[string]string{}, failOn: map[string]error{}}
	writeConfig(t, w.folder, restoreConfig)
	dir := t.TempDir()
	w.settings = filepath.Join(dir, "hive.conf")
	if err := os.WriteFile(w.settings, []byte("config = "+w.folder+"\nowner = ada\ndns = "+testDNS+"\nmemory = 4G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// A replacement machine: the owner, the owner's music that the external
	// backup restored, the secrets and logins, and nothing of the zones.
	w.f = statetest.Debian()
	w.f.UserList = append(w.f.UserList, ada)
	statetest.PutFolder(w.f, ada.Home, ada.UID, ada.GID)
	statetest.PutFolder(w.f, music, ada.UID, ada.GID)
	w.f.PutFile(music+"/song.flac", 0o644, ada.UID, ada.GID, []byte("song"))
	d := w.desired()
	statetest.PlaceSecrets(w.f, d)
	w.changer = statetest.NewMachine(w.f, d)

	w.hold = execute.RecoveryHold{Path: filepath.Join(dir, "hold", "restore.json")}
	if err := w.hold.Begin(); err != nil {
		t.Fatal(err)
	}
	w.manifest = w.generation(d)
	if err := backup.ValidateManifest(w.manifest); err != nil {
		t.Fatalf("the generation of the test is not valid: %v", err)
	}
	sum, err := backup.ManifestSum(w.manifest)
	if err != nil {
		t.Fatal(err)
	}
	w.receipt = backup.Receipt{Schema: backup.Schema, Generation: w.manifest.Generation, ManifestSHA256: sum, External: []string{"media/shared/music"}}
	return w
}

// desired is the target's configuration as the service works it out now.
func (w *restoreWorld) desired() *plan.Desired {
	w.t.Helper()
	cfg, problems := config.Load(os.DirFS(w.folder))
	if len(problems) > 0 {
		w.t.Fatal(problems)
	}
	dns := []netip.Addr{netip.MustParseAddr("192.0.2.53"), netip.MustParseAddr("2001:db8::53")}
	_, d, problems := reconcile.Desired(cfg, w.folder, w.f.UserList, w.f.GroupList, dns, "4G", nil, "ada")
	if len(problems) > 0 {
		w.t.Fatal(problems)
	}
	return d
}

// generation is what "hive backup prepare" recorded on the machine where
// the apps ran, with zone IDs of its own.
func (w *restoreWorld) generation(d *plan.Desired) backup.Manifest {
	t := w.t
	cfg, problems := config.Load(os.DirFS(w.folder))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	declared, _ := look.InspectStorage(w.folder, d, "", "")
	source := map[string]int{"notes": 2010, "media": 2011}
	running := map[string]string{"notes": notesImage, "tunes": tunesImage}
	var zones []look.StorageZone
	views := []look.LiveView{}
	status := look.Status{Config: w.folder}
	for _, z := range cfg.Zones {
		lz := look.StorageZone{Zone: z.Name, Volumes: []look.LiveVolume{}}
		sz := look.Zone{Name: z.Name, User: "hive-" + z.Name, UID: source[z.Name], State: look.ZoneRunning}
		for _, a := range z.Apps {
			for _, v := range a.Volumes {
				if v.Kind != config.VolumeNamed {
					continue
				}
				lz.Volumes = append(lz.Volumes, look.LiveVolume{Name: v.Source, Present: true, Comparison: "unknown", Claims: []look.VolumeUse{},
					References: []look.VolumeUse{{Container: a.Name, State: "running", Target: v.Target, Access: "rw"}}})
			}
			for _, folder := range a.Folders {
				mode := "rw"
				if folder.ReadOnly {
					mode = "ro"
				}
				views = append(views, look.LiveView{View: a.Name + "/" + folder.Name, Access: mode})
			}
			sz.Apps = append(sz.Apps, look.App{Name: a.Name, Zone: z.Name, State: look.Running, Quadlet: look.QuadletMatching,
				Image: a.Image, ImageID: running[a.Name],
				Container: &look.Container{Name: a.Name, ID: hexOf("container " + a.Name), State: "running", StartedAt: 1796860000}})
			if a.Name == "notes" {
				// Only notes follows releases; tunes runs its tag as is.
				sz.Apps[len(sz.Apps)-1].Release = &look.Release{VerifiedDigest: "sha256:" + hexOf(a.Name), PreviousImageID: formerImage}
			}
		}
		zones = append(zones, lz)
		status.Zones = append(status.Zones, sz)
	}
	data, err := json.Marshal(look.LiveStorage{Source: "service", Complete: true, Zones: zones, ViewSource: "mountinfo", Views: views})
	if err != nil {
		t.Fatal(err)
	}
	var live look.LiveStorage
	if err := json.Unmarshal(data, &live); err != nil {
		t.Fatal(err)
	}
	live.Compare(declared)
	live.CompareViews(d)
	p := backup.Build(cfg, declared, live, status, backup.Scope{})
	if len(p.Problems) > 0 {
		t.Fatalf("the plan of the test has problems: %v", p.Problems)
	}
	record := recovery.Record{Key: recovery.Key{Zone: "notes", App: "notes", UID: source["notes"], Source: "registry.example/notes:1"},
		Version: 1, Current: notesImage, CurrentDigest: "sha256:" + hexOf("notes"),
		Previous: formerImage, PreviousDigest: "sha256:" + hexOf("notes previous")}
	m := backup.Manifest{Schema: backup.Schema, Generation: "20261215T120000Z-0123abcd", Created: time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC),
		Hive: buildinfo.Info{SHA256: hexOf("hive")}, ConfigSHA256: p.ConfigSHA256, Plan: p, Releases: []recovery.Record{record}}
	add := func(id string, tree *portable.Summary) {
		content := []byte("the archive of " + id + "\n")
		w.contents[id] = content
		m.Artifacts = append(m.Artifacts, backup.Artifact{ID: id, Path: "data/" + hexOf(id) + ".tar", Size: int64(len(content)), SHA256: hexOf(string(content)), Tree: tree})
	}
	for _, st := range p.Stores {
		if st.Policy != backup.PolicyDisposable && !st.External {
			add(st.ID, &portable.Summary{Mode: 0o755, Entries: 3, Bytes: 12, SHA256: hexOf("tree " + st.ID)})
		}
	}
	for _, image := range []string{notesImage, tunesImage, formerImage} {
		add(backup.ImageKey(image), nil)
	}
	slices.SortFunc(m.Artifacts, func(a, b backup.Artifact) int { return strings.Compare(a.ID, b.ID) })
	return m
}

func (w *restoreWorld) server() *Server {
	return &Server{
		SettingsPath: w.settings,
		State:        w.f,
		Changer:      w.changer,
		Hold:         w.hold,
		Log:          log.New(w.log, "", 0),
		Now:          time.Now,
		startWait:    200 * time.Millisecond,
		startStep:    5 * time.Millisecond,
	}
}

func (w *restoreWorld) record(line string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.loaded = append(w.loaded, line)
}

// ops are the zones' Podman, in memory.
func (w *restoreWorld) ops() restoreOps {
	return restoreOps{
		space:  func(*recoveryTarget) error { return w.failOn["space"] },
		starts: func(context.Context, *plan.Zone, []backup.App) error { return w.failOn["starts"] },
		checkVolume: func(ctx context.Context, uid int, name string, imported, nonempty bool) error {
			if imported != (name != "notes-cache") || nonempty != imported {
				w.t.Fatalf("unexpected volume check of %s, imported %v, nonempty %v", name, imported, nonempty)
			}
			return w.failOn["check "+name]
		},
		loadVolume: func(ctx context.Context, uid int, name string, src io.Reader) error {
			if err := w.failOn["volume "+name]; err != nil {
				return err
			}
			w.mu.Lock()
			if w.volumes[uid][name] {
				w.mu.Unlock()
				return fmt.Errorf("volume %s exists", name)
			}
			w.mu.Unlock()
			line := fmt.Sprintf("%d: create %s", uid, name)
			if src != nil {
				data, err := io.ReadAll(src)
				if err != nil {
					return err
				}
				line = fmt.Sprintf("%d: import %s: %s", uid, name, strings.TrimSpace(string(data)))
			}
			w.mu.Lock()
			if w.volumes[uid] == nil {
				w.volumes[uid] = map[string]bool{}
			}
			w.volumes[uid][name] = true
			w.mu.Unlock()
			w.record(line)
			return nil
		},
		loadImage: func(ctx context.Context, uid int, id string, src io.Reader) error {
			data, err := io.ReadAll(src)
			if err != nil {
				return err
			}
			if err := w.failOn["image "+id]; err != nil {
				return err
			}
			if string(data) != "the archive of "+backup.ImageKey(id)+"\n" {
				return errors.New("not the archive of the image")
			}
			w.record(fmt.Sprintf("%d: image %s", uid, brief(id)))
			return nil
		},
		restoreImages: func(ctx context.Context, d *plan.Desired, m backup.Manifest) error {
			var uids []string
			for _, z := range d.Zones {
				uids = append(uids, fmt.Sprintf("%s=%d", z.Name, z.UID))
			}
			w.record("records for " + strings.Join(uids, " "))
			return nil
		},
		volumes: func(ctx context.Context, uid int) (map[string]bool, error) {
			w.mu.Lock()
			defer w.mu.Unlock()
			names := map[string]bool{}
			for name := range w.volumes[uid] {
				names[name] = true
			}
			return names, nil
		},
		apps: func(ctx context.Context, z *plan.Zone) map[string]look.App {
			w.mu.Lock()
			defer w.mu.Unlock()
			apps := map[string]look.App{}
			for _, a := range z.Apps {
				now := look.App{Name: a.Name, Zone: z.Name, State: look.Stopped}
				if w.f.ZoneUnits[state.ZoneUnitKey(z.UID, a.Unit)] {
					now = look.App{Name: a.Name, Zone: z.Name, State: look.Running, Health: cmp.Or(w.health[z.Name+"/"+a.Name], "healthy"), ImageID: w.images[z.Name+"/"+a.Name],
						Container: &look.Container{Name: a.Name, State: "running"}}
				}
				apps[a.Name] = now
			}
			return apps
		},
	}
}

// source is the owner's command: each artifact once, and the owner's vault
// restored in place when asked.
func (w *restoreWorld) source(id string, consume func(io.Reader) error) error {
	w.mu.Lock()
	if slices.Contains(w.served, id) {
		w.mu.Unlock()
		return fmt.Errorf("%s was already supplied", id)
	}
	w.served = append(w.served, id)
	w.mu.Unlock()
	if consume == nil {
		if id != "notes/shared/vault" {
			return fmt.Errorf("%s is restored by the service", id)
		}
		if _, skip := w.contents["skip vault"]; skip {
			// The owner's command says it restored the vault, and did not.
			return nil
		}
		statetest.PutFolder(w.f, vault, ada.UID, ada.GID)
		w.f.PutFile(vault+"/note.md", 0o600, ada.UID, ada.GID, []byte("note"))
		return nil
	}
	content, ok := w.contents[id]
	if !ok {
		return fmt.Errorf("%s is not an artifact", id)
	}
	return consume(bytes.NewReader(content))
}

func (w *restoreWorld) restore(s *Server, dryRun bool) (backup.RecoveryResult, error) {
	return s.restoreWith(context.Background(), backup.RestoreRequest{Manifest: w.manifest, Receipt: w.receipt, DryRun: dryRun}, w.source, w.ops())
}

func (w *restoreWorld) phase() string {
	w.t.Helper()
	st, err := w.hold.State()
	if err != nil {
		w.t.Fatal(err)
	}
	return st.Phase
}

// machineSnapshot is everything a reader can see of the fake machine.
func machineSnapshot(f *state.Fake) string {
	var b strings.Builder
	paths := make([]string, 0, len(f.Nodes))
	for p := range f.Nodes {
		paths = append(paths, p)
	}
	slices.Sort(paths)
	for _, p := range paths {
		n := f.Nodes[p]
		fmt.Fprintf(&b, "%s %v %o %d:%d %x\n", p, n.Info.Kind, n.Info.Mode, n.Info.UID, n.Info.GID, sha256.Sum256(n.Content))
	}
	data, _ := json.Marshal([]any{f.UserList, f.GroupList, f.Units, f.ZoneUnits, f.Stores, f.Mounts, f.Chain})
	b.Write(data)
	return b.String()
}

// appFiles lists the Quadlet files and the units of apps on the machine.
func appFiles(f *state.Fake) []string {
	var found []string
	for p := range f.Nodes {
		if strings.HasPrefix(p, plan.QuadletsDir+"/") && f.Nodes[p].Info.Kind == state.File || strings.HasPrefix(p, plan.CaddyDir+"/sites/") {
			found = append(found, p)
		}
	}
	for key, active := range f.ZoneUnits {
		if active {
			found = append(found, key)
		}
	}
	slices.Sort(found)
	return found
}

func wantLines(t *testing.T, what string, got, want []string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s:\n got:  %q\n want: %q", what, got, want)
	}
}

// A generation is checked without a change, restored into held zones that
// no app can run in, kept held across a restart of the machine, and
// started only by its release, from the images it ran.
func TestRestoreThenRelease(t *testing.T) {
	w := newRestoreWorld(t)
	s := w.server()
	before := machineSnapshot(w.f)

	dry, err := w.restore(s, true)
	if err != nil {
		t.Fatalf("dry run: %v\n%s", err, w.log)
	}
	if dry.Phase != phaseHeld || dry.Generation != w.manifest.Generation || dry.ManifestSHA256 != w.receipt.ManifestSHA256 {
		t.Errorf("dry run result %+v", dry)
	}
	wantLines(t, "stores", dry.Stores, []string{"media/shared/music", "media/volume/tunes-db", "notes/shared/vault", "notes/volume/notes-cache", "notes/volume/notes-data"})
	wantLines(t, "apps", dry.Apps, []string{"media/tunes", "notes/notes"})
	if after := machineSnapshot(w.f); after != before || len(w.changer.Done) != 0 || w.changer.Checked != 0 || len(w.served) != 0 || len(w.loaded) != 0 {
		t.Fatalf("the dry run changed something: done %v, served %v, loaded %v", w.changer.Done, w.served, w.loaded)
	}
	if w.phase() != phaseHeld {
		t.Fatalf("the dry run moved the hold to %s", w.phase())
	}

	result, err := w.restore(s, false)
	if err != nil {
		t.Fatalf("restore: %v\n%s", err, w.log)
	}
	if result.Phase != phaseReady || w.phase() != phaseReady {
		t.Fatalf("result %s, hold %s", result.Phase, w.phase())
	}
	wantLines(t, "supplied", w.served, []string{"notes/shared/vault", "media/volume/tunes-db", "notes/volume/notes-data",
		backup.ImageKey(notesImage), backup.ImageKey(tunesImage), backup.ImageKey(formerImage)})
	slices.Sort(w.loaded)
	wantLines(t, "loaded", w.loaded, []string{
		"2000: create notes-cache",
		"2000: image a1a1a1a1a1a1",
		"2000: image c3c3c3c3c3c3",
		"2000: import notes-data: the archive of notes/volume/notes-data",
		"2001: image b2b2b2b2b2b2",
		"2001: import tunes-db: the archive of media/volume/tunes-db",
		"records for media=2001 notes=2000",
	})
	// The zones are made, with their views, and nothing of an app.
	for _, name := range []string{"hive-notes", "hive-media"} {
		if !slices.ContainsFunc(w.f.UserList, func(u state.User) bool { return u.Name == name }) {
			t.Errorf("no user %s", name)
		}
	}
	for _, uid := range []int{notesUID, mediaUID} {
		if !w.f.Units[fmt.Sprintf("user@%d.service", uid)].Active {
			t.Errorf("the user manager of %d does not run", uid)
		}
	}
	for _, view := range []string{"/var/lib/hive/folders/notes/vault", "/var/lib/hive/folders/tunes/music"} {
		if !w.f.Mounts[view].Mounted {
			t.Errorf("%s is not mounted", view)
		}
	}
	wantLines(t, "app files and units while held", appFiles(w.f), nil)
	if w.changer.Checked != 1 {
		t.Errorf("the release's files were checked %d times", w.changer.Checked)
	}

	// The machine restarts: every user manager starts again and finds no
	// app; the hold is still there, for a new service too.
	d := w.desired()
	for i := range d.Zones {
		z := &d.Zones[i]
		statetest.Apply(w.f, d, diff.Change{Kind: diff.RestartUnit, Scope: z.Name, Zone: z, Unit: z.Manager})
	}
	wantLines(t, "app files and units after a restart", appFiles(w.f), nil)
	s = w.server()
	if _, err := w.restore(s, false); err == nil || !strings.Contains(err.Error(), "hive recovery release") {
		t.Errorf("a second restore: %v", err)
	}

	w.images["notes/notes"], w.images["media/tunes"] = notesImage, tunesImage
	released, err := s.releaseWith(context.Background(), w.ops())
	if err != nil {
		t.Fatalf("release: %v\n%s", err, w.log)
	}
	if released.Phase != phaseReleased || w.phase() != "" {
		t.Errorf("released %s, hold %q", released.Phase, w.phase())
	}
	wantLines(t, "app files and units once released", appFiles(w.f), []string{
		"/etc/containers/systemd/users/2000/notes.container",
		"/etc/containers/systemd/users/2001/tunes.container",
		"2000/notes.service",
		"2001/tunes.service",
	})
	if _, err := s.releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "not held") {
		t.Errorf("a second release: %v", err)
	}
}

// zoneAccount is the account of a zone as Hive makes it.
func zoneAccount(name string, uid int) state.User {
	return state.User{Name: "hive-" + name, UID: uid, GID: uid, Home: plan.HomesDir + "/" + name, Shell: plan.Shell}
}

// A restore that would not be whole, or not into a fresh target, is refused
// by its dry run and by itself alike, before it reads an artifact or changes
// anything.
func TestDisposableHostInputsStartEmpty(t *testing.T) {
	f := state.NewFake()
	s := Server{State: f}
	const path = "/srv/cache"
	check := func(kind string, ok bool) {
		t.Helper()
		reason, absent, err := s.hostInput(backup.Store{Kind: kind, Policy: backup.PolicyDisposable, Path: path})
		if err != nil || absent || (reason == "") != ok {
			t.Errorf("%s: allowed %t, got %q, absent %t, err %v", kind, ok, reason, absent, err)
		}
	}
	for _, kind := range []string{backup.StoreShared, backup.StoreBind} {
		f.Remove(path)
		check(kind, false)
		f.PutDir(path, 0700, 1000, 1000)
		check(kind, true)
		f.PutFile(path+"/.hidden", 0600, 1000, 1000, nil)
		check(kind, false)
	}
	f.Remove(path)
	f.PutFile(path, 0600, 1000, 1000, nil)
	check(backup.StoreBind, true)
	check(backup.StoreShared, false)
	f.PutFile(path, 0600, 1000, 1000, []byte("occupied"))
	check(backup.StoreBind, false)
}

func TestRestoreRefusals(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(w *restoreWorld)
		want string
	}{
		{"zone disk full", func(w *restoreWorld) {
			w.failOn["space"] = errors.New("insufficient space for zone images")
		}, "insufficient space for zone images"},
		{"not held", func(w *restoreWorld) {
			if err := os.Remove(w.hold.Path); err != nil {
				w.t.Fatal(err)
			}
		}, "not held for a recovery"},
		{"another configuration", func(w *restoreWorld) {
			writeConfig(w.t, w.folder, map[string]string{"Caddyfile": "import sites/*.caddy\n# changed\n"})
		}, "is not the one of this generation"},
		{"another store", func(w *restoreWorld) {
			// A configuration that keeps the vault as files has the digest
			// of neither generation nor plan.
			writeConfig(w.t, w.folder, map[string]string{"zones/notes/notes/hive.conf": "[updates]\npolicy = manual\n\n[folders]\nvault = /home/ada/Vault\n\n[backup]\nnotes-cache = disposable\nfolder:vault = files\n"})
		}, "Store notes/shared/vault is declared differently"},
		{"receipt without the music", func(w *restoreWorld) {
			w.receipt.External = nil
		}, "The receipt does not confirm this generation"},
		{"receipt of another generation", func(w *restoreWorld) {
			w.receipt.ManifestSHA256 = hexOf("another manifest")
		}, "The receipt does not confirm this generation"},
		{"missing music", func(w *restoreWorld) {
			w.f.Remove(music + "/song.flac")
			w.f.Remove(music)
		}, "a missing input is not an empty one"},
		{"music is a file", func(w *restoreWorld) {
			w.f.Remove(music + "/song.flac")
			w.f.Remove(music)
			w.f.PutFile(music, 0o644, ada.UID, ada.GID, []byte("not a folder"))
		}, "is not a folder"},
		{"vault with data", func(w *restoreWorld) {
			statetest.PutFolder(w.f, vault, ada.UID, ada.GID)
			w.f.PutFile(vault+"/old.md", 0o600, ada.UID, ada.GID, []byte("old"))
		}, "which is not empty"},
		{"a stray zone account", func(w *restoreWorld) {
			w.f.UserList = append(w.f.UserList, zoneAccount("old", 2005))
			w.f.GroupList = append(w.f.GroupList, state.Group{Name: "hive-old", GID: 2005})
		}, "The account hive-old (ID 2005)"},
		{"a zone account unlike the zone's", func(w *restoreWorld) {
			u := zoneAccount("notes", notesUID)
			u.Shell = "/bin/bash"
			w.f.UserList = append(w.f.UserList, u)
			w.f.GroupList = append(w.f.GroupList, state.Group{Name: u.Name, GID: u.GID})
		}, "The account hive-notes (ID 2000)"},
		{"a zone home", func(w *restoreWorld) {
			w.f.PutDir(plan.HomesDir, 0o755, 0, 0)
			w.f.PutDir(plan.HomesDir+"/notes", 0o700, notesUID, notesUID)
		}, "zone homes already"},
		{"installed Quadlet files", func(w *restoreWorld) {
			w.f.PutDir(plan.QuadletsDir+"/2000", 0o755, 0, 0)
		}, "Quadlet files of the zone user 2000"},
		{"views", func(w *restoreWorld) {
			w.f.PutDir(plan.FoldersDir, 0o755, 0, 0)
			w.f.PutDir(plan.FoldersDir+"/notes", 0o755, 0, 0)
		}, "views of shared folders already"},
		{"missing secret", func(w *restoreWorld) {
			d := w.desired()
			for _, z := range d.Zones {
				for _, a := range z.Apps {
					for _, s := range a.Secrets {
						w.f.Remove(s.Path)
					}
				}
			}
		}, "Secret=notes:token needs the file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRestoreWorld(t)
			tc.set(w)
			phase := w.phase()
			before := machineSnapshot(w.f)
			for _, dryRun := range []bool{true, false} {
				s := w.server()
				result, err := w.restore(s, dryRun)
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatalf("dry run %v: %+v, %v; want %q", dryRun, result, err, tc.want)
				}
				if !strings.Contains(err.Error(), "Nothing was changed") {
					t.Errorf("dry run %v: %v does not say that nothing changed", dryRun, err)
				}
				var p *problem
				if !errors.As(err, &p) {
					t.Errorf("dry run %v: %v is not a refusal of the request", dryRun, err)
				}
				if after := machineSnapshot(w.f); after != before || len(w.changer.Done) != 0 || w.changer.Checked != 0 || len(w.served) != 0 || len(w.loaded) != 0 {
					t.Fatalf("dry run %v changed something: done %v, served %v, loaded %v", dryRun, w.changer.Done, w.served, w.loaded)
				}
				if w.phase() != phase {
					t.Fatalf("dry run %v moved the hold from %q to %q", dryRun, phase, w.phase())
				}
			}
		})
	}
}

// The system backup of a replacement machine may bring back the zones'
// accounts, without anything of theirs: a restore takes exactly those.
func TestRestoreTakesTheZoneAccountsOfTheConfiguration(t *testing.T) {
	w := newRestoreWorld(t)
	for name, uid := range map[string]int{"notes": notesUID, "media": mediaUID} {
		w.f.UserList = append(w.f.UserList, zoneAccount(name, uid))
		w.f.GroupList = append(w.f.GroupList, state.Group{Name: "hive-" + name, GID: uid})
	}
	s := w.server()
	if _, err := w.restore(s, true); err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if _, err := w.restore(s, false); err != nil {
		t.Fatalf("restore: %v\n%s", err, w.log)
	}
	if w.phase() != phaseReady {
		t.Fatalf("hold %s", w.phase())
	}
	for _, done := range w.changer.Done {
		if strings.Contains(done, "create user") || strings.Contains(done, "CreateUser") {
			t.Errorf("an account was made again: %s", done)
		}
	}
	count := 0
	for _, u := range w.f.UserList {
		if strings.HasPrefix(u.Name, "hive-") {
			count++
		}
	}
	if count != 2 {
		t.Errorf("%d zone accounts: %v", count, w.f.UserList)
	}
	wantLines(t, "app files and units while held", appFiles(w.f), nil)
}

// A restore that fails once it has begun leaves the machine held, with
// what it made, and never begins again: neither another restore nor a
// release runs on a partial target, after a restart of the service too.
func TestRestoreFailureStaysHeld(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  func(w *restoreWorld)
		want string
	}{
		{"a volume that does not load", func(w *restoreWorld) {
			w.failOn["volume tunes-db"] = errors.New("no space left")
		}, "no space left"},
		{"an image that does not load", func(w *restoreWorld) {
			w.failOn["image "+tunesImage] = errors.New("not an image")
		}, "not an image"},
		{"an archive of other bytes", func(w *restoreWorld) {
			c := w.contents["notes/volume/notes-data"]
			c[0] ^= 1
		}, errMismatch.Error()},
		{"a longer archive", func(w *restoreWorld) {
			w.contents["notes/volume/notes-data"] = append(w.contents["notes/volume/notes-data"], '!')
		}, errLonger.Error()},
		{"a shorter archive", func(w *restoreWorld) {
			c := w.contents["media/volume/tunes-db"]
			w.contents["media/volume/tunes-db"] = c[:len(c)-1]
		}, errShorter.Error()},
		{"a missing archive", func(w *restoreWorld) {
			delete(w.contents, backup.ImageKey(formerImage))
		}, "is not an artifact"},
		{"a vault the owner did not restore", func(w *restoreWorld) {
			w.contents["skip vault"] = nil
		}, "is not a folder of ada"},
		{"a zone with a volume already", func(w *restoreWorld) {
			w.volumes[mediaUID] = map[string]bool{"leftover": true}
		}, "has volumes already"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newRestoreWorld(t)
			tc.set(w)
			s := w.server()
			if _, err := w.restore(s, true); err != nil {
				t.Fatalf("dry run: %v", err)
			}
			_, err := w.restore(s, false)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "stays held") {
				t.Fatalf("restore: %v; want %q", err, tc.want)
			}
			if w.phase() != phaseImporting {
				t.Fatalf("hold %s", w.phase())
			}
			wantLines(t, "app files and units", appFiles(w.f), nil)
			// A load that was given other bytes saw an error, not their
			// end, and kept nothing.
			for _, line := range w.loaded {
				if strings.Contains(line, "import notes-data") && strings.Contains(tc.name, "other bytes") ||
					strings.Contains(line, "import notes-data") && strings.Contains(tc.name, "longer") ||
					strings.Contains(line, "import tunes-db") && strings.Contains(tc.name, "shorter") {
					t.Errorf("kept: %s", line)
				}
			}
			loaded := len(w.loaded)
			for _, s := range []*Server{s, w.server()} {
				if _, err := w.restore(s, true); err == nil || !strings.Contains(err.Error(), "did not finish") {
					t.Errorf("another dry run: %v", err)
				}
				if _, err := w.restore(s, false); err == nil || !strings.Contains(err.Error(), "did not finish") {
					t.Errorf("another restore: %v", err)
				}
				if _, err := s.releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "Nothing was started") {
					t.Errorf("a release: %v", err)
				}
			}
			if len(w.loaded) != loaded || w.phase() != phaseImporting {
				t.Errorf("loaded %v, hold %s", w.loaded[loaded:], w.phase())
			}
			wantLines(t, "app files and units after", appFiles(w.f), nil)
		})
	}
}

// restored is a world whose generation is restored and ready.
func restored(t *testing.T) *restoreWorld {
	t.Helper()
	w := newRestoreWorld(t)
	if _, err := w.restore(w.server(), false); err != nil {
		t.Fatalf("restore: %v\n%s", err, w.log)
	}
	w.images["notes/notes"], w.images["media/tunes"] = notesImage, tunesImage
	return w
}

func TestReleaseWaitsForANormalRestart(t *testing.T) {
	w := restored(t)
	ops := w.ops()
	observe := ops.apps
	seen := 0
	ops.apps = func(ctx context.Context, z *plan.Zone) map[string]look.App {
		apps := observe(ctx, z)
		if z.Name == "media" {
			seen++
			if seen == 1 {
				apps["tunes"] = look.App{State: look.Restarting}
			}
		}
		return apps
	}
	result, err := w.server().releaseWith(t.Context(), ops)
	if err != nil || seen < 2 || result.Phase != phaseReleased {
		t.Fatal(err, seen, result)
	}
}

// A release checks the configuration and the restored data again before
// it starts anything, and lifts the hold only once every app runs, healthy,
// from the image it ran when the generation was made. Until then it can be
// run again.
func TestReleaseRefusals(t *testing.T) {
	t.Run("config edited between preflight and apply", func(t *testing.T) {
		w := restored(t)
		ops := w.ops()
		ops.starts = func(context.Context, *plan.Zone, []backup.App) error {
			writeConfig(t, w.folder, map[string]string{"Caddyfile": "import sites/*.caddy\n# edited during preflight\n"})
			return nil
		}
		_, err := w.server().releaseWith(t.Context(), ops)
		wantLines(t, "app files and units", appFiles(w.f), nil)
		if err == nil || !strings.Contains(err.Error(), "configuration changed") || w.phase() != phaseReady {
			t.Fatalf("release: %v, phase %q", err, w.phase())
		}
	})
	t.Run("a missing directory still listed by Podman", func(t *testing.T) {
		w := restored(t)
		w.failOn["check tunes-db"] = errors.New("missing volume directory")
		if _, err := w.server().releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "missing volume directory") {
			t.Fatalf("release: %v", err)
		}
		wantLines(t, "app files and units", appFiles(w.f), nil)
	})
	t.Run("an emptied vault", func(t *testing.T) {
		w := restored(t)
		w.f.Remove(vault + "/note.md")
		if _, err := w.server().releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "is empty") {
			t.Fatalf("release: %v", err)
		}
		wantLines(t, "app files and units", appFiles(w.f), nil)
	})
	t.Run("a tag moved before release", func(t *testing.T) {
		w := restored(t)
		w.failOn["starts"] = errors.New("the image tag changed")
		if _, err := w.server().releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "the image tag changed") {
			t.Fatalf("release: %v", err)
		}
		wantLines(t, "app files and units", appFiles(w.f), nil)
	})
	t.Run("missing folder view", func(t *testing.T) {
		w := restored(t)
		delete(w.f.Mounts, "/var/lib/hive/folders/notes/vault")
		if _, err := w.server().releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "view") {
			t.Fatalf("release: %v", err)
		}
		wantLines(t, "app files and units", appFiles(w.f), nil)
	})
	t.Run("another configuration", func(t *testing.T) {
		w := restored(t)
		writeConfig(t, w.folder, map[string]string{"Caddyfile": "import sites/*.caddy\n# changed\n"})
		if _, err := w.server().releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "is not the one of this generation") {
			t.Fatalf("release: %v", err)
		}
		if w.phase() != phaseReady {
			t.Errorf("hold %s", w.phase())
		}
		wantLines(t, "app files and units", appFiles(w.f), nil)
	})
	t.Run("a missing volume", func(t *testing.T) {
		w := restored(t)
		delete(w.volumes[mediaUID], "tunes-db")
		if _, err := w.server().releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "volume media/volume/tunes-db is missing") || !strings.Contains(err.Error(), "Nothing was started") {
			t.Fatalf("release: %v", err)
		}
		if w.phase() != phaseReady {
			t.Errorf("hold %s", w.phase())
		}
		wantLines(t, "app files and units", appFiles(w.f), nil)
	})
	t.Run("a missing input", func(t *testing.T) {
		w := restored(t)
		w.f.Remove(music + "/song.flac")
		w.f.Remove(music)
		if _, err := w.server().releaseWith(context.Background(), w.ops()); err == nil || !strings.Contains(err.Error(), "media/shared/music is missing") {
			t.Fatalf("release: %v", err)
		}
		wantLines(t, "app files and units", appFiles(w.f), nil)
	})
	for _, tc := range []struct {
		name string
		set  func(w *restoreWorld)
		want string
	}{
		{"another image", func(w *restoreWorld) { w.images["notes/notes"] = formerImage }, "notes/notes runs image c3c3c3c3c3c3, not a1a1a1a1a1a1"},
		{"unhealthy", func(w *restoreWorld) { w.health["media/tunes"] = "unhealthy" }, "media/tunes is unhealthy"},
		{"never healthy", func(w *restoreWorld) { w.health["media/tunes"] = "starting" }, "media/tunes is starting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := restored(t)
			good := maps.Clone(w.images)
			tc.set(w)
			s := w.server()
			_, err := s.releaseWith(context.Background(), w.ops())
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "stays held") {
				t.Fatalf("release: %v; want %q", err, tc.want)
			}
			if w.phase() != phaseReady {
				t.Fatalf("hold %s", w.phase())
			}
			// Once it runs as it was backed up, the release goes on from
			// where it stopped.
			w.images, w.health = good, map[string]string{}
			released, err := s.releaseWith(context.Background(), w.ops())
			if err != nil || released.Phase != phaseReleased || w.phase() != "" {
				t.Fatalf("release again: %+v, %v, hold %q", released, err, w.phase())
			}
		})
	}
}

// What the service reads of an artifact is checked against the manifest;
// a load sees the end only of bytes that are those.
func TestFetch(t *testing.T) {
	content := []byte(strings.Repeat("the archive ", 10000))
	a := backup.Artifact{ID: "zone/volume/data", Size: int64(len(content)), SHA256: hexOf(string(content))}
	serve := func(data []byte) backup.Source {
		return func(id string, consume func(io.Reader) error) error {
			if id != a.ID {
				return fmt.Errorf("asked for %s", id)
			}
			return consume(bytes.NewReader(data))
		}
	}
	var mu sync.Mutex
	got := map[int][]byte{}
	keep := func(i int) func(io.Reader) error {
		return func(r io.Reader) error {
			data, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			mu.Lock()
			got[i] = data
			mu.Unlock()
			return nil
		}
	}
	if err := fetch(serve(content), a, keep(0), keep(1), keep(2)); err != nil {
		t.Fatal(err)
	}
	for i := range 3 {
		if !bytes.Equal(got[i], content) {
			t.Errorf("load %d read %d bytes", i, len(got[i]))
		}
	}

	// A load that reads part, or nothing, leaves the rest to be checked.
	half := func(r io.Reader) error { _, err := io.CopyN(io.Discard, r, 10); return err }
	nothing := func(io.Reader) error { return nil }
	if err := fetch(serve(content), a, half, nothing); err != nil {
		t.Fatal(err)
	}
	if err := fetch(serve(content), a, nothing); err != nil {
		t.Fatal(err)
	}
	clear(got)

	other := bytes.Clone(content)
	other[len(other)-1] = '!'
	for _, tc := range []struct {
		name string
		data []byte
		want error
	}{
		{"other bytes", other, errMismatch},
		{"longer", append(bytes.Clone(content), 'x'), errLonger},
		{"shorter", content[:len(content)-1], errShorter},
		{"empty", nil, errShorter},
	} {
		for _, loads := range [][]func(io.Reader) error{{keep(0)}, {keep(0), keep(1)}, {nothing}} {
			err := fetch(serve(tc.data), a, loads...)
			if !errors.Is(err, tc.want) {
				t.Errorf("%s, %d loads: %v", tc.name, len(loads), err)
			}
			if len(got) != 0 {
				t.Errorf("%s: a load read to the end: %d", tc.name, len(got))
			}
		}
	}

	// A load that fails ends the others, and the fetch fails with it.
	failed := errors.New("disk full")
	fail := func(r io.Reader) error { io.CopyN(io.Discard, r, 100); return failed }
	if err := fetch(serve(content), a, keep(0), fail); !errors.Is(err, failed) {
		t.Errorf("a failed load: %v", err)
	}
	if len(got) != 0 {
		t.Errorf("a load read to the end beside a failed one")
	}
	if err := fetch(serve(content), a); err == nil {
		t.Error("a fetch into nothing")
	}
}
