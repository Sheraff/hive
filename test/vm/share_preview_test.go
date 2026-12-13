//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestSharePreview(t *testing.T) {
	chain(t, step{"existing apps", func(t *testing.T, m *machine) {
		m.edit(t, "zones/alpha/web/web.container", func(s string) string { return strings.Replace(s, "[Container]\n", "[Container]\nUser=1000:1000\n", 1) })
		installed(t, m)
	}}, step{"preview then install the owner's read-only view", sharePreview})
}

func sharePreview(t *testing.T, m *machine) {
	before := m.started(t, "alpha", "api")
	const source = "/home/owner/Photos"
	const cmd = "owner hive share --app web " + source + " --config " + configDir + " --at /photos --json"
	out := m.must(t, asOwner+"test ! -e "+source+" && "+cmd+" --dry-run")
	t.Log(out)
	var result struct{ Edits []config.ShareEdit }
	if err := json.Unmarshal([]byte(out), &result); err != nil || len(result.Edits) != 3 {
		t.Fatal(err, out)
	}
	// Write the two files as the owner. The helper has no source
	// directory to inspect or mount at this point.
	m.must(t, "chown -R owner:owner "+configDir+"/zones/alpha/web")
	testkit.Wants(t, "draft additions", m.must(t, asOwner+cmd), `"outcome": "written"`, "hive apply --share web/photos --dry-run")
	if out, code := m.sh(asOwner + "owner hive apply --all --dry-run"); code != 1 || !strings.Contains(out, "no such folder") {
		t.Fatalf("missing source was not refused: %s", out)
	}
	m.as(t, "owner", "umask 077; mkdir Photos; echo original > Photos/sample")
	out = m.must(t, asOwner+"owner hive storage --app web --json")
	testkit.Wants(t, "declared access", out, `"viewAccess": "ro"`, `"access": "ro"`)
	out, code := m.sh(asOwner + "owner hive apply --app web --dry-run")
	if code != 1 {
		t.Fatalf("app-only scope should refuse the mount change, got %d: %s", code, out)
	}
	testkit.Wants(t, "host mount is outside web's scope", out, "[outside]", "web/photos")
	t.Log(out)
	const scoped = "owner hive apply --share web/photos"
	plan := m.must(t, asOwner+scoped+" --dry-run")
	testkit.Wants(t, "explicit permission for one read-only view", plan, "[target]", "[shared-reload]", "web/photos", "read-only")
	wantsNot(t, "only this new view", plan, "[outside]")
	const sibling = configDir + "/zones/alpha/api/api.container"
	m.must(t, "cp "+sibling+" /tmp/copied-api && echo '# other change' >>"+sibling)
	if out, code := m.sh(asOwner + scoped + " --json"); code != 1 || !strings.Contains(out, `"made": 0`) {
		t.Fatalf("changed sibling: %s", out)
	}
	m.must(t, "cp /tmp/copied-api "+sibling+" && test ! -e /var/lib/hive/folders/web/photos")
	const file = configDir + "/zones/alpha/web/web.container"
	m.must(t, "cp "+file+" /tmp/copied-web && sed -i 's|:/photos:ro|:/photos:rw|' "+file)
	if out, code := m.sh(asOwner + scoped + " --json"); code != 1 || !strings.Contains(out, "read-only view") || !strings.Contains(out, `"made": 0`) {
		t.Fatalf("writable replacement: %s", out)
	}
	m.must(t, "cp /tmp/copied-web "+file+" && test ! -e /var/lib/hive/folders/web/photos")
	testkit.Wants(t, "scoped install", m.must(t, asOwner+scoped+" --json"), `"outcome": "applied"`, `"checks": "passed"`)
	testkit.Wants(t, "repeat", m.must(t, asOwner+scoped+" --dry-run"), "Nothing to change.")
	if got := m.inApp(t, "alpha/web", "cat /photos/sample"); got != "original" {
		t.Fatalf("read %q", got)
	}
	denied := m.refusedInApp(t, "alpha/web", "touch /photos/new")
	testkit.Wants(t, "read-only mount", denied, "Read-only file system")
	t.Log("container write:", denied)
	m.as(t, "owner", "test ! -e Photos/new && test $(cat Photos/sample) = original")
	if before != m.started(t, "alpha", "api") {
		t.Fatal("sibling restarted")
	}
}

// A new private application needs both the read-only collection and
// independent storage before its first start. Publish the site last.
func TestPrivateShareRollout(t *testing.T) {
	chain(t, step{"prepared private zone", readingZone},
		step{"storage before publication", privateShareRollout},
		step{"new zone with a writable folder", writableZone})
}

// The zone notes and the existing app apps/notes deliberately share a name.
// Reuse the image and private ingress already prepared by privateShareRollout.
func writableZone(t *testing.T, m *machine) {
	before := m.started(t, "apps", "notes")
	m.must(t, "chown owner:owner "+configDir+"/zones")
	m.as(t, "owner", "umask 077; mkdir Vault; echo original > Vault/input")
	const create = "owner hive new --app mirror --zone notes --zone-network --image " + registryAt + "/notes:latest --port 8080 --health /version --host mirror.home.example.com --private"
	const share = "owner hive share --app mirror /home/owner/Vault --at /vault --writable"
	const rollout = "owner hive apply --zone notes"
	guardCmd(t, m, create, 0, "hive apply --zone notes --dry-run")
	guardCmd(t, m, share+" --dry-run", 0, "No files changed.", ":/vault:rw")
	guardCmd(t, m, share, 0, "hive apply --zone notes --dry-run")
	m.must(t, asOwner+"owner hive validate")
	guardCmd(t, m, rollout+" --dry-run", 0, "create the user hive-notes", "zone.network", "mirror/vault", "mirror.caddy", "[shared-reload]")

	// Recheck the guard on the real request before creating even the user.
	const other = notesDir + "/notes.container"
	m.must(t, "cp "+other+" /tmp/other.unit && echo '# pending' >>"+other)
	guardCmd(t, m, rollout+" --json", 1, `"code": "outside_target"`, `"made": 0`)
	m.must(t, "! id hive-notes && test ! -e /var/lib/hive/folders/mirror/vault && cp /tmp/other.unit "+other)
	guardCmd(t, m, rollout+" --dry-run --json", 0, `"scope": "zone"`, `"target": "notes"`, `"allowed": true`)
	guardCmd(t, m, rollout+" --json", 0, `"outcome": "applied"`, `"checks": "passed"`)
	guardCmd(t, m, rollout+" --dry-run", 0, "Nothing to change.")
	m.must(t, asOwner+`owner hive shell --app mirror -- sh -ec 'test "$(cat /vault/input)" = original && echo received >/vault/output' </dev/null`)
	m.as(t, "owner", `test "$(cat Vault/output)" = received && test "$(stat -c %U:%G Vault/output)" = owner:owner`)
	m.must(t, asOwner+"owner hive diagnose --app mirror --path /version")
	if before != m.started(t, "apps", "notes") {
		t.Fatal("creating the zone notes restarted apps/notes")
	}
}

func privateShareRollout(t *testing.T, m *machine) {
	first := m.push(t, "notes", "good")
	before := m.started(t, "apps", "one")
	m.must(t, "chown owner:owner "+appsDir)
	m.as(t, "owner", "umask 077; mkdir 'Field Notes'; echo original > 'Field Notes/sample'")
	const host = "notes.home.example.com"
	m.must(t, asOwner+strings.Replace(newNotes, "notes.hive.test", host, 1)+" --private")
	testkit.Wants(t, "two stages", m.must(t, asOwner+"owner hive share --app notes '/home/owner/Field Notes' --at /library"), "hive apply --share notes/library --dry-run", "--require-new-volume", "separately")
	const both = "owner hive apply --share notes/library --require-new-volume notes-data"
	// Neither guard permits a combined first start and a new site.
	for _, cmd := range []string{both, "owner hive apply --app notes --require-new-volume notes-data"} {
		guardCmd(t, m, cmd+" --dry-run", 1, "[outside]")
		guardCmd(t, m, cmd+" --json", 1, "\"made\": 0")
	}
	const site = notesDir + "/proxy.caddy"
	const saved = "/tmp/pending-notes.caddy"
	m.must(t, "mv "+site+" "+saved)
	guardCmd(t, m, both+" --dry-run --json", 0, "\"volumeApp\": \"notes\"", "\"allowed\": true")
	m.must(t, "in-zone apps podman volume create notes-data")
	guardCmd(t, m, both+" --json", 1, "already exists", "\"made\": 0")
	m.must(t, asOwner+"test ! -e /var/lib/hive/folders/notes/library && owner sed -i 's/^Volume=notes-data:/Volume=notes-fresh:/' "+notesDir+"/notes.container")
	const fresh = "owner hive apply --share notes/library --require-new-volume notes-fresh"
	guardCmd(t, m, fresh+" --dry-run", 0, "notes-fresh was absent")
	guardCmd(t, m, fresh+" --json", 0, "\"checks\": \"passed\"")
	if got := m.inApp(t, "apps/notes", "cat /library/sample"); got != "original" {
		t.Fatalf("read %q", got)
	}
	m.refusedInApp(t, "apps/notes", "touch /library/test")
	m.must(t, asOwner+"owner hive shell --app notes -- sh -ec 'echo ok >/data/persist' </dev/null")
	started := m.started(t, "apps", "notes")
	m.must(t, "mv "+saved+" "+site)
	const publish = "owner hive apply --app notes"
	guardCmd(t, m, publish+" --dry-run", 0, "notes.caddy", "[shared-reload]")
	m.must(t, asOwner+publish)
	if got := m.must(t, "curl -fsS --max-time 5 --resolve "+host+":443:100.64.0.2 https://"+host+"/version"); got != first {
		t.Fatalf("private route returned %q, want %q", got, first)
	}
	if out, code := m.sh("curl -sS --max-time 5 --http1.1 --resolve " + host + ":443:127.0.0.1 https://" + host + "/version"); code != 52 {
		t.Fatalf("outside private address: %d %s", code, out)
	}
	if m.inApp(t, "apps/notes", "cat /data/persist") != "ok" || started != m.started(t, "apps", "notes") || before != m.started(t, "apps", "one") {
		t.Fatal("data changed or app restarted during site activation")
	}
}
