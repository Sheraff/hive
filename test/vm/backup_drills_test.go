//go:build vm

package vm

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/testkit"
)

// TestBackupDrills breaks cold captures of one zone while its apps are
// stopped: a full disk, killed, interrupted and stalled clients, a killed
// service, a crash, apps that do not stop cleanly, a stop systemd refuses,
// a restart that cannot happen, and every kind of change that must stop a
// publication. Each time Hive brings back the apps that ran (or says
// plainly that it could not), publishes nothing, and the earlier point
// stays selected and verifies.
func TestBackupDrills(t *testing.T) {
	chain(t,
		step{"a machine with its apps", installed},
		step{"a zone with a large cold volume", drillZone},
		step{"no space, before and during the stop", drillSpace},
		step{"the client and the service killed during the stop", drillKills},
		step{"the client interrupted during the stop", drillSignals},
		step{"a client that stops reading during the stop", drillStall},
		step{"changes during the stop refuse the publication", drillDrift},
		step{"apps that do not stop cleanly", drillUnclean},
		step{"a restart that cannot happen", drillBlockedRestart},
		step{"a crash during the stop", drillCrash},
		step{"a stop that systemd refuses", drillRefusedStop},
	)
}

const (
	// The output is a file system of its own in the guest, small enough
	// to fill. The root is a folder of the owner in it.
	drillFS  = "/home/owner/small"
	drillOut = drillFS + "/out"
	drillDir = "/home/owner/drill"
	// bulk writes 96 MiB once: long enough to hold the CLI in the middle
	// of a cold copy, and far larger than anything streamed before it.
	bulkBytes = 96 << 20
	// The stores and the app of the drills.
	drillScope = "--zone drill --allow-stop"
	bulkPort   = 20330
)

// bulk serves from a shell that ends its server and exits 0 on SIGTERM,
// as a well-behaved app does: Hive accepts no other stop. Two markers in
// its volume break it as a broken app would: /data/stubborn ignores
// SIGTERM (Podman kills it after StopTimeout), /data/unhandled leaves the
// server to die of the signal (status 143). The command has no $ or %, which
// systemd would expand in the unit.
var bulk = appFile{name: "bulk", port: bulkPort, mounts: []string{"bulk-data:/data"}, bare: true,
	extra: "StopTimeout=3\n",
	command: `sh -c 'test -e /data/fill || yes bulk-synthetic | head -c 100663296 >/data/fill; ` +
		`test -e /data/stubborn && trap "" TERM; ` +
		`test -e /data/stubborn -o -e /data/unhandled && exec httpd -f -p 8080 -h /etc; ` +
		`trap "killall httpd; wait; exit 0" TERM; httpd -f -p 8080 -h /etc & wait'`}

// drillGood is the drill zone's first published point; drillLatest is the
// point that LATEST names, which every drill keeps: drillGood until the
// capture after the crash.
var drillGood, drillLatest backup.Result

func drillZone(t *testing.T, m *machine) {
	m.put(t, "zones/drill/bulk/bulk.container", bulk.text())
	// The stock api's volume is copied while it runs, so that a capture of
	// the whole machine stops only the drill zone: the stock apps do not
	// handle SIGTERM, and their stop is not what these drills are about.
	m.put(t, "zones/alpha/api/hive.conf", "[backup]\napi-data = files\n")
	m.sendConfig(t)
	m.applyOK(t)
	m.healthy(t, "drill", "bulk")
	m.must(t, `set -e
truncate -s 512M /var/tmp/small.img
mkfs.ext4 -q -F /var/tmp/small.img
install -d -m 700 -o owner -g owner `+drillFS+` `+drillDir+`
mount -o loop /var/tmp/small.img `+drillFS+`
install -d -m 700 -o owner -g owner `+drillOut)
	p := m.backupPlan(t, "hive backup plan --zone drill --json", 0)
	if len(p.Stops) != 1 || p.Stops[0].Zone != "drill" || len(p.Stores) != 1 || p.Stores[0].Policy != backup.PolicyCold {
		t.Fatalf("the drill plan: stops %+v, stores %+v", p.Stops, p.Stores)
	}
	all := m.backupPlan(t, "hive backup plan --all --json", 0)
	if len(all.Stops) != 1 || all.Stops[0].Zone != "drill" || len(all.Problems) != 0 {
		t.Fatalf("the plan of the whole machine stops more than the drill zone: stops %+v, problems %q", all.Stops, all.Problems)
	}
	// The drills take longer than the half hour between two ticks of the
	// update timer, whose update of every zone would wait on them or
	// restart what they watch. It comes back with the crash's reboot.
	m.clearOfTick(t, 120)
	m.must(t, "systemctl stop hive-update.timer")
	// bulk stops on SIGTERM with status 0: the clean stop that a cold copy
	// needs, and the reference every drill compares with.
	before := m.started(t, "drill", "bulk")
	drillGood = m.drillPrepare(t)
	drillLatest = drillGood
	if m.started(t, "drill", "bulk") == before {
		t.Error("the cold capture did not restart bulk")
	}
	m.must(t, "test $(stat -c %s "+drillGood.Directory+"/data/*.tar | sort -n | tail -1) -ge "+itoa(bulkBytes))
}

// drillKept checks what every failed capture leaves: the drill zone up
// again and healthy within a bound, the peer of another zone untouched,
// the same published generations, LATEST unchanged, the good point still
// verifying, no command left running, and no staging unless the client
// was killed before it could clean up. (The root's own marker and lock
// stay.)
func drillKept(t *testing.T, m *machine, what, published, site string, staging bool) {
	t.Helper()
	m.settled(t, what, 90*time.Second, "drill", "bulk")
	if site != "" && m.started(t, "beta", "site") != site {
		t.Errorf("after %s the app of an unrelated zone was restarted", what)
	}
	if now := m.published(t); now != published {
		t.Errorf("after %s the output root holds:\n%s\nbefore:\n%s", what, now, published)
	}
	if got := m.latestIn(t, drillOut); got != drillLatest.Directory {
		t.Errorf("after %s LATEST names %s, want %s", what, got, drillLatest.Directory)
	}
	if got := m.verify(t, drillLatest.Directory); got.ManifestSHA256 != drillLatest.ManifestSHA256 {
		t.Errorf("after %s the latest point verifies as %s", what, got.ManifestSHA256)
	}
	if out, code := m.sh("pgrep -u owner -af 'hive backup'"); code == 0 {
		t.Errorf("after %s a backup command still runs:\n%s", what, out)
	}
	if left := m.must(t, "ls -A "+drillOut+" | grep '^\\.staging-' || true"); left != "" && !staging {
		t.Errorf("after %s a staging folder is left: %s", what, left)
	}
	// Nothing of the capture is left for the next one to find.
	if out := m.must(t, "journalctl -u hive.service --since=-10min --no-pager -o cat | grep -i 'cannot remove the record' || true"); out != "" {
		t.Errorf("after %s the service could not clear its record:\n%s", what, out)
	}
}

func drillSpace(t *testing.T, m *machine) {
	published, site := m.published(t), m.started(t, "beta", "site")
	free := func() int64 {
		n, err := strconv.ParseInt(m.must(t, "df --output=avail -B1 "+drillFS+" | tail -1"), 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	// Not enough room: refused before anything stops.
	bulkStart := m.started(t, "drill", "bulk")
	m.must(t, "fallocate -l "+itoa(free()-(32<<20))+" "+drillFS+"/filler")
	m.backupCmd(t, whenIdle("hive backup prepare "+drillScope+" --output "+drillOut+" --json"), refused,
		"Nothing was copied or stopped", `"code": "insufficient_space"`, `"phase": "preflight"`, `"zones": []`)
	if m.started(t, "drill", "bulk") != bulkStart {
		t.Error("a capture without room stopped the zone")
	}
	m.must(t, "rm "+drillFS+"/filler")
	drillKept(t, m, "too little room", published, site, false)

	// Room at the start, none in the middle of the cold copy.
	pid := m.holdCapture(t, drillScope)
	m.must(t, "fallocate -l $(( $(df --output=avail -B1 "+drillFS+" | tail -1) - 4096 )) "+drillFS+"/filler")
	out := m.resume(t, pid)
	testkit.Wants(t, "a full disk", out, "no space left on device", `"code": "insufficient_space"`, `"phase": "copy"`,
		`"artifact": "drill/volume/bulk-data"`, `"stop": "confirmed"`, `"restart": "confirmed"`)
	wantsNot(t, "a full disk", out, "exit=0")
	m.must(t, "rm "+drillFS+"/filler")
	drillKept(t, m, "a full disk", published, site, false)
}

func drillKills(t *testing.T, m *machine) {
	published, site := m.published(t), m.started(t, "beta", "site")

	// The owner's command dies: the service notices and starts the zone.
	pid := m.holdCapture(t, drillScope)
	m.must(t, "kill -KILL "+pid)
	testkit.Wants(t, "a killed client", m.resume(t, pid), "exit=137")
	drillKept(t, m, "a killed client", published, site, true)
	m.must(t, "rm -rf "+drillOut+"/.staging-*")

	// The service dies while the zone is stopped and the client waits. The
	// zone comes back from the persisted set, without any hive command.
	pid = m.holdCapture(t, drillScope)
	m.must(t, "systemctl kill -s KILL hive.service")
	m.settled(t, "the service killed", 120*time.Second, "drill", "bulk")
	out := m.resume(t, pid)
	wantsNot(t, "a killed service", out, "exit=0")
	drillKept(t, m, "a killed service", published, site, true)
	m.must(t, "rm -rf "+drillOut+"/.staging-*")
}

// drillSignals interrupts the owner's command as Ctrl-C, a scheduler's
// SIGTERM and a lost terminal would, while the zone is stopped: the
// command ends without publishing, removes its staging itself, and the
// zone comes back.
func drillSignals(t *testing.T, m *machine) {
	published, site := m.published(t), m.started(t, "beta", "site")
	for _, c := range []struct{ sig, says string }{
		{"INT", "interrupt signal received"},
		{"TERM", "terminated signal received"},
		{"HUP", "hangup signal received"},
	} {
		what := "SIG" + c.sig + " to the client"
		pid := m.holdCapture(t, drillScope)
		// Delivered when the command runs again.
		m.must(t, "kill -"+c.sig+" "+pid)
		out := m.resume(t, pid)
		testkit.Wants(t, what, out, "exit=1", `"outcome": "interrupted"`, c.says)
		// What was still in flight is no fault of the service.
		wantsNot(t, what, out, "exit=0", "exit=none", `"directory"`, "check hive version", "broke the backup protocol")
		drillKept(t, m, what, published, site, false)
	}
}

// drillStall stops the owner's command and leaves it stopped: the service
// does not wait for a client that does not read, starts the zone again by
// itself, and the client, once it runs again, publishes nothing.
func drillStall(t *testing.T, m *machine) {
	published, site := m.published(t), m.started(t, "beta", "site")
	pid := m.holdCapture(t, drillScope)
	held := time.Now()
	// Two minutes without progress, then the restart.
	m.settled(t, "a stalled client", 4*time.Minute, "drill", "bulk")
	if waited := time.Since(held); waited < 90*time.Second {
		t.Errorf("the zone came back %s after the client stopped reading, before it counted as stalled", waited.Round(time.Second))
	}
	if state := m.must(t, "ps -o stat= -p "+pid+" || true"); !strings.HasPrefix(state, "T") {
		t.Fatalf("the client was not held all along: state %q", state)
	}
	testkit.Wants(t, "the service's log", m.must(t, "journalctl -u hive.service --since=-5min --no-pager -o cat | grep 'backup capture' || true"), "bulk in zone drill run again")
	out := m.resume(t, pid)
	testkit.Wants(t, "a stalled client", out, "stalled transfer", `"zones": null`, "hive status")
	wantsNot(t, "a stalled client", out, "exit=0", "exit=none", `"directory"`)
	drillKept(t, m, "a stalled client", published, site, false)
}

func drillDrift(t *testing.T, m *machine) {
	published := m.published(t)
	for _, c := range []struct {
		what, change, undo string
		// all: hold a capture of the whole host, so that the change is in
		// its scope though in no stopped zone.
		all bool
	}{
		{what: "a config edit", change: "echo '# drift' >>" + configDir + "/zones/drill/bulk/bulk.container"},
		{what: "a restart in an unaffected zone", change: "in-zone beta systemctl --user restart site.service", all: true},
		// A container of its own unit, as storage_live_test.go starts one:
		// "podman run -d" from in-zone does not outlive its transient unit.
		{what: "an unexpected writer", change: "in-zone drill systemd-run --user --quiet --collect --unit=hive-test-intruder podman run --name intruder --network=none -v bulk-data:/data " + busybox + " sh -c 'echo intruder >/data/intruder; exec sleep 600'\n" +
			"for i in $(seq 100); do [ \"$(in-zone drill podman container inspect -f '{{.State.Running}}' intruder 2>/dev/null)\" = true ] && exit 0; sleep 0.2; done; echo the intruder never ran; exit 1",
			undo: "in-zone drill podman rm -f -t 0 intruder; in-zone drill systemctl --user stop hive-test-intruder.service 2>/dev/null; true"},
		{what: "a new volume", change: "in-zone drill podman volume create stray", undo: "in-zone drill podman volume rm stray"},
	} {
		site, scope := m.started(t, "beta", "site"), drillScope
		alpha := ""
		if c.all {
			scope = "--all --allow-stop"
			alpha = m.started(t, "alpha", "api") + m.started(t, "alpha", "web")
		}
		pid := m.holdCapture(t, scope)
		m.must(t, c.change)
		out := m.resume(t, pid)
		wantsNot(t, c.what, out, "exit=0", "exit=none", `"directory"`)
		if c.undo != "" {
			m.must(t, c.undo)
		}
		m.sendConfig(t)
		if c.all {
			site = ""
			m.settled(t, c.what, 90*time.Second, "alpha", "api", "web")
			m.healthy(t, "beta", "site")
			// Its volume is copied while it runs: the whole machine's
			// capture stopped no other zone.
			if now := m.started(t, "alpha", "api") + m.started(t, "alpha", "web"); now != alpha {
				t.Errorf("after %s the capture of the whole machine restarted alpha", c.what)
			}
		}
		drillKept(t, m, c.what, published, site, false)
		m.backupPlan(t, "hive backup plan --zone drill --json", 0)
	}
}

// drillUnclean breaks bulk's stop: an app that ignores SIGTERM and is
// killed after StopTimeout, and one that dies of SIGTERM. Neither stop is
// clean, so nothing is copied, and the zone still comes back.
func drillUnclean(t *testing.T, m *machine) {
	for _, c := range []struct{ what, marker, status string }{
		{"a forced stop", "stubborn", "status 137"},
		{"an unhandled SIGTERM", "unhandled", "status 143"},
	} {
		m.bulkMode(t, c.marker)
		published, site := m.published(t), m.started(t, "beta", "site")
		m.backupCmd(t, whenIdle("hive backup prepare "+drillScope+" --output "+drillOut+" --json"), refused,
			"did not shut down cleanly", c.status, "Nothing was copied")
		drillKept(t, m, c.what, published, site, false)
	}
	m.bulkMode(t, "")
}

// bulkMode restarts bulk with one of its markers, or none.
func (m *machine) bulkMode(t *testing.T, marker string) {
	t.Helper()
	script := "rm -f /data/stubborn /data/unhandled"
	if marker != "" {
		script += " && touch /data/" + marker
	}
	m.must(t, asOwner+"owner hive shell --app bulk -- sh -c '"+script+"' </dev/null")
	m.must(t, "in-zone drill systemctl --user restart bulk.service")
	m.healthy(t, "drill", "bulk")
}

// drillRefusedStop makes systemd refuse the stop (RefuseManualStop=, in a
// drop-in of the zone's own systemd, as a hand-made change would): nothing
// is copied, bulk keeps running the container it ran, and Hive says so.
func drillRefusedStop(t *testing.T, m *machine) {
	m.clearOfTick(t, 60)
	m.must(t, "systemctl stop hive-update.timer")
	defer m.must(t, "systemctl start hive-update.timer")
	published, site := m.published(t), m.started(t, "beta", "site")
	dropin := `h=$(getent passwd hive-drill | cut -d: -f6); d=$h/.config/systemd/user/bulk.service.d`
	m.must(t, dropin+`
install -d -o hive-drill -g hive-drill $h/.config $h/.config/systemd $h/.config/systemd/user $d
printf '[Unit]\nRefuseManualStop=yes\n' >$d/refuse.conf
chown hive-drill:hive-drill $d/refuse.conf
in-zone drill systemctl --user daemon-reload
test "$(in-zone drill systemctl --user show -P RefuseManualStop bulk.service)" = yes`)
	defer m.must(t, dropin+"; rm -rf $d; in-zone drill systemctl --user daemon-reload")
	before := m.started(t, "drill", "bulk")
	began := time.Now()
	out := m.backupCmd(t, whenIdle("hive backup prepare "+drillScope+" --output "+drillOut+" --json"), refused,
		"did not stop", "Nothing was copied", `"code": "stop_failed"`, `"stop": "unconfirmed"`, `"restart": "confirmed"`)
	if m.started(t, "drill", "bulk") != before {
		t.Error("bulk was restarted though its stop was refused")
	}
	if took := time.Since(began); took > 60*time.Second {
		t.Errorf("a refused stop held the capture for %s", took.Round(time.Second))
	}
	wantsNot(t, "a refused stop", out, "RESTART FAILED")
	m.must(t, dropin+"; rm -rf $d; in-zone drill systemctl --user daemon-reload")
	drillKept(t, m, "a refused stop", published, site, false)
}

// drillBlockedRestart takes bulk's published port while the zone is
// stopped, so that it cannot start again: the capture does not publish,
// the owner is told that the apps did not come back, and once the port is
// free the owner's restart brings bulk back.
func drillBlockedRestart(t *testing.T, m *machine) {
	published, site := m.published(t), m.started(t, "beta", "site")
	pid := m.holdCapture(t, drillScope)
	m.must(t, `d=`+drillDir+`
for i in $(seq 100); do
	setsid -f python3 -c '
import socket, sys, time
s = socket.socket()
try:
    s.bind(("127.0.0.1", `+strconv.Itoa(bulkPort)+`))
except OSError:
    sys.exit(1)
s.listen()
open(sys.argv[1], "w").write("held")
time.sleep(1800)' $d/port </dev/null >/dev/null 2>&1
	for j in $(seq 20); do [ -s $d/port ] && exit 0; sleep 0.05; done
done
echo "port `+strconv.Itoa(bulkPort)+` was never free"; exit 1`)
	defer m.sh("pkill -f 'time.sleep.1800'")
	out := m.resume(t, pid)
	testkit.Wants(t, "a blocked restart", out, "RESTART FAILED", "bulk", `"code": "restart_failed"`,
		`"stop": "confirmed"`, `"restart": "failed"`)
	wantsNot(t, "a blocked restart", out, "exit=0", "exit=none", `"directory"`)
	if state := m.must(t, "in-zone drill systemctl --user is-active bulk.service || true"); state == "active" {
		t.Errorf("bulk is %s while its port is taken", state)
	}
	m.must(t, "pkill -f 'time.sleep.1800'; rm -f "+drillDir+"/port")
	// Nothing of the capture is pending: the next start is the owner's.
	m.backupCmd(t, "hive restart --app bulk", 0)
	drillKept(t, m, "a blocked restart", published, site, false)
}

func drillCrash(t *testing.T, m *machine) {
	published := m.published(t)
	m.holdCapture(t, drillScope)
	m.rebootWith(t, "sync; echo b >/proc/sysrq-trigger")
	m.must(t, "mount -o loop /var/tmp/small.img "+drillFS)
	m.healthy(t, "beta", "site")
	m.clearOfTick(t, 120)
	m.must(t, "systemctl stop hive-update.timer")
	drillKept(t, m, "a crash", published, "", true)
	staged := m.must(t, "ls -d "+drillOut+"/.staging-* 2>/dev/null || true")
	for _, dir := range strings.Fields(staged) {
		m.backupCmd(t, "hive backup verify --input "+dir, refused)
	}
	// The owner removes what the crash left, as the refusal says.
	m.must(t, "rm -rf "+drillOut+"/.staging-*")

	// The next capture publishes past what the crash left.
	next := m.drillPrepare(t)
	if next.Generation == drillGood.Generation {
		t.Fatal("the capture after the drills reused " + drillGood.Directory)
	}
	if got := m.latestIn(t, drillOut); got != next.Directory {
		t.Errorf("LATEST names %s, want %s", got, next.Directory)
	}
	if got := m.verify(t, drillGood.Directory); got.Generation != drillGood.Generation {
		t.Errorf("the first point verifies as %s", got.Generation)
	}
	drillLatest = next
	m.healthy(t, "drill", "bulk")
	m.must(t, "systemctl start hive-update.timer")
	testkit.Wants(t, "hive check", m.must(t, asOwner+"owner hive check"), "checks, all hold")
}

// drillPrepare captures the drill zone into the drill output, and checks
// the document that the owner's command prints: the zone it stopped and
// started again, and a handoff that names the same generation as the
// result. (The document has a "directory" in both: it is read whole.)
func (m *machine) drillPrepare(t *testing.T) backup.Result {
	t.Helper()
	var doc struct {
		Outcome string        `json:"outcome"`
		Stops   []backup.Stop `json:"stops"`
		Result  backup.Result `json:"result"`
		Handoff struct {
			Generation, Directory, ManifestSHA256 string
		} `json:"handoff"`
	}
	if err := json.Unmarshal(m.ownerJSON(t, whenIdle("hive backup prepare "+drillScope+" --output "+drillOut+" --json"), 0, "stops"), &doc); err != nil {
		t.Fatal(err)
	}
	r := doc.Result
	if !strings.HasPrefix(r.Directory, drillOut+"/") || r.Files < 2 || r.Bytes <= 0 || len(r.Artifacts) == 0 {
		t.Fatalf("prepare %s: %+v", drillScope, r)
	}
	if len(doc.Stops) != 1 || doc.Stops[0].Zone != "drill" || strings.Join(doc.Stops[0].Apps, " ") != "bulk" {
		t.Errorf("the capture stopped %+v, want bulk in zone drill", doc.Stops)
	}
	if doc.Handoff.Directory != r.Directory || doc.Handoff.Generation != r.Generation || doc.Handoff.ManifestSHA256 != r.ManifestSHA256 {
		t.Errorf("the handoff %+v names another generation than %+v", doc.Handoff, r)
	}
	return r
}

// captureBusy is what the service answers while it still ends an earlier
// capture: after a client went away, it confirms the restart of the
// zone (healthy, then still running a moment later) before it lets
// another change begin, which outlasts what the test sees of the zone.
const captureBusy = "Another change of this machine"

// whenIdle runs a hive command of the owner (without single quotes) again
// while the service is busy ending an earlier capture, for a minute at most,
// and then exits as it did, its output and errors apart.
func whenIdle(command string) string {
	return `sh -c 'i=0; while :; do ` + command + ` >` + drillDir + `/last 2>` + drillDir + `/last.err; c=$?
if [ $i -lt 60 ] && grep -q "` + captureBusy + `" ` + drillDir + `/last ` + drillDir + `/last.err; then i=$((i+1)); sleep 1; continue; fi
cat ` + drillDir + `/last; cat ` + drillDir + `/last.err >&2; exit $c; done'`
}

// holdCapture starts a cold capture of scope in the background
// (once the service is idle) and stops the owner's command (SIGSTOP) once it has written part of
// bulk's archive: the zone is then stopped and the service waits on the
// client. It returns the command's process ID.
func (m *machine) holdCapture(t *testing.T, scope string) string {
	t.Helper()
	out := m.must(t, `d=`+drillDir+`
for attempt in $(seq 60); do
	rm -f $d/pid $d/status $d/out
	touch $d/began
	setsid -f bash -c 'cd /; setpriv --reuid owner --regid owner --init-groups -- hive backup prepare `+scope+` --output `+drillOut+` --json </dev/null >'$d'/out 2>&1 & echo $! >'$d'/pid; wait $!; echo $? >'$d'/status' </dev/null >/dev/null 2>&1
	for i in $(seq 100); do [ -s $d/pid ] && break; sleep 0.05; done
	pid=$(cat $d/pid)
	held=
	for i in $(seq 6000); do
		if find `+drillOut+` -type f -newer $d/began -size +16M 2>/dev/null | grep -q .; then kill -STOP $pid; held=1; break; fi
		if [ -s $d/status ]; then break; fi
		sleep 0.01
	done
	[ -n "$held" ] && break
	# The service still confirms the restart of an earlier capture.
	grep -q '`+captureBusy+`' $d/out || break
	sleep 1
done
if [ -z "$held" ]; then echo "the capture was never held:"; cat $d/out; kill -KILL $pid 2>/dev/null; exit 1; fi
state=$(in-zone drill systemctl --user is-active bulk.service || true)
if [ "$state" = active ]; then echo "held while bulk is still active"; kill -KILL $pid; exit 1; fi
echo $pid`)
	lines := strings.Split(out, "\n")
	return lines[len(lines)-1]
}

// resume continues a held capture and returns its exit status and output.
// A restart that fails takes the service's whole wait for health.
func (m *machine) resume(t *testing.T, pid string) string {
	t.Helper()
	out := m.must(t, `d=`+drillDir+`
kill -CONT `+pid+` 2>/dev/null || true
for i in $(seq 3000); do [ -s $d/status ] && break; sleep 0.1; done
echo "exit=$(cat $d/status 2>/dev/null || echo none)"
cat $d/out`)
	t.Logf("held capture ->\n%s", out)
	return out
}

// published lists the generations of the drill output, without staging.
func (m *machine) published(t *testing.T) string {
	t.Helper()
	return m.must(t, "ls "+drillOut+" && cat "+drillOut+"/"+backup.LatestName)
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }
