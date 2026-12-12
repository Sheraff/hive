package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

func TestUpdateOnlyPreview(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                           "import sites/*.caddy\n",
		"zones/apps/peer/peer.container":      "[Container]\nImage=registry.example/peer:main\nAutoUpdate=registry\n",
		"zones/notes/worker/worker.container": "[Container]\nImage=registry.example/worker:main\n",
		"zones/apps/notes/hive.conf":          "[updates]\npolicy=automatic\n",
		"zones/apps/notes/notes.container": `[Container]
ContainerName=notes
Image=registry.example/notes:main
HealthCmd=wget -q -O /dev/null http://127.0.0.1:8080/version
[Service]
Restart=on-failure
TimeoutStartSec=120
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5
`,
	})
	for _, args := range [][]string{{"notes"}, {"--only"}, {"--app", "notes", "--only"}, {"--app", "notes", "--config", dir}, {"--only", "notes", "peer"}, {"notes", "--only=1"}, {"notes", "--only", "--only"}, {"notes", "--only", "--config", dir}} {
		if _, _, code := runEnv(t, Env{}, append([]string{"release", "update"}, args...)...); code != exitUsage {
			t.Errorf("%v returned %d", args, code)
		}
	}
	preview := func(app string, want int, flags ...string) string {
		t.Helper()
		args := append([]string{"release", "update", "--app", app, "--dry-run", "--offline", "--config", dir}, flags...)
		out, msg, code := runEnv(t, Env{}, args...)
		if code != want {
			t.Fatalf("%v: %d %q %q", args, code, out, msg)
		}
		return out
	}
	if got := preview("notes", 0); strings.Contains(got, "peer") || !strings.Contains(got, "PREVIEW   apps/notes   Owner trial") {
		t.Fatal(got)
	}
	out := preview("notes", 0, "--json")
	var doc struct {
		Only, Offline, OK          bool
		App, Zone, Intent, Outcome string
		Zones                      []updateZone
	}
	if json.Unmarshal([]byte(out), &doc) != nil || !doc.Only || !doc.Offline || !doc.OK || doc.Outcome != "preview" ||
		doc.Intent != "owner_trial" || doc.App != "notes" || doc.Zone != "apps" ||
		len(doc.Zones) != 1 || len(doc.Zones[0].Apps) != 1 || doc.Zones[0].Apps[0] != (updateMember{true, "notes", "automatic"}) {
		t.Fatal(out)
	}
	out, msg, code := runEnv(t, Env{}, "release", "update", "--zone", "notes", "--dry-run", "--offline", "--config", dir, "--json")
	if code != 0 || msg != "" || !strings.Contains(out, `"intent": "automatic_check"`) || !strings.Contains(out, "worker") || strings.Contains(out, "peer") {
		t.Fatal(code, out, msg)
	}
	out = preview("absent", 1, "--json")
	testkit.Wants(t, "missing app", out, `"changed": false`, `"outcome": "refused"`, `"scope": "app"`, "hive list --offline --config "+draftArgument(dir))
	if got := preview("peer", 1, "--json"); !strings.Contains(got, `"outcome": "refused"`) {
		t.Fatal(got)
	}
}

func TestUpdateOnlyNeverFallsBack(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hive.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var count atomic.Int32
	old := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := count.Add(1)
		if r.Method != "POST" || r.URL.RequestURI() != "/v2/update/app?app=notes" {
			t.Errorf("unexpected request %s %s", r.Method, r.URL)
		}
		switch n {
		case 1:
			http.NotFound(w, r)
		case 2:
			w.Write([]byte(`{"app":"peer","ok":true,"outcome":"updated"}`))
		case 3:
			w.Write([]byte(`{"app":"notes","ok":true,"outcome":"rolled_back"}`))
		default:
			w.Write([]byte(`{"incomplete":`))
		}
	})}
	go old.Serve(ln)
	defer old.Close()
	for _, args := range [][]string{{}, {"notes", "peer"}, {"--app", "notes", "--zone", "apps"}} {
		_, msg, code := runEnv(t, Env{Socket: socket}, append([]string{"release", "update"}, args...)...)
		if count.Load() != 0 || code != exitUsage || !strings.Contains(msg, "hive release update") {
			t.Fatalf("%v: %d %q", args, code, msg)
		}
	}
	for i, want := range []string{"No zone fallback", `"outcome": "unknown"`, `"outcome": "unknown"`, `"outcome": "unknown"`} {
		out, msg, code := runEnv(t, Env{Socket: socket}, "release", "update", "--app", "notes", "--json")
		if count.Load() != int32(i+1) || code != exitRefused || !strings.Contains(out, want) || !strings.Contains(out, `"ok": false`) {
			t.Fatalf("%d: %s %s", code, out, msg)
		}
	}
}

func TestLostRecoveryAnswer(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hive.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var count atomic.Int32
	service := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch count.Add(1) {
		case 1:
			w.Write([]byte(`{"app":"notes","outcome":"reverted","ok":true`))
		case 2:
			http.Error(w, "unavailable", http.StatusBadGateway)
		case 3:
			w.Write([]byte(`{"app":"notes","outcome":"held","ok":true}`))
		case 4:
			w.Write([]byte(`{"app":"peer","outcome":"retired","ok":true}`))
		default:
			w.Write([]byte(`{"app":"notes","outcome":"resumed","ok":true}`))
		}
	})}
	go service.Serve(ln)
	defer service.Close()
	for i, args := range [][]string{{"release", "rollback", "--app", "notes"}, {"release", "hold", "--app", "notes"}, {"release", "resume", "--app", "notes"}, {"release", "retire", "--app", "notes"}, {"release", "retry", "--app", "notes"}} {
		out, diag, code := runEnv(t, Env{Socket: socket}, append(args, "--json")...)
		if code != exitRefused || count.Load() != int32(i+1) || !strings.Contains(out, `"outcome": "unknown"`) || !strings.Contains(out, "hive status --app notes") || !strings.Contains(out, "hive release status --app notes") || !strings.Contains(out, "hive history --app notes") || strings.Contains(out, `"changed"`) {
			t.Fatalf("%v: %s %s", args, out, diag)
		}
	}
}

func TestZoneUpdateDoesNotFallBack(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hive.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	var count atomic.Int32
	old := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		if r.Method != "POST" || (r.URL.Path != "/v2/update/zone" && r.URL.Path != "/v2/update/zone/result" && r.URL.Path != "/v2/update/all" && r.URL.Path != "/v2/update/all/result") {
			t.Errorf("unexpected fallback %s %s", r.Method, r.URL)
		}
		http.NotFound(w, r)
	})}
	go old.Serve(ln)
	defer old.Close()
	for i, args := range [][]string{{"--zone", "shared"}, {"--zone", "shared", "--json"}, {"--all"}, {"--all", "--json"}} {
		out, diag, code := runEnv(t, Env{Socket: socket}, append([]string{"release", "update"}, args...)...)
		if code != exitRefused || count.Load() != int32(i+1) || !strings.Contains(out+diag, "404") {
			t.Error(args, code, out, diag)
		}
	}
}

func TestRollbackTargetNeverFallsBack(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hive.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	target := "sha256:" + strings.Repeat("a", 64)
	var calls atomic.Int32
	old := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.Method != "POST" || r.URL.Path != "/v2/recovery" || len(q) != 3 || q.Get("app") != "notes" || q.Get("action") != "rollback-to" || q.Get("digest") != target {
			t.Errorf("wrong request %s %s", r.Method, r.URL)
		}
		calls.Add(1)
		http.Error(w, "unknown action", http.StatusBadRequest)
	})}
	go old.Serve(ln)
	defer old.Close()
	for _, args := range [][]string{{"release", "rollback", "--app", "notes", "--release-digest", "bad"}, {"release", "rollback", "--app", "notes", "--release-digest", target, "--release-digest", target}, {"release", "retry", "--app", "notes", "--release-digest", "partial"}, {"release", "rollback", "--app", "notes", "--digest", target}} {
		if _, _, code := runEnv(t, Env{Socket: socket}, args...); code != exitUsage || calls.Load() != 0 {
			t.Fatal(args, code, calls.Load())
		}
	}
	out, msg, code := runEnv(t, Env{Socket: socket}, "release", "rollback", "--app", "notes", "--release-digest", target, "--json")
	if code != exitRefused || !strings.Contains(out, "refused") || calls.Load() != 1 {
		t.Fatal(out, msg, code, calls.Load())
	}
}
