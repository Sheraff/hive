package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

// The units of the fixture, as an owner writes them. notes declares no
// backup policy: its named volume is cold by default. sync's bind mount
// is captured at its host path by the external backup.
const (
	notesUnit = `[Unit]
Description=Notes

[Container]
Image=registry.example/team/notes:main
Volume=notes-db:/var/lib/notes
HealthCmd=wget -q -O /dev/null http://127.0.0.1:3100/internal/health

[Install]
WantedBy=default.target
`
	syncUnit = `[Container]
Image=registry.example/team/sync:main
Volume=/srv/sync-data:/data
`
	syncConf = "[backup]\nbind:/data = files\n"
)

var (
	notesImage = "sha256:" + strings.Repeat("1", 64)
	syncImage  = "sha256:" + strings.Repeat("3", 64)
	configSum  = strings.Repeat("c", 64)
	manifestID = strings.Repeat("d", 64)
	notesStore = "media/volume/notes-db"
	syncStore  = "tools/bind/sync/data"
)

// fakeRemote is the service's side of a backup, as the generation
// functions see it. Each call is counted.
type fakeRemote struct {
	captures, restores, releases atomic.Int32
	capture                      func(context.Context, backup.CaptureRequest, backup.Sink) (backup.CaptureReport, error)
	restore                      func(context.Context, backup.RestoreRequest, backup.Source) (backup.RecoveryResult, error)
	release                      func(context.Context, bool) (backup.RecoveryResult, error)
}

func (r *fakeRemote) Capture(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
	r.captures.Add(1)
	if r.capture == nil {
		return backup.CaptureReport{}, errors.New("unexpected capture")
	}
	return r.capture(ctx, req, sink)
}

func (r *fakeRemote) Restore(ctx context.Context, req backup.RestoreRequest, src backup.Source) (backup.RecoveryResult, error) {
	r.restores.Add(1)
	if r.restore == nil {
		return backup.RecoveryResult{}, errors.New("unexpected restore")
	}
	return r.restore(ctx, req, src)
}

func (r *fakeRemote) ReleaseRecovery(ctx context.Context, dryRun bool) (backup.RecoveryResult, error) {
	r.releases.Add(1)
	if r.release == nil {
		return backup.RecoveryResult{}, errors.New("unexpected release")
	}
	return r.release(ctx, dryRun)
}

// backupHost is a disposable config folder, its settings, a fake
// read-only service and a fake remote. Nothing on the machine is read or
// changed.
type backupHost struct {
	env      Env
	folder   string
	remote   *fakeRemote
	requests atomic.Int32
	builds   atomic.Int32
}

func newBackupHost(t *testing.T) *backupHost {
	t.Helper()
	h := &backupHost{remote: &fakeRemote{}, folder: testkit.Config(t, map[string]string{
		"Caddyfile":                         "import sites/*.caddy\n",
		"zones/media/notes/notes.container": notesUnit,
		// Out of every scope below but notes', yet its storage is live.
		"zones/tools/sync/sync.container": syncUnit,
		"zones/tools/sync/hive.conf":      syncConf,
	})}
	abs, err := filepath.Abs(h.folder)
	if err != nil {
		t.Fatal(err)
	}
	h.folder = abs
	socket := filepath.Join(t.TempDir(), "hive.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.requests.Add(1)
		if r.Method != "GET" {
			t.Errorf("backup asked the service to change something: %s %s", r.Method, r.RequestURI)
		}
		switch {
		case r.URL.Path == wire.Storage && r.URL.RawQuery == "":
			io.WriteString(w, `{"source":"podman","complete":true,"zones":[{"zone":"media","volumes":[{"name":"notes-db","present":true}]}],"viewSource":"mountinfo","views":[]}`)
		case r.URL.Path == wire.Status && r.URL.RawQuery == "stats=0":
			io.WriteString(w, `{"time":"2026-12-10T00:36:40Z","config":"`+abs+`","zones":[]}`)
		default:
			t.Errorf("unexpected request %s", r.RequestURI)
			w.WriteHeader(http.StatusNotFound)
		}
	})}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	h.env = Env{State: statetest.Debian(), SettingsPath: settingsFor(t, h.folder), Socket: socket}
	h.env.backup = backupFuncs{
		identity: func() (identity, error) { return identity{UID: 1000, EUID: 1000, Name: "sam"}, nil },
		build:    h.plan(func(p *backup.Plan) {}),
		remote:   func(*client.Client) backup.Remote { return h.remote },
		prepare: func(context.Context, backup.Plan, string, bool, backup.Remote, func(backup.Plan) error) (backup.Result, error) {
			t.Error("prepare ran")
			return backup.Result{}, errors.New("unexpected")
		},
		prepareStream: func(context.Context, backup.Plan, int, int, bool, backup.Remote, func(backup.Plan) error) (backup.Result, error) {
			t.Error("prepareStream ran")
			return backup.Result{}, errors.New("unexpected")
		},
		verify: func(context.Context, string) (backup.Result, error) {
			t.Error("verify ran")
			return backup.Result{}, errors.New("unexpected")
		},
		restore: func(context.Context, string, string, bool, backup.Local, backup.Remote) (backup.RecoveryResult, error) {
			t.Error("restore ran")
			return backup.RecoveryResult{}, errors.New("unexpected")
		},
	}
	return h
}

// readyPlan is the schema 2 plan of the fixture: notes' cold volume stops
// zone media, sync's bind mount is an external input. Like the planner's,
// it holds only what its scope selects.
func readyPlan(scope backup.Scope) backup.Plan {
	p := wholePlan()
	p.Scope = scope
	zoneOf := map[string]string{"notes": "media", "sync": "tools"}
	in := func(zone, app string) bool {
		return scope.Zone == "" && scope.App == "" || scope.Zone == zone || scope.App == app && zoneOf[app] == zone
	}
	appOf := map[string]string{notesStore: "notes", syncStore: "sync"}
	p.Apps = slices.DeleteFunc(p.Apps, func(a backup.App) bool { return !in(a.Zone, a.Name) })
	p.Mounts = slices.DeleteFunc(p.Mounts, func(m backup.Mount) bool { return !in(m.Zone, m.App) })
	p.Stores = slices.DeleteFunc(p.Stores, func(st backup.Store) bool { return !in(st.Zone, appOf[st.ID]) })
	p.Stops = slices.DeleteFunc(p.Stops, func(st backup.Stop) bool { return !in(st.Zone, "notes") })
	if err := backup.ValidateStores(p); err != nil {
		panic(err)
	}
	return p
}

func wholePlan() backup.Plan {
	return backup.Plan{ConfigSHA256: configSum,
		Apps: []backup.App{
			{Zone: "media", Name: "notes", ZoneUser: "hive-media", ZoneUID: 2001, Image: "registry.example/team/notes:main",
				RunningImage: "registry.example/team/notes:main", ImageID: notesImage, ReleaseDigest: "sha256:" + strings.Repeat("a", 64),
				ContainerID: strings.Repeat("4", 64), StartedAt: 1765327000, State: "running"},
			{Zone: "tools", Name: "sync", ZoneUser: "hive-tools", ZoneUID: 2002, Image: "registry.example/team/sync:main",
				RunningImage: "registry.example/team/sync:main", ImageID: syncImage, ReleaseDigest: "sha256:" + strings.Repeat("b", 64),
				ContainerID: strings.Repeat("5", 64), StartedAt: 1765327001, State: "running"},
		},
		Mounts: []backup.Mount{
			{Zone: "media", App: "notes", Kind: config.VolumeNamed, Name: "notes-db", Target: "/var/lib/notes", Access: "rw", Policy: backup.PolicyCold, Store: notesStore, Live: "matching"},
			{Zone: "tools", App: "sync", Kind: config.VolumeBind, Key: "bind:/data", Path: "/srv/sync-data", Target: "/data", Access: "rw", Policy: backup.PolicyFiles, Store: syncStore},
		},
		Stores: []backup.Store{
			{ID: notesStore, Zone: "media", Kind: backup.StoreVolume, Name: "notes-db", Policy: backup.PolicyCold},
			{ID: syncStore, Zone: "tools", Kind: backup.StoreBind, Name: "sync/data", Path: "/srv/sync-data", Policy: backup.PolicyFiles, External: true},
		},
		Stops:    []backup.Stop{{Zone: "media", Apps: []string{"notes"}}},
		Problems: []string{},
	}
}

// plan builds the ready plan, then lets the test change it.
func (h *backupHost) plan(change func(*backup.Plan)) func(*config.Config, look.Storage, look.LiveStorage, look.Status, backup.Scope) backup.Plan {
	return func(cfg *config.Config, declared look.Storage, live look.LiveStorage, status look.Status, scope backup.Scope) backup.Plan {
		h.builds.Add(1)
		if cfg == nil || len(declared.Mounts) != 2 || !live.Complete || len(live.Zones) != 1 || status.Config != h.folder {
			panic("planner got incomplete inputs")
		}
		p := readyPlan(scope)
		change(&p)
		return p
	}
}

// restarted is what the service reports after a capture of zone media.
func restarted(p backup.Plan) backup.CaptureReport {
	a := p.Apps[0]
	a.ContainerID, a.StartedAt = strings.Repeat("6", 64), a.StartedAt+30
	return backup.CaptureReport{Restarted: []backup.App{a}}
}

func generationResult(dir string) backup.Result {
	return backup.Result{Directory: dir, Generation: filepath.Base(dir), Created: time.Date(2026, 12, 15, 3, 0, 0, 0, time.UTC),
		Timings:        &backup.Timings{Zones: []backup.ZoneTiming{}, ImagesMS: 123, ImageBytes: 2048, EstimatedBytes: 16384, VerifyMS: 17},
		ManifestSHA256: manifestID, ConfigSHA256: configSum, Scope: backup.Scope{}, Files: 4, Bytes: 4096,
		Artifacts: []backup.Artifact{
			{ID: backup.ImageKey(notesImage), Path: "data/" + strings.Repeat("7", 64) + ".tar", Size: 2048, SHA256: strings.Repeat("8", 64)},
			{ID: notesStore, Path: "data/" + strings.Repeat("9", 64) + ".tar", Size: 2048, SHA256: strings.Repeat("e", 64),
				Tree: &portable.Summary{UID: 0, GID: 0, Mode: 0o755, Entries: 3, Bytes: 120, SHA256: strings.Repeat("f", 64)}},
		},
		External: []string{syncStore}}
}

func decode(t *testing.T, out string) map[string]any {
	t.Helper()
	var r map[string]any
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	return r
}

func TestBackupReportsTemporaryDiskUse(t *testing.T) {
	timings := &backup.Timings{Zones: []backup.ZoneTiming{}, ImageBytes: 10, DiskImages: []backup.DiskImage{
		{ImageID: notesImage, Reason: "full"},
		{ImageID: syncImage, Reason: "memory"},
		{ImageID: strings.Repeat("c", 64), Reason: "unavailable"},
		{ImageID: strings.Repeat("d", 64), Reason: "failed"},
	}}
	var text strings.Builder
	writeBackupTimings(&text, timings)
	for _, line := range []string{
		notesImage[:12] + " used disk for temporary files (RAM storage filled)",
		syncImage[:12] + " used disk for temporary files (insufficient memory headroom)",
		"cccccccccccc used disk for temporary files (private RAM storage unavailable)",
		"dddddddddddd used disk for temporary files (first save failed before producing output)",
	} {
		if !strings.Contains(text.String(), line) {
			t.Errorf("missing %q in %q", line, text.String())
		}
	}
	encoded, err := json.Marshal(timings)
	if err != nil || !strings.Contains(string(encoded), `"diskImages":[{"imageId":"`+notesImage+`","reason":"full"}`) {
		t.Fatalf("%s: %v", encoded, err)
	}
	timings.DiskImages = nil
	encoded, err = json.Marshal(timings)
	if err != nil || strings.Contains(string(encoded), "diskImages") {
		t.Fatalf("%s: %v", encoded, err)
	}
}

func TestBackupUsage(t *testing.T) {
	for _, line := range []string{
		"backup absent", "backup plan extra", "backup plan --app a --zone b", "backup plan --all --app a",
		"backup plan --config dir", "backup plan --offline", "backup plan --output dir", "backup plan --allow-stop",
		"backup prepare --app a", "backup prepare --output dir", "backup prepare --all --zone z --output dir",
		"backup prepare --app a --output", "backup prepare --app a --output dir --dry-run",
		"backup prepare --app a --output dir --buffer-mib 8", "backup plan --stream-fd 3", "backup verify --input dir --stream-fd 3",
		"backup prepare --app a --output dir --allow-stop=yes", "backup prepare --app a --output dir --receipt r",
		"backup verify", "backup verify --input dir --app a", "backup verify --input", "backup verify --input dir --allow-stop",
		"backup restore", "backup restore --input dir", "backup restore --receipt r", "backup restore --input dir --receipt",
		"backup restore --input dir --receipt r extra", "backup restore --input dir --receipt r --app a",
		"backup restore --input dir --receipt r --all", "backup restore --input dir --receipt r --config c",
		"recovery absent", "recovery release extra", "recovery release --app a", "recovery release --dry-run=false",
		"setup --recovery=yes", "status --recovery",
		"backup", "recovery",
	} {
		args := strings.Fields(line)
		out, diag, code := runEnv(t, Env{}, args...)
		if line != "backup" && line != "recovery" && (code != exitUsage || out != "" || !strings.Contains(diag, "--help")) {
			t.Errorf("%s: %d %q %q", line, code, out, diag)
		}
		out, diag, code = runEnv(t, Env{}, append(args, "--json")...)
		if r := decode(t, out); code != exitUsage || diag != "" || r["ok"] != false || r["outcome"] != "usage" {
			t.Errorf("%s --json: %d %q %q", line, code, out, diag)
		}
	}
	if out, _, code := runEnv(t, Env{}, "backup"); code != exitDone || out != helpBackup {
		t.Error("bare backup shows its actions", code, out)
	}
	if out, _, code := runEnv(t, Env{}, "recovery"); code != exitDone || out != helpRecovery {
		t.Error("bare recovery shows its actions", code, out)
	}
}

func TestBackupPlan(t *testing.T) {
	h := newBackupHost(t)
	out, diag, code := runEnv(t, h.env, "backup", "plan", "--app", "notes", "--json")
	r := decode(t, out)
	if code != exitDone || diag != "" || r["ok"] != true || r["outcome"] != "planned" || r["configSHA256"] != configSum ||
		r["config"] != h.folder || r["scope"].(map[string]any)["app"] != "notes" || len(r["problems"].([]any)) != 0 ||
		len(r["stores"].([]any)) != 1 || len(r["stops"].([]any)) != 1 || r["jobs"] != nil ||
		!strings.Contains(out, "hive backup prepare --app notes --allow-stop --output DIR --expect-plan-sha256 "+r["planSHA256"].(string)) {
		t.Fatal(code, out, diag)
	}
	out, _, _ = runEnv(t, h.env, "backup", "plan", "--json")
	var round planDocument
	if err := json.Unmarshal([]byte(out), &round); err != nil || round.Stores[1].External != true || round.Mounts[0].Store != notesStore ||
		round.Stops[0].Zone != "media" || !slices.Equal(round.Stops[0].Apps, []string{"notes"}) {
		t.Fatal(err, out)
	}
	out, diag, code = runEnv(t, h.env, "backup", "plan")
	testkit.Wants(t, "plan text", out, "READY", "whole host", "stops 1 app(s) in 1 zone(s)", "--allow-stop", "Stops", "media", "notes",
		notesStore, "cold", "Hive copies it while the zone is stopped", syncStore, "your backup tool captures /srv/sync-data",
		"Mounts", "media/notes", notesImage, "hive backup prepare --all --allow-stop --output DIR")
	if code != exitDone || diag != "" || strings.Contains(out, "backup.sh") || strings.Contains(out, "outside the scope") {
		t.Fatal(code, diag, out)
	}

	h.env.backup.build = h.plan(func(p *backup.Plan) {
		p.Problems = []string{"media/notes mounts /srv/notes-cache, a host path without a [backup] policy."}
	})
	out, diag, code = runEnv(t, h.env, "backup", "plan", "--zone", "media", "--json")
	r = decode(t, out)
	if code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "refused" || len(r["problems"].([]any)) != 1 || r["mounts"] == nil {
		t.Fatal(code, out, diag)
	}
	out, _, code = runEnv(t, h.env, "backup", "plan", "--zone", "media")
	testkit.Wants(t, "refused plan", out, "REFUSED", "without a [backup] policy", "hive backup plan --zone media")
	// Each problem carries its own advice: no blanket storage check.
	if code != exitRefused || strings.Contains(out, "hive storage --live") {
		t.Fatal(code, out)
	}

	// Files and disposable data only, and a volume the zone keeps: no app
	// stops, and the plan never claims host paths are copied.
	h.env.backup.build = h.plan(func(p *backup.Plan) {
		p.Stops = nil
		p.Stores[0].Policy, p.Mounts[0].Policy = backup.PolicyFiles, backup.PolicyFiles
		p.Mounts = append(p.Mounts, backup.Mount{Zone: "media", Kind: config.VolumeNamed, Key: "old-db", Name: "old-db", Access: "none", Policy: backup.PolicyDisposable, Store: "media/volume/old-db"})
		p.Stores = append(p.Stores, backup.Store{ID: "media/volume/old-db", Zone: "media", Kind: backup.StoreVolume, Name: "old-db", Policy: backup.PolicyDisposable})
	})
	out, diag, code = runEnv(t, h.env, "backup", "plan", "--zone", "media")
	testkit.Wants(t, "live plan", out, "READY", "No app stops", "Hive archives it while the app runs", "left out, recreated empty",
		"old-db (retained, mounted by no app)", "Host paths that your backup tool captures are not in it", "hive backup prepare --zone media --output DIR")
	if code != exitDone || diag != "" || strings.Contains(out, "--allow-stop") || strings.Contains(out, "\nStops") {
		t.Fatal(code, out, diag)
	}
	out, _, _ = runEnv(t, h.env, "backup", "plan", "--zone", "media", "--json")
	if r := decode(t, out); r["stops"] == nil || len(r["stops"].([]any)) != 0 || !strings.Contains(out, "No app stops") {
		t.Fatal(out)
	}

	// An app's backup stops its peers: the plan shows it.
	h.env.backup.build = h.plan(func(p *backup.Plan) {
		p.Apps = p.Apps[:1]
		p.Stops[0].Apps = []string{"notes", "search"}
	})
	out, _, _ = runEnv(t, h.env, "backup", "plan", "--app", "notes")
	testkit.Wants(t, "peers", out, "stops 2 app(s)", "notes, search (outside the scope)")
}

func TestBackupPlanFailsClosed(t *testing.T) {
	h := newBackupHost(t)
	// The service reads another folder than the client: never mix them.
	other := h.env
	other.SettingsPath = settingsFor(t, t.TempDir())
	out, diag, code := runEnv(t, other, "backup", "plan", "--json")
	if r := decode(t, out); code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "refused" || r["error"] == "" || h.builds.Load() != 0 {
		t.Fatal(code, out, diag)
	}
	// Without a service there is no plan, and no partial plan.
	gone := h.env
	gone.Socket = filepath.Join(t.TempDir(), "absent.sock")
	out, diag, code = runEnv(t, gone, "backup", "plan", "--json")
	if r := decode(t, out); code != exitRefused || diag != "" || r["outcome"] != "refused" || !strings.Contains(r["error"].(string), "service") {
		t.Fatal(code, out, diag)
	}
	if _, diag, code = runEnv(t, gone, "backup", "plan"); code != exitRefused || !strings.Contains(diag, "setup") {
		t.Fatal(code, diag)
	}
}

func TestBackupPrepareRefusals(t *testing.T) {
	h := newBackupHost(t)
	output := t.TempDir()
	for name, tc := range map[string]struct {
		id   identity
		root bool
		args []string
		want string
	}{
		"root":            {identity{UID: 0, EUID: 0, Name: "root"}, false, nil, "never runs as root"},
		"sudo":            {identity{UID: 1000, EUID: 1000, Name: "sam"}, true, nil, "never runs as root"},
		"setuid":          {identity{UID: 1000, EUID: 1001, Name: "sam"}, false, nil, "effective"},
		"other user":      {identity{UID: 1001, EUID: 1001, Name: "ada"}, false, nil, "configured owner (sam)"},
		"inside config":   {identity{UID: 1000, EUID: 1000, Name: "sam"}, false, []string{"--output", filepath.Join(h.folder, "zones")}, "config folder"},
		"contains config": {identity{UID: 1000, EUID: 1000, Name: "sam"}, false, []string{"--output", filepath.Dir(h.folder)}, "config folder"},
		"root output":     {identity{UID: 1000, EUID: 1000, Name: "sam"}, false, []string{"--output", "/"}, "overlaps"},
		"socket folder":   {identity{UID: 1000, EUID: 1000, Name: "sam"}, false, []string{"--output", "/run/hive/out"}, "runtime"},
		"external input":  {identity{UID: 1000, EUID: 1000, Name: "sam"}, false, []string{"--output", "/srv/sync-data/backups"}, "storage of tools"},
	} {
		t.Run(name, func(t *testing.T) {
			env := h.env
			env.Root = tc.root
			env.backup.identity = func() (identity, error) { return tc.id, nil }
			args := tc.args
			if args == nil {
				args = []string{"--output", output}
			}
			before := h.requests.Load()
			out, diag, code := runEnv(t, env, append([]string{"backup", "prepare", "--app", "notes", "--allow-stop", "--json"}, args...)...)
			r := decode(t, out)
			if code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "refused" || !strings.Contains(r["error"].(string), tc.want) {
				t.Fatal(code, out, diag)
			}
			if tc.root || tc.id.UID != tc.id.EUID || tc.id.UID == 0 {
				if h.requests.Load() != before {
					t.Fatal("asked the service before checking who runs it")
				}
			}
		})
	}
	// A symbolic link must not smuggle the output into the config.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(h.folder, link); err != nil {
		t.Fatal(err)
	}
	if out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--allow-stop", "--output", filepath.Join(link, "out"), "--json"); code != exitRefused || !strings.Contains(out, "config folder") {
		t.Fatal(code, out)
	}
	// The inventory still guards the app's own storage, even though
	// the public plan no longer exposes the local volume path.
	var volume string
	in, err := readInstalled(h.env)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range in.declared.Mounts {
		if m.App == "notes" {
			volume = m.Path
		}
	}
	if volume == "" {
		t.Fatal("no volume in the local inventory")
	}
	if out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--allow-stop", "--output", filepath.Join(volume, "x"), "--json"); code != exitRefused || !strings.Contains(out, "storage of media/notes") {
		t.Fatal(code, out)
	}
	// A refused plan stops and copies nothing, and lists its problems.
	h.env.backup.build = h.plan(func(p *backup.Plan) {
		p.Problems = []string{"The release of media/notes is changing; back up after it settles."}
	})
	out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--allow-stop", "--output", output, "--json")
	if r := decode(t, out); code != exitRefused || r["outcome"] != "refused" || len(r["problems"].([]any)) != 1 || !strings.Contains(out, "Nothing was stopped") {
		t.Fatal(code, out)
	}

	// Stops need --allow-stop. Without it nothing stops, and the refusal
	// shows what would.
	h.env.backup.build = h.plan(func(*backup.Plan) {})
	out, diag, code := runEnv(t, h.env, "backup", "prepare", "--zone", "media", "--output", output, "--json")
	r := decode(t, out)
	if code != exitRefused || diag != "" || r["outcome"] != "refused" || !strings.Contains(r["error"].(string), "Add --allow-stop") ||
		len(r["stops"].([]any)) != 1 || !strings.Contains(out, "hive backup prepare --zone media --allow-stop --output "+output) || h.remote.captures.Load() != 0 {
		t.Fatal(code, out, diag)
	}
	_, diag, code = runEnv(t, h.env, "backup", "prepare", "--zone", "media", "--output", output)
	testkit.Wants(t, "stops refused", diag, "stops 1 app(s) in zone(s) media", "Nothing was stopped", "Stops", "notes", "--allow-stop")
	if code != exitRefused {
		t.Fatal(code)
	}
}

// Folders an app shares, used or not, and binds are guarded too.
func TestHostStorageCoversEveryApp(t *testing.T) {
	cfg := &config.Config{Zones: []config.Zone{{Name: "tools", Apps: []config.App{{Name: "sync",
		Folders: []config.Folder{{Name: "music", Path: "/home/sam/music"}},
		Volumes: []config.Volume{{Kind: config.VolumeBind, Source: "/srv/cache", Target: "/cache"}, {Kind: config.VolumeNamed, Source: "data"}},
	}}}}}
	got := map[string]string{}
	for _, g := range hostStorage(cfg, look.Storage{}, backup.Plan{Mounts: []backup.Mount{{Zone: "media", Path: "/var/tmp/kept"}}}) {
		got[g[0]] = g[1]
	}
	for path, label := range map[string]string{
		"/home/sam/music": "storage of tools/sync", config.ViewPath("sync", "music"): "storage of tools/sync",
		"/srv/cache": "storage of tools/sync", "/var/tmp/kept": "storage of media/the zone",
	} {
		if got[path] != label {
			t.Errorf("%s: %q in %v", path, got[path], got)
		}
	}
	if _, err := checkOutput("/home/sam/music/backups", "/etc/hive-config", "", hostStorage(cfg, look.Storage{}, backup.Plan{})); err == nil || !strings.Contains(err.Error(), "tools/sync") {
		t.Fatal(err)
	}
}

// SIGTERM, from systemd or a scheduler, and SIGHUP stop a running
// prepare like Ctrl-C: nothing is published.
func TestBackupPrepareStopsOnSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			h := newBackupHost(t)
			h.env.backup.prepare = func(ctx context.Context, p backup.Plan, _ string, _ bool, _ backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
				syscall.Kill(os.Getpid(), sig)
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Error("the signal did not stop prepare")
				}
				return backup.Result{}, recheck(p)
			}
			out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--allow-stop", "--output", filepath.Join(t.TempDir(), "x"), "--json")
			if r := decode(t, out); code != exitRefused || r["outcome"] != "interrupted" {
				t.Fatal(code, out)
			}
		})
	}
}

// The runner gets the plan, the consent and the service; the final check
// accepts only the new containers of the apps the capture restarted.
func TestBackupPrepareRecheck(t *testing.T) {
	h := newBackupHost(t)
	output := filepath.Join(t.TempDir(), "exports")
	head := strings.Repeat("e", 40)
	gitDir := filepath.Join(filepath.Dir(h.folder), ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(head+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// After the capture, the service runs notes in a new container.
	var captured atomic.Bool
	builds := func(after func(*backup.Plan)) {
		h.env.backup.build = h.plan(func(p *backup.Plan) {
			if captured.Load() {
				a := restarted(*p).Restarted[0]
				p.Apps[0].ContainerID, p.Apps[0].StartedAt = a.ContainerID, a.StartedAt
				after(p)
			}
		})
	}
	var got error
	var expected func(backup.Plan) backup.Plan
	h.env.backup.prepare = func(ctx context.Context, p backup.Plan, out string, allowStop bool, remote backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
		defer captured.Store(false)
		if p.ConfigRevision != head || p.ConfigSHA256 != configSum {
			t.Errorf("the manifest's plan lacks the config identity: %q %q", p.ConfigRevision, p.ConfigSHA256)
		}
		if out != output || !allowStop || remote != h.remote || len(p.Stops) != 1 || len(p.Stores) != 2 {
			t.Errorf("runner got %q %v %v %+v", out, allowStop, remote, p)
		}
		after, err := backup.AfterCapture(p, restarted(p))
		if err != nil {
			t.Fatal(err)
		}
		captured.Store(true)
		if got = recheck(expected(after)); got != nil {
			return backup.Result{}, got
		}
		r := generationResult(filepath.Join(out, "20261215T030000Z-0123abcd"))
		r.Timings.Zones = []backup.ZoneTiming{{Zone: "media", Apps: []string{"notes"}, Stop: "confirmed", Restart: "confirmed", HealthMS: 321}}
		return r, nil
	}
	expected = func(p backup.Plan) backup.Plan { return p }
	builds(func(*backup.Plan) {})

	out, diag, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--output", output, "--json")
	r := decode(t, out)
	generation := filepath.Join(output, "20261215T030000Z-0123abcd")
	if code != exitDone || diag != "" || got != nil || r["ok"] != true || r["outcome"] != "prepared" ||
		r["result"].(map[string]any)["directory"] != generation || h.builds.Load() != 2 ||
		r["configRevision"] != head || r["configSHA256"] != configSum || len(r["stops"].([]any)) != 1 {
		t.Fatal(code, out, diag, got)
	}
	var d prepareDocument
	if err := json.Unmarshal([]byte(out), &d); err != nil {
		t.Fatal(err)
	}
	want := handoff{Generation: "20261215T030000Z-0123abcd", Directory: generation, ManifestSHA256: manifestID, ConfigSHA256: configSum,
		External: []externalInput{{ID: syncStore, Path: "/srv/sync-data"}}}
	if fmt.Sprint(d.Handoff) != fmt.Sprint(want) || len(d.Result.Artifacts) != 2 {
		t.Fatalf("%+v", d.Handoff)
	}
	if d.Timings == nil || d.Timings.ImageBytes != 2048 || d.Timings.VerifyMS != 17 || len(d.Timings.Zones) != 1 ||
		d.Timings.Zones[0].HealthMS != 321 || r["result"].(map[string]any)["timings"] != nil {
		t.Fatal(out)
	}
	out, diag, code = runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--output", output)
	testkit.Wants(t, "prepared", out, "PREPARED", generation, "20261215T030000Z-0123abcd", manifestID, "2, 1 of them images",
		"1 app(s) in zone(s) media, started again", "External inputs", syncStore, "/srv/sync-data", "Pin this folder", "hive backup verify --input "+generation)
	testkit.Wants(t, "timings", out, "Estimated space  16384 bytes", "123ms, 2048 bytes", "restart confirmed", "health 321ms")
	if code != exitDone || !strings.Contains(diag, "will stop 1 app(s) in zone(s) media") {
		t.Fatal(code, diag)
	}

	for name, tc := range map[string]struct {
		after    func(*backup.Plan)
		expected func(backup.Plan) backup.Plan
		want     string
	}{
		"unreported restart": {func(*backup.Plan) {}, func(p backup.Plan) backup.Plan {
			p.Apps = slices.Clone(p.Apps)
			p.Apps[0].ContainerID, p.Apps[0].StartedAt = strings.Repeat("4", 64), 1765327000
			return p
		}, "changed during the backup"},
		"runner accepts another restart": {func(p *backup.Plan) { p.Apps[1].ContainerID = strings.Repeat("0", 64) }, func(p backup.Plan) backup.Plan {
			p.Apps = slices.Clone(p.Apps)
			p.Apps[1].ContainerID = strings.Repeat("0", 64)
			return p
		}, "differs from the prepared one"},
		"replaced image":      {func(p *backup.Plan) { p.Apps[0].ImageID = "sha256:" + strings.Repeat("2", 64) }, nil, "changed during the backup"},
		"other app restarted": {func(p *backup.Plan) { p.Apps[1].ContainerID = strings.Repeat("0", 64) }, nil, "changed during the backup"},
		"config edited":       {func(p *backup.Plan) { p.ConfigSHA256 = strings.Repeat("0", 64) }, nil, "changed during the backup"},
		"store added": {func(p *backup.Plan) {
			p.Stores = append(p.Stores, backup.Store{ID: "media/volume/new", Zone: "media", Kind: backup.StoreVolume, Name: "new", Policy: backup.PolicyCold})
		}, nil, "changed"},
		"new problem": {func(p *backup.Plan) { p.Problems = []string{"The release of media/notes is changing."} }, nil, "new problems"},
		"runner widens the plan": {func(*backup.Plan) {}, func(p backup.Plan) backup.Plan {
			p.Stops = nil
			return p
		}, "differs from the prepared one"},
		"output is storage now": {func(p *backup.Plan) {
			p.Stores = append(p.Stores, backup.Store{ID: "tools/bind/sync/out", Zone: "tools", Kind: backup.StoreBind, Name: "out", Path: output, Policy: backup.PolicyFiles, External: true})
		}, func(p backup.Plan) backup.Plan {
			p.Stores = append(p.Stores, backup.Store{ID: "tools/bind/sync/out", Zone: "tools", Kind: backup.StoreBind, Name: "out", Path: output, Policy: backup.PolicyFiles, External: true})
			return p
		}, "differs"},
		"planner panics": {func(p *backup.Plan) { panic("boom") }, nil, "final check failed"},
	} {
		t.Run(name, func(t *testing.T) {
			builds(tc.after)
			expected = func(p backup.Plan) backup.Plan { return p }
			if tc.expected != nil {
				expected = tc.expected
			}
			out, diag, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--output", output, "--json")
			if r := decode(t, out); code != exitRefused || diag != "" || got == nil || r["ok"] != false || r["outcome"] != "failed" ||
				r["result"] != nil || !strings.Contains(r["error"].(string), tc.want) || !strings.Contains(out, "hive status") {
				t.Fatal(code, out, diag, got)
			}
		})
	}

	// The output overlaps storage only after the capture: refused too.
	t.Run("output overlaps new storage", func(t *testing.T) {
		builds(func(p *backup.Plan) {
			p.Mounts = append(p.Mounts, backup.Mount{Zone: "tools", App: "sync", Kind: config.VolumeBind, Path: output, Target: "/out", Access: "rw"})
		})
		expected = func(p backup.Plan) backup.Plan {
			p.Mounts = append(p.Mounts, backup.Mount{Zone: "tools", App: "sync", Kind: config.VolumeBind, Path: output, Target: "/out", Access: "rw"})
			return p
		}
		out, _, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--output", output, "--json")
		if r := decode(t, out); code != exitRefused || r["outcome"] != "failed" || !strings.Contains(r["error"].(string), "differs") {
			t.Fatal(code, out)
		}
	})

	// A result that names external inputs the plan does not, or leaves
	// one out, is not a handoff to trust.
	builds(func(*backup.Plan) {})
	expected = func(p backup.Plan) backup.Plan { return p }
	for _, external := range [][]string{{"tools/bind/sync/other"}, {}} {
		inner := h.env.backup.prepare
		h.env.backup.prepare = func(ctx context.Context, p backup.Plan, out string, allowStop bool, remote backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
			r, err := inner(ctx, p, out, allowStop, remote, recheck)
			r.External = external
			return r, err
		}
		out, _, code := runEnv(t, h.env, "backup", "prepare", "--all", "--allow-stop", "--output", output, "--json")
		if r := decode(t, out); code != exitRefused || r["outcome"] != "failed" || r["directory"] != generation || !strings.Contains(r["error"].(string), "external input") {
			t.Fatal(code, out)
		}
		h.env.backup.prepare = inner
	}

	// Cancellation before publication fails closed and says so.
	ctx, cancel := context.WithCancel(context.Background())
	h.env.backup.prepare = func(_ context.Context, p backup.Plan, _ string, _ bool, _ backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
		cancel()
		return backup.Result{}, recheck(p)
	}
	h.env.backup.ctx = ctx
	out, _, code = runEnv(t, h.env, "backup", "prepare", "--zone", "media", "--allow-stop", "--output", output, "--json")
	if r := decode(t, out); code != exitRefused || r["outcome"] != "interrupted" || !strings.Contains(r["error"].(string), "Interrupted") {
		t.Fatal(code, out)
	}
}

// Without stops, prepare needs no consent and tells the runner so.
func TestBackupPrepareWithoutStops(t *testing.T) {
	h := newBackupHost(t)
	h.env.backup.build = h.plan(func(p *backup.Plan) {
		p.Stops, p.Stores[0].Policy, p.Mounts[0].Policy = nil, backup.PolicyFiles, backup.PolicyFiles
	})
	h.env.backup.prepare = func(_ context.Context, p backup.Plan, out string, allowStop bool, _ backup.Remote, recheck func(backup.Plan) error) (backup.Result, error) {
		if allowStop || len(p.Stops) != 0 {
			t.Errorf("runner got %v %+v", allowStop, p.Stops)
		}
		if err := recheck(p); err != nil {
			return backup.Result{}, err
		}
		return generationResult(filepath.Join(out, "20261215T030000Z-0123abcd")), nil
	}
	output := filepath.Join(t.TempDir(), "exports")
	out, diag, code := runEnv(t, h.env, "backup", "prepare", "--all", "--output", output, "--json")
	if r := decode(t, out); code != exitDone || diag != "" || r["outcome"] != "prepared" || len(r["stops"].([]any)) != 0 {
		t.Fatal(code, out, diag)
	}
	out, diag, code = runEnv(t, h.env, "backup", "prepare", "--all", "--output", output)
	if code != exitDone || !strings.Contains(diag, "No app stops") || strings.Contains(out, "started again") {
		t.Fatal(code, out, diag)
	}
}

func TestBackupVerify(t *testing.T) {
	input := t.TempDir()
	env := Env{SettingsPath: filepath.Join(t.TempDir(), "absent")}
	generation := filepath.Join(input, "20261215T030000Z-0123abcd")
	env.backup.verify = func(_ context.Context, in string) (backup.Result, error) {
		switch in {
		case input:
			r := generationResult(generation)
			r.Scope = backup.Scope{App: "notes"}
			return r, nil
		case generation:
			r := generationResult(in)
			r.Artifacts, r.External = nil, nil
			return r, nil
		}
		return backup.Result{}, errors.New("wrong input")
	}
	out, diag, code := runEnv(t, env, "backup", "verify", "--input", input, "--json")
	r := decode(t, out)
	result := r["result"].(map[string]any)
	if code != exitDone || diag != "" || r["ok"] != true || r["outcome"] != "verified" || r["input"] != input || r["viaLatest"] != true ||
		result["files"] != 4.0 || result["generation"] != "20261215T030000Z-0123abcd" || len(result["artifacts"].([]any)) != 2 ||
		result["external"].([]any)[0] != syncStore {
		t.Fatal(code, out, diag)
	}
	out, _, code = runEnv(t, env, "backup", "verify", "--input", input)
	testkit.Wants(t, "verified through LATEST", out, "VERIFIED", generation, "selected by", "LATEST", "app notes", "2, 1 of them images",
		"external inputs", syncStore, "contents of every archive, images included", "Other generations", "Not checked: the external inputs", "not tampering")
	if code != exitDone {
		t.Fatal(code)
	}
	// A generation given directly. Empty lists stay lists.
	out, _, code = runEnv(t, env, "backup", "verify", "--input", generation, "--json")
	if r := decode(t, out); code != exitDone || r["viaLatest"] != false || !strings.Contains(out, `"artifacts": []`) || !strings.Contains(out, `"external": []`) {
		t.Fatal(code, out)
	}
	out, _, code = runEnv(t, env, "backup", "verify", "--input", generation)
	if code != exitDone || strings.Contains(out, "selected by") || strings.Contains(out, "Other generations") {
		t.Fatal(code, out)
	}
	env.backup.verify = func(context.Context, string) (backup.Result, error) {
		return backup.Result{}, errors.New("artifact media/volume/notes-db: checksum mismatch")
	}
	out, diag, code = runEnv(t, env, "backup", "verify", "--input", input, "--json")
	if r := decode(t, out); code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "failed" || !strings.Contains(r["error"].(string), "mismatch") {
		t.Fatal(code, out, diag)
	}
	if _, diag, code = runEnv(t, env, "backup", "verify", "--input", input); code != exitRefused || !strings.Contains(diag, "mismatch") {
		t.Fatal(code, diag)
	}
}

// verify --config compares a config folder with the digest a generation
// records, on a machine with no service, no settings and no Hive install.
// It reads the folder and runs nothing from it.
func TestBackupVerifyConfig(t *testing.T) {
	files := map[string]string{
		"Caddyfile":                         "import sites/*.caddy\n",
		"zones/media/notes/notes.container": notesUnit,
		"zones/media/notes/hive.conf":       "[backup]\nnotes-db = cold\n",
		"zones/tools/sync/sync.container":   syncUnit,
		"zones/tools/sync/hive.conf":        syncConf,
	}
	folder := testkit.Config(t, files)
	cfg, problems := config.Load(os.DirFS(folder))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	recorded := cfg.BackupDigest()
	input := t.TempDir()
	generation := filepath.Join(input, "generation")
	verifyRuns := 0
	env := Env{SettingsPath: filepath.Join(t.TempDir(), "absent"), Socket: filepath.Join(t.TempDir(), "absent.sock")}
	env.backup.verify = func(_ context.Context, in string) (backup.Result, error) {
		verifyRuns++
		r := generationResult(generation)
		r.ConfigSHA256 = recorded
		return r, nil
	}
	verify := func(t *testing.T, folder string, extra ...string) (map[string]any, string, int) {
		t.Helper()
		out, diag, code := runEnv(t, env, append([]string{"backup", "verify", "--input", input, "--config", folder, "--json"}, extra...)...)
		if diag != "" {
			t.Fatal(diag)
		}
		return decode(t, out), out, code
	}

	// Same config: a clear success, in JSON and text.
	r, out, code := verify(t, folder)
	check, _ := r["configCheck"].(map[string]any)
	if code != exitDone || r["outcome"] != "verified" || check["match"] != true || check["foundSHA256"] != recorded ||
		check["recordedSHA256"] != recorded || check["folder"] != folder {
		t.Fatal(code, out)
	}
	out, diag, code := runEnv(t, env, "backup", "verify", "--input", input, "--config", folder)
	testkit.Wants(t, "config matched", out, "VERIFIED", "and so does the config folder", "config folder", folder, "same SHA-256", "nothing was applied or run")
	if code != exitDone || diag != "" {
		t.Fatal(code, out, diag)
	}
	// Without --config: unchanged, with no comparison claimed.
	out, _, code = runEnv(t, env, "backup", "verify", "--input", input, "--json")
	if r := decode(t, out); code != exitDone || r["configCheck"] != nil || strings.Contains(out, "configCheck") {
		t.Fatal(code, out)
	}
	out, _, _ = runEnv(t, env, "backup", "verify", "--input", input)
	if !strings.Contains(out, "every archive match.") || strings.Contains(out, "config folder") {
		t.Fatal(out)
	}

	// A linked config folder is the folder it names.
	link := filepath.Join(t.TempDir(), "config")
	if err := os.Symlink(folder, link); err != nil {
		t.Fatal(err)
	}
	if r, out, code := verify(t, link); code != exitDone || r["configCheck"].(map[string]any)["match"] != true {
		t.Fatal(code, out)
	}

	edit := func(t *testing.T, change func(dir string)) string {
		t.Helper()
		dir := testkit.Config(t, files)
		change(dir)
		return dir
	}
	write := func(path, content string) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	outside := filepath.Join(t.TempDir(), "hive.conf")
	write(outside, "[backup]\nnotes-db = cold\n")
	marker := filepath.Join(t.TempDir(), "ran")
	for name, tc := range map[string]struct {
		change  func(dir string)
		outcome string
		want    string
	}{
		"edited policy": {func(dir string) {
			write(filepath.Join(dir, "zones/media/notes/hive.conf"), "[backup]\nnotes-db = files\n")
		}, "mismatch", "differs from the one this generation recorded"},
		"implicit policy": {func(dir string) {
			os.Remove(filepath.Join(dir, "zones/media/notes/hive.conf"))
		}, "mismatch", "differs"},
		"edited container": {func(dir string) {
			write(filepath.Join(dir, "zones/media/notes/notes.container"), strings.Replace(notesUnit, ":main", ":v2", 1))
		}, "mismatch", "differs"},
		"added app": {func(dir string) {
			os.MkdirAll(filepath.Join(dir, "zones/media/extra"), 0o755)
			write(filepath.Join(dir, "zones/media/extra/extra.container"), "[Container]\nImage=registry.example/team/extra:main\n")
		}, "mismatch", "differs"},
		"leftover script": {func(dir string) {
			write(filepath.Join(dir, "zones/media/notes/backup.sh"), "#!/bin/sh\ntouch "+marker+"\n")
		}, "failed", "not a valid configuration"},
		"linked policy": {func(dir string) {
			path := filepath.Join(dir, "zones/media/notes/hive.conf")
			os.Remove(path)
			os.Symlink(outside, path)
		}, "failed", "not a valid configuration"},
		"linked zone": {func(dir string) {
			os.Rename(filepath.Join(dir, "zones/media"), filepath.Join(dir, "media"))
			os.Symlink(filepath.Join(dir, "media"), filepath.Join(dir, "zones/media"))
		}, "failed", "not a valid configuration"},
		"no zones": {func(dir string) { os.RemoveAll(filepath.Join(dir, "zones")) }, "failed", "not a valid configuration"},
		"absent":   {func(dir string) { os.RemoveAll(dir) }, "failed", "Cannot open the config folder"},
		"a file": {func(dir string) {
			os.RemoveAll(dir)
			write(dir, "not a folder")
		}, "failed", "Cannot open the config folder"},
	} {
		t.Run(name, func(t *testing.T) {
			dir := edit(t, tc.change)
			r, out, code := verify(t, dir)
			check, _ := r["configCheck"].(map[string]any)
			if code != exitRefused || r["ok"] != false || r["outcome"] != tc.outcome || !strings.Contains(r["error"].(string), tc.want) ||
				check["match"] != false || check["recordedSHA256"] != recorded || r["directory"] != generation {
				t.Fatal(code, out)
			}
			if (tc.outcome == "mismatch") != (check["foundSHA256"] != nil) {
				t.Fatal("a digest is reported only for a folder that loaded", out)
			}
			if tc.outcome == "failed" && strings.Contains(tc.want, "valid") && len(r["problems"].([]any)) == 0 {
				t.Fatal("the problems are listed", out)
			}
			_, diag, code := runEnv(t, env, "backup", "verify", "--input", input, "--config", dir)
			if code != exitRefused || !strings.Contains(diag, tc.want) || strings.Contains(diag, "..") {
				t.Fatal(code, diag)
			}
		})
	}

	// A generation that fails its own checks is reported as such; the
	// config is not compared, and a recorded digest Hive cannot read
	// matches nothing.
	env.backup.verify = func(context.Context, string) (backup.Result, error) {
		return backup.Result{}, errors.New("the manifest of " + generation + " is damaged")
	}
	if r, out, code := verify(t, folder); code != exitRefused || r["outcome"] != "failed" || r["configCheck"] != nil || !strings.Contains(out, "damaged") {
		t.Fatal(code, out)
	}
	for _, bad := range []string{"", "not-a-digest", strings.Repeat("A", 64), strings.Repeat("a", 40)} {
		env.backup.verify = func(context.Context, string) (backup.Result, error) {
			return backup.Result{Directory: generation, ConfigSHA256: bad}, nil
		}
		if r, out, code := verify(t, folder); code != exitRefused || r["outcome"] != "failed" || !strings.Contains(out, "no valid config digest") {
			t.Fatal(bad, code, out)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("a script of the config ran")
	}
	if verifyRuns == 0 {
		t.Fatal("verify never ran")
	}
	// --config needs a folder, and only verify takes it.
	for _, line := range []string{"backup verify --input dir --config", "backup verify --config dir", "backup prepare --app a --output dir --config dir"} {
		if _, _, code := runEnv(t, Env{}, strings.Fields(line)...); code != exitUsage {
			t.Error(line, code)
		}
	}
}

// Nothing reads the progress pipe until the capture has returned. In
// particular, the second artifact's progress cannot delay the callback
// that lets the service start the zone again.
func TestBlockedProgressDoesNotHoldTheCapture(t *testing.T) {
	p := readyPlan(backup.Scope{Zone: "media"})
	p.Apps[0].ImageID = strings.TrimPrefix(notesImage, "sha256:")
	r, w := io.Pipe()
	ctx, finish := prepareProgress(t.Context(), w, false)
	defer func() {
		r.Close()
		finish()
		w.Close()
	}()
	sent := errors.New("copy finished")
	service := &fakeRemote{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		for _, id := range []string{backup.ImageKey(p.Apps[0].ImageID), notesStore} {
			if err := sink(id, func(dst io.Writer) error {
				_, err := io.WriteString(dst, "data")
				return err
			}); err != nil {
				return backup.CaptureReport{}, err
			}
		}
		return backup.CaptureReport{}, sent
	}}
	done := make(chan error, 1)
	out := filepath.Join(t.TempDir(), "backup")
	go func() {
		_, err := backup.Prepare(ctx, p, out, true, service, func(backup.Plan) error { return nil })
		done <- err
	}()
	select {
	case err := <-done:
		if !errors.Is(err, sent) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		r.Close()
		t.Fatalf("the capture waited for progress output: %v", <-done)
	}
}

// Exercise the real owner-side writer, including progress and the failure
// it receives from the service. No output root may hold a generation.
func TestPrepareReportsTheActualAttempt(t *testing.T) {
	h := newBackupHost(t)
	h.env.backup.build = h.plan(func(p *backup.Plan) {
		p.Apps[0].ImageID = strings.TrimPrefix(notesImage, "sha256:")
	})
	h.env.backup.prepare = backup.Prepare
	for _, tc := range []struct {
		code, phase string
		zones       []backup.ZoneTiming
	}{
		{backup.CodeAppUnhealthy, "before_stop", []backup.ZoneTiming{}},
		{"restart_pending", "restart", []backup.ZoneTiming{{Zone: "media", Apps: []string{"notes"}, Stop: "confirmed", Restart: "pending", StopMS: 53}}},
		{"connection_lost", "capture", nil},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h.remote.capture = func(_ context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
				if len(req.Plan.Stops) != 1 || !req.AllowStop {
					t.Fatal(req)
				}
				if err := sink(backup.ImageKey(req.Plan.Apps[0].ImageID), func(w io.Writer) error {
					_, err := io.WriteString(w, "image")
					return err
				}); err != nil {
					t.Fatal(err)
				}
				r := backup.CaptureReport{}
				why := &backup.Failure{Code: tc.code, Phase: tc.phase, Cause: errors.New("capture could not finish")}
				if tc.zones != nil {
					r.Timings = &backup.Timings{ImageBytes: 5, Zones: tc.zones}
					why.Zone, why.App = "media", "notes"
				}
				return r, why
			}
			output := filepath.Join(t.TempDir(), "backup")
			args := []string{"backup", "prepare", "--app", "notes", "--allow-stop", "--output", output}
			out, diag, code := runEnv(t, h.env, append(args, "--json")...)
			var r backupRefusal
			if json.Unmarshal([]byte(out), &r) != nil || code != exitRefused || diag != "" || r.Code != tc.code ||
				r.Phase != tc.phase || r.Timings == nil || r.Timings.Zones == nil != (tc.zones == nil) ||
				len(r.Timings.Zones) != len(tc.zones) || len(r.Stops) != 0 || r.Directory != "" {
				t.Fatal(code, out, diag)
			}
			if tc.zones != nil && (r.Zone != "media" || r.App != "notes" || r.Timings.ImageBytes != 5 || r.Next[0].Command != "hive status --app notes") {
				t.Fatal(out)
			}
			out, diag, code = runEnv(t, h.env, args...)
			if code != exitRefused || out != "" {
				t.Fatal(code, out, diag)
			}
			testkit.Wants(t, tc.code, diag, "Archiving images", "nothing was published")
			switch {
			case tc.zones == nil:
				testkit.Wants(t, "unknown", diag, "did not confirm which apps", "hive status")
			case len(tc.zones) == 0:
				testkit.Wants(t, "no interruption", diag, "did not stop any apps")
			default:
				testkit.Wants(t, "pending", diag, "stop confirmed in 53ms", "restart pending")
			}
			if _, err := os.Stat(filepath.Join(output, backup.LatestName)); !errors.Is(err, os.ErrNotExist) {
				t.Fatal(err)
			}
		})
	}
}

// A failed prepare says what happened in plain sentences: one period
// each, useful advice for a full disk, and never a recommendation to use
// what a failed run left behind.
func TestBackupPrepareFailures(t *testing.T) {
	h := newBackupHost(t)
	output := filepath.Join(t.TempDir(), "exports")
	generation := filepath.Join(output, "generation")
	for name, tc := range map[string]struct {
		dir   string
		err   error
		wants []string
		not   []string
	}{
		"latest not moved": {generation, errors.New(generation + " is complete, but LATEST may still name an older generation: rename: input/output error"),
			[]string{"is complete, but LATEST", "Earlier generations are kept.", "Inspect what this failed run left", "not a successful backup", "hive backup verify --input " + generation, "hive status"},
			[]string{"Nothing was published", "point your tool", "Copy"}},
		"full disk": {"", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC},
			[]string{"no space left", "is full or over quota", "Free space there or choose another --output", "Nothing was published.", "Earlier generations are kept."}, nil},
		"full disk wrapped": {"", fmt.Errorf("media/volume/notes-db: %w", fmt.Errorf("writing archive: %w", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC})),
			[]string{"media/volume/notes-db: writing archive", "no space left", "is full or over quota", "Nothing was published."}, nil},
		"quota": {"", fmt.Errorf("cannot make output folder %s: %w", output, &os.PathError{Op: "mkdir", Path: output, Err: syscall.EDQUOT}),
			[]string{"quota exceeded", "is full or over quota", "Free space there or choose another --output"}, nil},
		"words without the error": {"", errors.New("the service refused the capture: no space left on device for staging"),
			[]string{"no space left on device", "Nothing was published."}, []string{"is full or over quota"}},
		"other system error": {"", &os.PathError{Op: "write", Path: "x", Err: syscall.EIO},
			[]string{"input/output error", "Earlier generations are kept."}, []string{"is full or over quota"}},
		"restart failed": {"", errors.New("media/notes did not start again after the capture; nothing was published"),
			[]string{"did not start again", "Check that every stopped app runs again", "hive status", "Earlier generations are kept."}, []string{"Nothing was published. Nothing"}},
		"recheck": {"", errors.New("the plan changed before publication, nothing was published: Configuration, images, containers or storage changed during the backup."),
			[]string{"The plan changed", "Earlier generations are kept."}, []string{"Nothing was published."}},
	} {
		t.Run(name, func(t *testing.T) {
			h.env.backup.prepare = func(context.Context, backup.Plan, string, bool, backup.Remote, func(backup.Plan) error) (backup.Result, error) {
				return backup.Result{Directory: tc.dir}, tc.err
			}
			out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--allow-stop", "--output", output, "--json")
			r := decode(t, out)
			if code != exitRefused || r["outcome"] != "failed" || r["directory"] != nil && r["directory"] != tc.dir {
				t.Fatal(code, out)
			}
			_, diag, _ := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--allow-stop", "--output", output)
			testkit.Wants(t, name, diag, tc.wants...)
			for _, not := range append(tc.not, "..", ". .") {
				if strings.Contains(diag, not) {
					t.Fatalf("%q in %s", not, diag)
				}
			}
		})
	}
	for in, want := range map[string]string{"backup failed.. ": "Backup failed.", "media/volume/notes-db: exit status 1": "media/volume/notes-db: exit status 1.", "zone main has no stop": "Zone main has no stop."} {
		if got := sentence(in); got != want {
			t.Fatalf("sentence(%q) = %q, want %q", in, got, want)
		}
	}
}

// restoreHost is a backupHost whose generation and receipt the fake
// restore expects.
func restoreHost(t *testing.T) (*backupHost, string, string) {
	t.Helper()
	h := newBackupHost(t)
	dir := t.TempDir()
	input, receipt := filepath.Join(dir, "20261215T030000Z-0123abcd"), filepath.Join(dir, "receipt.json")
	h.remote.restore = func(_ context.Context, req backup.RestoreRequest, _ backup.Source) (backup.RecoveryResult, error) {
		phase := "ready"
		if req.DryRun {
			phase = "held"
		}
		return backup.RecoveryResult{Phase: phase, Generation: "20261215T030000Z-0123abcd", ManifestSHA256: manifestID,
			Stores: []string{notesStore}, Apps: []string{"media/notes", "tools/sync"}}, nil
	}
	h.env.backup.restore = func(ctx context.Context, in, rec string, dryRun bool, local backup.Local, remote backup.Remote) (backup.RecoveryResult, error) {
		if in != input || rec != receipt || remote != h.remote {
			t.Errorf("restore got %q %q %v", in, rec, remote)
		}
		// The original stores come from the installed configuration: the
		// real reading, never the generation.
		ids := []string{}
		for _, s := range local.Stores {
			ids = append(ids, s.ID)
			if s.ID == syncStore && (s.Path != "/srv/sync-data" || !s.External) {
				t.Errorf("local store %+v", s)
			}
		}
		if !slices.Equal(ids, []string{notesStore, syncStore}) {
			t.Errorf("local stores %v", ids)
		}
		return remote.Restore(ctx, backup.RestoreRequest{DryRun: dryRun}, nil)
	}
	return h, input, receipt
}

func TestBackupRestore(t *testing.T) {
	h, input, receipt := restoreHost(t)
	out, diag, code := runEnv(t, h.env, "backup", "restore", "--input", input, "--receipt", receipt, "--dry-run", "--json")
	r := decode(t, out)
	result, _ := r["result"].(map[string]any)
	if code != exitDone || diag != "" || r["ok"] != true || r["outcome"] != "checked" || r["dryRun"] != true || r["input"] != input ||
		r["receipt"] != receipt || r["config"] != h.folder || len(r["stores"].([]any)) != 2 || result["phase"] != "held" ||
		!strings.Contains(out, "hive backup restore --input "+input+" --receipt "+receipt+`"`) || h.remote.restores.Load() != 1 {
		t.Fatal(code, out, diag)
	}
	out, diag, code = runEnv(t, h.env, "backup", "restore", "--input", input, "--receipt", receipt, "--dry-run")
	testkit.Wants(t, "dry run", out, "CHECKED", "Nothing was changed", "20261215T030000Z-0123abcd", manifestID, "held",
		notesStore, "imported into a new, empty volume", syncStore, "restored at /srv/sync-data by your recovery", "media/notes, tools/sync",
		"fresh, empty storage only")
	if code != exitDone || diag != "" {
		t.Fatal(code, diag)
	}
	out, diag, code = runEnv(t, h.env, "backup", "restore", "--input", input, "--receipt", receipt, "--json")
	if r := decode(t, out); code != exitDone || diag != "" || r["outcome"] != "restored" || r["dryRun"] != false ||
		r["result"].(map[string]any)["phase"] != "ready" || !strings.Contains(out, "hive recovery release") {
		t.Fatal(code, out, diag)
	}
	out, _, code = runEnv(t, h.env, "backup", "restore", "--input", input, "--receipt", receipt)
	testkit.Wants(t, "restored", out, "RESTORED", "keeps every app stopped", "ready", "start only after hive recovery release", "Keep the machine isolated", "hive recovery release")
	if code != exitDone {
		t.Fatal(code)
	}

	// A failure keeps the hold and never suggests importing over data.
	h.remote.restore = func(context.Context, backup.RestoreRequest, backup.Source) (backup.RecoveryResult, error) {
		return backup.RecoveryResult{}, &client.Refused{Status: 409, Message: "media/volume/notes-db is not empty"}
	}
	out, _, code = runEnv(t, h.env, "backup", "restore", "--input", input, "--receipt", receipt, "--json")
	if r := decode(t, out); code != exitRefused || r["outcome"] != "failed" || !strings.Contains(r["error"].(string), "not empty.") ||
		!strings.Contains(out, "hive status") || strings.Contains(out, "--dry-run") || r["input"] != input {
		t.Fatal(code, out)
	}
	_, diag, code = runEnv(t, h.env, "backup", "restore", "--input", input, "--receipt", receipt, "--dry-run")
	testkit.Wants(t, "dry run refused", diag, "is not empty.", "Nothing was changed.")
	if code != exitRefused || strings.Contains(diag, "hold stays") {
		t.Fatal(code, diag)
	}
}

// Only the owner restores, directly, never root, and only through the
// service.
func TestBackupRestoreRefusals(t *testing.T) {
	h, input, receipt := restoreHost(t)
	for name, tc := range map[string]struct {
		id   identity
		root bool
		want string
	}{
		"root":       {identity{UID: 0, EUID: 0, Name: "root"}, false, "never runs as root"},
		"sudo":       {identity{UID: 1000, EUID: 1000, Name: "sam"}, true, "never runs as root"},
		"setuid":     {identity{UID: 1000, EUID: 1001, Name: "sam"}, false, "effective"},
		"other user": {identity{UID: 1001, EUID: 1001, Name: "ada"}, false, "configured owner (sam)"},
	} {
		t.Run(name, func(t *testing.T) {
			env := h.env
			env.Root = tc.root
			env.backup.identity = func() (identity, error) { return tc.id, nil }
			for _, args := range [][]string{{"backup", "restore", "--input", input, "--receipt", receipt, "--dry-run"}, {"recovery", "release"}, {"recovery", "release", "--dry-run"}} {
				out, diag, code := runEnv(t, env, append(args, "--json")...)
				if r := decode(t, out); code != exitRefused || diag != "" || r["outcome"] != "refused" || !strings.Contains(r["error"].(string), tc.want) {
					t.Fatal(args, code, out, diag)
				}
			}
		})
	}
	if h.remote.restores.Load() != 0 || h.remote.releases.Load() != 0 || h.requests.Load() != 0 {
		t.Fatal("the service was asked")
	}
	gone := h.env
	gone.Socket = filepath.Join(t.TempDir(), "absent.sock")
	for _, args := range [][]string{{"backup", "restore", "--input", input, "--receipt", receipt}, {"recovery", "release"}} {
		out, diag, code := runEnv(t, gone, append(args, "--json")...)
		if r := decode(t, out); code != exitRefused || diag != "" || r["outcome"] != "refused" || !strings.Contains(r["error"].(string), "not reachable") {
			t.Fatal(args, code, out, diag)
		}
		if _, diag, code = runEnv(t, gone, args...); code != exitRefused || !strings.Contains(diag, "setup") {
			t.Fatal(args, code, diag)
		}
	}
	// An installed configuration that a restore cannot read refuses.
	h.env.backup.stores = func(*config.Config, look.Storage) ([]backup.Store, error) {
		return nil, errors.New("media/notes mounts /srv/notes-cache without a [backup] policy")
	}
	out, _, code := runEnv(t, h.env, "backup", "restore", "--input", input, "--receipt", receipt, "--json")
	if r := decode(t, out); code != exitRefused || !strings.Contains(r["error"].(string), "Cannot list the stores") || h.remote.restores.Load() != 0 {
		t.Fatal(code, out)
	}
}

func TestRecoveryRelease(t *testing.T) {
	h := newBackupHost(t)
	h.remote.release = func(_ context.Context, dryRun bool) (backup.RecoveryResult, error) {
		if dryRun {
			t.Fatal("the release was only previewed")
		}
		return backup.RecoveryResult{Phase: "released", Generation: "20261215T030000Z-0123abcd", ManifestSHA256: manifestID, Apps: []string{"media/notes", "tools/sync"}}, nil
	}
	out, diag, code := runEnv(t, h.env, "recovery", "release", "--json")
	r := decode(t, out)
	if code != exitDone || diag != "" || r["ok"] != true || r["outcome"] != "released" || r["result"].(map[string]any)["generation"] != "20261215T030000Z-0123abcd" ||
		!strings.Contains(out, "hive status") || h.remote.releases.Load() != 1 || h.requests.Load() != 0 {
		t.Fatal(code, out, diag)
	}
	out, _, code = runEnv(t, h.env, "recovery", "release")
	testkit.Wants(t, "released", out, "RELEASED", "20261215T030000Z-0123abcd", "media/notes, tools/sync", "Keep the machine isolated", "hive check")
	if code != exitDone {
		t.Fatal(code)
	}
	h.remote.release = func(context.Context, bool) (backup.RecoveryResult, error) {
		return backup.RecoveryResult{}, &client.Refused{Status: 409, Message: "the restore is not complete: media/volume/notes-db is missing"}
	}
	out, _, code = runEnv(t, h.env, "recovery", "release", "--json")
	if r := decode(t, out); code != exitRefused || r["outcome"] != "failed" || !strings.Contains(r["error"].(string), "is missing. Check the recovery state") {
		t.Fatal(code, out)
	}
}

func TestRecoveryReleasePreview(t *testing.T) {
	h := newBackupHost(t)
	want := backup.RecoveryResult{Phase: "ready", Generation: "20261215T030000Z-0123abcd", ManifestSHA256: manifestID, Apps: []string{"media/notes"}, Mounts: []string{"notes/inbox"}}
	h.remote.release = func(_ context.Context, dryRun bool) (backup.RecoveryResult, error) {
		if !dryRun {
			t.Fatal("preview attempted to release apps")
		}
		return want, nil
	}
	out, diag, code := runEnv(t, h.env, "recovery", "release", "--dry-run", "--json")
	r := decode(t, out)
	result, _ := r["result"].(map[string]any)
	mounts, _ := result["mounts"].([]any)
	if code != exitDone || diag != "" || r["outcome"] != "checked" || r["dryRun"] != true || len(mounts) != 1 || mounts[0] != "notes/inbox" {
		t.Fatal(code, out, diag)
	}
	out, _, code = runEnv(t, h.env, "recovery", "release", "--dry-run")
	testkit.Wants(t, "preview", out, "CHECKED", "Nothing was changed", "would mount", "notes/inbox", "media/notes", "hive recovery release")
	if code != exitDone {
		t.Fatal(code)
	}
	want.Phase = "releasing"
	out, _, code = runEnv(t, h.env, "recovery", "release", "--dry-run")
	if code != exitDone || !strings.Contains(out, "may already be running") || strings.Contains(out, "remain held") {
		t.Fatal(code, out)
	}
	h.remote.release = func(context.Context, bool) (backup.RecoveryResult, error) {
		return want, errors.New("one app did not start")
	}
	out, _, code = runEnv(t, h.env, "recovery", "release", "--json")
	if r := decode(t, out); code != exitRefused || r["recoveryPhase"] != "releasing" || !strings.Contains(out, "may already be running") {
		t.Fatal(code, out)
	}
}

// The real store reading of a restore, from the fixture's installed
// configuration: an implicit cold volume and an external bind mount.
func TestRestoreReadsInstalledStores(t *testing.T) {
	h := newBackupHost(t)
	in, err := readInstalled(h.env)
	if err != nil {
		t.Fatal(err)
	}
	stores, err := backup.ConfigStores(in.model.Config, in.declared)
	if err != nil {
		t.Fatal(err)
	}
	want := []backup.Store{
		{ID: notesStore, Zone: "media", Kind: backup.StoreVolume, Name: "notes-db", Policy: backup.PolicyCold},
		{ID: syncStore, Zone: "tools", Kind: backup.StoreBind, Name: "sync/data", Path: "/srv/sync-data", Policy: backup.PolicyFiles, External: true},
	}
	if fmt.Sprint(stores) != fmt.Sprint(want) {
		t.Fatalf("%+v", stores)
	}
}

// hive setup --recovery hands the hold to the installer and says what
// comes next.
func TestSetupRecovery(t *testing.T) {
	folder := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/media/notes/notes.container": notesUnit})
	env := Env{Root: true, State: statetest.Debian(), SettingsPath: settingsFor(t, folder)}
	var got []bool
	env.Install = func(s execute.Setup, say func(string)) error {
		if s.Settings.Config != folder || s.Settings.Owner != "sam" || s.SettingsPath != env.SettingsPath {
			t.Fatalf("setup did not preserve the restored machine settings: %+v", s)
		}
		got = append(got, s.Recovery)
		return nil
	}
	out, diag, code := runEnv(t, env, "setup", "--recovery")
	testkit.Wants(t, "recovery setup", out, "Recovery is held", "hive recovery release", "hive backup restore --input GENERATION --receipt FILE --dry-run")
	if code != exitDone || diag != "" {
		t.Fatal(code, out, diag)
	}
	if out, _, code = runEnv(t, env, "setup"); code != exitDone || strings.Contains(out, "Recovery is held") {
		t.Fatal(code, out)
	}
	if !slices.Equal(got, []bool{true, false}) {
		t.Fatal(got)
	}
}
func TestConfigRevision(t *testing.T) {
	head := strings.Repeat("a", 40)
	packed := strings.Repeat("b", 40)
	write := func(t *testing.T, files map[string]string) string {
		root := t.TempDir()
		for name, content := range files {
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.MkdirAll(filepath.Join(root, "config"), 0o755); err != nil {
			t.Fatal(err)
		}
		return root
	}
	for name, tc := range map[string]struct {
		files map[string]string
		want  string
	}{
		"branch":      {map[string]string{".git/HEAD": "ref: refs/heads/main\n", ".git/refs/heads/main": head + "\n"}, head},
		"packed":      {map[string]string{".git/HEAD": "ref: refs/heads/main\n", ".git/packed-refs": "# pack-refs\n" + packed + " refs/heads/main\n"}, packed},
		"detached":    {map[string]string{".git/HEAD": head + "\n"}, head},
		"unborn":      {map[string]string{".git/HEAD": "ref: refs/heads/main\n"}, ""},
		"escape":      {map[string]string{".git/HEAD": "ref: refs/../../secret\n", "secret": head}, ""},
		"not a hash":  {map[string]string{".git/HEAD": "ref: refs/heads/main\n", ".git/refs/heads/main": "$(touch pwned)\n"}, ""},
		"worktree":    {map[string]string{".git": "gitdir: /elsewhere\n"}, ""},
		"no checkout": {map[string]string{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			root := write(t, tc.files)
			for _, folder := range []string{root, filepath.Join(root, "config")} {
				if got := configRevision(folder); got != tc.want {
					t.Fatalf("%s: %q", folder, got)
				}
			}
		})
	}
	// A linked HEAD is not followed.
	root := write(t, map[string]string{"target": head + "\n"})
	os.Mkdir(filepath.Join(root, ".git"), 0o755)
	if err := os.Symlink(filepath.Join(root, "target"), filepath.Join(root, ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	if got := configRevision(root); got != "" {
		t.Fatal(got)
	}
	// Nor is a linked folder that leaves the Git folder.
	outside := write(t, map[string]string{"heads/main": head + "\n"})
	root = write(t, map[string]string{".git/HEAD": "ref: refs/heads/main\n"})
	os.Mkdir(filepath.Join(root, ".git", "refs"), 0o755)
	if err := os.Symlink(filepath.Join(outside, "heads"), filepath.Join(root, ".git", "refs", "heads")); err != nil {
		t.Fatal(err)
	}
	if got := configRevision(root); got != "" {
		t.Fatal(got)
	}
	// A pipe in place of HEAD neither blocks nor counts.
	root = write(t, map[string]string{})
	os.Mkdir(filepath.Join(root, ".git"), 0o755)
	if err := syscall.Mkfifo(filepath.Join(root, ".git", "HEAD"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := configRevision(root); got != "" {
		t.Fatal(got)
	}
}

// A new app's named volume is backed up cold with no further file: hive
// new says so, and writes no backup script or [backup] section.
func TestNewNamesColdDefault(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/media/.gitkeep": ""})
	args := []string{"new", "--app", "notes", "--zone", "media", "--image", "registry.example/team/notes:main", "--port", "3100",
		"--volume", "/var/lib/notes", "--offline", "--config", dir, "--dry-run", "--json"}
	out, diag, code := runEnv(t, Env{SettingsPath: t.TempDir()}, args...)
	var got struct {
		Notes []string
		Files []draftFile
	}
	if code != exitDone || diag != "" || json.Unmarshal([]byte(out), &got) != nil {
		t.Fatal(code, out, diag)
	}
	if !slices.ContainsFunc(got.Notes, func(n string) bool {
		return strings.Contains(n, "Backups copy notes-notes cold by default") && strings.Contains(n, "stops the apps of zone media")
	}) {
		t.Fatal(got.Notes)
	}
	for _, f := range got.Files {
		if strings.HasSuffix(f.Path, ".sh") || strings.Contains(f.Content, "[backup]") {
			t.Fatal("hive new wrote backup configuration", f.Path)
		}
	}
	if !strings.Contains(strings.Join(strings.Fields(helpNew), " "), "Each named volume is backed up cold by default") {
		t.Fatal("hive new --help does not say it")
	}
}
