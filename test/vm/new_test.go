//go:build vm

package vm

import (
	"fmt"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

// The owner starts with a running zone, a tagged HTTP image in a registry
// and no files for that image. The test drives the installed CLI throughout.
func TestNewApp(t *testing.T) {
	chain(t,
		step{"two existing apps in the same zone", registryInstall},
		step{"preview, validate and deploy a new HTTP app", onboardHTTP},
		step{"a worker with its own readiness command", onboardWorker},
		step{"app-only and zone updates and a failed startup with rollback", updateHTTP},
	)
}

const (
	notesDir = configDir + "/zones/apps/notes"
	newNotes = "owner hive new --app notes --zone apps --image " + registryAt + "/notes:latest --port 8080 --health /version --host notes.hive.test" +
		" --volume /cache --volume-name notes-work --volume /data --volume-name notes-data --env TZ=Europe/Paris --env PAGE=40"
)

func onboardHTTP(t *testing.T, m *machine) {
	testkit.Wants(t, "running service build", m.must(t, asOwner+"owner hive version --service --json"), `"match": true`)
	// A second executable with the same Git metadata but different bytes.
	m.must(t, "cp /usr/local/bin/hive /usr/local/bin/other-hive && printf x >> /usr/local/bin/other-hive")
	if out, code := m.sh(asOwner + "owner other-hive version --service --json"); code != 1 {
		t.Fatalf("mismatch returned %d: %s", code, out)
	} else {
		testkit.Wants(t, "different executable", out, `"match": false`)
	}
	first := m.push(t, "notes", "good")
	before := m.started(t, "apps", "one")
	// The test harness normally copies the config as root. The owner
	// needs write access to this one zone for the new app.
	m.must(t, "chown owner:owner "+configDir+"/zones/apps")
	files := m.must(t, asOwner+newNotes+" --dry-run && test ! -e "+notesDir)
	testkit.Wants(t, "the proposed files", files, "PublishPort=127.0.0.1:20402:8080", "policy = automatic", "Volume=notes-work:/cache", "Volume=notes-data:/data", "Environment=TZ=Europe/Paris", "Environment=PAGE=40", "notes.hive.test", "import hive_internal", "reverse_proxy 127.0.0.1:20402")
	testkit.Wants(t, "guarded first deployment", m.must(t, asOwner+newNotes), "hive apply --app notes --require-new-volume notes-work --require-new-volume notes-data --dry-run")
	// The test CA handles .test with no external DNS. Shorten the
	// startup timeout for the deliberately broken image, keeping the
	// generated health gate and its full five seconds after readiness.
	m.must(t, asOwner+`set -e
owner sed -i 's/import hive_internal/import site/' `+notesDir+`/proxy.caddy
owner sed -i 's/^TimeoutStartSec=120$/TimeoutStartSec=20/' `+notesDir+`/notes.container
owner hive validate`)
	const fresh = "owner hive apply --app notes --require-new-volume notes-work --require-new-volume notes-data"
	plan := m.must(t, asOwner+fresh+" --dry-run")
	testkit.Wants(t, "fresh name", plan, "notes-work was absent", "notes-data was absent", "--require-new-volume notes-data")
	testkit.Wants(t, "the preview", plan, "[target]", "[shared-reload]", "notes.container", "notes.caddy", "notes.service")
	m.healthy(t, "apps", "one", "two")
	if m.started(t, "apps", "one") != before {
		t.Fatal("preview replaced an existing container")
	}
	// Podman can have retained data even if no current declaration
	// uses that name. A preview is not a reservation.
	m.must(t, "in-zone apps podman volume create --label example=old-data notes-data")
	testkit.Wants(t, "retained data", m.must(t, asOwner+"owner hive storage --app notes --live"), "unattached", "reuse old data")
	for _, opt := range []string{" --dry-run --json", " --json"} {
		out, code := m.sh(asOwner + fresh + opt + " 2>&1")
		if code != 1 {
			t.Fatalf("retained volume exit %d: %s", code, out)
		}
		testkit.Wants(t, "refused data reuse", out, "already exists", `"allowed": false`)
		wantsNot(t, "no label disclosure", out, "old-data")
	}
	m.must(t, "test -z \"$(find /etc/containers/systemd/users -name notes.container)\" && in-zone apps podman volume exists notes-data && ! in-zone apps podman volume exists notes-work")
	// Pick a new name, leaving the synthetic old volume alone.
	m.must(t, asOwner+"owner sed -i 's/^Volume=notes-data:/Volume=notes-v2:/' "+notesDir+"/notes.container")
	const rollout = "owner hive apply --app notes --require-new-volume notes-work --require-new-volume notes-v2"
	testkit.Wants(t, "updated draft", m.must(t, asOwner+rollout+" --dry-run --json"), `"newVolumes": [`, `"notes-work"`, `"notes-v2"`, `"allowed": true`)
	// A sibling edit between preview and apply must invalidate the guard.
	const sibling = configDir + "/zones/apps/one/one.container"
	m.must(t, "cp "+sibling+" /tmp/one.before && echo '# pending' >>"+sibling)
	if out, code := m.sh(asOwner + rollout + " --json"); code != 1 {
		t.Fatalf("expected refusal, got %d: %s", code, out)
	} else {
		testkit.Wants(t, "refused sibling edit", out, `"allowed": false`, `"made": 0`)
	}
	m.must(t, "cp /tmp/one.before "+sibling)
	testkit.Wants(t, "real apply result", m.must(t, asOwner+rollout+" --json"), `"outcome": "applied"`, `"checks": "passed"`, `"remaining": 0`)
	testkit.Wants(t, "second apply result", m.must(t, asOwner+"owner hive apply --all --json"), `"outcome": "unchanged"`, `"made": 0`)
	if m.started(t, "apps", "one") != before {
		t.Error("adding notes restarted one")
	}
	if uid := m.must(t, asOwner+"owner hive shell --app notes -- id -u </dev/null"); uid != "1000" {
		t.Errorf("notes runs as UID %s", uid)
	}
	m.must(t, asOwner+`owner hive shell --app notes -- sh -ec 'test "$TZ" = Europe/Paris && test "$PAGE" = 40 && test -d /cache' </dev/null`)
	const inventory = asOwner + "owner hive storage --app notes --json"
	testkit.Wants(t, "declared data", m.must(t, inventory), `"access": "rw"`, `"target": "/data"`, "/volumes/notes-v2/_data")
	m.must(t, asOwner+"owner hive shell --app notes -- sh -ec 'echo keep-me >/data/marker' </dev/null")
	if out, code := m.sh(asOwner + rollout + " --dry-run --json"); code != 1 {
		t.Fatalf("reused freshness assertion: %s", out)
	}
	testkit.Wants(t, "original data left alone", m.must(t, asOwner+"owner hive storage --zone apps --live"), "notes-data", "retained", "notes-v2", "notes-work", "matching")
	testkit.Wants(t, "zone status", m.must(t, asOwner+"owner hive status --zone apps --json"), `"zone": "apps"`, `"name": "notes"`)
	testkit.Wants(t, "zone readiness", m.must(t, asOwner+"owner hive wait --zone apps --timeout 15s --json"), `"matched": true`)
	testkit.Wants(t, "zone diagnosis", m.must(t, asOwner+"owner hive diagnose --zone apps --json"), `"app": "notes"`, `"routeState": "skipped"`)
	testkit.Wants(t, "zone releases", m.must(t, asOwner+"owner hive release status --zone apps --json"), `"app": "notes"`, `"app": "one"`)
	testkit.Wants(t, "successful host checks", m.must(t, asOwner+"owner hive check --failures --json"), `"failed": 0`, `"checks": []`)
	m.healthy(t, "apps", "notes", "one", "two")
	notesVersion(t, m, first)
	testkit.Wants(t, "structured restart", m.must(t, asOwner+"owner hive restart --app notes --json"), `"outcome": "restarted"`, `"state": "running"`, `"health": "healthy"`)
	testkit.Wants(t, "structured app update", m.must(t, asOwner+"owner hive release update --app notes --json"), `"outcome": "up_to_date"`, `"app": "notes"`)
}

func notesVersion(t *testing.T, m *machine, want string) {
	t.Helper()
	if got := m.https(t, "notes.hive.test", "/version"); got != want+" [200]" {
		t.Errorf("notes returned %q, want build %s over HTTPS", got, want)
	}
}

func updateHTTP(t *testing.T, m *machine) {
	m.clearOfTick(t, 90)
	untouched := m.started(t, "apps", "two")
	testkit.Wants(t, "initial history", m.must(t, asOwner+"owner hive history --app notes --json"), `"entries": []`)
	other := m.push(t, "one", "good")
	latest := m.push(t, "notes", "good")
	a := ask{who: "owner", app: "notes"}
	got := m.round(a)[0]
	m.told(t, "new builds of notes and one", a, got, 0, updatedWords)
	if other == m.must(t, "echo "+buildOf("one")) {
		t.Fatal("updating notes also promoted one")
	}
	guardCmd(t, m, "owner hive release update --zone apps", 0, updatedOne)
	m.runs(t, "after zone update", "one", other)
	m.healthy(t, "apps", "jobs", "notes", "one", "two")
	notesVersion(t, m, latest)

	revision := fmt.Sprintf("%040s", latest)
	wait := asOwner + "owner hive wait --app notes --json --timeout 8s --revision "
	testkit.Wants(t, "waiting for the live build", m.must(t, wait+revision), revision, `"matched": true`)
	bad := m.push(t, "notes", "broken")
	since := m.now(t)
	a.who = "asker"
	m.told(t, "broken build of notes", a, m.round(a)[0], 1, rolledBackWords)
	m.startsOf(t, "failed startup and recovery", since, "notes", rolledBack)
	m.healthy(t, "apps", "jobs", "notes", "one", "two")
	notesVersion(t, m, latest)
	if out, status := m.sh(wait + fmt.Sprintf("%040s", bad)); status != 1 {
		t.Errorf("wait for rolled back revision returned %d: %s", status, out)
	} else {
		testkit.Wants(t, "waiting after rollback", out, revision, `"matched": false`)
	}
	m.must(t, "journalctl --sync; systemctl restart hive.service")
	history := m.must(t, asOwner+"owner hive history --app notes --json")
	testkit.Wants(t, "retained across service restart", history, `"outcome": "updated"`, `"outcome": "rolled_back"`, revision)
	testkit.Wants(t, "sibling update", m.must(t, asOwner+"owner hive history --app one -n1"), "updated")
	testkit.Wants(t, "zone update history", m.must(t, asOwner+"owner hive history --zone apps --json"), `"app": "one"`, `"app": "notes"`, `"outcome": "rolled_back"`)
	testkit.Wants(t, "unchanged sibling", m.must(t, asOwner+"owner hive history --app two --json"), `"entries": []`)
	if value := m.must(t, asOwner+"owner hive shell --app notes -- cat /data/marker </dev/null"); value != "keep-me" {
		t.Fatalf("marker after update and rollback: %q", value)
	}
	if m.started(t, "apps", "two") != untouched {
		t.Error("two restarted without a new image")
	}
}

func onboardWorker(t *testing.T, m *machine) {
	build := m.push(t, "jobs", "worker")
	m.must(t, asOwner+"owner hive new --app jobs --zone apps --image "+registryAt+"/jobs:latest --health-command 'test -s /state/ready' --volume /state --volume-name jobs-state")
	testkit.Wants(t, "chosen worker volume", m.must(t, asOwner+"owner hive storage --app jobs --json"), "/volumes/jobs-state/_data")
	m.must(t, asOwner+"owner hive apply --app jobs")
	m.must(t, asOwner+"owner hive wait --app jobs --revision "+fmt.Sprintf("%040s", build)+" --timeout 8s")
	testkit.Wants(t, "worker readiness", m.must(t, asOwner+"owner hive shell --app jobs -- cat /state/ready </dev/null"), "ready")
}
