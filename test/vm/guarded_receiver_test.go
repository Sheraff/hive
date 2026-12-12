//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestGuardedReceiver(t *testing.T) {
	chain(t, step{"opt in one existing app", guardedInstall},
		step{"signal an automatic release from a receiver", func(t *testing.T, m *machine) {
			m.put(t, "zones/apps/two/two.container", managedRegistryApp("two", portTwo, 18))
			m.put(t, "zones/apps/two/hive.conf", "[updates]\npolicy=manual\n")
			m.sendConfig(t)
			guardCmd(t, m, "owner hive apply --all --dry-run", 0, "one app per request")
			m.applyOK(t)
			m.healthy(t, "hooks", "asker")
			m.clearOfTick(t, 120)
			const receiver = "in-zone hooks podman exec asker /hive release update "
			const ask = receiver + "--signal --app "
			old := m.started(t, "apps", "two")
			peer := m.push(t, "two", "good")
			next := m.push(t, "one", "good")
			digest := m.must(t, `curl -fsSI -H 'Accept: application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json' https://`+registryAt+`/v2/one/manifests/latest | tr -d '\r' | awk 'tolower($1)=="docker-content-digest:" {print $2}'`)
			since := m.now(t)
			for _, invalid := range []string{"--signal one", "--signal --zone apps", "--signal --all"} {
				guardCmd(t, m, receiver+invalid, 2)
			}
			guardCmd(t, m, ask+"two --json", 1, `"outcome": "manual"`)
			guardCmd(t, m, receiver+"--app one", 1, "recovery")
			guardCmd(t, m, "owner hive release hold --app one", 0, "HELD")
			guardCmd(t, m, ask+"one", 1, "one: held")
			guardCmd(t, m, "owner hive release resume --app one", 0, "RESUMED")
			out := guardCmd(t, m, ask+"one --json", 0, `"outcome": "updated"`)
			var brief map[string]any
			if json.Unmarshal([]byte(out), &brief) != nil || len(brief) != 3 || brief["ok"] != true || brief["app"] != "one" {
				t.Fatal(out)
			}
			m.runs(t, "after receiver promotion", "one", next)
			guardCmd(t, m, fmt.Sprintf("owner hive wait --app one --revision %040s --digest %s --timeout 5s", next, digest), 0)
			guardCmd(t, m, ask+"one", 0, "one: up to date")
			m.runsOfPodman(t, "only the two eligible signals pull", since, 2)
			if m.started(t, "apps", "two") != old {
				t.Fatal("pending sibling changed")
			}
			guardCmd(t, m, "systemctl start hive-update.service", 0)
			if m.started(t, "apps", "two") != old {
				t.Fatal("timer changed a manual sibling")
			}
			guardCmd(t, m, "owner hive release update --app two", 0, "UPDATED")
			m.runs(t, "explicit owner update", "two", peer)
		}})
}
