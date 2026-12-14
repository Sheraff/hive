package cli

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
)

// backupHost is a disposable config folder, its settings and a fake
// read-only service. Nothing on the machine is read or changed.
type backupHost struct {
	env      Env
	folder   string
	requests atomic.Int32
	builds   atomic.Int32
}

func newBackupHost(t *testing.T) *backupHost {
	t.Helper()
	h := &backupHost{folder: testkit.Config(t, map[string]string{
		"Caddyfile":                         "import sites/*.caddy\n",
		"zones/media/notes/notes.container": "[Container]\nImage=x/notes:main\nVolume=notes-db:/db\n",
		// Out of every scope below but notes', yet its storage is live.
		"zones/tools/sync/sync.container": "[Container]\nImage=x/sync:main\nVolume=/srv/sync-data:/data\n",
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
		prepare: func(context.Context, backup.Plan, string, func() error) (backup.Result, error) {
			t.Error("prepare ran")
			return backup.Result{}, errors.New("unexpected")
		},
		verify: func(context.Context, string) (backup.Result, error) {
			t.Error("verify ran")
			return backup.Result{}, errors.New("unexpected")
		},
	}
	return h
}

// plan builds a ready plan with one export job, then lets the test change it.
func (h *backupHost) plan(change func(*backup.Plan)) func(*config.Config, look.Storage, look.LiveStorage, look.Status, backup.Scope) backup.Plan {
	return func(cfg *config.Config, declared look.Storage, live look.LiveStorage, status look.Status, scope backup.Scope) backup.Plan {
		h.builds.Add(1)
		if cfg == nil || len(declared.Mounts) != 2 || !live.Complete || len(live.Zones) != 1 || status.Config != h.folder {
			panic("planner got incomplete inputs")
		}
		var volume string
		for _, m := range declared.Mounts {
			if m.App == "notes" {
				volume = m.Path
			}
		}
		p := backup.Plan{Scope: scope, ConfigSHA256: strings.Repeat("c", 64),
			Apps:   []backup.App{{Zone: "media", Name: "notes", ImageID: "sha256:" + strings.Repeat("1", 64)}},
			Mounts: []backup.Mount{{Zone: "media", App: "notes", Kind: "named", Key: "notes-db", Name: "notes-db", Path: volume, Target: "/db", Access: "rw", Policy: backup.PolicyScript}},
			Jobs:   []backup.Job{{Zone: "media", App: "notes", Apps: []string{"notes"}, Keys: []string{"notes:notes-db"}, Prepare: []byte("#!/bin/sh\nexit 0\n"), PrepareSHA256: strings.Repeat("d", 64)}},
		}
		change(&p)
		return p
	}
}

func decode(t *testing.T, out string) map[string]any {
	t.Helper()
	var r map[string]any
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("%v: %q", err, out)
	}
	return r
}

func TestBackupUsage(t *testing.T) {
	for _, line := range []string{
		"backup absent", "backup plan extra", "backup plan --app a --zone b", "backup plan --all --app a",
		"backup plan --config dir", "backup plan --offline", "backup plan --output dir",
		"backup prepare --app a", "backup prepare --output dir", "backup prepare --all --zone z --output dir",
		"backup prepare --app a --output", "backup prepare --app a --output dir --dry-run",
		"backup verify", "backup verify --input dir --app a", "backup verify --input",
		"backup",
	} {
		args := strings.Fields(line)
		out, diag, code := runEnv(t, Env{}, args...)
		if line != "backup" && (code != exitUsage || out != "" || !strings.Contains(diag, "--help")) {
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
}

func TestBackupPlan(t *testing.T) {
	h := newBackupHost(t)
	out, diag, code := runEnv(t, h.env, "backup", "plan", "--app", "notes", "--json")
	r := decode(t, out)
	if code != exitDone || diag != "" || r["ok"] != true || r["outcome"] != "planned" || r["configSHA256"] != strings.Repeat("c", 64) ||
		r["config"] != h.folder || r["scope"].(map[string]any)["app"] != "notes" || len(r["problems"].([]any)) != 0 ||
		strings.Contains(out, "exit 0") || !strings.Contains(out, "hive backup prepare --app notes --output DIR") {
		t.Fatal(code, out, diag)
	}
	out, diag, code = runEnv(t, h.env, "backup", "plan")
	testkit.Wants(t, "plan text", out, "READY", "whole host", "media/notes", "notes-db", "script", "app backup.sh", "hive backup prepare --all --output DIR")
	if code != exitDone || diag != "" {
		t.Fatal(code, diag)
	}

	h.env.backup.build = h.plan(func(p *backup.Plan) { p.Problems = []string{"media/notes mounts notes-db without a [backup] policy."} })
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

	// Files only, and a volume the zone keeps: nothing runs, the plan
	// says so, and never claims the files are copied.
	h.env.backup.build = h.plan(func(p *backup.Plan) {
		p.Jobs = nil
		p.Mounts[0].Policy = backup.PolicyFiles
		p.Mounts = append(p.Mounts, backup.Mount{Zone: "media", Kind: "named", Key: "old-db", Name: "old-db", Access: "none", Policy: backup.PolicyFiles})
	})
	out, diag, code = runEnv(t, h.env, "backup", "plan", "--zone", "media")
	testkit.Wants(t, "files-only plan", out, "READY", "metadata only", "old-db (retained, mounted by no app)", "never the data of files policies", "hive backup prepare --zone media --output DIR")
	if code != exitDone || diag != "" || strings.Contains(out, "media/ ") || strings.Contains(out, "app backup.sh") {
		t.Fatal(code, out, diag)
	}
	out, _, _ = runEnv(t, h.env, "backup", "plan", "--zone", "media", "--json")
	if r := decode(t, out); len(r["jobs"].([]any)) != 0 || !strings.Contains(out, "No data is copied") {
		t.Fatal(out)
	}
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
			out, diag, code := runEnv(t, env, append([]string{"backup", "prepare", "--app", "notes", "--json"}, args...)...)
			r := decode(t, out)
			if code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "refused" || !strings.Contains(r["error"].(string), tc.want) {
				t.Fatal(code, out, diag)
			}
			if tc.root || tc.id.UID != tc.id.EUID || tc.id.UID == 0 {
				if h.requests.Load() != before {
					t.Fatal("asked the service before checking who runs the scripts")
				}
			}
		})
	}
	// A symbolic link must not smuggle the output into the config.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(h.folder, link); err != nil {
		t.Fatal(err)
	}
	if out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", filepath.Join(link, "out"), "--json"); code != exitRefused || !strings.Contains(out, "config folder") {
		t.Fatal(code, out)
	}
	// The app's own storage is live input, not an output.
	var volume string
	h.env.backup.build = h.plan(func(p *backup.Plan) { volume = p.Mounts[0].Path })
	runEnv(t, h.env, "backup", "plan", "--json")
	if out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", filepath.Join(volume, "x"), "--json"); code != exitRefused || !strings.Contains(out, "storage of media/notes") {
		t.Fatal(code, out)
	}
	// So is another app's, out of the scope: its plan has no mount there.
	h.env.backup.build = h.plan(func(*backup.Plan) {})
	if out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", "/srv/sync-data/exports", "--json"); code != exitRefused || !strings.Contains(out, "storage of tools/sync") {
		t.Fatal(code, out)
	}
	// A refused plan runs nothing and lists its problems.
	h.env.backup.build = h.plan(func(p *backup.Plan) { p.Problems = []string{"pending release"} })
	out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output, "--json")
	if r := decode(t, out); code != exitRefused || r["outcome"] != "refused" || len(r["problems"].([]any)) != 1 {
		t.Fatal(code, out)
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

// A scope without backup.sh still records its plan, images and storage:
// the runner writes the manifest only, and the CLI never says otherwise.
func TestBackupPrepareMetadataOnly(t *testing.T) {
	h := newBackupHost(t)
	output := filepath.Join(t.TempDir(), "exports")
	h.env.backup.build = h.plan(func(p *backup.Plan) { p.Jobs, p.Mounts[0].Policy = nil, backup.PolicyFiles })
	h.env.backup.prepare = func(_ context.Context, p backup.Plan, out string, recheck func() error) (backup.Result, error) {
		if len(p.Jobs) != 0 || len(p.Mounts) != 1 {
			t.Errorf("runner got %+v", p)
		}
		if err := recheck(); err != nil {
			return backup.Result{}, err
		}
		return backup.Result{Directory: filepath.Join(out, "generation"), Files: 0, Exports: []backup.Export{}}, nil
	}
	out, diag, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output, "--json")
	if r := decode(t, out); code != exitDone || diag != "" || r["outcome"] != "prepared" || r["metadataOnly"] != true {
		t.Fatal(code, out, diag)
	}
	out, diag, code = runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output)
	testkit.Wants(t, "metadata only", out, "PREPARED", "Manifest only", "no data was exported", "exports", "Pin this folder", "not in it")
	if code != exitDone || !strings.Contains(diag, "manifest only") || strings.Contains(diag, "export job") {
		t.Fatal(code, diag)
	}
}

// SIGTERM, from systemd or a scheduler, and SIGHUP stop a running
// prepare like Ctrl-C: nothing is published.
func TestBackupPrepareStopsOnSignals(t *testing.T) {
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		t.Run(sig.String(), func(t *testing.T) {
			h := newBackupHost(t)
			h.env.backup.prepare = func(ctx context.Context, _ backup.Plan, _ string, recheck func() error) (backup.Result, error) {
				syscall.Kill(os.Getpid(), sig)
				select {
				case <-ctx.Done():
				case <-time.After(10 * time.Second):
					t.Error("the signal did not stop prepare")
				}
				return backup.Result{}, recheck()
			}
			out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", filepath.Join(t.TempDir(), "x"), "--json")
			if r := decode(t, out); code != exitRefused || r["outcome"] != "interrupted" {
				t.Fatal(code, out)
			}
		})
	}
}

func TestBackupPrepareRecheck(t *testing.T) {
	h := newBackupHost(t)
	output := filepath.Join(t.TempDir(), "exports")
	var got error
	head := strings.Repeat("e", 40)
	gitDir := filepath.Join(filepath.Dir(h.folder), ".git")
	if err := os.MkdirAll(gitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte(head+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.env.backup.prepare = func(ctx context.Context, p backup.Plan, out string, recheck func() error) (backup.Result, error) {
		if p.ConfigRevision != head {
			t.Errorf("the manifest's plan lacks the Git revision: %q", p.ConfigRevision)
		}
		if out != output || len(p.Jobs) != 1 || p.Jobs[0].Prepare == nil {
			t.Errorf("runner got %q %+v", out, p)
		}
		if got = recheck(); got != nil {
			return backup.Result{}, got
		}
		return backup.Result{Directory: filepath.Join(out, "generation"), Files: 2, Bytes: 10}, nil
	}

	out, diag, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output, "--json")
	r := decode(t, out)
	if code != exitDone || diag != "" || got != nil || r["ok"] != true || r["outcome"] != "prepared" ||
		r["result"].(map[string]any)["directory"] != filepath.Join(output, "generation") || h.builds.Load() != 2 ||
		r["configRevision"] != head || r["metadataOnly"] != false {
		t.Fatal(code, out, diag, got)
	}
	out, _, _ = runEnv(t, h.env, "backup", "plan", "--app", "notes", "--json")
	if r := decode(t, out); r["configRevision"] != head {
		t.Fatal(out)
	}
	out, diag, code = runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output)
	testkit.Wants(t, "prepared", out, "PREPARED", "generation", "hive backup verify --input")
	if code != exitDone || !strings.Contains(diag, "1 export job") {
		t.Fatal(code, diag)
	}

	for name, second := range map[string]func(*backup.Plan){
		"replaced container": func(p *backup.Plan) { p.Apps[0].ImageID = "sha256:" + strings.Repeat("2", 64) },
		"new problem":        func(p *backup.Plan) { p.Problems = []string{"release pending"} },
		"changed script":     func(p *backup.Plan) { p.Jobs[0].Prepare = []byte("#!/bin/sh\nexit 1\n") },
		"planner panics":     func(p *backup.Plan) { panic("boom") },
	} {
		t.Run(name, func(t *testing.T) {
			calls := 0
			first := h.plan(func(*backup.Plan) {})
			then := h.plan(second)
			h.env.backup.build = func(c *config.Config, d look.Storage, l look.LiveStorage, s look.Status, sc backup.Scope) backup.Plan {
				if calls++; calls == 1 {
					return first(c, d, l, s, sc)
				}
				return then(c, d, l, s, sc)
			}
			out, diag, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output, "--json")
			if r := decode(t, out); code != exitRefused || diag != "" || got == nil || r["ok"] != false || r["outcome"] != "failed" || r["result"] != nil {
				t.Fatal(code, out, diag, got)
			}
		})
	}

	// Cancellation before publication fails closed and says so.
	h.env.backup.build = h.plan(func(*backup.Plan) {})
	ctx, cancel := context.WithCancel(context.Background())
	h.env.backup.prepare = func(_ context.Context, _ backup.Plan, _ string, recheck func() error) (backup.Result, error) {
		cancel()
		return backup.Result{}, recheck()
	}
	h.env.backup.ctx = ctx
	out, _, code = runEnv(t, h.env, "backup", "prepare", "--zone", "media", "--output", output, "--json")
	if r := decode(t, out); code != exitRefused || r["outcome"] != "interrupted" || !strings.Contains(r["error"].(string), "Interrupted") {
		t.Fatal(code, out)
	}
}

func TestBackupVerify(t *testing.T) {
	input := t.TempDir()
	env := Env{SettingsPath: filepath.Join(t.TempDir(), "absent")}
	exports := []backup.Export{{Zone: "media", App: "notes", Directory: "data/media/notes", Files: 3, Bytes: 42}}
	env.backup.verify = func(_ context.Context, in string) (backup.Result, error) {
		switch in {
		case input:
			return backup.Result{Directory: filepath.Join(in, "generation"), Files: 3, Bytes: 42, Exports: exports, Scope: backup.Scope{App: "notes"}}, nil
		case filepath.Join(input, "generation"):
			return backup.Result{Directory: in, Exports: []backup.Export{}}, nil
		}
		return backup.Result{}, errors.New("wrong input")
	}
	out, diag, code := runEnv(t, env, "backup", "verify", "--input", input, "--json")
	r := decode(t, out)
	if code != exitDone || diag != "" || r["ok"] != true || r["outcome"] != "verified" || r["input"] != input || r["viaLatest"] != true || r["result"].(map[string]any)["files"] != 3.0 {
		t.Fatal(code, out, diag)
	}
	out, _, code = runEnv(t, env, "backup", "verify", "--input", input)
	testkit.Wants(t, "verified through LATEST", out, "VERIFIED", "generation", "selected by", "LATEST", "app notes",
		"every exported file under data/", "Other generations", "Not checked: data under files policies", "not tampering")
	if code != exitDone {
		t.Fatal(code)
	}
	// A generation given directly, holding no export.
	out, _, code = runEnv(t, env, "backup", "verify", "--input", filepath.Join(input, "generation"))
	testkit.Wants(t, "verified metadata", out, "VERIFIED", "holds no export", "Not checked")
	if code != exitDone || strings.Contains(out, "selected by") || strings.Contains(out, "Other generations") {
		t.Fatal(code, out)
	}
	env.backup.verify = func(context.Context, string) (backup.Result, error) {
		return backup.Result{}, errors.New("data/media/notes/db.sql: checksum mismatch")
	}
	out, diag, code = runEnv(t, env, "backup", "verify", "--input", input, "--json")
	if r := decode(t, out); code != exitRefused || diag != "" || r["ok"] != false || r["outcome"] != "failed" || !strings.Contains(r["error"].(string), "mismatch") {
		t.Fatal(code, out, diag)
	}
	if _, diag, code = runEnv(t, env, "backup", "verify", "--input", input); code != exitRefused || !strings.Contains(diag, "mismatch") {
		t.Fatal(code, diag)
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

// The real runner, on a disposable output, with a synthetic export. Only
// the planner is replaced: its inputs here are a fake service.
func TestBackupPrepareWithRunner(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("export scripts never run as root")
	}
	h := newBackupHost(t)
	h.env.backup.prepare, h.env.backup.verify = nil, nil
	script := []byte("#!/bin/sh\nprintf 'synthetic\\n' > \"$HIVE_BACKUP_DIR/dump.sql\"\n")
	sum := sha256.Sum256(script)
	ready := func(p *backup.Plan) { p.Jobs[0].Prepare, p.Jobs[0].PrepareSHA256 = script, hex.EncodeToString(sum[:]) }
	h.env.backup.build = h.plan(ready)
	output := filepath.Join(t.TempDir(), "exports")

	out, diag, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output, "--json")
	r := decode(t, out)
	if code != exitDone || diag != "" || r["outcome"] != "prepared" {
		t.Fatal(code, out, diag)
	}
	generation := r["result"].(map[string]any)["directory"].(string)
	if filepath.Dir(generation) != output || strings.Contains(out, "synthetic") {
		t.Fatal(out)
	}
	for _, input := range []string{output, generation} {
		out, diag, code = runEnv(t, h.env, "backup", "verify", "--input", input, "--json")
		if r := decode(t, out); code != exitDone || diag != "" || r["result"].(map[string]any)["directory"] != generation {
			t.Fatal(input, code, out, diag)
		}
	}

	// A container replaced while the export ran: nothing new is published.
	calls := 0
	h.env.backup.build = func(c *config.Config, d look.Storage, l look.LiveStorage, s look.Status, sc backup.Scope) backup.Plan {
		calls++
		return h.plan(func(p *backup.Plan) {
			ready(p)
			if calls > 1 {
				p.Apps[0].ImageID = "sha256:" + strings.Repeat("2", 64)
			}
		})(c, d, l, s, sc)
	}
	out, _, code = runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output, "--json")
	if r := decode(t, out); code != exitRefused || r["outcome"] != "failed" || r["directory"] != nil {
		t.Fatal(code, out)
	}
	entries, err := os.ReadDir(output)
	if err != nil {
		t.Fatal(err)
	}
	generations := 0
	for _, e := range entries {
		if e.IsDir() {
			generations++
		}
	}
	out, _, _ = runEnv(t, h.env, "backup", "verify", "--input", output, "--json")
	if generations != 1 || decode(t, out)["result"].(map[string]any)["directory"] != generation {
		t.Fatalf("%d generations, latest %s", generations, out)
	}
}

// verify --config compares a config folder with the digest a generation
// records, on a machine with no service, no settings and no Hive install.
// It reads the folder and runs nothing from it.
func TestBackupVerifyConfig(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "ran")
	script := "#!/bin/sh\ntouch " + marker + "\n"
	files := map[string]string{
		"Caddyfile":                         "import sites/*.caddy\n",
		"zones/media/notes/notes.container": "[Container]\nImage=x/notes:main\nVolume=notes-db:/db\n",
		"zones/media/notes/hive.conf":       "[backup]\nnotes-db = script\n",
		"zones/media/notes/backup.sh":       script,
		"zones/media/notes/verify.sh":       script,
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
		return backup.Result{Directory: generation, ConfigSHA256: recorded, Exports: []backup.Export{}}, nil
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
	if !strings.Contains(out, "checksums match.") || strings.Contains(out, "config folder") {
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
	outside := filepath.Join(t.TempDir(), "outside.sh")
	write(outside, script)
	for name, tc := range map[string]struct {
		change  func(dir string)
		outcome string
		want    string
	}{
		"edited script": {func(dir string) { write(filepath.Join(dir, "zones/media/notes/backup.sh"), script+"# changed\n") }, "mismatch", "differs from the one this generation recorded"},
		"edited verify": {func(dir string) { write(filepath.Join(dir, "zones/media/notes/verify.sh"), script+"true\n") }, "mismatch", "differs"},
		"removed script": {func(dir string) {
			os.Remove(filepath.Join(dir, "zones/media/notes/verify.sh"))
		}, "mismatch", "differs"},
		"edited container": {func(dir string) {
			write(filepath.Join(dir, "zones/media/notes/notes.container"), "[Container]\nImage=x/notes:v2\nVolume=notes-db:/db\n")
		}, "mismatch", "differs"},
		"edited policy": {func(dir string) {
			write(filepath.Join(dir, "zones/media/notes/hive.conf"), "[backup]\nnotes-db = files\n")
		}, "mismatch", "differs"},
		"added app": {func(dir string) {
			os.MkdirAll(filepath.Join(dir, "zones/media/extra"), 0o755)
			write(filepath.Join(dir, "zones/media/extra/extra.container"), "[Container]\nImage=x/extra:main\n")
		}, "mismatch", "differs"},
		"linked script": {func(dir string) {
			path := filepath.Join(dir, "zones/media/notes/backup.sh")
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
			[]string{"is complete, but LATEST", "Earlier generations are kept.", "Inspect what this failed run left", "not a successful backup", "hive backup verify --input " + generation},
			[]string{"Nothing was published", "point your tool", "Copy"}},
		"full disk": {"", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC},
			[]string{"no space left", "is full or over quota", "Free space there or choose another --output", "Nothing was published.", "Earlier generations are kept."}, nil},
		"full disk wrapped": {"", fmt.Errorf("main/notes backup.sh: %w", fmt.Errorf("writing export: %w", &os.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC})),
			[]string{"main/notes backup.sh: writing export", "no space left", "is full or over quota", "Nothing was published."}, nil},
		"quota": {"", fmt.Errorf("cannot make output folder %s: %w", output, &os.PathError{Op: "mkdir", Path: output, Err: syscall.EDQUOT}),
			[]string{"quota exceeded", "is full or over quota", "Free space there or choose another --output"}, nil},
		"words without the error": {"", errors.New("notes/backup.sh exited with status 1: no space left on device"),
			[]string{"no space left on device", "Nothing was published."}, []string{"is full or over quota"}},
		"other system error": {"", &os.PathError{Op: "write", Path: "x", Err: syscall.EIO},
			[]string{"input/output error", "Earlier generations are kept."}, []string{"is full or over quota"}},
		"recheck": {"", errors.New("the plan changed before publication, nothing was published: Configuration, images, containers or storage changed while the exports ran."),
			[]string{"The plan changed", "Earlier generations are kept."}, []string{"Nothing was published."}},
	} {
		t.Run(name, func(t *testing.T) {
			h.env.backup.prepare = func(context.Context, backup.Plan, string, func() error) (backup.Result, error) {
				return backup.Result{Directory: tc.dir}, tc.err
			}
			out, _, code := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output, "--json")
			r := decode(t, out)
			if code != exitRefused || r["outcome"] != "failed" || r["directory"] != nil && r["directory"] != tc.dir {
				t.Fatal(code, out)
			}
			_, diag, _ := runEnv(t, h.env, "backup", "prepare", "--app", "notes", "--output", output)
			testkit.Wants(t, name, diag, tc.wants...)
			for _, not := range append(tc.not, "..", ". .") {
				if strings.Contains(diag, not) {
					t.Fatalf("%q in %s", not, diag)
				}
			}
		})
	}
	for in, want := range map[string]string{"backup failed.. ": "Backup failed.", "main/notes backup.sh: exit status 1": "main/notes backup.sh: exit status 1.", "zone main backup.sh is empty": "Zone main backup.sh is empty."} {
		if got := sentence(in); got != want {
			t.Fatalf("sentence(%q) = %q, want %q", in, got, want)
		}
	}
}
