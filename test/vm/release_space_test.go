//go:build vm

package vm

import (
	"testing"

	"github.com/Sheraff/hive/internal/recovery"
)

// Fail the commit after a working candidate has already answered traffic.
// Only the disposable guest's copy of the release directory is constrained.
// The Podman store, the guest root filesystem and app data retain free space.
func TestReleaseRecordFull(t *testing.T) {
	chain(t, step{"adopt", guardedInstall}, step{"out of space after starting a healthy build", func(t *testing.T, m *machine) {
		m.clearOfTick(t, 100)
		a := savedRelease(t, m, "one")
		sibling := m.started(t, "apps", "two")
		b := m.push(t, "one", "good")
		m.must(t, asOwner+`
set -eu
systemd-detect-virt --vm --quiet
dir=`+recovery.Directory+`
cp -p `+adoptionRecord+` /root/baseline.json
mount -t tmpfs -o size=64k,mode=0711 tmpfs "$dir"
test "$(findmnt -no FSTYPE --mountpoint "$dir")" = tmpfs
cp -p /root/baseline.json `+adoptionRecord+`
owner hive release update --zone apps >/tmp/release.out 2>&1 &
job=$!
for i in $(seq 1 200); do
    if grep -q '"pending":' `+adoptionRecord+` && [[ "`+buildOf("one")+`" = "`+b+`" ]]; then
        if dd if=/dev/zero of="$dir/full" bs=4096 count=32 2>/tmp/dd.err; then exit 31; fi
        grep -q 'No space left on device' /tmp/dd.err
        if wait "$job"; then cat /tmp/release.out; exit 32; fi
        cat /tmp/release.out
        grep -F 'Recovery required' /tmp/release.out
        exit
    fi
    sleep 0.1
done
cat /tmp/release.out
exit 33`)
		m.runs(t, "healthy but uncommitted B", "one", b)
		trial := savedRelease(t, m, "one")
		if trial.Current != a.Current || trial.Pending == "" || trial.InProgress || !trial.Held || trial.LastRejectedDigest() == "" {
			t.Fatal(trial)
		}
		guardCmd(t, m, "owner hive status --app one --json", 0, `"recoveryRequired": true`, `"restoreDigest": "`+a.CurrentDigest+`"`)
		guardCmd(t, m, "owner hive wait --app one --release-digest "+a.CurrentDigest+" --timeout 1s", 1)
		guardCmd(t, m, "owner hive wait --app one --release-digest "+trial.LastRejectedDigest()+" --timeout 1s", 1)
		guardCmd(t, m, "owner hive restart --app one", 1, "no settled installed release")
		guardCmd(t, m, "owner hive release update --zone apps", 1, "FAILED   apps/one", "Recovery required")
		if !savedRelease(t, m, "one").Record.Equal(trial.Record) {
			t.Fatal("an automatic check rewrote an unresolved decision")
		}
		m.must(t, "truncate -s 0 "+recovery.Directory+"/full && systemctl stop hive-test-registry.service")
		guardCmd(t, m, "owner hive release retry --app one --release-digest "+trial.LastRejectedDigest(), 0)
		m.runs(t, "explicit offline retry", "one", b)
		current := savedRelease(t, m, "one")
		if current.CurrentDigest != trial.LastRejectedDigest() || current.Previous != a.Current || !current.Held ||
			current.Pending != "" || len(current.Rejected) != 0 || m.started(t, "apps", "two") != sibling {
			t.Fatal(current)
		}
		guardCmd(t, m, "owner hive wait --app one --release-digest "+current.CurrentDigest+" --timeout 5s", 0)
	}})
}
