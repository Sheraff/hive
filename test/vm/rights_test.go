//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/testkit"
)

// A right on hive: an app whose hive.conf says "may = update" asks hive's
// service, from inside its container, for the update of an app of another
// zone. Next to the apps of the other tests (testdata/vm):
//
//	hooks/asker      User=1000:1000, has the right and the socket
//	hooks/rooted     root in its container, has the right and the socket
//	hooks/bystander  an app of the same zone with the right, which is its
//	                 zone's, and without the socket
//	beta/target      automatic app in another zone, with a guest-only registry
//
// The apps ask with the hive command itself, which their files mount at
// /hive: the same requests on the same socket as any other client's.
//
// Two tests, each a chain on a machine of its own, next to the others and at
// the same time. TestRights looks at how the right and the socket come to a
// zone of a machine that runs, at what is asked through them, and at how
// they leave. TestRightsReboot begins with a plain install of the same apps
// with the right and the socket (rightsInstalled), and has what a zone can
// reach then, and a reboot. One alone:
//
//	go test -tags vm -v -count=1 -run 'TestRights$' ./test/vm
func TestRights(t *testing.T) {
	chain(t,
		step{"a zone is given hive's socket, on a machine that runs", rightsInstall},
		step{"what the app may ask, and what its container sees", rightsAsk},
		step{"the owner's hive status, timed", rightsTiming},
		step{"two asks at once", rightsAtOnce},
		step{"what is refused before anything changes", rightsRefusals},
		step{"the socket taken out of the zone, and given again", rightsTakenAway},
		step{"hive set up again, its service and its socket restarted", rightsServiceRestarted},
	)
}

func TestRightsReboot(t *testing.T) {
	chain(t,
		step{"a machine with its apps, a zone that asks hive among them", rightsInstalled},
		step{"the isolation promise, for the zone that asks", func(t *testing.T, m *machine) { isolationOf(t, m, "hooks", "asker") }},
		step{"reboot", rightsReboot},
	)
}

const (
	// The zone hooks publishes in the block of the ID 2003.
	hooksID = 2003
	// The user 1000 of a container of that zone, on the machine.
	askerID = hooksID*65536 + 999
	// The line that gives a container the folder of hive's socket, and the
	// one that gives the test's apps a client to ask with.
	socketMount = "/run/hive:/run/hive:ro"
	clientMount = "/usr/local/bin/hive:/hive:ro"

	mayUpdate = "[rights]\n# This app has other apps updated when their image was built.\nmay = update\n"

	updatedWords = "updated"
)

var (
	asker     = appFile{name: "asker", port: 20300, who: "User=1000:1000\n", mounts: []string{socketMount, clientMount}, bare: true}
	rooted    = appFile{name: "rooted", port: 20301, mounts: []string{socketMount, clientMount}, bare: true}
	bystander = appFile{name: "bystander", port: 20302}
)

// without is an app's file before it is given the socket: the client only.
func without(a appFile) appFile {
	a.mounts = []string{clientMount}
	return a
}

// asks runs the hive command in the container of an app ("zone/name") and
// returns what it printed and its exit status.
func (m *machine) asks(app, arguments string) (string, int) {
	zone, name, _ := strings.Cut(app, "/")
	out, status := m.sh(`in-zone ` + zone + ` podman exec ` + name + ` /hive ` + arguments + ` 2>&1`)
	return strings.TrimSpace(out), status
}

// Prepare the target in this guest's registry, independently from Hive.
func (m *machine) newImage(t *testing.T) string {
	t.Helper()
	m.clearOfTick(t, 20)
	return m.push(t, "target", "good")
}

func installTarget(t *testing.T, m *machine) string {
	t.Helper()
	setupRegistry(t, m)
	first := m.newImage(t)
	m.put(t, "zones/beta/target/target.container", managedRegistryApp("target", 20120, 18))
	m.put(t, "zones/beta/target/hive.conf", guardedConf)
	m.sendConfig(t)
	m.applyOK(t)
	return first
}

// clearOfTick is called before a part of a chain that lasts so many seconds
// and must have no tick of the machine's timer in it. The timer ticks at
// every half hour of the machine's clock. When the next tick is closer than
// the part is long, this waits for it to pass; and it waits for what the
// timer started, the update of every zone, to end.
//
// The timer itself is left alone: it runs on every machine of every chain,
// as on a real one.
func (m *machine) clearOfTick(t *testing.T, seconds int) {
	t.Helper()
	out := m.must(t, fmt.Sprintf(`left=$(( 1800 - $(date +%%s) %% 1800 ))
if (( left <= %d )); then
	echo "a tick of the timer is $left s away: waiting for it to pass"
	sleep $(( left + 3 ))
fi
for i in $(seq 1500); do
	case $(systemctl show --property=ActiveState --value hive-update.service) in
	inactive|failed) exit 0 ;;
	esac
	sleep 1
done
echo "the update of every zone, which the timer started, did not end"; exit 1`, seconds))
	if out != "" {
		t.Log(out)
	}
}

// imageOf is the build number of the image that the target runs.
func (m *machine) imageOf(t *testing.T) string {
	t.Helper()
	return m.must(t, `in-zone beta podman inspect --format '{{index .Config.Labels "build"}}' target`)
}

// now is the time of the machine, to the microsecond, for a look at the
// journal from here on: journalctl --since takes it so.
func (m *machine) now(t *testing.T) string {
	t.Helper()
	return m.must(t, `date '+%Y-%m-%d %H:%M:%S.%6N'`)
}

// startedOnce reads the journal of the zone hooks since a moment, and wants
// each of the zone's three apps started exactly once in it, with no start
// that failed.
func (m *machine) startedOnce(t *testing.T, when, since string) {
	t.Helper()
	journal := m.must(t, fmt.Sprintf(`journalctl --no-pager -o cat _UID=%d --since '%s' | grep -E '(asker|rooted|bystander)\.service|Dependency failed' || true`, hooksID, since))
	t.Logf("the journal of the zone hooks about its apps, %s:\n%s", when, journal)
	for _, app := range []string{"asker", "rooted", "bystander"} {
		if n := strings.Count(journal, "Starting "+app+".service"); n != 1 {
			t.Errorf("%s: %s.service began to start %d times, want once", when, app, n)
		}
		if n := strings.Count(journal, "Started "+app+".service"); n != 1 {
			t.Errorf("%s: %s.service was started %d times, want once", when, app, n)
		}
	}
	wantsNot(t, "the journal of the zone hooks, "+when, journal, "Failed to start", "Dependency failed", "operation timed out")
}

// hooksNow says which containers the zone hooks runs, and since when.
func (m *machine) hooksNow(t *testing.T) string {
	t.Helper()
	return m.started(t, "hooks", "asker") + m.started(t, "hooks", "rooted") + m.started(t, "hooks", "bystander")
}

// othersNow is the same for the apps of the zones that ask nothing.
func (m *machine) othersNow(t *testing.T) string {
	t.Helper()
	return m.started(t, "alpha", "web") + m.started(t, "alpha", "api") + m.started(t, "beta", "site")
}

// A machine runs its apps, a zone of three among them that asks
// nothing yet. Then the zone is given the right, in the three, and two of
// them the socket:
// the dry run says what that restarts, and the apply restarts that zone and
// no other.
func rightsInstall(t *testing.T, m *machine) {
	for _, app := range []appFile{without(asker), without(rooted), bystander} {
		m.put(t, "zones/hooks/"+app.name+"/"+app.name+".container", app.text())
	}
	installed(t, m)
	// A machine without an app that asks hive has the table all the same,
	// with no zone in it, and no zone has the folder of the socket.
	if table := m.must(t, `grep -v '^#' /etc/hive/zone-rights | grep . || true; stat -c '%a %U:%G' /etc/hive/zone-rights`); table != "644 root:root" {
		t.Errorf("the table of a machine where no app has a right:\n%s", table)
	}
	if got := m.must(t, `grep -l 'hive.socket\|/run/hive' /etc/systemd/system/user@*.service.d/hive-zone.conf || true`); got != "" {
		t.Errorf("these zones are given the folder of hive's socket, and no app asks hive:\n%s", got)
	}
	m.healthy(t, "hooks", "asker", "bystander", "rooted")
	if got, ok := m.tryInApp("hooks/asker", "ls -d /run/hive"); ok {
		t.Errorf("a container of a zone that asks nothing has %s", got)
	}

	first := installTarget(t, m)
	if got := m.imageOf(t); got != first {
		t.Fatalf("target runs the image %s, want the one that was built, %s", got, first)
	}
	hooksBefore, othersBefore, targetBefore := m.hooksNow(t), m.othersNow(t), m.started(t, "beta", "target")
	alphaDropIn := m.must(t, `md5sum /etc/systemd/system/user@2000.service.d/hive-zone.conf /etc/systemd/system/user@2001.service.d/hive-zone.conf`)

	// The right, and the way to the socket.
	for _, app := range []appFile{asker, rooted, bystander} {
		m.put(t, "zones/hooks/"+app.name+"/"+app.name+".container", app.text())
		m.put(t, "zones/hooks/"+app.name+"/hive.conf", mayUpdate)
	}
	m.sendConfig(t)
	const (
		noteAsker     = "zones/hooks/asker/hive.conf: asker reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request."
		noteBystander = "zones/hooks/bystander/hive.conf: bystander is given a right on hive, and its .container file has no line for hive's socket, so its container cannot ask. To use the right: Volume=" + socketMount
		noteRooted    = "zones/hooks/rooted/hive.conf: rooted reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request."
	)
	dry := m.must(t, hive+" apply --all --dry-run")
	t.Log("the dry run of the config that gives the right:\n" + dry)
	testkit.Wants(t, "the dry run", dry,
		"rights: replace /etc/hive/zone-rights: its content differs",
		"hooks: restart its user manager, and with it its containers, for the new settings",
		noteAsker, noteRooted, noteBystander)
	// The files of the two apps are installed before the restart, which is
	// the zone's last line: no app is started a second time after it.
	wantsNot(t, "the dry run", dry, "alpha: ", "beta: ", "firewall: ", "proxy: ", "(re)start ", "make the zone's systemd read its units again")
	if file, restart := strings.Index(dry, "hooks: replace /etc/containers/systemd/users/2003/rooted.container"), strings.Index(dry, "hooks: restart its user manager"); file < 0 || file > restart {
		t.Errorf("the dry run does not install the apps' files before it restarts the user manager:\n%s", dry)
	}
	if m.hooksNow(t) != hooksBefore {
		t.Error("the dry run restarted an app of the zone hooks")
	}

	since := m.now(t)
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply", out, noteAsker, noteRooted, noteBystander)
	m.healthy(t, "hooks", "asker", "bystander", "rooted")
	m.active(t, "after the apply that gave the right", 0, "hooks/asker", "hooks/rooted", "hooks/bystander")
	// Each app of the zone was started once: from its new file, by the
	// restart of the user manager.
	m.startedOnce(t, "in the apply that gave the zone the socket", since)
	// The zone that was given the socket was restarted, as the dry run
	// said. Nothing of any other zone was: not its apps, not its settings.
	if m.hooksNow(t) == hooksBefore {
		t.Error("the zone hooks was not restarted for its new settings")
	}
	if now := m.othersNow(t); now != othersBefore {
		t.Errorf("giving the zone hooks a right restarted apps of other zones:\nbefore %s\nnow    %s", othersBefore, now)
	}
	if m.started(t, "beta", "target") != targetBefore {
		t.Error("giving the zone hooks a right restarted the app target")
	}
	if now := m.must(t, `md5sum /etc/systemd/system/user@2000.service.d/hive-zone.conf /etc/systemd/system/user@2001.service.d/hive-zone.conf`); now != alphaDropIn {
		t.Error("giving the zone hooks a right changed the settings of other zones")
	}

	// What is installed for it: one line of the table, three lines of the
	// zone's own settings, and an order at boot.
	table := m.must(t, `cat /etc/hive/zone-rights`)
	testkit.Wants(t, "the table", table, "\n# for asker, bystander, rooted\nhooks = update")
	if lines := m.must(t, `grep -v '^#' /etc/hive/zone-rights | grep .`); lines != "hooks = update" {
		t.Errorf("the table gives:\n%s", lines)
	}
	settings := fmt.Sprintf("/etc/systemd/system/user@%d.service.d/hive-zone.conf", hooksID)
	if got := m.must(t, `grep -h 'hive.socket\|/run/hive' `+settings+` | grep -v '^#'`); got != "Wants=hive.socket\nAfter=hive.socket\nBindReadOnlyPaths=/run/hive" {
		t.Errorf("the settings of the zone hooks say of the socket:\n%s", got)
	}
	if got := m.must(t, `grep -l 'hive.socket\|/run/hive' /etc/systemd/system/user@*.service.d/hive-zone.conf`); got != settings {
		t.Errorf("the zones that are given the folder of the socket:\n%s", got)
	}
	order := m.must(t, fmt.Sprintf(`systemctl show user@%d.service --property=After --property=Wants`, hooksID))
	for _, line := range strings.Split(order, "\n") {
		if !strings.Contains(" "+strings.SplitN(line, "=", 2)[1]+" ", " hive.socket ") {
			t.Errorf("the user manager of the zone hooks does not wait for hive's socket: %s", line)
		}
	}

	// The checks know which zone must have the folder.
	check := m.must(t, hive+" check")
	testkit.Wants(t, "hive check", check,
		"ok    rights: what each zone may ask of hive's service is installed as the config has it (/etc/hive/zone-rights)",
		"ok    hooks: as the zone's user, this machine and the home network cannot be reached (",
		"ok    hooks: as the zone's user, names resolve, the internet is reached, and the folder of hive's socket is there for the app that asks hive (",
		"ok    hooks: as a user inside a container (one of the zone's sub-IDs), names resolve, the internet is reached, and the folder of hive's socket is there for the app that asks hive (",
		"ok    alpha: as the zone's user, this machine, the home network and hive's socket cannot be reached (",
		"ok    beta: as a user inside a container (one of the zone's sub-IDs), this machine, the home network and hive's socket cannot be reached (",
	)
	if again := m.applyOK(t); !strings.Contains(again, "Nothing to change.") {
		t.Errorf("a second apply finds something to change:\n%s", again)
	}
}

// rightsInstalled gives a machine its apps, among them the zone that asks,
// with its right and its socket, and the app that is updated, for the chain
// that begins there. How the right and the socket come to a zone of a
// machine that runs is looked at once, by rightsInstall, on the machine of
// TestRights.
func rightsInstalled(t *testing.T, m *machine) {
	for _, app := range []appFile{asker, rooted, bystander} {
		m.put(t, "zones/hooks/"+app.name+"/"+app.name+".container", app.text())
		m.put(t, "zones/hooks/"+app.name+"/hive.conf", mayUpdate)
	}
	installed(t, m)
	m.healthy(t, "hooks", "asker", "bystander", "rooted")
	m.active(t, "after the first hive apply", 0, "hooks/asker", "hooks/rooted", "hooks/bystander")
	first := installTarget(t, m)
	if got := m.imageOf(t); got != first {
		t.Fatalf("target runs the image %s, want the one that was built, %s", got, first)
	}
	for _, app := range []string{"hooks/asker", "hooks/rooted"} {
		if out, status := m.asks(app, "release update --signal --app target"); status != 0 || out != "target: up to date" {
			t.Errorf("%s, hive release update --signal --app target: status %d\n%s", app, status, out)
		}
	}
}

// From inside its container, the app has another zone's app
// updated, and is refused everything else. Its container has the folder of
// the socket and nothing more of the machine; the third app of its zone
// has nothing.
func rightsAsk(t *testing.T, m *machine) {
	// What the two containers see.
	for _, app := range []struct {
		name, id string
	}{{"hooks/asker", "1000:1000"}, {"hooks/rooted", "0:0"}} {
		saw := m.inApp(t, app.name, `echo "who $(id -u):$(id -g)"
echo "capabilities $(grep CapEff /proc/self/status | cut -f2)"
echo "in-the-folder $(ls -A /run/hive | tr '\n' ' ')"
echo "folder $(stat -c '%A %U:%G' /run/hive)"
echo "socket $(stat -c '%A %U:%G' /run/hive/hive.sock)"
echo "mount $(awk '$5 == "/run/hive" {print $4, $6}' /proc/self/mountinfo)"
echo "of-the-machine's-run $(ls -d /run/systemd /run/user /run/dbus /run/sshd.pid /run/caddy /run/hive/../hive 2>/dev/null | tr '\n' ' ')"
echo "in-run $(ls -A /run | tr '\n' ' ')."`)
		t.Logf("what the container of %s sees:\n%s", app.name, saw)
		testkit.Wants(t, "the container of "+app.name, saw,
			"who "+app.id+"\n",
			"capabilities 0000000000000000\n",
			"in-the-folder hive.sock \n",
			"folder drwxr-xr-x nobody:nobody\n",
			"socket srw-rw-rw- nobody:nobody\n",
			// The mount is the folder hive of the machine's /run, and
			// nothing else of it.
			"mount /hive ro,nosuid,nodev,noexec,relatime\n",
			"of-the-machine's-run /run/hive/../hive \n",
			// What else the container's own /run holds is Podman's.
			"in-run .containerenv hive podman-init .")
		// The folder cannot be written, and the socket cannot be removed
		// or replaced, by root of a container either.
		for _, command := range []string{"touch /run/hive/mine", "rm /run/hive/hive.sock", "mv /run/hive/hive.sock /run/hive/other", "chmod 600 /run/hive/hive.sock"} {
			m.refusedInApp(t, app.name, command)
		}
	}
	if got := m.must(t, `ls -A /run/hive; stat -c '%a %U' /run/hive/hive.sock`); got != "hive.sock\n666 root" {
		t.Errorf("on the machine, the folder of the socket has:\n%s", got)
	}
	// The third app of the zone has no line for the socket: there is no
	// socket anywhere in its container. (Its zone does have the folder: a
	// process of the zone outside a container is the zone, to hive.)
	if got := m.inApp(t, "hooks/bystander", `ls -d /run/hive 2>/dev/null || true
find / -path /proc -prune -o -name 'hive.sock' -print 2>/dev/null`); got != "" {
		t.Errorf("the container of bystander, which has no line for the socket, has:\n%s", got)
	}

	// No newer image waits: the answer is one line about the app.
	before, site := m.started(t, "beta", "target"), m.started(t, "beta", "site")
	if out, status := m.asks("hooks/asker", "release update --signal --app target"); status != 0 || out != "target: up to date" {
		t.Errorf("asker, hive release update --signal --app target, with no newer image: status %d\n%s", status, out)
	}
	if m.started(t, "beta", "target") != before {
		t.Error("target was restarted with no newer image")
	}

	// A newer image waits: the app of the other zone is replaced by it.
	// Asked by the app that is 1000:1000 in its container, then by the one
	// that is root in its own.
	for _, app := range []string{"hooks/asker", "hooks/rooted"} {
		image := m.newImage(t)
		before := m.started(t, "beta", "target")
		out, status := m.asks(app, "release update --signal --app target")
		if status != 0 || out != "target: "+updatedWords {
			t.Fatalf("%s, hive release update --signal --app target, with a newer image: status %d\n%s", app, status, out)
		}
		if got := m.imageOf(t); got != image {
			t.Errorf("after the update that %s asked for, target runs the image %s, want the newer one, %s", app, got, image)
		}
		if m.started(t, "beta", "target") == before {
			t.Errorf("after the update that %s asked for, target is the container it was", app)
		}
		m.healthy(t, "beta", "site", "target")
		m.active(t, "after an update that an app asked for", 0, "beta/target", "beta/site")
	}
	if m.started(t, "beta", "site") != site {
		t.Error("the updates of target restarted site, which had no newer image")
	}

	// Any other client: the zone's own user on the machine, with curl. The
	// answer is the stream that the hive command reads.
	stream := m.must(t, `in-zone hooks curl -s --unix-socket /run/hive/hive.sock -X POST 'http://hive/v2/update/signal?app=target'`)
	if stream != `{"out":"target: up to date\n"}`+"\n"+`{"exit":0}` {
		t.Errorf("the zone's user, with curl, was answered:\n%s", stream)
	}

	// Everything else is refused, with who the caller is to hive and what
	// it may ask. Nothing is said of the machine.
	asked := []struct{ action, command string }{
		{"status", "status"}, {"status", "status --app target --json"}, {"logs", "logs --app target"}, {"check", "check"},
		{"restart", "restart --app target"}, {"shell", "shell --app target -- id"}, {"dry-run", "apply --all --dry-run"}, {"apply", "apply --all"},
		{"prune", "prune"},
	}
	for _, who := range []struct{ app, caller string }{
		{"hooks/asker", fmt.Sprintf("the zone hooks (ID %d, a user inside one of its containers)", askerID)},
		{"hooks/rooted", fmt.Sprintf("the zone hooks (ID %d)", hooksID)},
	} {
		for _, a := range asked {
			out, status := m.asks(who.app, a.command)
			want := fmt.Sprintf("hive refuses %s: the zone hooks may not ask for %q. It may ask for: update.", who.caller, a.action)
			if strings.HasSuffix(a.command, " --json") {
				// The error document must reveal no app or host fields
				// beyond the target the caller supplied.
				var doc map[string]any
				if status != 1 || json.Unmarshal([]byte(out), &doc) != nil || len(doc) != 4 ||
					doc["app"] != "target" || doc["ok"] != false || doc["outcome"] != "refused" || doc["error"] != want {
					t.Errorf("%s, hive %s: status %d\n%s\nexpected only a refusal for target with error %q", who.app, a.command, status, out, want)
				}
				continue
			}
			if status != 1 || out != want {
				t.Errorf("%s, hive %s: status %d\n%s\nwant:\n%s", who.app, a.command, status, out, want)
			}
		}
	}
	// An app that is not there: that, and no list of the apps that are.
	if out, status := m.asks("hooks/asker", "release update --signal --app nothing"); status != 1 || out != "There is no app nothing." {
		t.Errorf("asker, hive release update --signal --app nothing: status %d\n%s", status, out)
	}
	// The owner is told more, as before.
	ownerSays, _ := m.sh(asOwner + `owner ` + hive + ` release update --app nothing`)
	testkit.Wants(t, "the owner's answer about an app that is not there", ownerSays, "There is no app nothing in "+configDir+". The apps are: ", "asker", "target")

	// An app that Podman does not update for anybody.
	if out, status := m.asks("hooks/asker", "release update --signal --app web"); status != 1 || out != "web: skipped, no Hive update policy" {
		t.Errorf("asker, hive release update --signal --app web: status %d\n%s", status, out)
	}

	// The service's journal has who asked for what, by zone.
	journal := m.must(t, `journalctl -b -u hive.service --no-pager -o cat | grep 'the zone hooks' | sort | uniq -c`)
	t.Log("the service's journal about the zone hooks:\n" + journal)
	testkit.Wants(t, "the service's journal", journal,
		fmt.Sprintf("the zone hooks (ID %d, a user inside one of its containers): POST /v2/update/signal?app=target", askerID),
		fmt.Sprintf("the zone hooks (ID %d): POST /v2/update/signal?app=target", hooksID),
		fmt.Sprintf("REFUSED the zone hooks (ID %d, a user inside one of its containers): GET /v1/status", askerID),
		fmt.Sprintf("REFUSED the zone hooks (ID %d): POST /v2/preview?intent=all", hooksID),
		fmt.Sprintf("REFUSED the zone hooks (ID %d): POST /v2/apply?intent=all", hooksID))

	// A zone without the right cannot even try: it has no socket.
	out, status := m.sh(`in-zone alpha ` + hive + ` release update --signal --app target 2>&1`)
	if status != 1 || !strings.Contains(out, "there is no socket /run/hive/hive.sock") {
		t.Errorf("the zone alpha, hive release update --signal --app target: status %d\n%s", status, out)
	}
}

// Two asks at the same moment are two runs of Podman, one after
// the other: one replaces the app, the other finds nothing newer, and both
// succeed. Without the service's own order (README, "One update of a zone
// at a time") the second caller was told that Podman did not look at the
// app, with status 1.
func rightsAtOnce(t *testing.T, m *machine) {
	image := m.newImage(t)
	since := m.must(t, `date '+%Y-%m-%d %H:%M:%S'`)
	out := m.must(t, `
for n in 1 2; do
	( in-zone hooks podman exec asker /hive release update --signal --app target >/tmp/at-once-$n 2>&1; echo "status $?" >>/tmp/at-once-$n ) &
done
wait
for n in 1 2; do echo "$(tr '\n' ' ' </tmp/at-once-$n)."; done`)
	answers := strings.Split(out, "\n")
	sort.Strings(answers)
	want := []string{"target: up to date status 0 .", "target: " + updatedWords + " status 0 ."}
	if len(answers) != 2 || answers[0] != want[0] || answers[1] != want[1] {
		t.Errorf("two asks at once were answered:\n%s\nwant:\n%s", out, strings.Join(want, "\n"))
	}
	if got := m.imageOf(t); got != image {
		t.Errorf("target runs the image %s, want the newer one, %s", got, image)
	}
	// The app was started once, and no start of it was cut short. (The
	// container that is replaced ends with the stop signal, which systemd
	// calls a failure of the old one: that line is there for every update.)
	journal := m.must(t, `journalctl --no-pager -o cat _UID=2001 --since '`+since+`' | grep 'target\.service' || true`)
	t.Log("the journal of the zone beta about target.service:\n" + journal)
	if n := strings.Count(journal, "Started target.service"); n != 1 {
		t.Errorf("target.service was started %d times for two asks at once, want once", n)
	}
	if n := strings.Count(journal, "Starting target.service"); n != 1 {
		t.Errorf("target.service began to start %d times for two asks at once, want once", n)
	}
	wantsNot(t, "the journal of the zone beta", journal, "Control process exited", "code=killed", "result 'signal'", "status=1/FAILURE")
	m.healthy(t, "beta", "site", "target")
	m.active(t, "after two asks at once", 0, "beta/target")
}

// The line for the socket without the right, a zone in which one
// app has the right and another does not, and another way to the socket are
// refused when the config is read. Nothing changes. One refusal of each
// kind: the unit tests have them all (internal/config).
func rightsRefusals(t *testing.T, m *machine) {
	hooksBefore, othersBefore := m.hooksNow(t), m.othersNow(t)
	web, err := readConfig(m, "zones/alpha/web/web.container")
	if err != nil {
		t.Fatal(err)
	}
	withLine := func(line string) string {
		return strings.Replace(web, "PublishPort=", line+"\nPublishPort=", 1)
	}
	const refusedRight = `this is the folder of the socket of hive's service, and the app is given no right on hive: its hive.conf has no line "may" under [rights]. Only an app with that line is given the way to the socket. Add it ("may = update"), or remove this line.`
	cases := []struct {
		name  string
		files map[string]string
		want  string
	}{
		{"an app of another zone, with the line and no right", map[string]string{"zones/alpha/web/web.container": withLine("Volume=" + socketMount)},
			"zones/alpha/web/web.container: Volume=" + socketMount + ": " + refusedRight},
		// A right is its zone's: an app of a zone that has one, without it.
		{"an app without the right, in the zone that has it", map[string]string{"zones/hooks/bystander/hive.conf": "# This app asks nothing of hive.\n"},
			`zones/hooks/bystander/hive.conf: bystander is in the zone hooks, where asker has the right "update" on hive, and does not have it. A right is its zone's, because hive knows a caller by its zone's user ID alone: give bystander the right too ("may = update" under [rights]), or move it to another zone.`},
		{"the folder through PodmanArgs=", map[string]string{"zones/hooks/asker/asker.container": strings.Replace(asker.text(), "Volume="+socketMount, "PodmanArgs=--volume /run/hive:/run/hive", 1)},
			"the way to hive's socket is a Volume= line, not through PodmanArgs=: hive would not see it. Write: Volume=" + socketMount},
		{"a right that no app can be given", map[string]string{"zones/hooks/asker/hive.conf": "[rights]\nmay = update restart\n"},
			`zones/hooks/asker/hive.conf, line 2: "restart" cannot be given to an app. What an app may ask of hive is: update.`},
	}
	for _, c := range cases {
		kept := map[string]string{}
		for file, content := range c.files {
			kept[file], _ = readConfig(m, file)
			m.put(t, file, content)
		}
		m.sendConfig(t)
		out, status := m.apply()
		if status != 1 || !strings.Contains(out, c.want) || strings.Contains(out, "Making ") {
			t.Errorf("%s: hive apply ended with status %d and does not refuse with:\n%s\n--- it printed:\n%s", c.name, status, c.want, out)
		} else {
			t.Logf("%s:\n%s", c.name, strings.TrimSpace(out))
		}
		for file, content := range kept {
			if content == "" {
				m.drop(t, file)
			} else {
				m.put(t, file, content)
			}
		}
	}
	// The dry run refuses in the same words.
	m.put(t, "zones/alpha/web/web.container", withLine("Volume="+socketMount))
	m.sendConfig(t)
	if out, status := m.sh(hive + " apply --all --dry-run"); status != 1 || !strings.Contains(out, "has 1 problem") || !strings.Contains(out, refusedRight) || !strings.Contains(out, "Nothing was changed.") {
		t.Errorf("the dry run of a refused config: status %d\n%s", status, out)
	}
	m.put(t, "zones/alpha/web/web.container", web)

	// A zone with the right, in its two apps, and no line for the socket is
	// not refused: it is a note, and the apps cannot ask. (Only the dry
	// run.)
	m.put(t, "zones/alpha/web/hive.conf", mayUpdate)
	m.put(t, "zones/alpha/api/hive.conf", mayUpdate)
	m.sendConfig(t)
	out, status := m.sh(hive + " apply --all --dry-run")
	if status != 0 || !strings.Contains(out, "zones/alpha/web/hive.conf: web is given a right on hive, and its .container file has no line for hive's socket, so its container cannot ask. To use the right: Volume="+socketMount) {
		t.Errorf("an app with the right and without the line: status %d\n%s", status, out)
	}
	m.drop(t, "zones/alpha/web/hive.conf")
	m.drop(t, "zones/alpha/api/hive.conf")
	// The machine's /run is an app's to mount, with a Volume= line, a
	// Mount= line or PodmanArgs=: in a zone that is not given the socket,
	// the zone's own /run has nothing of hive. (Only the dry run.)
	m.put(t, "zones/alpha/web/web.container", withLine("Volume=/run:/host-run:ro\nVolume=/proc/1/root:/machine:ro\nMount=type=bind,source=/run,destination=/other-run\nPodmanArgs=-v /run/user:/users"))
	m.sendConfig(t)
	if out, status := m.sh(hive + " apply --all --dry-run"); status != 0 || !strings.Contains(out, "alpha: replace /etc/containers/systemd/users/2000/web.container") {
		t.Errorf("the machine's /run in an app of a zone without the socket: status %d\n%s", status, out)
	}
	if got := m.must(t, `in-zone alpha ls -A /run | tr '\n' ' '`); strings.Contains(got, "hive") {
		t.Errorf("the zone alpha, which has no app that asks hive, has in its /run: %s", got)
	} else {
		t.Logf("the /run of the zone alpha holds: %s", got)
	}
	m.put(t, "zones/alpha/web/web.container", web)

	// Nothing was changed by any of them.
	m.sendConfig(t)
	if out := m.applyOK(t); !strings.Contains(out, "Nothing to change.") {
		t.Errorf("after the refusals, an apply of the config as it was finds something to change:\n%s", out)
	}
	if m.hooksNow(t) != hooksBefore || m.othersNow(t) != othersBefore {
		t.Error("the refused applies restarted apps")
	}
	if got := m.must(t, `grep -v '^#' /etc/hive/zone-rights | grep .`); got != "hooks = update" {
		t.Errorf("after the refusals, the table gives:\n%s", got)
	}
}

// The socket is taken away from one app, and the zone keeps it for
// the other; then the socket from both and the right from the zone, which
// takes the socket out of the zone: the service refuses the zone from that
// apply on, the zone is
// restarted once, every app of it starts once and none fails to, and no
// container has the socket any more. Then both are given again, and again
// every app of the zone starts once.
func rightsTakenAway(t *testing.T, m *machine) {
	othersBefore, targetBefore := m.othersNow(t), m.started(t, "beta", "target")
	allowed := func(app string) {
		t.Helper()
		if out, status := m.asks(app, "release update --signal --app target"); status != 0 || out != "target: up to date" {
			t.Errorf("%s, hive release update --signal --app target, with the right: status %d\n%s", app, status, out)
		}
	}
	noSocket := func(when string, apps ...string) {
		t.Helper()
		for _, app := range apps {
			if got, ok := m.tryInApp("hooks/"+app, "ls -d /run/hive"); ok {
				t.Errorf("%s, the container of %s has %s", when, app, got)
			}
			if out, status := m.asks("hooks/"+app, "release update --signal --app target"); status != 1 || !strings.Contains(out, "there is no socket /run/hive/hive.sock") {
				t.Errorf("%s, %s, hive release update --signal --app target: status %d\n%s", when, app, status, out)
			}
		}
	}
	others := func(when string) {
		t.Helper()
		if now := m.othersNow(t); now != othersBefore || m.started(t, "beta", "target") != targetBefore {
			t.Errorf("%s: an app of another zone was restarted", when)
		}
	}
	settings := fmt.Sprintf("/etc/systemd/system/user@%d.service.d/hive-zone.conf", hooksID)

	// From one app of the two. Its file loses the line of the socket, and
	// it keeps the right, which is its zone's; the zone still has the
	// socket, for the other, so the zone's settings stay, and that one app
	// is started again.
	rootedBefore, bystanderBefore := m.started(t, "hooks", "rooted"), m.started(t, "hooks", "bystander")
	m.put(t, "zones/hooks/asker/asker.container", without(asker).text())
	m.sendConfig(t)
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply", out,
		"hooks: replace /etc/containers/systemd/users/2003/asker.container: its content differs",
		"hooks: (re)start asker.service with the new settings",
		"zones/hooks/asker/hive.conf: asker is given a right on hive, and its .container file has no line for hive's socket, so its container cannot ask.",
		"zones/hooks/rooted/hive.conf: rooted reaches hive's socket, and its zone, hooks, may ask hive to check any automatic app on this machine, one app per request.")
	wantsNot(t, "hive apply", out, "restart its user manager", "rights: ")
	if got := m.must(t, `grep -B1 '^hooks' /etc/hive/zone-rights`); got != "# for asker, bystander, rooted\nhooks = update" {
		t.Errorf("with the socket in rooted alone, the table says:\n%s", got)
	}
	m.healthy(t, "hooks", "asker", "bystander", "rooted")
	noSocket("after the socket was taken from asker", "asker")
	allowed("hooks/rooted")
	if m.started(t, "hooks", "rooted") != rootedBefore || m.started(t, "hooks", "bystander") != bystanderBefore {
		t.Error("taking the socket from asker restarted the other apps of its zone")
	}

	// From both, and the right from the zone: the socket leaves the zone.
	// The dry run names the one restart, after the file.
	m.put(t, "zones/hooks/rooted/rooted.container", without(rooted).text())
	for _, app := range []string{"asker", "rooted", "bystander"} {
		m.drop(t, "zones/hooks/"+app+"/hive.conf")
	}
	m.sendConfig(t)
	dry := m.must(t, hive+" apply --all --dry-run")
	t.Log("the dry run of the config that takes the socket out of the zone:\n" + dry)
	testkit.Wants(t, "the dry run", dry, "rights: replace /etc/hive/zone-rights: its content differs",
		"hooks: replace "+settings+": its content differs",
		"hooks: replace /etc/containers/systemd/users/2003/rooted.container: its content differs",
		"hooks: restart its user manager, and with it its containers, for the new settings")
	wantsNot(t, "the dry run", dry, "alpha: ", "beta: ", "(re)start ", "reaches hive's socket")
	if file, restart := strings.Index(dry, "rooted.container"), strings.Index(dry, "hooks: restart its user manager"); file > restart {
		t.Errorf("the dry run restarts the user manager before the file of rooted is installed:\n%s", dry)
	}
	allowed("hooks/rooted") // a dry run takes nothing away

	since := m.now(t)
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply", out, "hooks: restart its user manager, and with it its containers, for the new settings")
	// The apps run, each started once, from its file without the socket:
	// no start failed for a folder that the zone no longer has.
	m.healthy(t, "hooks", "asker", "bystander", "rooted")
	m.active(t, "after the socket was taken out of the zone", 0, "hooks/asker", "hooks/rooted", "hooks/bystander")
	m.startedOnce(t, "in the apply that took the socket out of the zone", since)
	// The socket is gone: from the containers, from the zone, from the
	// zone's settings.
	noSocket("after the socket was taken out of the zone", "asker", "rooted")
	if got := m.must(t, `in-zone hooks ls -A /run | tr '\n' ' '`); strings.Contains(got, "hive") {
		t.Errorf("after the socket was taken out, the zone hooks has in its /run: %s", got)
	}
	if got := m.must(t, `grep -l 'hive.socket\|/run/hive' /etc/systemd/system/user@*.service.d/hive-zone.conf || true`); got != "" {
		t.Errorf("after the socket was taken out, these zones are given its folder:\n%s", got)
	}
	// And the right is refused. Nothing of the zone reaches the socket any
	// more, so the test asks as the zone's user from outside the zone's
	// view of the machine, which no process of the zone has.
	if got := m.must(t, `grep -v '^#' /etc/hive/zone-rights | grep . || true`); got != "" {
		t.Errorf("after the right was taken away, the table gives:\n%s", got)
	}
	answer := m.must(t, fmt.Sprintf(`setpriv --reuid %d --regid %d --clear-groups curl -s --unix-socket /run/hive/hive.sock -X POST 'http://hive/v2/update/signal?app=target'`, hooksID, hooksID))
	if want := fmt.Sprintf(`{"error":"hive refuses the zone hooks (ID %d): the zone hooks may not ask for \"update\". No right on hive is given to it."}`, hooksID); answer != want {
		t.Errorf("the zone hooks, without the right, was answered:\n%s\nwant:\n%s", answer, want)
	}
	others("after the socket was taken out of the zone hooks")
	check := m.must(t, hive+" check")
	testkit.Wants(t, "hive check", check, "ok    hooks: as the zone's user, this machine, the home network and hive's socket cannot be reached (")

	// Given again, the right to the zone and the socket to both: the zone
	// is restarted once more, and again every app of it starts once, from
	// its new file.
	for _, app := range []appFile{asker, rooted, bystander} {
		m.put(t, "zones/hooks/"+app.name+"/"+app.name+".container", app.text())
		m.put(t, "zones/hooks/"+app.name+"/hive.conf", mayUpdate)
	}
	m.sendConfig(t)
	since = m.now(t)
	m.applyOK(t)
	m.healthy(t, "hooks", "asker", "bystander", "rooted")
	m.active(t, "after the socket was given again", 0, "hooks/asker", "hooks/rooted", "hooks/bystander")
	m.startedOnce(t, "in the apply that gave the socket again", since)
	allowed("hooks/asker")
	allowed("hooks/rooted")
	if got, ok := m.tryInApp("hooks/bystander", "ls -d /run/hive"); ok {
		t.Errorf("after the socket was given again, the container of bystander has %s", got)
	}
	others("after the socket was given to the zone hooks again")
}

// The owner's "hive status", timed: three runs. Nothing is asserted. The
// number is compared by hand with the one of the commit before the service
// was given its limits.
func rightsTiming(t *testing.T, m *machine) {
	t.Log(m.must(t, asOwner+`owner `+hive+` status >/dev/null
s=$(date +%s%N); for i in $(seq 3); do owner `+hive+` status >/dev/null || exit 1; done; e=$(date +%s%N)
echo "3 runs of hive status as the owner: $(( (e-s)/3000000 )) ms each"`))
}

// Hive is set up again, as for a newer hive, and its socket's unit
// is restarted, which makes the socket again. The containers that have its
// folder go on asking, without a restart of their own.
func rightsServiceRestarted(t *testing.T, m *machine) {
	hooksBefore := m.hooksNow(t)
	look := `stat -c 'socket %i' /run/hive/hive.sock; stat -c 'folder %i' /run/hive; systemctl show hive.service --property=MainPID`
	before := m.must(t, look)
	out := m.must(t, fresh+" setup")
	testkit.Wants(t, "hive setup", out, "hive.service is restarted: the installed program answers from now on.", "hive's service answers.")
	ask := func(when string) {
		t.Helper()
		for _, app := range []string{"hooks/asker", "hooks/rooted"} {
			if out, status := m.asks(app, "release update --signal --app target"); status != 0 || out != "target: up to date" {
				t.Errorf("%s, %s, hive release update --signal --app target: status %d\n%s", when, app, status, out)
			}
		}
	}
	ask("after hive setup")

	// What "hive setup" does when the socket's unit has changed.
	m.must(t, `systemctl stop hive.service && systemctl restart hive.socket`)
	after := m.must(t, look)
	t.Logf("the socket, its folder and the service, before:\n%s\nafter:\n%s", before, after)
	b, a := strings.Split(before, "\n"), strings.Split(after, "\n")
	if a[0] == b[0] {
		t.Error("the socket is the file it was: the restart of its unit did not make it again, and this step shows nothing")
	}
	if a[1] != b[1] {
		t.Error("the folder of the socket was made again")
	}
	ask("after a restart of hive.socket")
	image := m.newImage(t)
	if out, status := m.asks("hooks/asker", "release update --signal --app target"); status != 0 || out != "target: "+updatedWords || m.imageOf(t) != image {
		t.Errorf("after a restart of hive.socket, hive release update --signal --app target with a newer image: status %d\n%s", status, out)
	}
	if m.hooksNow(t) != hooksBefore {
		t.Error("an app of the zone hooks was restarted")
	}
}

// After a reboot that nobody logs in after, the zone that asks is
// up with its socket, which was there before the zone started, and the app
// asks as before.
func rightsReboot(t *testing.T, m *machine) {
	m.restart(t)
	times := m.must(t, fmt.Sprintf(`
for unit in hive.socket user@%d.service; do
	echo "$unit $(systemctl show "$unit" --property=ActiveState --value) $(systemctl show "$unit" --property=ActiveEnterTimestampMonotonic --value)"
done
echo "first-login $(journalctl -b -u 'ssh*' --no-pager -o short-monotonic | grep -m1 'Accepted publickey' | sed 's/^\[ *\([0-9]*\)\.\([0-9]*\)\].*/\1\2/')"`, hooksID))
	t.Log("times since boot, in microseconds:\n" + times)
	var socket, manager, login int
	fmt.Sscanf(times, "hive.socket active %d\nuser@2003.service active %d\nfirst-login %d", &socket, &manager, &login)
	if socket == 0 || manager == 0 || login == 0 || socket > manager || manager > login {
		t.Errorf("want hive's socket active before the user manager of the zone hooks, and that one before the first login:\n%s", times)
	}
	// Logging in proves the manager was started at boot. Its containers
	// may still be running their first health check on a busy guest.
	m.settled(t, "after the reboot", 30*time.Second, "hooks", "asker", "bystander", "rooted")
	m.settled(t, "after the reboot", 30*time.Second, "beta", "site", "target")
	m.healthy(t, "hooks", "asker", "bystander", "rooted")
	m.healthy(t, "beta", "site", "target")
	m.active(t, "after the reboot", 0, "hooks/asker", "hooks/rooted", "hooks/bystander", "beta/target")

	if got := m.inApp(t, "hooks/asker", "ls -A /run/hive"); got != "hive.sock" {
		t.Errorf("after the reboot, the container of asker has in /run/hive: %q", got)
	}
	if got, ok := m.tryInApp("hooks/bystander", "ls -d /run/hive"); ok {
		t.Errorf("after the reboot, the container of bystander has %s", got)
	}
	image := m.newImage(t)
	if out, status := m.asks("hooks/asker", "release update --signal --app target"); status != 0 || out != "target: "+updatedWords || m.imageOf(t) != image {
		t.Errorf("after the reboot, asker, hive release update --signal --app target with a newer image: status %d\n%s", status, out)
	}
	if out, status := m.asks("hooks/rooted", "status"); status != 1 || !strings.Contains(out, `may not ask for "status". It may ask for: update.`) {
		t.Errorf("after the reboot, rooted, hive status: status %d\n%s", status, out)
	}
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply after the reboot", out, "Nothing to change.")

	// No start of a unit of the zone ran out of time, in any boot (the
	// same look as the end of every chain has for its two zones).
	if timedOut := m.must(t, fmt.Sprintf(`journalctl --no-pager -o short-iso _UID=%d | grep -E 'start(-post)? operation timed out' || true`, hooksID)); timedOut != "" {
		t.Errorf("A UNIT WAS LEFT STARTING in the zone hooks:\n%s", timedOut)
	}
	t.Run("isolation still holds", func(t *testing.T) { isolationOf(t, m, "hooks", "asker") })
}

// readConfig returns a file of the working copy of the config folder, or
// "" when it is not there.
func readConfig(m *machine, file string) (string, error) {
	content, err := os.ReadFile(filepath.Join(m.config, file))
	if os.IsNotExist(err) {
		return "", nil
	}
	return string(content), err
}
