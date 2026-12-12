//go:build vm

package vm

import (
	"strings"
	"testing"
)

// Exercise failures both before the first health check and after the
// container starts. A systemd job can reach ExecCondition more than once.
// Count actual container creations in the rootless Podman store too.
func TestReleaseStartupFailures(t *testing.T) {
	chain(t, step{"adopt", guardedInstall}, step{"reject a crash, a missing program and a delayed exit", func(t *testing.T, m *machine) {
		// Give this unit three starts for the whole test: the verified
		// build, a crashing candidate and systemd's fast retry. The
		// retry must stop at the one-use condition. The verified fallback
		// needs a fresh budget, even on a slow test host.
		m.must(t, "in-zone apps systemctl --user reset-failed one.service")
		unit := managedRegistryApp("one", portOne, 18)
		unit = strings.Replace(unit, "[Unit]", "[Unit]\nStartLimitIntervalSec=5min\nStartLimitBurst=3", 1)
		m.put(t, oneFile, strings.Replace(unit, "Restart=on-failure", "Restart=on-failure\nRestartSec=1ms", 1))
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0)
		m.clearOfTick(t, 150)
		good := m.must(t, "echo "+buildOf("one"))
		base := savedRelease(t, m, "one")
		peer := m.started(t, "apps", "two")
		for i, kind := range []string{"exit", "missing", "delayed-exit"} {
			t.Log("candidate", kind)
			m.push(t, "one", kind)
			since := m.now(t)
			guardCmd(t, m, "owner hive release update --zone apps", 1, restoredOne)
			m.runs(t, "after "+kind, "one", good)
			r := savedRelease(t, m, "one")
			if r.Held || r.Current != base.Current || r.Pending != "" || len(r.Rejected) != i+1 {
				t.Fatal(r)
			}
			restored := m.started(t, "apps", "one")
			guardCmd(t, m, "owner hive release update --zone apps", 0, rejectedOne)
			if m.started(t, "apps", "one") != restored || m.started(t, "apps", "two") != peer {
				t.Fatal("unexpected restart after", kind)
			}
			m.checkFallbackCreates(t, since, "one")
		}
	}})
}
