//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestGuardedRecovery(t *testing.T) {
	chain(t, step{"opt in one existing app", guardedInstall},
		step{"promote then roll back without the registry", guardedRollback},
		step{"skip a broken digest until the owner retries it", guardedReject})
}

func managedRegistryApp(name string, port, limit int) string {
	return strings.ReplaceAll(registryApp(name, port, limit, realStay), "AutoUpdate=registry\n", "")
}

func guardedInstall(t *testing.T, m *machine) {
	one, two := registryMachine(t, m, realStay)
	m.put(t, "zones/apps/one/hive.conf", "[updates]\npolicy = automatic\n")
	m.put(t, "zones/apps/one/one.container", managedRegistryApp("one", portOne, 18))
	m.sendConfig(t)
	guardCmd(t, m, "owner hive release update --app one", 1, "installed unit is missing or differs")
	// Inject a stopped apply after writing the unit and before reloading
	// systemd. The still-running registry container must not bypass a hold.
	const installed = "/etc/containers/systemd/users/2004/one.container"
	draft := config.App{Zone: "apps", Name: "one", Image: registryAt + "/one:latest", Policy: "automatic", Container: []byte(managedRegistryApp("one", portOne, 18))}
	m.must(t, "cp "+installed+" /tmp/one.native && cat >"+installed+" <<'UNIT'\n"+string(draft.InstalledContainer())+"UNIT")
	guardCmd(t, m, "owner hive release update --app one", 1, "no verified release")
	m.must(t, "cat /tmp/one.native >"+installed)
	applyGuarded(t, m)
	m.runs(t, "after enabling guarded updates", "one", one)
	m.runs(t, "after enabling guarded updates", "two", two)
	inspect := m.must(t, "in-zone apps podman container inspect --format '{{.State.Running}} {{.Image}} {{.ImageName}}' one")
	testkit.Wants(t, "initial local selector", inspect, "true ", "localhost/hive-recovery/one:boot")
	t.Log(inspect)
	native := m.must(t, "in-zone apps podman auto-update --dry-run --format json")
	if strings.Contains(native, "one.service") || !strings.Contains(native, "two.service") {
		t.Fatal(native)
	}
	t.Log("Podman manages only the ordinary sibling.")
}

func guardCmd(t *testing.T, m *machine, cmd string, want int, words ...string) string {
	t.Helper()
	out, code := m.sh(asOwner + cmd + " 2>&1")
	if code != want {
		t.Fatalf("%s exited %d, want %d\n%s\n%s", cmd, code, want, out, m.must(t, "journalctl --no-pager -o cat _SYSTEMD_USER_UNIT=one.service -n 18; in-zone apps podman images; journalctl -u hive.service -n 12 --no-pager"))
	}
	testkit.Wants(t, cmd, out, words...)
	t.Logf("%s -> %d\n%s", cmd, code, out)
	return out
}

func guardedRollback(t *testing.T, m *machine) {
	m.clearOfTick(t, 75)
	first, second := m.must(t, "echo "+buildOf("one")), m.push(t, "one", "good")
	guardCmd(t, m, "owner hive release update --app one", 0, "UPDATED")
	m.runs(t, "after a successful promotion", "one", second)
	guardCmd(t, m, "owner hive release status --app one --json", 0, `"held": false`, `"previous":`)
	sibling := m.started(t, "apps", "two")
	m.must(t, "systemctl stop hive-test-registry.service")
	var target struct{ PreviousDigest string }
	saved := m.must(t, asOwner+"owner hive release status --app one --json")
	if json.Unmarshal([]byte(saved), &target) != nil || target.PreviousDigest == "" {
		t.Fatal(saved)
	}
	guarded := "owner hive release rollback --app one --release-digest "
	guardCmd(t, m, guarded+"sha256:"+strings.Repeat("a", 64), 1, "differs from the saved previous digest")
	m.runs(t, "stale target", "one", second)
	guardCmd(t, m, guarded+target.PreviousDigest+" --json", 0, "\"held\": true", "\"ok\": true")
	after := m.started(t, "apps", "one")
	guardCmd(t, m, guarded+target.PreviousDigest, 0, "CURRENT", "requested image again. No restart.")
	if m.started(t, "apps", "one") != after {
		t.Fatal("replay restarted the restored app")
	}
	m.runs(t, "offline rollback", "one", first)
	guardCmd(t, m, "owner hive status --app one", 0, "Automatic updates on hold", "hive release status --app one")
	guardCmd(t, m, "owner hive release status --app one", 0, "Previous   sha256:", "Verified   sha256:")
	guardCmd(t, m, "owner hive diagnose --app one --json", 0, `"verifiedDigest": "sha256:`, `"held": true`)
	if m.started(t, "apps", "two") != sibling {
		t.Fatal("manual rollback restarted the sibling")
	}
	m.must(t, "systemctl start hive-test-registry.service")
	m.push(t, "two", "good")
	stable := m.started(t, "apps", "one")
	guardCmd(t, m, "systemctl start hive-update.service", 0)
	got := guardCmd(t, m, "in-zone hooks podman exec asker /hive release update --signal --app one --json", 1, `"outcome": "held"`)
	var brief map[string]any
	if json.Unmarshal([]byte(got), &brief) != nil || len(brief) != 3 || brief["ok"] != false || brief["app"] != "one" {
		t.Fatal(got)
	}
	guardCmd(t, m, "in-zone hooks podman exec asker /hive release hold --app one --json", 1, "refused")
	if m.started(t, "apps", "one") != stable {
		t.Fatal("timer restarted the held app")
	}
	if m.started(t, "apps", "two") != sibling {
		t.Fatal("timer updated an unconverted app")
	}
	guardCmd(t, m, "owner hive release rollback --app one", 1, "previous release was rejected")
	guardCmd(t, m, "owner hive release resume --app one", 0, "RESUMED")
	guardCmd(t, m, "systemctl start hive-update.service", 0)
	if m.started(t, "apps", "one") != stable {
		t.Fatal("resume redeployed the rejected release")
	}
	guardCmd(t, m, "owner hive release hold --app one", 0, "HELD")
	m.push(t, "one", "good") // a newer release must not change the meaning of retry
	m.must(t, "systemctl stop hive-test-registry.service")
	guardCmd(t, m, "owner hive release retry --app one --json", 0, `"held": true`)
	m.runs(t, "after offline retry", "one", second)
	m.must(t, "systemctl start hive-test-registry.service")
	guardCmd(t, m, "owner hive release resume --app one", 0, "RESUMED")
}

func guardedReject(t *testing.T, m *machine) {
	m.clearOfTick(t, 120)
	verified := m.must(t, "echo "+buildOf("one"))
	const inspect = "in-zone apps podman image inspect --format '{{.Id}}' "
	older := m.must(t, inspect+"localhost/hive-recovery/one:previous")
	latest := m.must(t, inspect+"localhost/hive-recovery/one:verified")
	m.push(t, "one", "broken")
	guardCmd(t, m, "owner hive release update --zone apps", 1, restoredOne)
	m.runs(t, "after startup failure", "one", verified)
	guardCmd(t, m, "owner hive diagnose --app one", 0, "Hive skips one rejected image.")
	stable := m.started(t, "apps", "one")
	guardCmd(t, m, "systemctl start hive-update.service", 0)
	guardCmd(t, m, "in-zone hooks podman exec asker /hive release update --signal --app one --json", 1, `"outcome": "rejected"`)
	if m.started(t, "apps", "one") != stable {
		t.Fatal("repeated a rejected build")
	}
	guardCmd(t, m, "owner hive release retry --app one --json", 1, `"outcome": "failed"`, `"pending":`, `"held": true`)
	m.must(t, "sleep 3; ! in-zone apps systemctl --user is-active --quiet one.service")
	guardCmd(t, m, "owner hive restart --app one", 1, "hive release status")
	guardCmd(t, m, "owner hive release restore --app one", 0, "RESTORED")
	m.runs(t, "explicit restore", "one", verified)
	fixed := m.push(t, "one", "good")
	guardCmd(t, m, "owner hive release update --app one --json", 0, `"held": true`, `"outcome": "updated"`)
	m.runs(t, "fixed image", "one", fixed)
	if got := m.must(t, inspect+"localhost/hive-recovery/one:previous"); got != latest {
		t.Fatal(got, latest)
	}
	m.must(t, "in-zone apps podman image prune -f")
	if _, status := m.sh("in-zone apps podman image exists " + older); status != 1 {
		t.Fatal("earlier image was not released")
	}
	m.must(t, "in-zone apps podman image exists "+latest)

}

// No fault-injection interface is compiled into Hive. Kill the real
// service after the new image starts but before its health gate passes.
func TestGuardedInterruption(t *testing.T) {
	chain(t, step{"opt in an ordinary app", guardedInstall},
		step{"service death during promotion, then a timer check", func(t *testing.T, m *machine) { guardedFault(t, m, false) }},
		step{"service death during promotion, then a reboot", func(t *testing.T, m *machine) { guardedFault(t, m, true) }})
}

func guardedFault(t *testing.T, m *machine, boot bool) {
	m.clearOfTick(t, 65)
	const file = "/var/lib/hive/recovery/apps.one.json"
	old := m.must(t, "echo "+buildOf("one"))
	next := m.push(t, "one", "broken")
	// Observe the actual candidate, not merely the pending record. The
	// app has to pass its standard five-second gate to be committed.
	out := m.must(t, asOwner+`
owner hive release update --app one >/tmp/owner-update 2>&1 &
waiter=$!
for i in $(seq 1 200); do
    if grep -q '"pending"' `+file+` 2>/dev/null && [[ "`+buildOf("one")+`" = "`+next+`" ]]; then
        echo "Candidate `+next+` is running and pending."
        if owner hive release hold --app one >/tmp/conflict 2>&1; then exit 1; fi
        grep 'release operation is already in progress' /tmp/conflict || exit 1
        systemctl kill --kill-whom=main --signal=KILL hive.service || exit 1
        if wait $waiter; then echo 'The interrupted update succeeded';exit 1; fi
        sleep 2
        grep '"pending"' `+file+` || exit 1
        exit 0
    fi
    sleep 0.1
done
cat /tmp/owner-update; exit 1`)
	t.Log(out)
	if boot {
		m.restart(t)
		m.must(t, "! in-zone apps systemctl --user is-active --quiet one.service && in-zone apps systemctl --user is-active --quiet two.service")
		guardCmd(t, m, fmt.Sprintf("owner hive wait --app one --revision %040s --timeout 3s", old), 1, "Recovery required")
	}
	guardCmd(t, m, "owner hive status --json", 0, `"recoveryRequired": true`)
	guardCmd(t, m, "owner hive diagnose --app one", 1, "Recovery required")
	guardCmd(t, m, "owner hive release resume --app one", 1, "no confirmed outcome")
	guardCmd(t, m, "owner hive release update --all", 1, "FAILED   apps/one", "Recovery required")
	guardCmd(t, m, "owner hive release status --app one --json", 0, `"pending":`)
	guardCmd(t, m, "owner hive release restore --app one", 0, "RESTORED")
	m.runs(t, "after recovery", "one", old)
	got := guardCmd(t, m, "owner hive release status --app one --json", 0, `"held": true`)
	if strings.Contains(got, `"pending"`) {
		t.Fatal(got)
	}
	stable := m.started(t, "apps", "one")
	m.push(t, "one", "good")
	guardCmd(t, m, "systemctl start hive-update.service", 0)
	if stable != m.started(t, "apps", "one") {
		t.Fatal("a later release overrode the hold")
	}
	m.runs(t, "held after a fixed build", "one", old)
	guardCmd(t, m, "owner hive release resume --app one", 0, "RESUMED")
}

func TestGuardedRetirement(t *testing.T) {
	chain(t, step{"opt in an ordinary app", guardedInstall},
		step{"pin before opting out and reusing a name", guardedRetirement})
}

func guardedRetirement(t *testing.T, m *machine) {
	const conf = "zones/apps/one/hive.conf"
	const unit = "zones/apps/one/one.container"
	const source = registryAt + "/one:latest"
	const record = "/var/lib/hive/recovery/apps.one.json"

	m.clearOfTick(t, 75)
	one := m.must(t, "echo "+buildOf("one"))
	var info struct{ Pin string }
	got := guardCmd(t, m, "owner hive release hold --app one --json", 0, `"held": true`)
	if json.Unmarshal([]byte(got), &info) != nil || !strings.HasPrefix(info.Pin, registryAt+"/one@sha256:") {
		t.Fatal(got)
	}
	guardCmd(t, m, "owner hive release retire --app one", 1, "apply the exact verified pin")
	guardCmd(t, m, "owner hive release resume --app one", 0, "RESUMED")
	m.push(t, "one", "broken")
	guardCmd(t, m, "owner hive release update --zone apps", 1, restoredOne)
	guardCmd(t, m, "owner hive release hold --app one", 0, "HELD")
	guardCmd(t, m, "owner hive release status --app one", 0, "HELD", "Rejected   sha256:")
	m.must(t, `set -e
test "$(stat -c '%u:%g:%a' `+record+`)" = 0:2004:640
in-zone apps test ! -w `+record+` && in-zone hooks test ! -r `+record)
	stable := m.started(t, "apps", "two")
	original := managedRegistryApp("one", portOne, 18)
	m.put(t, unit, strings.Replace(original, source, registryAt+"/different:latest", 1))
	m.sendConfig(t)
	guardCmd(t, m, "owner hive apply --all --dry-run", 1, "retained managed release", info.Pin, "hive release retire --app one")
	guardCmd(t, m, "owner hive release update --app one", 1, "installed unit is missing or differs")
	m.runs(t, "blocked source switch", "one", one)

	m.drop(t, "zones/apps/one")
	m.sendConfig(t)
	applyGuarded(t, m)
	m.must(t, "test -f "+record)
	m.put(t, unit, original)
	m.sendConfig(t)
	guardCmd(t, m, "owner hive apply --all --dry-run", 1, "retained managed release", info.Pin)
	m.put(t, conf, "[updates]\npolicy = automatic\n")
	m.sendConfig(t)
	applyGuarded(t, m)
	m.runs(t, "restored application with retained record", "one", one)
	guardCmd(t, m, "owner hive release status --app one --json", 0, `"held": true`)
	m.drop(t, conf)
	m.put(t, unit, strings.Replace(strings.Replace(original, source, info.Pin, 1), "AutoUpdate=registry\n", "", 1))
	m.sendConfig(t)
	applyGuarded(t, m)
	m.runs(t, "after applying the verified digest", "one", one)
	guardCmd(t, m, "owner hive release status --app one", 0, "PINNED")
	guardCmd(t, m, "owner hive release retire --app one --json", 0, `"outcome": "retired"`)
	m.must(t, "test ! -e "+record+" && test -f "+record+".retired")
	if stable != m.started(t, "apps", "two") {
		t.Fatal("sibling restarted during retirement")
	}
	m.put(t, unit, original)
	m.sendConfig(t)
	guardCmd(t, m, "owner hive apply --all --dry-run", 1, "Pull=always")
	m.drop(t, "zones/apps")
	m.sendConfig(t)
	guardCmd(t, m, "owner hive prune --zone apps", 0, "Deleted the zone apps")
	m.must(t, "test ! -e "+record+".retired")
}

func applyGuarded(t *testing.T, m *machine) {
	t.Helper()
	if out, status := m.apply(); status != 0 {
		t.Fatal(out, m.must(t, "journalctl --no-pager -o cat _SYSTEMD_USER_UNIT=one.service -n 24; in-zone apps podman images"))
	}
}

func TestGuardedScaffold(t *testing.T) {
	chain(t, step{"ordinary apps in the same zone", registryInstall}, step{"first install and persistent data", func(t *testing.T, m *machine) {
		m.clearOfTick(t, 90)
		before := m.started(t, "apps", "two")
		first := m.push(t, "notes", "good")
		m.must(t, "chown owner:owner "+configDir+"/zones/apps")
		m.must(t, asOwner+newNotes)
		m.must(t, asOwner+`set -e
owner sed -i 's/import hive_internal/import site/' `+notesDir+`/proxy.caddy
owner hive validate`)
		guardCmd(t, m, "owner hive apply --app notes --json", 0, `"outcome": "applied"`)
		notesVersion(t, m, first)
		guardCmd(t, m, "owner hive release status --app notes", 0, "Verified")
		guardCmd(t, m, "owner hive release hold --app notes --json", 0, `"held": true`)
		m.must(t, asOwner+"owner hive shell --app notes -- sh -ec 'echo data-a >/data/marker' </dev/null")
		second := m.push(t, "notes", "good")
		guardCmd(t, m, "owner hive release resume --app notes", 0, "RESUMED")
		guardCmd(t, m, "owner hive release update --app notes --json", 0, `"outcome": "updated"`)
		notesVersion(t, m, second)
		m.must(t, asOwner+"owner hive shell --app notes -- sh -ec 'echo data-b >/data/marker' </dev/null")
		got := guardCmd(t, m, "owner hive release rollback --app notes --json", 0, `"held": true`)
		var saved struct{ CurrentDigest string }
		if json.Unmarshal([]byte(got), &saved) != nil || !strings.HasPrefix(saved.CurrentDigest, "sha256:") {
			t.Fatal(got)
		}
		guardCmd(t, m, "owner hive wait --app notes --digest "+saved.CurrentDigest+" --timeout 5s --json", 0, `"matched": true`)
		guardCmd(t, m, "owner hive history --app notes --json", 0, `"outcome": "updated"`, `"outcome": "reverted"`)
		notesVersion(t, m, first)
		if got := m.must(t, asOwner+"owner hive shell --app notes -- cat /data/marker </dev/null"); got != "data-b" {
			t.Fatal(got)
		}
		if before != m.started(t, "apps", "two") {
			t.Fatal("sibling restarted")
		}
	}})
}

// Lose the caller after the service accepted the request. Repeating the
// selected target must never replace it with the build we rolled away from.
func TestLostRollbackReply(t *testing.T) {
	chain(t, step{"guarded app", guardedInstall}, step{"disconnect after trial begins", func(t *testing.T, m *machine) {
		first := m.must(t, "echo "+buildOf("one"))
		second := m.push(t, "one", "good")
		guardCmd(t, m, "owner hive release update --app one", 0)
		m.runs(t, "promotion", "one", second)
		var r struct{ PreviousDigest string }
		s := m.must(t, asOwner+"owner hive release status --app one --json")
		if json.Unmarshal([]byte(s), &r) != nil || !strings.HasPrefix(r.PreviousDigest, "sha256:") {
			t.Fatal(s)
		}
		m.must(t, "systemctl stop hive-test-registry.service")
		const file = "/var/lib/hive/recovery/apps.one.json"
		request := "hive release rollback --app one --release-digest " + r.PreviousDigest
		m.must(t, `setpriv --reuid owner --regid owner --init-groups -- `+request+` >/tmp/lost 2>&1 &
pid=$!
for i in {1..150}; do
  if grep -q '"pending"' `+file+`; then
    kill -KILL "$pid" || exit 1
    wait "$pid" && exit 1
    test ! -s /tmp/lost || exit 1
    exit 0
  fi
  sleep .05
done
cat /tmp/lost; exit 1`)
		m.must(t, asOwner+"owner hive wait --app one --timeout 35s --release-digest "+r.PreviousDigest)
		m.runs(t, "after lost reply", "one", first)
		got := m.started(t, "apps", "one")
		guardCmd(t, m, "owner "+request+" --json", 0, "\"outcome\": \"up_to_date\"", "\"held\": true")
		m.runs(t, "idempotent replay", "one", first)
		if got != m.started(t, "apps", "one") {
			t.Fatal("already restored app restarted")
		}
		if strings.Count(m.must(t, asOwner+"owner hive history --app one --json"), "\"outcome\": \"reverted\"") != 1 {
			t.Fatal("expected exactly one rollback in history")
		}
	}})
}
