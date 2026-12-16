//go:build vm

package vm

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/testkit"
)

// Run via test/recovery/guarded.sh with a compatible baseline.
// No live app, host config or actual data enter this test.
func TestGuardedDowngrade(t *testing.T) {
	old := os.Getenv("HIVE_TEST_PREVIOUS")
	if old == "" {
		t.Skip("run test/recovery/guarded.sh")
	}
	chain(t, step{"managed and pinned rollback without registry access", func(t *testing.T, m *machine) {
		const previous = "/usr/local/bin/hive-test-previous"
		if out, err := m.vm("push", old, previous).CombinedOutput(); err != nil {
			t.Fatalf("sending previous build: %v %s", err, out)
		}
		m.must(t, "chmod 755 "+previous)
		t.Log(m.must(t, "sha256sum "+previous+" "+fresh))
		if _, status := m.sh("cmp -s " + previous + " " + fresh); status == 0 {
			t.Fatal("choose a previous binary different from the candidate")
		}
		install := func(program string) {
			t.Helper()
			out := m.must(t, program+" setup")
			testkit.Wants(t, "setup", out, "service answers")
			m.must(t, "set -e; cmp "+program+" "+hive+"; cmp "+program+" /proc/$(systemctl show -p MainPID --value hive.service)/exe")
			guardCmd(t, m, "owner hive version --service --json", 0, `"match": true`)
			t.Log("installed and running", program)
		}
		install(previous)
		one, two := registryMachine(t, m, realStay)
		m.clearOfTick(t, 240)
		const site = "zones/apps/one/proxy.caddy"
		const source = registryAt + "/one:latest"
		const unit = "/etc/containers/systemd/users/2004/one.container"
		original := strings.Replace(registryApp("one", portOne, limitOne, realStay), "ReadOnly=true", "ReadOnly=true\nVolume=keepsake:/www/records", 1)
		m.put(t, adoptionUnit, original)
		m.put(t, site, "one.hive.test {\n\timport site\n\treverse_proxy 127.0.0.1:20400\n}\n")
		m.sendConfig(t)
		m.applyOK(t)
		m.must(t, asOwner+"owner hive shell --app one -- sh -ec 'echo proof-unchanged >/www/records/entry' </dev/null")
		proof := func(when string) {
			t.Helper()
			if got := m.https(t, "one.hive.test", "/records/entry"); !strings.Contains(got, "proof-unchanged") || !strings.HasSuffix(got, "[200]") {
				t.Fatal(when, got)
			}
			m.runs(t, when, "one", one)
			m.runs(t, when, "two", two)
		}
		proof("original ordinary app")
		stable := m.started(t, "apps", "one")
		// Compatible builds can speak the same protocol. Verify that a
		// mismatched client detects the running service in both directions.
		const candidate = "/usr/local/bin/hive-test-current"
		m.must(t, "install -m 755 "+fresh+" "+candidate)
		guardCmd(t, m, "owner "+candidate+" version --service --json", 1, `"match": false`)
		install(fresh)
		guardCmd(t, m, "owner "+previous+" version --service --json", 1, `"match": false`)
		if m.started(t, "apps", "one") != stable {
			t.Fatal("binary upgrade changed the live app")
		}
		guardCmd(t, m, "owner hive apply --all --dry-run", 0, "Nothing to change.")
		m.put(t, adoptionUnit, strings.Replace(original, "AutoUpdate=registry\n", "", 1))
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		second := m.push(t, "one", "good")
		guardCmd(t, m, "owner hive release update --app one", 0, "UPDATED")
		m.runs(t, "promotion", "one", second)
		data := guardCmd(t, m, "owner hive release rollback --app one --json", 0, `"held": true`)
		var saved struct{ Pin, CurrentDigest string }
		if json.Unmarshal([]byte(data), &saved) != nil || !strings.HasPrefix(saved.Pin, registryAt+"/one@sha256:") {
			t.Fatal(data)
		}
		m.must(t, "cp -p "+adoptionRecord+" /root/verified-release; grep -F 'hive select-release' "+unit)
		newer := m.push(t, "one", "good")
		t.Logf("verified=%s rolled away from=%s unpublished to app=%s", one, second, newer)
		proof("held rollback")
		offline := func() {
			t.Helper()
			m.must(t, "set -eu; ! systemctl is-active --quiet hive-test-registry.service; ip route replace unreachable "+registryAt+"/32; ! curl -fsS --noproxy '*' --max-time 2 https://"+registryAt+"/v2/")
		}
		rebootOffline := func() {
			t.Helper()
			m.restart(t)
			offline()
			// A healthy HTTP response can arrive while ExecStartPost
			// still runs. Observe both units before checking their pins.
			m.settled(t, "offline reboot", 30*time.Second, "apps", "one", "two")
		}
		m.must(t, "systemctl disable --now hive-test-registry.service")
		offline()
		stable = m.started(t, "apps", "one")
		guardCmd(t, m, "owner "+previous+" list --offline --config "+configDir, 0, source)
		install(previous)
		if m.started(t, "apps", "one") != stable {
			t.Fatal("downgrade restarted the app")
		}
		proof("held rollback before reboot")
		guardCmd(t, m, "owner hive apply --all --dry-run", 0, "Nothing to change.")
		rebootOffline()
		proof("held offline reboot on previous Hive")
		m.must(t, "cmp /root/verified-release "+adoptionRecord)
		install(fresh)
		guardCmd(t, m, "owner hive apply --app one --dry-run", 0)
		guardCmd(t, m, "owner hive restart --app one --json", 0, `"outcome": "restarted"`)
		guardCmd(t, m, "owner hive wait --app one --digest "+saved.CurrentDigest+" --timeout 15s --json", 0, `"matched": true`)
		guardCmd(t, m, "owner hive release status --app one --json", 0, saved.Pin, `"held": true`)
		m.must(t, "cmp /root/verified-release "+adoptionRecord)
		proof("offline recovery with compatible binary")
		rebootOffline()
		m.must(t, "cmp /root/verified-release "+adoptionRecord)
		proof("held offline reboot on compatible Hive")
		m.drop(t, adoptionConf)
		m.put(t, adoptionUnit, strings.Replace(strings.Replace(original, source, saved.Pin, 1), "AutoUpdate=registry\n", "", 1))
		m.sendConfig(t)
		stable = m.started(t, "apps", "one")
		guardCmd(t, m, "owner hive apply --app one --dry-run", 0, "one.container", "pulls it by digest")
		if out, code := m.sh("in-zone apps podman image exists " + saved.Pin); code != 1 {
			t.Fatalf("expected a missing repository digest, got %d: %s", code, out)
		}
		guardCmd(t, m, "owner hive apply --app one", 1, "cannot fetch the verified digest")
		if stable != m.started(t, "apps", "one") {
			t.Fatal("offline pin failure interrupted the held app")
		}
		m.must(t, "set -e; cmp /root/verified-release "+adoptionRecord+"; grep -F 'hive select-release' "+unit)
		proof("refused cold pin")
		m.must(t, "set -e; ip route del unreachable "+registryAt+"/32; systemctl start hive-test-registry.service; for i in $(seq 100); do if curl -fsS --noproxy '*' --max-time 1 https://"+registryAt+"/v2/ >/dev/null 2>&1; then exit 0; fi; sleep 0.1; done; exit 1")
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		m.must(t, "systemctl stop hive-test-registry.service")
		offline()
		proof("installed exact pin offline")
		guardCmd(t, m, "owner hive wait --app one --digest "+saved.CurrentDigest+" --timeout 15s --json", 0, `"matched": true`)
		m.must(t, "set -e; grep -F 'Image="+saved.Pin+"' "+unit+"; ! grep -F 'hive select-release' "+unit)
		guardCmd(t, m, "owner hive release retire --app one --json", 0, `"outcome": "retired"`)
		guardCmd(t, m, "owner "+previous+" list --offline --config "+configDir, 0, saved.Pin)
		install(previous)
		guardCmd(t, m, "owner hive apply --all --dry-run", 0, "Nothing to change.")
		rebootOffline()
		proof("pinned offline reboot on old Hive")
		m.must(t, "test -f "+adoptionRecord+".retired && test ! -f "+adoptionRecord)
		t.Log("verified pin and named-volume data survived reboot with the previous build offline")
	}})
}
