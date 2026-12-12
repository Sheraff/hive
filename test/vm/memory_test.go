//go:build vm

package vm

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/testkit"
)

// hog is an app of the zone alpha that serves like the others and, once a
// file /tmp/eat is in its container, takes memory until something stops it:
// tail reads /dev/zero, which has no line end, into one line. tail is then
// the container's main process, under its small init.
var hog = strings.NewReplacer(
	"web", "hog",
	"127.0.0.1:20000:", "127.0.0.1:20002:",
	"Exec=httpd -f -p 8080 -h /etc", `Exec=sh -c "httpd -p 8080 -h /etc; until [ -e /tmp/eat ]; do sleep 0.2; done; exec tail /dev/zero"`,
)

// The last step of TestChange: the setting "memory", and a zone that
// reaches it. The machine has the zones alpha (the app web) and gamma (the
// app shop), 2 GB of memory, and from here on a swap file, so that "no
// swap" is something the kernel has to hold.
//
// The setting goes from 4G to 300M with "hive setup --memory 300M
// --change", and the next apply writes it for every zone and restarts the
// zones. Then an app of alpha takes memory. The kernel kills its main
// process at the cap, counted on the zone's user manager and not on the
// machine; nothing of the zone went to swap; the app's unit fails and its
// Restart=on-failure starts it again. The zone's user manager, the zone's
// other app and the other zone are as they were.
func memoryCap(t *testing.T, m *machine) {
	const (
		alphaGroup = "/sys/fs/cgroup/user.slice/user-2000.slice/user@2000.service"
		gammaGroup = "/sys/fs/cgroup/user.slice/user-2001.slice/user@2001.service"
	)
	// held is the line of hive check for a zone, read from the kernel.
	held := func(zone, amount, bytes string) string {
		return "ok    " + zone + ": the kernel holds everything the zone runs to " + amount + " of memory together, and to no swap (memory.max " + bytes + ", memory.swap.max 0)\n"
	}
	m.must(t, `fallocate -l 256M /swap && chmod 600 /swap && mkswap -q /swap && swapon /swap && swapon --show=NAME --noheadings | grep -qx /swap`)
	check := m.must(t, hive+" check")
	testkit.Wants(t, "hive check with the setup's memory", check, held("alpha", "4G", "4294967296"), held("gamma", "4G", "4294967296"))

	// The setting is the machine's: the setup changes it when it is told
	// to, and refuses what is not an amount.
	if out, status := m.sh(hive + ` setup --memory 300M`); status != 1 || !strings.Contains(out, "hive is already set up on this machine, with other answers") || !strings.Contains(out, "memory = 300M") {
		t.Errorf("hive setup with another amount of memory and no --change: status %d\n%s", status, out)
	}
	if out, status := m.sh(hive + ` setup --memory 300 --change`); status != 1 || !strings.Contains(out, `--memory: "300" is not an amount of memory. Write a whole number and M, G or T, for example: memory = 4G`) {
		t.Errorf("hive setup with a number that is no amount: status %d\n%s", status, out)
	}
	out := m.must(t, hive+` setup --memory 300M --change`)
	testkit.Wants(t, "hive setup --memory 300M --change", out, ", memory = 300M.")

	// One apply for the setting and for the app that will take memory.
	container, err := os.ReadFile(filepath.Join(m.config, "zones/alpha/web/web.container"))
	if err != nil {
		t.Fatal(err)
	}
	m.put(t, "zones/alpha/hog/hog.container", hog.Replace(string(container)))
	m.sendConfig(t)
	web, shop := m.started(t, "alpha", "web"), m.started(t, "gamma", "shop")
	dry := m.must(t, asOwner+`owner hive apply --all --dry-run`)
	lines := func(zone, id string) []string {
		return []string{
			zone + ": replace /etc/systemd/system/user@" + id + ".service.d/hive-zone.conf: its content differs\n",
			zone + ": make systemd read its units again\n",
			zone + ": restart its user manager, and with it its containers, for the new settings\n",
		}
	}
	testkit.Wants(t, "the dry run with the new setting", dry, append(lines("alpha", "2000"), lines("gamma", "2001")...)...)
	out = m.applyOK(t)
	t.Log("hive apply with memory = 300M and a new app:\n" + out)
	testkit.Wants(t, "hive apply with the new setting", out, append(lines("alpha", "2000"), lines("gamma", "2001")...)...)
	check = m.must(t, hive+" check")
	testkit.Wants(t, "hive check with memory = 300M", check, held("alpha", "300M", "314572800"), held("gamma", "300M", "314572800"), " checks, all hold.")
	if got, want := m.must(t, `grep -h '^Memory' /etc/systemd/system/user@2000.service.d/hive-zone.conf /etc/systemd/system/user@2001.service.d/hive-zone.conf | sort | uniq -c | sed 's/^ *//'`), "2 MemoryMax=300M\n2 MemorySwapMax=0"; got != want {
		t.Errorf("the zones' settings after the apply:\n%s\nwant:\n%s", got, want)
	}
	m.healthy(t, "alpha", "hog", "web")
	m.healthy(t, "gamma", "shop")
	m.active(t, "after the apply with the new setting", 0, "alpha/hog", "alpha/web", "gamma/shop")
	if m.started(t, "alpha", "web") == web || m.started(t, "gamma", "shop") == shop {
		t.Error("the zones were not restarted for the new setting")
	}
	// The owner's status of an app says what its zone may take.
	status := m.must(t, asOwner+`owner hive status --app hog`)
	testkit.Wants(t, "hive status --app hog", status, " now; everything its zone runs may take 300.0 MiB together")
	wantsNot(t, "hive status --app hog", status, " allowed\n")

	// The app takes memory.
	const now = `
echo "manager $(systemctl show user@2000.service --property=MainPID,ActiveEnterTimestampMonotonic --value | tr '\n' ' ')"
echo "other-zone $(systemctl show user@2001.service --property=MainPID,ActiveEnterTimestampMonotonic --value | tr '\n' ' ')"`
	web, shop = m.started(t, "alpha", "web"), m.started(t, "gamma", "shop")
	first, before := m.started(t, "alpha", "hog"), m.must(t, now)
	began := time.Now()
	m.must(t, `dmesg -C; in-zone alpha podman exec hog touch /tmp/eat`)
	m.must(t, until(60, `[ "$(in-zone alpha systemctl --user show hog.service --property=NRestarts --value)" = 1 ]`, "the unit of the app that took memory is started again"))
	t.Logf("the app's unit was started again %.1f s after the app began to take memory", time.Since(began).Seconds())

	// What the kernel did: one process killed, the one that held the
	// memory, for the cap of the zone's user manager.
	kernel := m.must(t, `dmesg | grep -e 'oom-kill:' -e 'Killed process' | sed 's/^\[[^]]*\] //' | cut -c1-700`)
	t.Log("the kernel's lines:\n" + kernel)
	testkit.Wants(t, "the kernel's lines", kernel,
		"oom-kill:constraint=CONSTRAINT_MEMCG,", ",oom_memcg=/user.slice/user-2000.slice/user@2000.service,",
		",task_memcg=/user.slice/user-2000.slice/user@2000.service/app.slice/hog.service", ",task=tail,",
		"Memory cgroup out of memory: Killed process ", " (tail) ")
	if n := strings.Count(kernel, "Killed process "); n != 1 {
		t.Errorf("the kernel killed %d processes, want 1", n)
	}
	counted := m.must(t, `
echo "alpha $(grep -w oom_kill `+alphaGroup+`/memory.events) swap.peak $(cat `+alphaGroup+`/memory.swap.peak) memory.peak $(cat `+alphaGroup+`/memory.peak)"
echo "gamma $(grep -w oom_kill `+gammaGroup+`/memory.events)"`)
	t.Log("what the kernel counted for the zones:\n" + counted)
	testkit.Wants(t, "what the kernel counted for the zones", counted, "alpha oom_kill 1 swap.peak 0 memory.peak ", "gamma oom_kill 0")

	// The unit failed with its container, and was started again.
	journal := m.must(t, `journalctl -b --no-pager -o cat _UID=2000 | grep -F 'hog.service: ' | tail -n 6`)
	t.Log("the zone's systemd about the app:\n" + journal)
	testkit.Wants(t, "the zone's systemd about the app", journal,
		"hog.service: Main process exited, code=exited, status=137/n/a",
		"hog.service: Failed with result 'exit-code'.",
		"hog.service: Scheduled restart job, ", "restart counter is at 1.")
	m.must(t, until(60, `in-zone alpha podman ps --filter name='^hog$' --format '{{.Status}}' | grep -q '(healthy)$'`, "the app that took memory is healthy again"))
	m.active(t, "after the app was started again", 15*time.Second, "alpha/hog")
	if m.started(t, "alpha", "hog") == first {
		t.Error("the app that took memory runs in the container it had")
	}
	m.answers(t, 20002)
	t.Logf("the app counts as started again %.1f s after it began to take memory", time.Since(began).Seconds())

	// Everything else is as it was.
	if after := m.must(t, now); after != before {
		t.Errorf("a user manager was restarted:\n%s\nbefore:\n%s", after, before)
	}
	if m.started(t, "alpha", "web") != web {
		t.Error("the other app of the zone was restarted")
	}
	if m.started(t, "gamma", "shop") != shop {
		t.Error("the app of the other zone was restarted")
	}
	m.healthy(t, "alpha", "hog", "web")
	m.healthy(t, "gamma", "shop")
	m.answers(t, 20000)
	m.answers(t, 20100)
	testkit.Wants(t, "the last hive apply", m.applyOK(t), "Nothing to change.")
}
