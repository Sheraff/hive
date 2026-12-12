//go:build vm

package vm

import (
	"strings"
	"testing"
)

const (
	adoptionUnit   = "zones/apps/one/one.container"
	adoptionRecord = "/var/lib/hive/recovery/apps.one.json"
	adoptionConf   = "zones/apps/one/hive.conf"
	guardedConf    = "[updates]\npolicy=automatic\n"
)

func TestGuardedPinAdoption(t *testing.T) {
	chain(t, step{"cached tag, active digest, registry offline and interrupted apply", func(t *testing.T, m *machine) {
		first, _ := registryMachine(t, m, realStay)
		m.clearOfTick(t, 110)
		const source = registryAt + "/one:latest"
		before := m.started(t, "apps", "two")
		original := registryApp("one", portOne, 18, realStay)
		pinned := m.must(t, "registry build one good && podman push --quiet --digestfile /tmp/one.digest "+registryAt+"/one:built "+source)
		pin := registryAt + "/one@" + m.must(t, "cat /tmp/one.digest")
		m.put(t, adoptionUnit, strings.Replace(strings.Replace(original, source, pin, 1), "AutoUpdate=registry\n", "", 1))
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		m.runs(t, "on an immutable pin", "one", pinned)
		cached := m.must(t, "in-zone apps podman image inspect --format '{{index .Labels \"build\"}}' "+source)
		if cached != first {
			t.Fatalf("test needs a stale cached tag, got %q, want %q", cached, first)
		}
		future := m.push(t, "one", "good")
		t.Logf("Cached tag %s, pinned live build %s, registry now %s.", cached, pinned, future)
		m.must(t, "systemctl stop hive-test-registry.service")
		m.put(t, adoptionUnit, managedRegistryApp("one", portOne, 18))
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one --dry-run", 0, "one.container")
		m.must(t, "test ! -e "+adoptionRecord+" && ! in-zone apps podman image exists localhost/hive-recovery/one:verified")
		// A bind mount on the old unit blocks the installer's atomic
		// replacement immediately after the baseline is saved.
		const block = "/etc/containers/systemd/users/2004/one.container"
		m.must(t, "mount --bind "+block+" "+block)
		guardCmd(t, m, "owner hive apply --app one", 1, "device or resource busy")
		m.must(t, "grep -q '\"held\":true' "+adoptionRecord+" && cp "+adoptionRecord+" /tmp/pin.seed")
		m.runs(t, "failed cutover with a seeded pin", "one", pinned)
		m.must(t, "umount "+block)
		// Image migration succeeds offline. The final connectivity checks
		// correctly report that the registry's TCP port is unavailable.
		guardCmd(t, m, "owner hive apply --app one", 1, "Made 3 changes. The machine matches the config.", "tcp/"+registryAt+"/443: refused", "2 FAILED")
		m.must(t, "cmp /tmp/pin.seed "+adoptionRecord)
		m.runs(t, "guarded after offline migration", "one", pinned)
		guardCmd(t, m, "owner hive release status --app one --json", 0, pin, `"held": true`)
		m.must(t, "systemctl start hive-test-registry.service")
		guardCmd(t, m, "owner hive apply --app one", 0, "Nothing to change.", "checks, all hold")
		guardCmd(t, m, "systemctl start hive-update.service", 0)
		m.runs(t, "guarded after the registry returned", "one", pinned)
		guardCmd(t, m, "owner hive release resume --app one", 0, "RESUMED")
		guardCmd(t, m, "owner hive release update --app one --json", 0, `"outcome": "updated"`)
		m.runs(t, "after deliberate resume", "one", future)
		if before != m.started(t, "apps", "two") {
			t.Fatal("sibling restarted")
		}
	}})
}

func TestGuardedTagAdoption(t *testing.T) {
	chain(t, step{"active tag differs from local cache and registry", func(t *testing.T, m *machine) {
		first, _ := registryMachine(t, m, realStay)
		m.clearOfTick(t, 75)
		second := m.push(t, "one", "good")
		m.must(t, "in-zone apps podman pull --quiet "+registryAt+"/one:latest && systemctl stop hive-test-registry.service")
		m.runs(t, "tag moved in the store", "one", first)
		m.put(t, adoptionUnit, managedRegistryApp("one", portOne, 18))
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		// Image migration succeeds offline. The final connectivity checks
		// correctly report that the registry's TCP port is unavailable.
		guardCmd(t, m, "owner hive apply --app one", 1, "Made 3 changes. The machine matches the config.", "tcp/"+registryAt+"/443: refused", "2 FAILED")
		m.runs(t, "after offline guarded adoption", "one", first)
		guardCmd(t, m, "owner hive release status --app one --json", 0, `"held": false`)
		m.must(t, "systemctl start hive-test-registry.service")
		guardCmd(t, m, "owner hive release update --app one --json", 0, `"outcome": "updated"`)
		m.runs(t, "after registry came back", "one", second)
	}})
}

func TestGuardedFirstFailure(t *testing.T) {
	chain(t, step{"fresh install refuses a stale cache and a failed bootstrap", func(t *testing.T, m *machine) {
		registryMachine(t, m, realStay)
		m.clearOfTick(t, 105)
		const source = registryAt + "/notes:latest"
		const record = "/var/lib/hive/recovery/apps.notes.json"
		first := m.push(t, "notes", "good")
		m.must(t, "in-zone apps podman pull --quiet "+source)
		broken := m.push(t, "notes", "broken")
		t.Logf("A stale healthy image %s is cached. The registry tag is now broken build %s.", first, broken)
		m.must(t, "systemctl stop hive-test-registry.service")
		unit := strings.Replace(managedRegistryApp("notes", 20402, 18), "Restart=on-failure", "Restart=no", 1)
		m.put(t, "zones/apps/notes/notes.container", unit)
		m.put(t, "zones/apps/notes/hive.conf", guardedConf)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app notes", 1, "FAILED", "hive status --app notes", "hive logs --app notes -n 50")
		m.must(t, "test ! -e "+record+" && ! in-zone apps podman image exists localhost/hive-recovery/notes:boot")
		m.must(t, "systemctl start hive-test-registry.service")
		guardCmd(t, m, "owner hive apply --app notes --json", 1, "FAILED", "\"failures\": [", "\"app\": \"notes\"", "\"zone\": \"apps\"")
		guardCmd(t, m, "owner hive release status --app notes --json", 0, `"pending"`, `"rejected"`)
		guardCmd(t, m, "owner hive release restore --app notes", 1, "no verified release to restore")
		if got := m.must(t, "in-zone apps podman image inspect --format '{{index .Labels \"build\"}}' localhost/hive-recovery/notes:boot"); got != broken {
			t.Fatal(got)
		}
		fixed := m.push(t, "notes", "good")
		guardCmd(t, m, "owner hive release replace --app notes --json", 0, `"outcome": "updated"`)
		guardCmd(t, m, "owner hive apply --app notes", 0, "checks, all hold")
		guardCmd(t, m, "owner hive release status --app notes", 0, "Verified")
		m.must(t, "systemctl stop hive-test-registry.service")
		guardCmd(t, m, "owner hive restart --app notes --json", 0, `"outcome": "restarted"`)
		if got := m.must(t, "echo "+buildOf("notes")); got != fixed {
			t.Fatal(got)
		}
	}})
}

func TestGuardedAdoptionRefusals(t *testing.T) {
	chain(t, step{"refuse a new repository and a stopped native unit", func(t *testing.T, m *machine) {
		first, _ := registryMachine(t, m, realStay)
		m.clearOfTick(t, 65)
		before := m.started(t, "apps", "one")
		const installed = "/etc/containers/systemd/users/2004/one.container"
		m.must(t, "cp "+installed+" /tmp/one.native")
		original := managedRegistryApp("one", portOne, 18)
		m.put(t, adoptionUnit, strings.Replace(original, "/one:latest", "/other:latest", 1))
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 1, "Change the image separately")
		if before != m.started(t, "apps", "one") {
			t.Fatal("a refused migration restarted the live app")
		}
		m.runs(t, "after refused repository change", "one", first)
		m.put(t, adoptionUnit, managedRegistryApp("one", portOne, 18))
		m.sendConfig(t)
		m.must(t, "in-zone apps systemctl --user stop one.service")
		guardCmd(t, m, "owner hive apply --app one", 1, "cannot adopt its running image")
		m.must(t, "cmp /tmp/one.native "+installed+" && test ! -e "+adoptionRecord)
		m.must(t, "in-zone apps systemctl --user start one.service")
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		m.runs(t, "after resolving the stopped native service", "one", first)
	}})
}
