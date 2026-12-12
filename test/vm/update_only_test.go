//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/recovery"
)

func TestGuardedUpdateOnly(t *testing.T) {
	chain(t, step{"opt in one existing app", guardedInstall},
		step{"keep a sibling pending through guarded promotion, rejection and rollback", func(t *testing.T, m *machine) {
			m.clearOfTick(t, 120)
			// Debian 13 Podman has no native name or label filter for an
			// auto-update. Check this assumption without mutating images.
			for _, selector := range []string{"two", "--filter name=two", "--label name=two"} {
				guardCmd(t, m, "in-zone apps podman auto-update --dry-run "+selector, 125)
			}
			sibling := m.started(t, "apps", "two")
			peer := m.push(t, "two", "good")
			next := m.push(t, "one", "good")
			// Invalid or obsolete commands must fail before contacting the service.
			for _, args := range []string{
				"update one", "update --app one", "recovery one --update",
				"release update one --zone apps", "release update one",
				"release update --signal one", "release update --signal --all",
				"release update --signal --zone apps", "apply", "apply --dry-run", "apply --scope one",
			} {
				guardCmd(t, m, "owner hive "+args, 2)
			}
			guardCmd(t, m, "owner hive release update", 2, "Choose exactly one target")
			guardCmd(t, m, "owner hive release update --app one --zone apps", 2, "Choose exactly one target")
			guardCmd(t, m, "owner hive release update --app two", 1, "has no Hive update policy")
			guardCmd(t, m, "in-zone hooks podman exec asker /hive release update --app one", 1, "may not ask")
			const post = "curl -sS --unix-socket /run/hive/hive.sock -X POST -w '[%{http_code}]' http://hive/v1/update"
			// A stale owner client cannot accidentally check a zone.
			for _, suffix := range []string{"?app=one", "/result?app=one"} {
				guardCmd(t, m, "owner "+post+suffix, 0, "[400]", "Use hive release update", "as the owner")
			}
			guardCmd(t, m, "owner hive release update --zone apps --dry-run", 0, "Zone apps", "one", "two")
			guardCmd(t, m, "owner hive release update --zone hooks --json", 0, `"zone": "hooks"`)
			if m.started(t, "apps", "two") != sibling {
				t.Fatal("updating another zone touched the pending peer")
			}
			guardCmd(t, m, "owner hive release update --app one --json", 0, `"outcome": "updated"`)
			m.runs(t, "after selected promotion", "one", next)
			if m.started(t, "apps", "two") != sibling {
				t.Fatal("pending sibling changed during selection")
			}
			m.push(t, "one", "broken")
			guardCmd(t, m, "in-zone hooks podman exec asker /hive release update --signal --app one --json", 1, `"outcome": "rolled_back"`)
			failed := guardCmd(t, m, "owner hive release status --app one --json", 0, `"rejected"`)
			var record recovery.Result
			if json.Unmarshal([]byte(failed), &record) != nil || record.Check(record.Key) != nil || record.LastRejectedDigest() == "" || record.LastRejectedDigest() == record.CurrentDigest {
				t.Fatal(failed)
			}
			m.runs(t, "after selected rollback", "one", next)
			stable := m.started(t, "apps", "one")
			guardCmd(t, m, "owner hive release update --app one --json", 1, `"outcome": "rejected"`)
			if m.started(t, "apps", "one") != stable || m.started(t, "apps", "two") != sibling {
				t.Fatal("unexpected restart after rejection")
			}
			guardCmd(t, m, "owner hive history --app one -n 1 --json", 0, `"outcome": "rolled_back"`,
				`"attemptedDigest": "`+record.LastRejectedDigest()+`"`, `"verifiedDigest": "`+record.CurrentDigest+`"`)
			guardCmd(t, m, "owner hive history --app one -n 1", 0, "rolled back (tried "+strings.TrimPrefix(record.LastRejectedDigest(), "sha256:")[:12]+")")
			m.put(t, "zones/apps/two/two.container", managedRegistryApp("two", portTwo, 18))
			m.put(t, "zones/apps/two/hive.conf", guardedConf)
			m.sendConfig(t)
			guardCmd(t, m, "owner hive apply --app two", 0, "checks, all hold")
			guardCmd(t, m, "owner hive release update --zone apps --json", 0, `"zone": "apps"`, `"app": "two"`, `"outcome": "updated"`)
			m.runs(t, "explicit zone update takes pending peer", "two", peer)
			later := m.push(t, "two", "good")
			guardCmd(t, m, "systemctl cat hive-update.service", 0, "ExecStart=/usr/local/bin/hive release update --all")
			guardCmd(t, m, "systemctl start hive-update.service", 0)
			m.runs(t, "timer checks the enrolled peer", "two", later)
			// Real receivers speak these two routes directly. Neither
			// response may disclose the rejected peer or the zone name.
			for suffix, want := range map[string]string{"?app=two": "no newer image", "/result?app=two": "up_to_date"} {
				reply := guardCmd(t, m, "in-zone hooks "+post+suffix, 0, "[200]", want)
				if strings.Contains(reply, "one") || strings.Contains(reply, "apps") {
					t.Fatalf("receiver saw details of its peer: %s", reply)
				}
			}
		}})
}
