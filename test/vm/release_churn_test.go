//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

// Opt-in release endurance drill. The ordinary systemd timer is tested
// independently. Trigger its actual service between batches here so the
// stock image prune cannot race an assertion about an intermediate build.
func TestReleaseChurn(t *testing.T) {
	rounds, _ := strconv.Atoi(os.Getenv("HIVE_VM_RELEASE_ROUNDS"))
	if rounds < 1 || rounds > 120 {
		t.Skip("set HIVE_VM_RELEASE_ROUNDS between 1 and 120")
	}
	chain(t, step{"mixed policy", guardedInstall}, step{"repeated deployments", func(t *testing.T, m *machine) {
		m.must(t, "systemctl stop hive-update.timer")
		current := m.must(t, "echo "+buildOf("one"))
		peer := m.started(t, "apps", "two")
		type expected struct{ outcome, revision, attempted, verified string }
		entries := []expected{}
		release := func(command string, code int, want string) recovery.Result {
			t.Helper()
			data, rc := m.sh(asOwner + "owner hive " + command + " --json")
			var r recovery.Result
			if rc != code || json.Unmarshal([]byte(data), &r) != nil || r.App != "one" || r.Outcome != want {
				t.Fatalf("%s: wanted %s, got %d: %s", command, want, rc, data)
			}
			return r
		}
		verify := func(build string, r recovery.Result) {
			t.Helper()
			m.runs(t, "expected build", "one", build)
			rev := fmt.Sprintf("%040s", build)
			m.must(t, asOwner+"owner hive wait --app one --timeout 15s --revision "+rev+" --release-digest "+r.CurrentDigest+" --json")
		}
		record := func(outcome, build string, r recovery.Result) {
			attempted := r.CurrentDigest
			if outcome == recovery.Restored {
				attempted = r.LastRejectedDigest()
			}
			if attempted == "" || r.CurrentDigest == "" {
				t.Fatal("missing digest")
			}
			entries = append([]expected{{outcome, fmt.Sprintf("%040s", build), attempted, r.CurrentDigest}}, entries...)
			if len(entries) > 100 {
				entries = entries[:100]
			}
		}
		verifyJournal := func() {
			t.Helper()
			data := m.must(t, asOwner+"owner hive history --app one -n 100 --json")
			var history struct {
				OK           bool
				Outcome, App string
				Entries      []look.Deployment
			}
			if json.Unmarshal([]byte(data), &history) != nil || !history.OK || history.Outcome != "completed" || history.App != "one" {
				t.Fatalf("invalid history response: %s", data)
			}
			if len(history.Entries) != len(entries) {
				t.Fatalf("expected %d, received %d deployment entries", len(entries), len(history.Entries))
			}
			for j, e := range history.Entries {
				got := expected{e.Outcome, e.ContainerRevision, e.AttemptedDigest, e.VerifiedDigest}
				if got != entries[j] || e.App != "one" || e.State != "running" || e.Health != "healthy" {
					t.Fatalf("journal row %d: expected %+v, got %+v", j, entries[j], e)
				}
			}
		}
		sizes := func() string {
			return m.must(t, `set -eu
images=$(in-zone apps podman images -aq --no-trunc | sort -u | wc -l)
pending=$(in-zone apps podman images --filter dangling=true -q | sort -u |wc -l)
free=$(df --output=avail -B1 /var/lib/hive |tail -1)
test "$free" -gt 536870912
pid=$(systemctl show -p MainPID --value hive.service)
echo "images=$images dangling=$pending free_bytes=$free descriptors=$(ls /proc/$pid/fd |wc -l) rss_kib=$(awk '/^VmRSS:/ {print $2}' /proc/$pid/status)"`)
		}
		t.Log("baseline", sizes())
		for i := 1; i <= rounds; i++ {
			began := time.Now()
			previous := current
			current = m.push(t, "one", "good")
			r := release("release update --app one", 0, "updated")
			verify(current, r)
			record("updated", current, r)
			if i%2 == 0 {
				m.push(t, "one", "broken")
				guardCmd(t, m, "in-zone hooks podman exec asker /hive release update --signal --app one", 1, rolledBackWords)
				failed := savedRelease(t, m, "one")
				verify(current, failed)
				record("rolled_back", current, failed)
				start := m.started(t, "apps", "one")
				denied := release("release update --app one", 1, "rejected")
				if denied.LastRejectedDigest() == "" || denied.LastRejectedDigest() != failed.LastRejectedDigest() || start != m.started(t, "apps", "one") {
					t.Fatal("suppression changed the healthy service")
				}
			}
			if i%3 == 0 {
				command := "release rollback --app one --release-digest " + r.PreviousDigest
				restored := release(command, 0, "reverted")
				if !restored.Held || restored.Current != r.Previous {
					t.Fatal("rollback lost verified state")
				}
				current = previous
				verify(current, restored)
				record("reverted", current, restored)
				start := m.started(t, "apps", "one")
				replayed := release(command, 0, recovery.Current)
				if !replayed.Held || replayed.CurrentDigest != r.PreviousDigest || start != m.started(t, "apps", "one") {
					t.Fatal("repeated request changed the held release")
				}
				guardCmd(t, m, "owner hive release update --zone apps", 0, pausedOne)
				release("release resume --app one", 0, "resumed")
			}
			if i%5 == 0 || i == rounds {
				t.Logf("before timer at %d: %s", i, sizes())
				// A manual rollback can leave a different but valid upstream
				// digest. Keep the current image held while testing retention.
				release("release hold --app one", 0, "held")
				m.must(t, "systemctl start hive-update.service && systemctl restart hive.service")
				observed := release("release status --app one", 0, "status")
				if !observed.Held {
					t.Fatal("lost hold")
				}
				verify(current, observed)
				for _, id := range []string{observed.Current, observed.Previous} {
					if observed.Check(observed.Key) != nil || len(id) != 64 {
						t.Fatal("unexpected image identity")
					}
					m.must(t, "in-zone apps podman image exists "+id)
				}
				release("release resume --app one", 0, "resumed")
				verifyJournal()
				m.dangling(t, "after machine-wide check", 0)
				t.Logf("after timer at %d: %s (journal entries %d)", i, sizes(), len(entries))
			}
			if peer != m.started(t, "apps", "two") {
				t.Fatal("unexpected change to sibling")
			}
			t.Logf("round %d/%d served %s, elapsed %s", i, rounds, current, time.Since(began).Round(time.Millisecond))
		}
	}})
}
