//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

func savedRelease(t *testing.T, m *machine, app string) recovery.Result {
	t.Helper()
	var rec recovery.Result
	body := m.must(t, asOwner+"owner hive release status --app "+app+" --json")
	if json.Unmarshal([]byte(body), &rec) != nil || rec.Check(rec.Key) != nil || rec.App != app || !rec.OK {
		t.Fatal(body)
	}
	return rec
}

// Reset the disposable QEMU guest without giving systemd a chance to
// stop Hive or finish the pending job. Trigger on the real container.
// This is an interrupted OS test, not a physical disk power-loss test.
func TestReleaseDoubleReset(t *testing.T) {
	chain(t, step{"adopt", guardedInstall}, step{"reset during rollback and again during restoration", func(t *testing.T, m *machine) {
		m.must(t, "systemctl disable --now hive-update.timer")
		a := m.must(t, "echo "+buildOf("one"))
		peer := m.must(t, "echo "+buildOf("two"))
		b := m.push(t, "one", "good")
		guardCmd(t, m, "owner hive release update --app one", 0, "UPDATED")
		m.runs(t, "before rollback", "one", b)
		before := savedRelease(t, m, "one")
		if before.PreviousDigest == "" {
			t.Fatal(before)
		}
		m.must(t, "sync")
		for _, cmd := range []string{"release rollback --app one --release-digest " + before.PreviousDigest, "release restore --app one"} {
			m.rebootWith(t, asOwner+`
systemd-detect-virt --vm --quiet || exit 30
test -e `+adoptionRecord+` || exit 31
owner hive `+cmd+` >/tmp/operation 2>&1 &
for i in $(seq 1 200); do
 if grep -q '"rollingBack":true' `+adoptionRecord+` && [[ "`+buildOf("one")+`" = "`+a+`" ]]; then
   echo b >/proc/sysrq-trigger
   exit 32
 fi
 sleep 0.1
done
cat /tmp/operation
exit 33`)
			m.must(t, "! in-zone apps systemctl --user is-active --quiet one.service && in-zone apps systemctl --user is-active --quiet two.service")
			m.runs(t, "sibling after interrupted "+cmd, "two", peer)
			pending := savedRelease(t, m, "one")
			if pending.InProgress || !pending.Held || !pending.RollingBack || pending.RestoreTarget().Digest != before.PreviousDigest || pending.LastRejectedDigest() != before.CurrentDigest {
				t.Fatal(pending)
			}
			guardCmd(t, m, "owner hive status --app one --json", 0, `"recoveryRequired": true`, `"restoreDigest": "`+before.PreviousDigest+`"`)
			guardCmd(t, m, "owner hive restart --app one", 1, "no settled installed release")
			guardCmd(t, m, "owner hive release update --zone apps", 1, "FAILED   apps/one", "Recovery required")
		}
		m.must(t, "systemctl stop hive-test-registry.service")
		guardCmd(t, m, "owner hive release restore --app one", 0, "RESTORED")
		m.runs(t, "offline recovery", "one", a)
		restored := savedRelease(t, m, "one")
		if !restored.Held || restored.Pending != "" || restored.CurrentDigest != before.PreviousDigest || restored.LastRejectedDigest() != before.CurrentDigest {
			t.Fatal(restored)
		}
		guardCmd(t, m, "owner hive release rollback --app one", 1, "previous release was rejected")
		guardCmd(t, m, "owner hive release resume --app one", 0, "RESUMED")
		m.must(t, "systemctl start hive-test-registry.service")
		guardCmd(t, m, "owner hive release update --zone apps", 0, rejectedOne)
		m.runs(t, "resuming skips B", "one", a)
		fixed := m.push(t, "one", "good")
		guardCmd(t, m, "owner hive release update --zone apps", 0, updatedOne)
		m.runs(t, "after a different publication", "one", fixed)
		if savedRelease(t, m, "one").LastRejectedDigest() != before.CurrentDigest {
			t.Fatal("publishing C forgot rejected B")
		}
	}})
}

// A shared registry tag must not change the manual sibling, even if it
// restarts after the first app pulls or the whole machine loses power.
// Both containers can run different versions of the same upstream app.
func TestReleaseSharedTag(t *testing.T) {
	chain(t, step{"manual and automatic apps with the same tag", func(t *testing.T, m *machine) {
		m.put(t, oneFile, managedRegistryApp("one", portOne, limitOne))
		m.put(t, twoFile, strings.Replace(managedRegistryApp("two", portTwo, limitOne), "/two:latest", "/one:latest", 1))
		m.put(t, adoptionConf, guardedConf)
		m.put(t, "zones/apps/two/hive.conf", "[updates]\npolicy=manual\n")
		first, _ := installWithRegistry(t, m)
		m.clearOfTick(t, 100)
		m.runs(t, "manual baseline", "two", first)
		baseline := savedRelease(t, m, "two")
		second := m.push(t, "one", "good")
		sibling := m.started(t, "apps", "two")
		guardCmd(t, m, "in-zone hooks podman exec asker /hive release update --signal --app one", 0, "one: updated")
		if m.started(t, "apps", "two") != sibling {
			t.Fatal("signal restarted a sibling")
		}
		guardCmd(t, m, "owner hive restart --app two", 0)
		m.runs(t, "manual restart after a sibling pull", "two", first)
		m.runs(t, "the new automatic build", "one", second)
		m.must(t, "systemctl start hive-update.service && systemctl disable --now hive-test-registry.service")
		m.restart(t)
		m.runs(t, "offline reboot of manual app", "two", first)
		m.runs(t, "offline reboot of automatic app", "one", second)
		if other := savedRelease(t, m, "two"); !other.Record.Equal(baseline.Record) || other.Policy != recovery.Manual {
			t.Fatal(other)
		}
		guardCmd(t, m, "owner hive release rollback --app one", 0, "RESTORED")
		guardCmd(t, m, "owner hive release retry --app one", 0, "UPDATED")
		m.runs(t, "retry of the locally retained candidate", "one", second)
		m.runs(t, "unchanged manual app", "two", first)
	}})
}

// A failed owner trial must never be treated like an automatic one.
// An operator may elect to go forward after an incompatible migration.
func TestManualRelease(t *testing.T) {
	chain(t, step{"enroll a manual app", func(t *testing.T, m *machine) {
		registryMachine(t, m, realStay)
		m.clearOfTick(t, 160)
		m.put(t, adoptionUnit, managedRegistryApp("one", portOne, 18))
		m.put(t, adoptionConf, "[updates]\npolicy=manual\n")
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
	}}, step{"attempt a failed build once", func(t *testing.T, m *machine) {
		before := m.started(t, "apps", "one")
		peer := m.started(t, "apps", "two")
		initial := savedRelease(t, m, "one")
		if initial.Policy != recovery.Manual {
			t.Fatal(initial)
		}
		// The same read-only command moves from optional inspection to
		// the first next step once the deployment needs recovery.
		checkStatus := func(interrupted bool) {
			t.Helper()
			raw := m.must(t, asOwner+"owner hive status --app one --json")
			var status look.Status
			if err := json.Unmarshal([]byte(raw), &status); err != nil {
				t.Fatal(err)
			}
			steps := status.Explore
			if interrupted {
				steps = status.Next
			}
			if !interrupted && len(status.Next) != 0 || len(steps) == 0 || steps[0].Command != "hive release status --app one" ||
				strings.Contains(steps[0].Purpose, "interrupted") != interrupted {
				t.Fatalf("unexpected advice for interrupted=%v: %s", interrupted, raw)
			}
		}
		checkStatus(false)
		m.push(t, "one", "broken")
		guardCmd(t, m, "systemctl start hive-update.service", 0)
		guardCmd(t, m, "in-zone hooks podman exec asker /hive release update --signal --app one", 1, "skipped, manual updates")
		for _, action := range []string{"hold", "resume"} {
			guardCmd(t, m, "owner hive release "+action+" --app one", 1, "manual updates are already owner-only")
		}
		if before != m.started(t, "apps", "one") {
			t.Fatal("manual app restarted without explicit intent")
		}
		since := m.now(t)
		guardCmd(t, m, "owner hive release update --app one --json", 1, `"outcome": "failed"`, "Recovery required")
		pending := savedRelease(t, m, "one")
		if pending.Pending == "" || pending.CurrentDigest != initial.CurrentDigest || pending.LastRejectedDigest() == "" {
			t.Fatal(pending)
		}
		checkStatus(true)
		m.must(t, "in-zone apps systemctl --user start one.service; ! in-zone apps systemctl --user is-active --quiet one.service")
		got := m.must(t, "journalctl --no-pager -o cat _SYSTEMD_USER_UNIT=one.service --since '"+since+"'")
		if !strings.Contains(got, "Recovery required") {
			t.Fatalf("missing blocked start: %s", got)
		}
		fixed := m.push(t, "one", "good")
		guardCmd(t, m, "owner hive release update --app one", 1, "no confirmed outcome")
		guardCmd(t, m, "owner hive release replace --app one", 0, "UPDATED")
		m.runs(t, "explicit replacement", "one", fixed)
		next := savedRelease(t, m, "one")
		if next.Pending != "" || next.PreviousDigest != initial.CurrentDigest || next.LastRejectedDigest() != pending.LastRejectedDigest() {
			t.Fatal(next)
		}
		m.must(t, "systemctl stop hive-test-registry.service")
		guardCmd(t, m, "owner hive release rollback --app one", 0, "RESTORED")
		guardCmd(t, m, "owner hive wait --app one --release-digest "+initial.CurrentDigest+" --timeout 5s", 0)
		if peer != m.started(t, "apps", "two") {
			t.Fatal("sibling restarted")
		}
	}})
}
