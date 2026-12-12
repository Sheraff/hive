//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"
)

// A successful health gate cannot detect every regression. Reintroducing
// a bad build after a deliberate rollback can be a silent deployment.
func TestGuardedExitToNative(t *testing.T) {
	chain(t, step{"opt in", guardedInstall}, step{"retire after a manual rollback and return to native updates", func(t *testing.T, m *machine) {
		exerciseNativeReturn(t, m, false)
	}})
}

func TestGuardedExitAfterRejection(t *testing.T) {
	chain(t, step{"opt in", guardedInstall}, step{"retire after a failed startup and return to native updates", func(t *testing.T, m *machine) {
		exerciseNativeReturn(t, m, true)
	}})
}

func exerciseNativeReturn(t *testing.T, m *machine, broken bool) {
	m.clearOfTick(t, 200)
	const source = registryAt + "/one:latest"
	before := m.started(t, "apps", "two")
	initial := m.must(t, "echo "+buildOf("one"))
	kind := "good"
	if broken {
		kind = "broken"
	}
	bad := m.push(t, "one", kind)
	if broken {
		guardCmd(t, m, "owner hive release update --zone apps --json", 1, `"outcome": "rolled_back"`)
	} else {
		guardCmd(t, m, "owner hive release update --app one --json", 0, `"outcome": "updated"`)
		m.runs(t, "the new build passed health", "one", bad)
		guardCmd(t, m, "owner hive release rollback --app one --json", 0, `"held": true`)
	}
	m.runs(t, "back on the first image", "one", initial)
	var saved struct{ Pin string }
	data := guardCmd(t, m, "owner hive release hold --app one --json", 0, `"held": true`)
	if json.Unmarshal([]byte(data), &saved) != nil || !strings.HasPrefix(saved.Pin, registryAt+"/one@sha256:") {
		t.Fatal(data)
	}
	fixed := m.push(t, "one", "good")
	original := registryApp("one", portOne, 18, realStay)
	m.drop(t, adoptionConf)
	pin := strings.Replace(strings.Replace(original, source, saved.Pin, 1), "AutoUpdate=registry\n", "", 1)
	if !broken {
		m.put(t, adoptionUnit, strings.Replace(original, source, registryAt+"/different:latest", 1))
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one --dry-run", 1, "retained managed release", saved.Pin)
	}
	m.put(t, adoptionUnit, pin)
	m.sendConfig(t)
	guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
	m.runs(t, "verified digest pin", "one", initial)
	guardCmd(t, m, "owner hive release retire --app one --json", 0, `"outcome": "retired"`)
	local := m.must(t, "in-zone apps podman image inspect --format '{{index .Labels \"build\"}}' "+source+" 2>/dev/null || echo absent")
	t.Logf("verified=%s rolled away from=%s published fix=%s local mutable tag after retirement=%s", initial, bad, fixed, local)
	m.put(t, adoptionUnit, original)
	m.sendConfig(t)
	guardCmd(t, m, "owner hive apply --app one --dry-run", 1, "Pull=always", source)
	guardCmd(t, m, "owner hive apply --app one", 1, "Pull=always", source)
	m.runs(t, "refused implicit tag reuse", "one", initial)
	if !broken {
		// A deliberate return to managed mode adopts the live pin on hold.
		m.put(t, adoptionUnit, managedRegistryApp("one", portOne, 18))
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		state := guardCmd(t, m, "owner hive release status --app one --json", 0, saved.Pin, `"held": true`)
		if strings.Contains(state, `"previous"`) || strings.Contains(state, `"rejected"`) {
			t.Fatal("inherited retired state", state)
		}
		guardCmd(t, m, "owner hive release update --zone apps", 0, pausedOne)
		m.runs(t, "adopted pin stays held", "one", initial)
		m.drop(t, adoptionConf)
		m.put(t, adoptionUnit, pin)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		guardCmd(t, m, "owner hive release retire --app one --json", 0, `"outcome": "retired"`)
		m.drop(t, "zones/apps/one")
		m.put(t, "zones/apps/renamed/renamed.container", strings.Replace(registryApp("renamed", portOne, 18, realStay), "/renamed:latest", "/one:latest", 1))
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --all --dry-run", 1, "renamed", "Pull=always", source)
		m.drop(t, "zones/apps/renamed")
		m.put(t, adoptionUnit, original)
		m.sendConfig(t)
	}
	stage := strings.Replace(original, "AutoUpdate=registry", "Pull=always", 1)
	if !broken {
		// Crash immediately after installing the refresh file, before restart.
		m.must(t, "cat >/etc/containers/systemd/users/2004/one.container <<'UNIT'\n"+stage+"UNIT")
		guardCmd(t, m, "owner hive apply --app one --dry-run", 1, "refresh is installed", "--app one --refresh")
		guardCmd(t, m, "owner hive apply --app one", 1, "refresh is installed")
		m.runs(t, "interrupted refresh", "one", initial)
	}
	m.put(t, adoptionUnit, stage)
	m.sendConfig(t)
	request := "owner hive apply --app one"
	if !broken {
		request += " --refresh"
		guardCmd(t, m, request+" --dry-run", 0, "restart one.service")
	}
	guardCmd(t, m, request, 0, "checks, all hold")
	m.runs(t, "explicit refresh", "one", fixed)
	m.put(t, adoptionUnit, original)
	m.sendConfig(t)
	guardCmd(t, m, "owner hive apply --app one --dry-run", 0, "one.container")
	guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
	m.runs(t, "native restart after refresh", "one", fixed)
	if !broken {
		// An archive which cannot be read must still allow existing native
		// apps to be diagnosed, repaired or pinned.
		m.must(t, "chmod 0600 "+adoptionRecord+".retired")
		guardCmd(t, m, "owner hive apply --app one --dry-run", 0)
		m.must(t, "chmod 0640 "+adoptionRecord+".retired")
		// A changed source is a new history even with the same app name.
		alternate := m.push(t, "different", "good")
		const replacement = registryAt + "/different:latest"
		m.put(t, adoptionUnit, strings.Replace(original, source, replacement, 1))
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		m.runs(t, "same app, different repository", "one", alternate)
		m.put(t, adoptionUnit, strings.Replace(managedRegistryApp("one", portOne, 18), source, replacement, 1))
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		state := guardCmd(t, m, "owner hive release status --app one --json", 0, replacement, `"held": false`)
		if strings.Contains(state, `"previous"`) || strings.Contains(state, `"rejected"`) {
			t.Fatal("inherited the retired source history", state)
		}
		guardCmd(t, m, "owner hive release rollback --app one", 1, "no previous verified release")
		m.runs(t, "new source cannot restore old history", "one", alternate)
	}
	if before != m.started(t, "apps", "two") {
		t.Fatal("sibling restarted")
	}
}

func TestGuardedZoneReuse(t *testing.T) {
	chain(t, step{"opt in", guardedInstall}, step{"remove and recreate, then reuse the account number", func(t *testing.T, m *machine) {
		m.clearOfTick(t, 150)
		first := m.must(t, "echo "+buildOf("one"))
		guardCmd(t, m, "owner hive release hold --app one --json", 0, `"held": true`)
		next := m.push(t, "one", "good")
		m.must(t, `set -e
cp -p `+adoptionRecord+` /tmp/saved-release
sed -i 's/"uid":2004/"uid":2005/' `+adoptionRecord)
		guardCmd(t, m, "owner hive apply --all --dry-run", 1, "recovery record")
		guardCmd(t, m, "owner hive release update --app one --json", 1, `"ok": false`)
		m.runs(t, "malformed record refusal", "one", first)
		m.must(t, "cp -p /tmp/saved-release "+adoptionRecord)
		m.drop(t, "zones/apps/one")
		m.sendConfig(t)
		applyGuarded(t, m)
		m.must(t, "cmp /tmp/saved-release "+adoptionRecord)
		renamed := strings.Replace(registryApp("renamed", portOne, 18, realStay), "/renamed:latest", "/one", 1)
		m.put(t, "zones/apps/renamed/renamed.container", renamed)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --all --dry-run", 1, "renamed", "Pull=always")
		m.drop(t, "zones/apps/renamed")
		m.put(t, adoptionUnit, managedRegistryApp("one", portOne, 18))
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		applyGuarded(t, m)
		m.runs(t, "removed and restored guarded app", "one", first)
		guardCmd(t, m, "owner hive release status --app one --json", 0, `"held": true`)
		m.drop(t, "zones/apps")
		m.sendConfig(t)
		guardCmd(t, m, "owner hive prune --zone apps", 0, "Deleted the zone apps")
		m.must(t, "test ! -e "+adoptionRecord)
		for _, z := range []string{"replacement", "apps"} {
			m.put(t, "zones/"+z+"/one/one.container", managedRegistryApp("one", portOne, 18))
			m.put(t, "zones/"+z+"/one/hive.conf", guardedConf)
			m.sendConfig(t)
			guardCmd(t, m, "owner hive apply --all", 0, "checks, all hold")
			guardCmd(t, m, "owner hive release status --app one --json", 0, `"zone": "`+z+`"`, `"uid": 2004`, `"held": false`)
			if got := m.must(t, "curl -fsS http://127.0.0.1:20400/version"); got != next {
				t.Fatal(got, next)
			}
			if z == "replacement" {
				m.drop(t, "zones/"+z)
				m.sendConfig(t)
				guardCmd(t, m, "owner hive prune --zone "+z, 0, "Deleted the zone "+z)
				m.must(t, "test ! -e /var/lib/hive/recovery/replacement.one.json")
			}
		}
	}})
}
