//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/recovery"
)

// Use the same image from the existing registry fixture, once with an
// additional architecture and once without. Never run foreign-arch code.
func TestGuardedIndex(t *testing.T) {
	chain(t, step{"opt in", guardedInstall}, step{"index identity", func(t *testing.T, m *machine) {
		indexFixture(t, m)
		sibling := m.started(t, "apps", "two")
		check := func(command string, code int, want string) recovery.Result {
			t.Helper()
			raw, got := m.sh(asOwner + "owner hive " + command + " --json")
			var r recovery.Result
			if got != code || json.Unmarshal([]byte(raw), &r) != nil || (want != "" && r.Outcome != want) {
				t.Fatalf("%s (%d): %s", command, got, raw)
			}
			return r
		}
		update := "release update --app one"
		good := m.must(t, "registry build one good")
		index, child := publishIndex(t, m, "localhost/first-pair", true)
		r := check(update, 0, recovery.Promoted)
		if r.CurrentDigest != child {
			t.Fatalf("saved %s, expected platform %s", r.CurrentDigest, child)
		}
		m.runs(t, "first index", "one", good)
		wait := func(flags string, code int, hint string) {
			t.Helper()
			out, got := m.sh(asOwner + "owner hive wait --app one --timeout 3s " + flags)
			if got != code || !strings.Contains(out, hint) {
				t.Fatalf("wait %s (%d): %s", flags, got, out)
			}
		}
		wait("--release-digest "+child+" --digest "+index+" --revision "+fmt.Sprintf("%040s", good), 0, child)
		wait("--digest "+child, 1, "--release-digest")
		wait("--release-digest "+index, 1, child)
		started := m.started(t, "apps", "one")
		changed, same := publishIndex(t, m, "localhost/first-local", false)
		if changed == index || same != child {
			t.Fatal("expected two indexes sharing one runnable manifest")
		}
		check(update, 0, recovery.Current)
		wait("--digest "+changed, 1, index)
		if m.started(t, "apps", "one") != started {
			t.Fatal("repacking an unchanged build restarted it")
		}

		m.must(t, "registry build one broken")
		failed, bad := publishIndex(t, m, "localhost/broken-pair", true)
		guardCmd(t, m, "owner hive release update --zone apps", 1, restoredOne)
		restored := check("release status --app one", 0, recovery.Status)
		if restored.CurrentDigest != child || restored.LastRejectedDigest() != bad {
			t.Fatal(restored)
		}
		m.runs(t, "startup rollback", "one", good)
		check(update, 1, recovery.Rejected)
		started = m.started(t, "apps", "one")
		other, same := publishIndex(t, m, "localhost/broken-local", false)
		if failed == other || same != bad {
			t.Fatal("expected same broken build in a different index")
		}
		check(update, 1, recovery.Rejected)
		if m.started(t, "apps", "one") != started {
			t.Fatal("retried a repacked rejection")
		}

		m.must(t, "registry build one good && registry push one")
		newer := check(update, 0, recovery.Promoted)
		if newer.PreviousDigest != child {
			t.Fatal(newer)
		}
		m.must(t, "systemctl stop hive-test-registry.service")
		command := "release rollback --app one --release-digest " + newer.PreviousDigest
		last := check(command, 0, recovery.Reverted)
		if !last.Held || last.CurrentDigest != child || last.Current != r.Current {
			t.Fatal(last)
		}
		started = m.started(t, "apps", "one")
		check(command, 0, recovery.Current)
		if m.started(t, "apps", "one") != started {
			t.Fatal("a repeated rollback restarted the indexed image")
		}
		wait("--release-digest "+newer.PreviousDigest, 0, child)
		m.runs(t, "offline rollback to indexed build", "one", good)
		if m.started(t, "apps", "two") != sibling {
			t.Fatal("other app restarted")
		}
	}})
}

func indexFixture(t *testing.T, m *machine) {
	t.Helper()
	m.must(t, `set -eu
systemctl stop hive-update.timer
mkdir /tmp/other
echo foreign > /tmp/other/marker
printf 'FROM scratch\nCOPY marker /marker\n' >/tmp/other/Containerfile
podman build -q --network=none --pull=never --arch arm64 -t localhost/other:arm64 /tmp/other`)

}
func publishIndex(t *testing.T, m *machine, index string, extra bool) (string, string) {
	t.Helper()
	add := ""
	if extra {
		add = "podman manifest add " + index + " containers-storage:localhost/other:arm64 >/dev/null"
	}
	d := m.must(t, fmt.Sprintf(`set -e
podman manifest create %[1]s >/dev/null
podman manifest add %[1]s containers-storage:203.0.113.2/one:built >/dev/null
%[2]s
podman manifest push -q --all --format oci --digestfile /tmp/idx %[1]s docker://203.0.113.2/one:latest
cat /tmp/idx`, index, add))
	if !strings.HasPrefix(d, "sha256:") || len(d) != 71 {
		t.Fatalf("manifest %q", d)
	}
	raw := m.must(t, `curl -fsS -H 'Accept: application/vnd.oci.image.index.v1+json' https://203.0.113.2/v2/one/manifests/latest`)
	var idx struct {
		Manifests []struct {
			Digest   string
			Platform struct{ Architecture string }
		}
	}
	if err := json.Unmarshal([]byte(raw), &idx); err != nil {
		t.Fatal(err)
	}
	for _, m := range idx.Manifests {
		if m.Platform.Architecture == "amd64" && m.Digest != "" && m.Digest != d {
			return d, m.Digest
		}
	}
	t.Fatalf("no platform manifest in %s", raw)
	return "", ""
}
func TestReleaseIndexAdoption(t *testing.T) {
	chain(t, step{"adopt an offline running OCI index pin without moving the app", func(t *testing.T, m *machine) {
		registryMachine(t, m, realStay)
		indexFixture(t, m)
		m.must(t, "systemctl start hive-update.timer")
		m.clearOfTick(t, 65)
		build := m.must(t, "registry build one good")
		idx, child := publishIndex(t, m, "localhost/migration", true)
		original := managedRegistryApp("one", portOne, 18)
		m.put(t, adoptionUnit, strings.Replace(original, "one:latest", "one@"+idx, 1))
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		m.runs(t, "on OCI index pin", "one", build)
		m.push(t, "one", "good")
		m.must(t, "systemctl stop hive-test-registry.service")
		m.put(t, adoptionUnit, original)
		m.put(t, adoptionConf, guardedConf)
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one", 1, "The machine matches the config.", "tcp/"+registryAt+"/443: refused")
		r := savedRelease(t, m, "one")
		// With an indexed tag the saved digest can be the platform
		// manifest. For an explicit index pin, preserve that exact pin.
		if !r.Held || r.CurrentDigest != idx || r.Previous != "" || r.Pin() != registryAt+"/one@"+idx {
			t.Fatal(r, idx, child)
		}
		m.runs(t, "after offline migration", "one", build)
		guardCmd(t, m, "owner hive wait --app one --release-digest "+idx+" --timeout 5s", 0)
		m.must(t, "systemctl start hive-test-registry.service")
		guardCmd(t, m, "owner hive release update --app one", 0, "UPDATED")
		m.must(t, "systemctl stop hive-test-registry.service")
		guardCmd(t, m, "owner hive release rollback --app one --release-digest "+idx, 0, "RESTORED")
		guardCmd(t, m, "owner hive wait --app one --release-digest "+idx+" --timeout 5s", 0)
		m.runs(t, "offline rollback to adopted index", "one", build)
		// Returning to the very same immutable index must also work.
		// Exact lookup under the original reference can report its
		// selected platform manifest on this version of Podman.
		m.drop(t, adoptionConf)
		m.put(t, adoptionUnit, strings.Replace(original, "one:latest", "one@"+idx, 1))
		m.sendConfig(t)
		guardCmd(t, m, "owner hive apply --app one --dry-run", 0, "pulls it by digest")
		m.must(t, "systemctl start hive-test-registry.service")
		guardCmd(t, m, "owner hive apply --app one", 0, "checks, all hold")
		m.must(t, "systemctl stop hive-test-registry.service")
		guardCmd(t, m, "owner hive release retire --app one --json", 0, `"outcome": "retired"`)
		m.runs(t, "retired exact original index", "one", build)
	}})
}
