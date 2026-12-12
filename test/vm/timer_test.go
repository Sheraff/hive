//go:build vm

package vm

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

// A real systemd timer checks automatic apps. Every request that
// overlaps a running check must observe at least one later pull. A
// rejected build should cause just one failed startup across all
// competing signals, scheduled checks and future ticks.
func TestTimer(t *testing.T) {
	chain(t,
		step{"the machine of TestRegistry, and the machine's timer", timerInstall},
		step{"a tick during a run that was asked for, a good image", timerDuringAsk},
		step{"an ask during a run of the timer's, a good image", timerAskDuringRun},
		step{"an image pushed during a run of the timer's", timerPushedMeanwhile},
		step{"a tick of the timer", timerTick},
	)
}

func TestTimerApply(t *testing.T) {
	chain(t,
		step{"the machine of TestRegistry", timerMachine},
		step{"hive apply and a tick", timerApply},
		step{"hive restart waits for a run of the timer's", timerRestartWaits},
		step{"the timer stopped by hand", timerStopped},
		step{"what the chain measured", timerMeasured},
	)
}

func TestTimerBrokenAskFirst(t *testing.T) {
	chain(t,
		step{"the machine of TestRegistry", timerMachine},
		step{"a tick during a failing signal, then more ticks", timerBrokenAskFirst},
		step{"what the chain measured", timerMeasured},
	)
}

func TestTimerBrokenTickFirst(t *testing.T) {
	chain(t,
		step{"the machine of TestRegistry", timerMachine},
		step{"a signal during a failing tick, then a different publication", timerBrokenTickFirst},
		step{"what the chain measured", timerMeasured},
	)
}

const (
	restartWaits    = "The zone apps is updating right now. The restart of one begins when that update has ended."
	timerNotActive  = "hive-update.timer is not active: nothing looks for newer images when nobody asks. Run: sudo hive setup"
	timerNotEnabled = "hive-update.timer is not enabled: it would not run after the next boot. Run: sudo hive setup"
)

// timerZones are the zones of the machine.
var timerZones = []string{"alpha", "apps", "beta", "hooks"}

// ticked checks what a tick came to: the exit status of the timer's unit,
// which is 0 when no zone's update failed, and what the unit wrote in its
// journal since a moment, which has every one of lines. A run in which
// Hive restored the previous image is a failure of that zone's
// update.
func (m *machine) ticked(t *testing.T, when, since string, got answer, status int, lines ...string) {
	t.Helper()
	record := fmt.Sprintf("%s | a tick: the timer's unit, started | exit %d | %.1f s", when, got.status, got.took)
	m.measured = append(m.measured, record)
	t.Log(record)
	if (got.status != 0) != (status != 0) {
		t.Errorf("%s: the timer's unit ended with status %d after %.1f s, want %d:\n%s", when, got.status, got.took, status, got.out)
	}
	said := m.must(t, `journalctl --no-pager -o cat -u hive-update.service --since '`+since+`' | grep -v '^Starting \|^Finished \|^Failed to start \|^hive-update.service: ' || true`)
	t.Logf("%s, the journal of the timer's unit:\n%s", when, said)
	testkit.Wants(t, when+", the journal of the timer's unit", said+"\n", lines...)
}

// The machine is installed as the one of TestRegistry. It has
// hive's timer, every half hour, and no zone has a timer or a unit for
// updates: hive's are not there, and Podman's own are neither enabled nor
// running.
func timerInstall(t *testing.T, m *machine) {
	automaticMachine(t, m)
	got := m.must(t, `systemctl show hive-update.timer --property=ActiveState,UnitFileState,Unit,FragmentPath,TimersCalendar,AccuracyUSec,NextElapseUSecRealtime | sed 's/ ; next_elapse=.*}/ }/'
echo "the next half hour: $(date -u -d "@$(( ($(date +%s) / 1800 + 1) * 1800 ))" '+%a %Y-%m-%d %H:%M:%S UTC')"
systemctl show hive-update.service --property=Type,UnitFileState,ActiveState
systemctl show hive.service --property=TimeoutStopUSec`)
	next := ""
	for line := range strings.SplitSeq(got, "\n") {
		if rest, ok := strings.CutPrefix(line, "the next half hour: "); ok {
			next = rest
		}
	}
	t.Logf("the machine's timer:\n%s", got)
	testkit.Wants(t, "the machine's timer", got,
		"ActiveState=active\n", "UnitFileState=enabled\n", "Unit=hive-update.service\n", "FragmentPath=/etc/systemd/system/hive-update.timer\n",
		"TimersCalendar={ OnCalendar=*-*-* *:00/30:00 }\n", "AccuracyUSec=1s\n", "NextElapseUSecRealtime="+next+"\n",
		"Type=oneshot\n", "UnitFileState=static\n", "TimeoutStopUSec=21min")
	for _, zone := range timerZones {
		got := m.must(t, `in-zone `+zone+` systemctl --user show hive-update.timer hive-update.service podman-auto-update.timer podman-auto-update.service --property=Id,LoadState,ActiveState | grep . | paste -sd' ' | sed 's/ Id=/\nId=/g'
echo "Podman's own timer is $(in-zone `+zone+` systemctl --user is-enabled podman-auto-update.timer 2>&1)"
in-zone `+zone+` systemctl --user list-timers --all --no-legend | awk '{print "a timer: " $(NF-1) " starts " $NF}' | grep -v '^a timer: [0-9a-f]\{64\}-' || true`)
		// The other timers of a zone are those of the containers' health
		// checks, which the script leaves out.
		t.Logf("the zone %s:\n%s", zone, got)
		testkit.Wants(t, "the zone "+zone, got+"\n",
			"Id=hive-update.timer LoadState=not-found ActiveState=inactive\n", "Id=hive-update.service LoadState=not-found ActiveState=inactive\n",
			"Id=podman-auto-update.timer LoadState=loaded ActiveState=inactive\n", "Id=podman-auto-update.service LoadState=loaded ActiveState=inactive\n",
			"Podman's own timer is disabled\n")
		if strings.Contains(got, "a timer: ") {
			t.Errorf("the zone %s has a timer of its own:\n%s", zone, got)
		}
	}
	check := m.must(t, asOwner+`owner `+hive+` check`)
	testkit.Wants(t, "hive check", check, "ok    updates: the machine's timer, hive-update.timer, which has hive look for newer images in every zone every half hour, is active and enabled\n", " checks, all hold.")
	wantsNot(t, "hive check", check, "hive-update.service")
}

// timerMachine is the plain install of that machine, for the chains that
// begin there.
func timerMachine(t *testing.T, m *machine) { automaticMachine(t, m) }

// The last step of those chains: nothing has started Podman's own unit or
// timer in any zone, and the record of the chain, whole.
func timerMeasured(t *testing.T, m *machine) {
	m.podmansOwn(t)
	m.allHealthy(t)
	t.Log("what the chain measured:\n" + strings.Join(m.measured, "\n"))
}

// podmansOwn checks Podman's own unit and timer for updates: in the whole
// chain, nothing has enabled or started either in any zone.
func (m *machine) podmansOwn(t *testing.T) {
	t.Helper()
	for _, zone := range timerZones {
		got := m.must(t, `echo "Podman's own timer is $(in-zone `+zone+` systemctl --user is-enabled podman-auto-update.timer 2>&1), $(in-zone `+zone+` systemctl --user is-active podman-auto-update.timer podman-auto-update.service | paste -sd' '); $(journalctl --no-pager -o cat _UID=$(id -u hive-`+zone+`) | grep -c 'podman-auto-update') lines about it in the zone's journal"`)
		if got != "Podman's own timer is disabled, inactive inactive; 0 lines about it in the zone's journal" {
			t.Errorf("the zone %s: %s", zone, got)
		}
	}
}

// allHealthy checks that every app of the machine is up and healthy.
func (m *machine) allHealthy(t *testing.T) {
	t.Helper()
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "apps", "one", "two")
	m.healthy(t, "beta", "site")
	m.healthy(t, "hooks", "asker")
}

// notHolding is the lines of "hive check" about checks that do not hold.
func notHolding(check string) string {
	var lines []string
	for line := range strings.SplitSeq(check, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "ok") && strings.TrimSpace(line) != "" {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n")
}

// one has a good newer image and is asked for, and a tick comes 0,
// 1, 3 and 5 seconds after the ask. The tick does not join the run that is
// going: it gets the run after it, which finds nothing newer. Two runs, the
// caller is told "updated", and the app is started once.
//
// At 0 seconds either can be first: when the tick is, its run deploys the
// image, and the ask has the run after it and is told "up to date".
func timerDuringAsk(t *testing.T, m *machine) {
	for _, gap := range []float64{0, 1, 3, 5} {
		when := fmt.Sprintf("a good image: a tick %g s after an ask", gap)
		m.clearOfTick(t, 40)
		two := m.started(t, "apps", "two")
		number := m.push(t, "one", "good")
		since := m.now(t)
		asks := []ask{{who: "asker", app: "one"}, {who: "timer", after: gap}}
		got := m.round(asks...)
		words := []string{updatedWords}
		if gap == 0 {
			words = []string{updatedWords, "up to date"}
		}
		m.told(t, when, asks[0], got[0], 0, words...)
		m.ticked(t, when, since, got[1], 0)
		m.runs(t, when, "one", number)
		m.startsOf(t, when, since, "one", once)
		m.runsOfPodman(t, when, since, 3)
		if m.started(t, "apps", "two") != two {
			t.Errorf("%s: the app two, which had no newer image, was restarted", when)
		}
		m.dangling(t, when, 0)
	}
}

// The all-zones check collects only dangling images. Verified and
// previous releases stay named. Single-app requests never run a prune.
func (m *machine) dangling(t *testing.T, when string, want int) {
	t.Helper()
	got := m.must(t, `in-zone apps podman images --filter dangling=true --format '{{.ID}}' | wc -l`)
	record := fmt.Sprintf("%s | images of the zone without a name | %s", when, got)
	m.measured = append(m.measured, record)
	t.Log(record)
	if got != strconv.Itoa(want) {
		t.Errorf("%s: the zone apps has %s images without a name, want %d:\n%s", when, got, want, m.must(t, `in-zone apps podman images --all`))
	}
}

func timerBrokenAskFirst(t *testing.T, m *machine)  { timerBroken(t, m, false) }
func timerBrokenTickFirst(t *testing.T, m *machine) { timerBroken(t, m, true) }

func timerBroken(t *testing.T, m *machine, timerFirst bool) {
	m.clearOfTick(t, 150)
	one := m.started(t, "apps", "one")
	old := m.must(t, "echo "+buildOf("two"))
	broken := m.push(t, "two", "broken")
	since := m.now(t)
	signal := ask{who: "asker", app: "two"}
	tick := ask{who: "timer"}
	first, second := signal, tick
	if timerFirst {
		first, second = tick, signal
	}
	going := m.meanwhile(first)
	m.must(t, until(30, `[[ `+buildOf("two")+` == `+broken+` ]]`, "the failed candidate starts"))
	overlap := m.round(second)[0]
	if timerFirst {
		m.ticked(t, "failing tick", since, <-going, 1, restoredTwo)
		m.told(t, "overlapping signal", signal, overlap, 1, "skipped, rejected build")
	} else {
		m.told(t, "failing signal", signal, <-going, 1, rolledBackWords)
		m.ticked(t, "overlapping tick", since, overlap, 0, rejectedTwo)
	}
	r := savedRelease(t, m, "two")
	if r.LastRejectedDigest() == "" || r.Held || r.Pending != "" {
		t.Fatal(r)
	}
	stable := m.started(t, "apps", "two")
	for i := 0; i < 2; i++ {
		then := m.now(t)
		m.ticked(t, "later tick", then, m.round(tick)[0], 0, rejectedTwo)
	}
	m.runs(t, "after repeated checks", "two", old)
	m.runsOfPodman(t, "two later sweeps and the overlap", since, 7)
	m.startsOf(t, "only one failed start and one restore", since, "two", rolledBack)
	if stable != m.started(t, "apps", "two") || one != m.started(t, "apps", "one") {
		t.Fatal("a rejected image restarted a healthy container")
	}
	if got := m.must(t, `in-zone apps systemctl --user show two.service --property=NRestarts --value`); got != "0" {
		t.Fatalf("systemd restart loop: %s", got)
	}
	fixed := m.push(t, "two", "good")
	since = m.now(t)
	m.ticked(t, "a different build", since, m.round(tick)[0], 0, updatedTwo)
	m.runs(t, "after a different publication", "two", fixed)
	m.startsOf(t, "after a different publication", since, "two", once)
	m.dangling(t, "after a different publication", 0)
	if savedRelease(t, m, "two").LastRejectedDigest() != r.LastRejectedDigest() {
		t.Fatal("lost the original rejection")
	}
}

// one has a good newer image, a tick begins a run, and the app is
// asked for 0.2, 1 and 3 seconds later. The run that is going began before
// the ask, so the ask does not use it: it gets the run after it, which
// finds nothing newer, and says so with status 0. The app is started once.
//
// (At 0.2 seconds the ask can still be first at hive's service: its run
// then deploys the image, and it is told "updated".)
func timerAskDuringRun(t *testing.T, m *machine) {
	for _, gap := range []float64{0.2, 1, 3} {
		when := fmt.Sprintf("a good image: an ask %g s after a tick", gap)
		m.clearOfTick(t, 40)
		number := m.push(t, "one", "good")
		since := m.now(t)
		asks := []ask{{who: "timer"}, {who: "asker", app: "one", after: gap}}
		got := m.round(asks...)
		m.ticked(t, when, since, got[0], 0, updatedOne+"\n")
		if gap < 1 {
			m.told(t, when, asks[1], got[1], 0, "up to date", updatedWords)
		} else {
			m.told(t, when, asks[1], got[1], 0, "up to date")
		}
		m.runsOfPodman(t, when, since, 3)
		m.runs(t, when, "one", number)
		m.startsOf(t, when, since, "one", once)
		m.dangling(t, when, 0)
	}
}

// An image is pushed while a run of the timer's is going, and
// nobody asks for it. The run that is going may have looked for it before
// it was there, and then the run of the next tick deploys it; or it came to
// two after the push and deployed it itself (once in 29 runs of this step up
// to 2026-12-11), and then the next tick finds nothing newer. (The first run
// is long because the image of one waits before it starts the app.)
func timerPushedMeanwhile(t *testing.T, m *machine) {
	const when = "an image pushed during a run of the timer's"
	m.clearOfTick(t, 50)
	slow := m.push(t, "one", "slow")
	since := m.now(t)
	m.must(t, `systemctl start --no-block hive-update.service`)
	m.must(t, until(30, `[[ `+buildOf("one")+` == `+slow+` ]]`, "Podman starts one with its slow image"))
	newer := m.push(t, "two", "good")
	if state := m.must(t, `systemctl show --property=ActiveState --value hive-update.service`); state != "activating" {
		t.Fatalf("the timer's unit is %s after the other image was pushed: the run with the slow image has ended, and this step measured nothing", state)
	}
	// The run that is going ends.
	m.clearOfTick(t, 0)
	m.runs(t, when+", after the run that was going", "one", slow)
	first := m.must(t, `echo `+buildOf("two"))
	record := fmt.Sprintf("%s | after the run that was going | two runs the image %s; the one pushed meanwhile is %s", when, first, newer)
	m.measured = append(m.measured, record)
	t.Log(record)

	got := m.round(ask{who: "timer"})
	m.ticked(t, when+", the next tick", since, got[0], 0, updatedOne+"\n", updatedTwo+"\n")
	m.runs(t, when+", after the next tick", "one", slow)
	m.runs(t, when+", after the next tick", "two", newer)
	m.startsOf(t, when, since, "one", once)
	m.startsOf(t, when, since, "two", once)
	m.runsOfPodman(t, when, since, 4)
	m.dangling(t, when, 0)
}

// "hive apply" next to the timer.
//
// An apply that arrives while a run of the timer's is going says what it
// waits for, and works when that run has ended: a run of the timer's is a
// run like any other.
//
// A tick while an apply works is answered like every ask then: no zone is
// updated, and the timer's unit ends as failed with that sentence in its
// journal. The apply here restarts every zone's user manager (the file that
// each zone reads as /etc/hosts was changed by hand, and hive puts its own
// back), and the tick comes at the first of those restarts: no run is cut
// by one. The image that waited is deployed by the next tick.
func timerApply(t *testing.T, m *machine) {
	when := "hive apply during a run of the timer's"
	m.clearOfTick(t, 90)
	slow := m.push(t, "one", "slow")
	since := m.now(t)
	m.must(t, `systemctl start --no-block hive-update.service`)
	m.must(t, until(30, `[[ `+buildOf("one")+` == `+slow+` ]]`, "Podman starts one with its slow image"))
	out := m.must(t, `rm -f /tmp/apply.*
`+hive+` apply --all >/tmp/apply.out 2>&1; echo "status $?"
echo "the timer's unit, when the apply ended: $(systemctl show --property=ActiveState,Result --value hive-update.service | paste -sd' ')"
cat /tmp/apply.out`)
	t.Logf("%s:\n%s", when, out)
	testkit.Wants(t, when, out, "status 0\n", applyWaits+"\n", "Nothing to change.", " checks, all hold.")
	m.runs(t, when, "one", slow)
	m.startsOf(t, when, since, "one", once)
	m.runsOfPodman(t, when, since, 1)

	when = "a tick while hive apply restarts the user managers"
	waiting := m.push(t, "one", "good")
	before := m.must(t, `echo `+buildOf("one"))
	manager := m.must(t, `systemctl show --property=ActiveEnterTimestampMonotonic --value user@`+strconv.Itoa(appsID)+`.service`)
	since = m.now(t)
	out = m.must(t, `rm -f /tmp/apply.*
echo '# a line that hive did not write' >>/etc/hive/zone-hosts
(
	for i in $(seq 600); do
		grep -q '^  alpha: restart its user manager' /tmp/apply.out 2>/dev/null && break
		sleep 0.1
	done
	systemctl start hive-update.service >/dev/null 2>&1
	echo "the tick: status $?" >/tmp/apply.tick
) &
`+hive+` apply --all >/tmp/apply.out 2>&1; echo "status $?"
wait
cat /tmp/apply.tick
echo "the user manager of apps $(systemctl show --property=ActiveEnterTimestampMonotonic --value user@`+strconv.Itoa(appsID)+`.service)"
echo "the timer is $(systemctl is-active hive-update.timer)"
echo "--- the journal of the timer's unit"
journalctl --no-pager -o cat -u hive-update.service --since '`+since+`'
echo "--- hive apply"
cat /tmp/apply.out`)
	t.Logf("%s:\n%s", when, out)
	testkit.Wants(t, when, out, "status 0\nthe tick: status 1\n", "the timer is active\n", "\n"+busyWords+"\n",
		"  apps: restart its user manager, and with it its containers, for the new settings\n", " checks, all hold.")
	wantsNot(t, when, out, "the user manager of apps "+manager+"\n", "The zone ")
	m.runsOfPodman(t, when, since, 0)
	m.runs(t, when, "one", before)
	m.allHealthy(t)

	when = "the tick after the apply"
	since = m.now(t)
	got := m.round(ask{who: "timer"})
	m.ticked(t, when, since, got[0], 0, updatedOne+"\n")
	m.runs(t, when, "one", waiting)
	m.startsOf(t, when, since, "one", once)
	m.dangling(t, when, 0)
}

// "hive restart --app one" during a run of the timer's: it says what it
// waits for, and restarts the app when the run has ended.
func timerRestartWaits(t *testing.T, m *machine) {
	const when = "hive restart --app one during a run of the timer's"
	m.clearOfTick(t, 40)
	slow := m.push(t, "one", "slow")
	since := m.now(t)
	m.must(t, `systemctl start --no-block hive-update.service`)
	m.must(t, until(30, `[[ `+buildOf("one")+` == `+slow+` ]]`, "Podman starts one with its slow image"))
	out := m.must(t, asOwner+`owner `+hive+` restart --app one >/tmp/restart.out 2>&1; echo "status $?"
echo "the timer's unit, when the restart ended: $(systemctl show --property=ActiveState,Result --value hive-update.service | paste -sd' ')"
cat /tmp/restart.out`)
	t.Logf("%s:\n%s", when, out)
	testkit.Wants(t, when, out, "status 0\n", restartWaits+"\n")
	m.runs(t, when, "one", slow)
	m.startsOf(t, when, since, "one", "began to start 2, started 2, failed to start 0")
	m.clearOfTick(t, 0)
	m.runsOfPodman(t, when, since, 2)
}

// The machine's timer, stopped by hand and then disabled: "hive
// check" says so, "hive apply" has nothing to change (the timer is not its
// own to install), and "hive setup" mends it. No app is restarted by any of
// it.
func timerStopped(t *testing.T, m *machine) {
	m.clearOfTick(t, 30)
	one := m.started(t, "apps", "one")
	for _, tt := range []struct{ how, problem string }{
		{"stop", timerNotActive},
		{"disable", timerNotEnabled},
	} {
		when := "the machine's timer, after systemctl " + tt.how
		m.must(t, `systemctl `+tt.how+` hive-update.timer 2>&1`)
		check, status := m.sh(asOwner + `owner ` + hive + ` check`)
		t.Logf("%s, hive check (status %d): its lines that do not hold:\n%s", when, status, notHolding(check))
		if status != 1 || !strings.Contains(check, "FAIL  updates: ") || !strings.Contains(check, "\n      "+tt.problem+"\n") || strings.Count(check, "FAIL") != 2 {
			t.Errorf("%s, hive check ended with status %d:\n%s\nwant status 1 and one check that fails:\n%s", when, status, check, tt.problem)
		}
		dry := m.must(t, asOwner+`owner `+hive+` apply --all --dry-run`)
		testkit.Wants(t, when+", the dry run", dry, "Nothing to change.")
		out := m.must(t, fresh+" setup")
		testkit.Wants(t, when+", hive setup", out, "hive-update.timer is enabled and runs: every half hour, hive looks for newer images in every zone.")
		if got := m.must(t, `echo $(systemctl is-enabled hive-update.timer) $(systemctl is-active hive-update.timer)`); got != "enabled active" {
			t.Errorf("%s, and then hive setup: the timer is %s", when, got)
		}
		check = m.must(t, asOwner+`owner `+hive+` check`)
		testkit.Wants(t, when+", hive check after hive setup", check, " checks, all hold.")
	}
	if m.started(t, "apps", "one") != one {
		t.Errorf("the app one was restarted while the timer was mended")
	}
}

// A real tick. one has a good newer image that nobody asks for. The
// machine's clock is put four seconds before the next half hour, with its
// time synchronisation switched off: the machine's timer ticks, hive's
// service updates every zone, and the run of the zone apps deploys the
// image.
//
// The timer may be a second late by its own file (AccuracySec=1s), and a
// few more on a host that is busy: tickLate is what the step allows.
func timerTick(t *testing.T, m *machine) {
	const (
		when     = "a tick of the timer, with a good image waiting"
		tickLate = 5
	)
	m.clearOfTick(t, 30)
	number := m.push(t, "one", "good")
	since := m.must(t, `timedatectl set-ntp false
date -s "@$(( ($(date +%s) / 1800 + 1) * 1800 - 4 ))" >/dev/null
date '+%Y-%m-%d %H:%M:%S'`)
	journal := `journalctl --no-pager -o cat -u hive-update.service --since '` + since + `'`
	m.must(t, until(60, journal+` | grep -q '^Starting hive-update.service'`, "the timer starts its unit"))
	m.must(t, until(120, journal+` | grep -q '^Finished hive-update.service\|^hive-update.service: Failed with result'`, "the timer's unit ends"))
	got := m.must(t, `echo "the timer's unit: $(systemctl show --property=ActiveState,Result --value hive-update.service | paste -sd' ')"
last=$(systemctl show hive-update.timer --property=LastTriggerUSec --value)
echo "the timer's last tick is $(( $(date -d "$last" +%s) % 1800 )) s after a half hour"
echo "--- the journal of the timer's unit"
`+journal+`
echo "--- the journal of hive's service"
journalctl --no-pager -o cat -u hive.service --since '`+since+`'`)
	t.Logf("%s:\n%s", when, got)
	head, journals, _ := strings.Cut(got, "\n--- the journal of the timer's unit\n")
	units, services, _ := strings.Cut(journals, "\n--- the journal of hive's service\n")
	const updatedLine = updatedOne + "\n"
	if !strings.HasPrefix(head, "the timer's unit: success inactive\n") || !strings.Contains(units+"\n", updatedLine) || !strings.Contains(services, "hive-update-v1 one ") || !strings.Contains(services, `"outcome":"updated"`) {
		t.Errorf("%s: expected a successful tick, a recorded deployment and the timer journal line\n%s", when, updatedLine)
	}
	rest, _, _ := strings.Cut(strings.TrimPrefix(head, "the timer's unit: success inactive\nthe timer's last tick is "), " s after a half hour")
	if late, err := strconv.Atoi(rest); err != nil || late < 0 || late > tickLate {
		t.Errorf("%s: the timer's last tick is %q s after a half hour, want at most %d", when, rest, tickLate)
	}
	for _, zone := range timerZones {
		got := m.must(t, `uid=$(id -u hive-`+zone+`)
echo "pulls $(journalctl --no-pager -o cat _UID=$uid --since '`+since+`' | grep -c '^Started hive-call-.*podman pull --quiet')"
echo "native $(journalctl --no-pager -o cat _UID=$uid --since '`+since+`' | grep -c 'podman auto-update\|podman-auto-update')"`)
		pulls := 0
		if zone == "apps" {
			pulls = 2
		}
		if got != fmt.Sprintf("pulls %d\nnative 0", pulls) {
			t.Errorf("%s, zone %s: %s, expected %d pulls and no native auto-update", when, zone, got, pulls)
		}
	}
	m.runs(t, when, "one", number)
	m.startsOf(t, when, since, "one", once)
	m.dangling(t, when, 0)
	m.podmansOwn(t)
	m.allHealthy(t)
	record := when + " | nobody asked | the image " + number + " runs"
	m.measured = append(m.measured, record)
	t.Log("what the chain measured:\n" + strings.Join(m.measured, "\n"))
}
