//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/testkit"
)

// Updates from a registry: what a caller of "hive release update" is told, how many
// times the app was started for it, and which image runs in the end.
//
// The machine has a registry of its own (the script "registry" next to this
// file says where it listens and why the zones reach it), and next to the
// apps of the other tests:
//
//	apps/one, apps/two  automatic: their images are pushed to the
//	                    machine's registry by the steps, good ones, broken
//	                    ones (never healthy) and slow ones
//	hooks/asker         has the right "update" and the socket, and asks from
//	                    inside its container, as in TestRights
//
// Avoid unrelated half-hour checks while measuring an individual signal.
// Timer tests make the same measurement with an overlapping tick.
func TestRegistry(t *testing.T) {
	chain(t,
		step{"a registry in the machine, and two apps that update from it", registryInstall},
		step{"a good image, asked for by the owner and by a zone", registryGood},
		step{"a broken image, asked for twice", registryBroken},
		step{"a fixed image pushed over the broken one", registryFixed},
		step{"a good image and a broken one, in both orders", registryGoodAndBroken},
		step{"what the chain measured", registryMeasured},
	)
}

func TestRegistryMeanwhile(t *testing.T) {
	chain(t,
		step{"a registry in the machine, and two apps that update from it", func(t *testing.T, m *machine) { automaticMachine(t, m) }},
		step{"two apps with newer images, asked for at once", registryTwoApps},
		step{"an image pushed while a run is going", registryPushedMeanwhile},
		step{"hive apply waits for an update to end", registryApplyWaits},
		step{"prune while a broken image starts", registryStuck},
		step{"what the chain measured", registryMeasured},
	)
}

const (
	// The registry of the machine (the script "registry").
	registryAt = "203.0.113.2"
	// The zone apps publishes in the block of the ID 2004.
	appsID           = 2004
	portOne, portTwo = 20400, 20401
	// TimeoutStartSec of the two apps, in seconds.
	limitOne, limitTwo = 40, 10

	// The timer and an owner zone check show the same results. A
	// receiver sees only the short reply for its requested app.
	updatedOne  = "UPDATED   apps/one   The new image passed startup checks."
	updatedTwo  = "UPDATED   apps/two   The new image passed startup checks."
	restoredOne = "RESTORED   apps/one   Startup failed. Hive restored the verified image."
	restoredTwo = "RESTORED   apps/two   Startup failed. Hive restored the verified image."
	rejectedOne = "SKIPPED   apps/one   Hive rejected this image in an earlier deployment."
	rejectedTwo = "SKIPPED   apps/two   Hive rejected this image in an earlier deployment."
	pausedOne   = "SKIPPED   apps/one   Automatic updates are paused."

	rolledBackWords = "startup failed, verified image restored"
	applyWaits      = "hive apply waits for the automatic check of one to end, and begins then. No other update and no restart begins meanwhile."
	busyWords       = `"hive apply" or "hive prune" is changing this machine right now. Try again when it is done.`

	// What the zone's journal has about an app that was started once, and
	// about one whose newer image did not start and was rolled back: the
	// try, which failed, and the start of the previous image.
	once       = "began to start 1, started 1, failed to start 0"
	rolledBack = "began to start 2, started 1, failed to start 1"
	untouched  = "began to start 0, started 0, failed to start 0"
)

// registryApp is the file of an app of these chains: the file of the other
// test apps (testdata/vm/zones/alpha/web), with an image of the machine's
// registry, AutoUpdate=registry, and a health check that asks the image for
// its number. limit is its TimeoutStartSec, and stay the seconds its
// container stays up before the unit counts as started (stayLine).
func registryApp(name string, port, limit, stay int) string {
	return fmt.Sprintf(`[Unit]
Description=%[1]s, a test app

[Container]
ContainerName=%[1]s
Image=`+registryAt+`/%[1]s:latest
AutoUpdate=registry
# Serves the image's /www: /www/version says which image this is.
Exec=httpd -f -p 8080 -h /www
PublishPort=127.0.0.1:%[2]d:8080

ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true
RunInit=true

HealthCmd=wget -q -O /dev/null http://127.0.0.1:8080/version
HealthInterval=30s
HealthTimeout=5s
HealthStartupCmd=wget -q -O /dev/null http://127.0.0.1:8080/version
HealthStartupInterval=2s
HealthStartupTimeout=5s

[Service]
Restart=on-failure
TimeoutStartSec=%[3]d
ExecStartPost=/usr/bin/podman wait --condition=healthy %%N
%[4]s

[Install]
WantedBy=default.target
`, name, port, limit, stayLine(stay))
}

// push builds an image of an app (good, broken or slow) and pushes it to
// the machine's registry, over the tag that the app's file names. It
// returns the number of the image: its label "build", and what a good one
// answers at /version.
func (m *machine) push(t *testing.T, app, kind string) string {
	t.Helper()
	return m.must(t, `registry build `+app+` `+kind+` && registry push `+app)
}

// buildOf is, in a script of the machine, the number of the image that the
// container of an app runs; nothing when there is no such container.
func buildOf(app string) string {
	return `$(in-zone apps podman inspect --format '{{index .Config.Labels "build"}}' ` + app + ` 2>/dev/null)`
}

// until ends a script of the machine: it waits for a condition, looked at a
// few times a second, and fails when it has not come.
func until(seconds int, condition, what string) string {
	return fmt.Sprintf(`
for i in $(seq %d); do
	if %s; then exit 0; fi
	sleep 0.2
done
echo "this did not come in %d s: %s"; exit 1`, seconds*5, condition, seconds, what)
}

// runs checks which image an app of the zone apps runs, by its number, that
// it answers with it, and that its unit counts as started over a healthy
// container.
func (m *machine) runs(t *testing.T, when, app, number string) {
	t.Helper()
	port := map[string]int{"one": portOne, "two": portTwo}[app]
	got := m.must(t, fmt.Sprintf(`echo "image `+buildOf(app)+`"
echo "answers $(curl -s -m 5 http://127.0.0.1:%[2]d/version)"
echo "unit $(in-zone apps systemctl --user show %[1]s.service --property=ActiveState,SubState --value | paste -sd' ')"
echo "container $(in-zone apps podman ps --all --filter name='^%[1]s$' --format '{{.Status}}' | sed 's/.*(\(.*\))$/\1/')"`, app, port))
	want := "image " + number + "\nanswers " + number + "\nunit active running\ncontainer healthy"
	if got != want {
		t.Errorf("%s, the app %s:\n%s\nwant:\n%s", when, app, got, want)
	}
}

// ask is one ask for the update of an app.
type ask struct {
	// who asks: "owner", with the hive command on the machine, or an app
	// of the zone hooks, with the hive command in its container.
	//
	// "timer" is a tick of the machine's timer without the wait for the
	// half hour: it starts the unit that the timer starts, which asks hive
	// to update every zone, and waits for it to end. It has no app, and its
	// answer is what systemctl said and its exit status: 0 when no zone's
	// update failed.
	who string
	app string
	// after is how many seconds after the first ask of its round this one
	// is sent.
	after float64
}

// answer is what a caller was told.
type answer struct {
	out    string
	status int
	// took is how long the caller waited, in seconds, and ended the
	// machine's clock at the answer, in milliseconds.
	took  float64
	ended int64
}

// round sends asks from the machine itself, each at its moment, and waits
// for all the answers.
func (m *machine) round(asks ...ask) []answer {
	script := asOwner + `at=$(mktemp -d /tmp/asks.XXXXXX)
ask() {
	sleep "$3"
	local began status=0
	began=$(date +%s%3N)
	case $2 in
	owner) owner ` + hive + ` release update --app "$4" --json ;;
	timer) systemctl start hive-update.service ;;
	*) in-zone hooks podman exec "$2" /hive release update --signal --app "$4" ;;
	esac >"$at/$1.out" 2>&1 || status=$?
	echo "$status $(($(date +%s%3N) - began)) $(date +%s%3N)" >"$at/$1.end"
}
`
	for i, a := range asks {
		app := a.app
		if a.who == "timer" {
			app = "-"
		}
		script += fmt.Sprintf("ask %d %s %g %s &\n", i, a.who, a.after, app)
	}
	script += "wait\n"
	for i := range asks {
		script += fmt.Sprintf("cat \"$at/%[1]d.end\" \"$at/%[1]d.out\"; echo; echo '=== the end of an answer'\n", i)
	}
	out, status := m.sh(script + "rm -r \"$at\"\n")
	answers := make([]answer, len(asks))
	parts := strings.Split(out, "=== the end of an answer\n")
	for i := range answers {
		answers[i] = answer{out: "the asks could not be sent:\n" + out, status: -1}
		if status != 0 || len(parts) != len(asks)+1 {
			continue
		}
		end, said, _ := strings.Cut(parts[i], "\n")
		var exit int
		var took, ended int64
		if _, err := fmt.Sscanf(end, "%d %d %d", &exit, &took, &ended); err == nil {
			answers[i] = answer{out: strings.TrimSpace(said), status: exit, took: float64(took) / 1000, ended: ended}
		}
	}
	return answers
}

// meanwhile sends one ask and goes on: the answer comes later.
func (m *machine) meanwhile(a ask) <-chan answer {
	c := make(chan answer, 1)
	go func() { c <- m.round(a)[0] }()
	return c
}

// told checks an answer: its exit status, and the line about the app that
// was asked for, which is one of words. A zone's answer is that line and
// nothing else. The owner's answer lists every app of the zone, and marks
// the line of the app that was asked for with a star.
func (m *machine) told(t *testing.T, when string, a ask, got answer, status int, words ...string) {
	t.Helper()
	line := got.out
	if a.who == "owner" {
		var x struct {
			App, Outcome string
			OK           bool
		}
		if err := json.Unmarshal([]byte(got.out), &x); err != nil || x.App != a.app || x.OK != (got.status == 0) {
			t.Fatalf("invalid owner response: %s", got.out)
		}
		line = x.App + ": " + x.Outcome
		if x.Outcome == "up_to_date" {
			line = x.App + ": up to date"
		}
	}
	short := strings.TrimPrefix(line, a.app+": ")
	record := fmt.Sprintf("%s | %s asks for %s | %s | exit %d | %.1f s", when, a.who, a.app, short, got.status, got.took)
	m.measured = append(m.measured, record)
	t.Log(record)
	ok := false
	for _, w := range words {
		ok = ok || line == a.app+": "+w
	}
	if got.status != status || !ok {
		t.Errorf("%s: %s asked for the update of %s and was told this, with status %d, after %.1f s:\n%s\nwant status %d, and of the app:\n%s: %s",
			when, a.who, a.app, got.status, got.took, got.out, status, a.app, strings.Join(words, "\nor "+a.app+": "))
	}
}

// startsOf reads the journal of the zone apps since a moment: how many
// times the unit of an app began to start, was started, and failed to
// start.
func (m *machine) startsOf(t *testing.T, when, since, app, want string) {
	t.Helper()
	journal := m.must(t, fmt.Sprintf(`journalctl --no-pager -o cat _UID=%d --since '%s' | grep -F '%s.service' || true`, appsID, since, app))
	got := fmt.Sprintf("began to start %d, started %d, failed to start %d",
		strings.Count(journal, "Starting "+app+".service"), strings.Count(journal, "Started "+app+".service"), strings.Count(journal, "Failed to start "+app+".service"))
	record := fmt.Sprintf("%s | the unit of %s | %s", when, app, got)
	m.measured = append(m.measured, record)
	t.Log(record)
	if want == rolledBack {
		// With the manager's short RestartSec, systemd can schedule a
		// third job before stop cancels it. It may reach ExecCondition
		// but must never launch a second copy of the failed candidate.
		m.checkFallbackCreates(t, since, app)
		if got == "began to start 3, started 1, failed to start 1" &&
			strings.Count(journal, app+".service: Scheduled restart job") == 1 {
			return
		}
	}
	if got != want {
		t.Errorf("%s: %s.service %s; want: %s. The zone's journal about it:\n%s", when, app, got, want, journal)
	}
}

// Check the actual workload starts independently of systemd condition
// checks. Use the same guest clock and precision as the journal sample.
func (m *machine) checkFallbackCreates(t *testing.T, since, app string) {
	t.Helper()
	events := m.must(t, `in-zone apps podman events --stream=false --since "$(date --date='`+since+`' -u +%Y-%m-%dT%H:%M:%S.%NZ)" --filter type=container --format '{{.Status}} {{.Name}}'`)
	creates := 0
	for line := range strings.SplitSeq(events, "\n") {
		if line == "create "+app {
			creates++
		}
	}
	if creates != 2 {
		t.Fatalf("%s: want exactly two creates (failed candidate and verified fallback), got %d. Podman events:\n%s", app, creates, events)
	}
}

// runsOfPodman counts actual image pulls in the zone apps since a
// moment, whoever asked for them: the owner, an app, or the machine's
// timer. hive's service runs each in a unit of the zone with a name of its
// own, and the zone's journal has one line for each that was started. It
// must be one of want.
func (m *machine) runsOfPodman(t *testing.T, when, since string, want ...int) int {
	t.Helper()
	out := m.must(t, fmt.Sprintf(`journalctl --no-pager -o cat _UID=%d --since '%s' | grep -c '^Started hive-call-.*podman pull --quiet' || true`, appsID, since))
	got, err := strconv.Atoi(out)
	if err != nil {
		t.Fatalf("%s: the runs of an update in the journal of the zone apps: %q", when, out)
	}
	record := fmt.Sprintf("%s | Podman pulls | %d", when, got)
	m.measured = append(m.measured, record)
	t.Log(record)
	if !slices.Contains(want, got) {
		t.Errorf("%s: %d runs of an update began in the zone apps, want %v", when, got, want)
	}
	return got
}

// The machine is given a registry, the first images of two apps are
// pushed to it, and one hive apply installs the apps of the other tests,
// the two apps that update from the registry, and the app that asks.
func registryInstall(t *testing.T, m *machine) {
	one, two := automaticMachine(t, m)
	m.clearOfTick(t, 10)
	m.runs(t, "after the first hive apply", "one", one)
	m.runs(t, "after the first hive apply", "two", two)
	// The zone has its images from the registry: nobody built one in it.
	if images := m.must(t, `in-zone apps podman images --format '{{.Repository}}:{{.Tag}}' | grep -v ^localhost/hive-recovery/ | sort`); images != registryAt+"/one:latest\n"+registryAt+"/two:latest" {
		t.Errorf("the images of the zone apps:\n%s", images)
	}
	// The firewall table is hive's, unchanged, and no registry is marked
	// insecure: the zone reaches this one as it reaches any other.
	if got := m.must(t, `grep -rs 'insecure' /etc/containers/registries.conf /etc/containers/registries.conf.d /var/lib/hive/zones/apps/.config/containers 2>/dev/null | grep -v '^[^:]*:#' || true`); got != "" {
		t.Errorf("a registry is marked insecure:\n%s", got)
	}
}

// registryMachine is that install, for the chains that have a registry: it
// returns the numbers of the first images of the apps one and two. stay is
// the stay of the app one; two has the short one on every machine.
func registryMachine(t *testing.T, m *machine, stay int) (one, two string) {
	m.put(t, oneFile, registryApp("one", portOne, limitOne, stay))
	m.put(t, twoFile, registryApp("two", portTwo, limitTwo, noStay))
	return installWithRegistry(t, m)
}

// Managed units use the same startup gate as the production scaffold.
func automaticMachine(t *testing.T, m *machine) (one, two string) {
	m.put(t, oneFile, managedRegistryApp("one", portOne, limitOne))
	m.put(t, twoFile, managedRegistryApp("two", portTwo, 18))
	for _, name := range []string{"one", "two"} {
		m.put(t, "zones/apps/"+name+"/hive.conf", guardedConf)
	}
	return installWithRegistry(t, m)
}

func setupRegistry(t *testing.T, m *machine) {
	t.Helper()
	// The program of the registry is kept by the harness, which downloads
	// it once (vm.sh registry). The images are built in the machine, from
	// the public image that every test app runs.
	program, err := m.vm("registry").Output()
	if err != nil {
		t.Fatalf("the registry program: %v", err)
	}
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for local, remote := range map[string]string{
		strings.TrimSpace(string(program)): "/usr/local/bin/distribution-registry",
		filepath.Join(here, "registry"):    "/usr/local/bin/registry",
	} {
		if out, err := m.vm("push", local, remote).CombinedOutput(); err != nil {
			t.Fatalf("sending %s: %v\n%s", local, err, out)
		}
	}
	m.must(t, `registry setup`)
}

func installWithRegistry(t *testing.T, m *machine) (one, two string) {
	t.Helper()
	began := time.Now()
	setupRegistry(t, m)
	one, two = m.push(t, "one", "good"), m.push(t, "two", "good")
	t.Logf("the registry runs and has the first image of each app, after %.0f s", time.Since(began).Seconds())

	m.put(t, "zones/hooks/asker/asker.container", asker.text())
	m.put(t, "zones/hooks/asker/hive.conf", mayUpdate)
	installed(t, m)
	m.healthy(t, "apps", "one", "two")
	m.healthy(t, "hooks", "asker")
	m.active(t, "after the first hive apply", 0, "apps/one", "apps/two", "hooks/asker")
	if id := m.must(t, `id -u hive-apps`); id != strconv.Itoa(appsID) {
		t.Fatalf("the zone apps has the ID %s, want %d", id, appsID)
	}
	return one, two
}

// A newer image that is good. Asked for by the owner, then, with
// the next image, by the zone that has the right; each asks a second time.
func registryGood(t *testing.T, m *machine) {
	m.clearOfTick(t, 40)
	for _, who := range []string{"owner", "asker"} {
		when := "a good image, asked for by " + who
		two := m.started(t, "apps", "two")
		number := m.push(t, "one", "good")
		since := m.now(t)
		a := ask{who: who, app: "one"}
		got := m.round(a)[0]
		m.told(t, when, a, got, 0, updatedWords)
		wantsNot(t, "named result", got.out, "two:", "/two:")
		m.runs(t, when, "one", number)

		again := m.round(a)[0]
		m.told(t, when+", asked again", a, again, 0, "up to date")
		m.runs(t, when+", asked again", "one", number)
		m.startsOf(t, when+", both asks", since, "one", once)
		m.runsOfPodman(t, when, since, 2)
		if m.started(t, "apps", "two") != two {
			t.Errorf("%s: the app two, which had no newer image, was restarted", when)
		}
	}

	// Asked twelve times in a row, as fast as the answers come: every ask
	// has a run and an answer.
	const when = "asked twelve times in a row"
	since := m.now(t)
	began := time.Now()
	out, status := m.sh(asOwner + `for i in $(seq 12); do owner ` + hive + ` release update --app one --json | grep -c '"outcome": "up_to_date"' || exit 1; done`)
	t.Logf("%s, in %.1f s", when, time.Since(began).Seconds())
	if status != 0 || out != strings.Repeat("1\n", 12) {
		t.Errorf("status %d: %s", status, out)
	}
	m.runsOfPodman(t, when, since, 12)
}

// A failed automatic check restores the old release. A second request,
// whether automatic or explicit, must not start that candidate again.
func registryBroken(t *testing.T, m *machine) {
	m.clearOfTick(t, 65)
	old := m.must(t, "echo "+buildOf("two"))
	one := m.started(t, "apps", "one")
	m.push(t, "two", "broken")
	since := m.now(t)
	for _, tt := range []struct{ who, words string }{{"asker", rolledBackWords}, {"owner", "rejected"}, {"asker", "skipped, rejected build"}} {
		a := ask{who: tt.who, app: "two"}
		m.told(t, "failed build", a, m.round(a)[0], 1, tt.words)
		m.runs(t, "after "+tt.who+" check", "two", old)
	}
	m.startsOf(t, "three checks of one bad build", since, "two", rolledBack)
	if m.started(t, "apps", "one") != one {
		t.Fatal("unrelated app restarted")
	}
}

// A good image is pushed over the broken one, and deployed by the
// next ask.
func registryFixed(t *testing.T, m *machine) {
	m.clearOfTick(t, 20)
	fixed := m.push(t, "two", "good")
	since := m.now(t)
	a := ask{who: "asker", app: "two"}
	m.told(t, "a fixed image", a, m.round(a)[0], 0, updatedWords)
	m.runs(t, "after the fixed image", "two", fixed)
	m.startsOf(t, "a fixed image", since, "two", once)
}

// Each caller gets its own app's result even when both arrive together.
func registryTwoApps(t *testing.T, m *machine) {
	m.clearOfTick(t, 40)
	for _, gap := range []float64{0, 1} {
		when := fmt.Sprintf("two apps with newer images, asked for %g s apart", gap)
		one, two := m.push(t, "one", "good"), m.push(t, "two", "good")
		since := m.now(t)
		asks := []ask{{who: "asker", app: "one"}, {who: "asker", app: "two", after: gap}}
		got := m.round(asks...)
		for i := range asks {
			m.told(t, when, asks[i], got[i], 0, updatedWords)
		}
		m.runs(t, when, "one", one)
		m.runs(t, when, "two", two)
		m.startsOf(t, when, since, "one", once)
		m.startsOf(t, when, since, "two", once)
		m.runsOfPodman(t, when, since, 2)
	}
}

// Deploy a good and a broken image in both orders. Then republish the
// first failure after the second. Both releases must remain excluded.
func registryGoodAndBroken(t *testing.T, m *machine) {
	m.clearOfTick(t, 140)
	old := m.must(t, "echo "+buildOf("two"))
	for _, reverse := range []bool{false, true} {
		good := m.push(t, "one", "good")
		m.push(t, "two", "broken")
		if !reverse {
			m.must(t, "podman tag "+registryAt+"/two:built localhost/two:bad-first")
		}
		when := fmt.Sprintf("good and broken, broken first %t", reverse)
		since := m.now(t)
		asks := []ask{{who: "asker", app: "one"}, {who: "asker", app: "two"}}
		if reverse {
			asks[0].after = 1
		} else {
			asks[1].after = 1
		}
		got := m.round(asks...)
		m.told(t, when, asks[0], got[0], 0, updatedWords)
		m.told(t, when, asks[1], got[1], 1, rolledBackWords)
		m.runs(t, when, "one", good)
		m.runs(t, when, "two", old)
		m.startsOf(t, when, since, "one", once)
		m.startsOf(t, when, since, "two", rolledBack)
		m.runsOfPodman(t, when, since, 2)
	}
	before := m.started(t, "apps", "two")
	m.must(t, "podman push -q localhost/two:bad-first "+registryAt+"/two:latest")
	a := ask{who: "asker", app: "two"}
	m.told(t, "republished first failure", a, m.round(a)[0], 1, "skipped, rejected build")
	if m.started(t, "apps", "two") != before {
		t.Fatal("a known broken image ran twice")
	}
	registryFixed(t, m)
}

// Publish a second app while the first is still starting.
func registryPushedMeanwhile(t *testing.T, m *machine) {
	m.clearOfTick(t, 40)
	const when = "an image pushed while a run is going"
	slow := m.push(t, "one", "slow")
	since := m.now(t)
	first := ask{who: "asker", app: "one"}
	going := m.meanwhile(first)
	// The run is going: Podman has replaced the container of one.
	m.must(t, until(30, `[[ `+buildOf("one")+` == `+slow+` ]]`, "Podman starts one with its slow image"))
	newer := m.push(t, "two", "good")
	select {
	case got := <-going:
		t.Fatalf("the run with the slow image ended before the other image was pushed, after %.1f s: this step measured nothing", got.took)
	default:
	}
	second := ask{who: "asker", app: "two"}
	got := m.round(second)[0]
	m.told(t, when+": the ask for the slow image", first, <-going, 0, updatedWords)
	m.told(t, when+": the ask for the image pushed meanwhile", second, got, 0, updatedWords)
	m.runs(t, when, "one", slow)
	m.runs(t, when, "two", newer)
	m.startsOf(t, when, since, "one", once)
	m.startsOf(t, when, since, "two", once)
	m.runsOfPodman(t, when, since, 2)
}

// "hive apply" arrives while an update is going. It says what it
// waits for and waits; an ask for an update that arrives meanwhile is told
// that the machine is being changed, with status 1, and causes no run; when
// the update has ended, the apply runs.
func registryApplyWaits(t *testing.T, m *machine) {
	m.clearOfTick(t, 50)
	const when = "hive apply during an update"
	slow := m.push(t, "one", "slow")
	two := m.started(t, "apps", "two")
	since := m.now(t)
	first := ask{who: "asker", app: "one"}
	going := m.meanwhile(first)
	m.must(t, until(30, `[[ `+buildOf("one")+` == `+slow+` ]]`, "Podman starts one with its slow image"))

	// The apply, started and left to itself: what it has said so far is in
	// a file.
	m.must(t, `rm -f /tmp/apply.*
( date +%s%3N >/tmp/apply.began; `+hive+` apply --all >/tmp/apply.out 2>&1; echo $? >/tmp/apply.status; date +%s%3N >/tmp/apply.ended ) >/dev/null 2>&1 </dev/null &
for i in $(seq 100); do
	if grep -q 'waits for' /tmp/apply.out 2>/dev/null; then exit 0; fi
	if test -e /tmp/apply.status; then break; fi
	sleep 0.1
done
echo "hive apply did not say that it waits. It said:"; cat /tmp/apply.out; exit 1`)
	if said := m.must(t, `cat /tmp/apply.out`); said != applyWaits {
		t.Errorf("hive apply, while the update of the zone apps is going, has said:\n%s\nwant:\n%s", said, applyWaits)
	}

	// An ask that arrives now is not kept waiting, and begins nothing.
	second := ask{who: "asker", app: "two"}
	refused := m.round(second)[0]
	record := fmt.Sprintf("%s | %s asks for %s while hive apply waits | %s | exit %d | %.1f s", when, second.who, second.app, refused.out, refused.status, refused.took)
	m.measured = append(m.measured, record)
	t.Log(record)
	if refused.status != 1 || refused.out != busyWords {
		t.Errorf("an ask while hive apply waits was answered with status %d:\n%s\nwant status 1 and:\n%s", refused.status, refused.out, busyWords)
	}
	if got := m.must(t, `cat /tmp/apply.status 2>/dev/null || echo waits`); got != "waits" {
		t.Errorf("hive apply ended (status %s) while the update was still going", got)
	}

	// The update goes to its end, and its caller is answered as ever.
	updated := <-going
	m.told(t, when+": the update that was going", first, updated, 0, updatedWords)
	// Then the apply runs.
	m.must(t, until(120, `test -e /tmp/apply.ended`, "hive apply ends"))
	out := m.must(t, `cat /tmp/apply.out`)
	times := strings.Fields(m.must(t, `cat /tmp/apply.status /tmp/apply.began /tmp/apply.ended`))
	began, _ := strconv.ParseInt(times[1], 10, 64)
	ended, _ := strconv.ParseInt(times[2], 10, 64)
	record = fmt.Sprintf("%s | hive apply | waited %.1f s for the update, and ended %.1f s after it began | exit %s",
		when, float64(updated.ended-began)/1000, float64(ended-began)/1000, times[0])
	m.measured = append(m.measured, record)
	t.Log(record + "\n" + out)
	if times[0] != "0" || !strings.HasPrefix(out, applyWaits+"\n") {
		t.Errorf("hive apply, after the update, ended with status %s:\n%s", times[0], out)
	}
	testkit.Wants(t, "hive apply, after the update", out, "Nothing to change.", " checks, all hold.")
	if ended <= updated.ended {
		t.Errorf("hive apply ended %d ms before the update that it waited for was answered", updated.ended-ended)
	}
	m.runs(t, when, "one", slow)
	m.startsOf(t, when, since, "one", once)
	// One run of Podman: the ask that was refused began none.
	m.runsOfPodman(t, when, since, 1)
	if m.started(t, "apps", "two") != two {
		t.Errorf("%s: the app two was restarted", when)
	}
}

// A manual dangling-image prune during a failed trial used to destroy
// the only rollback copy. A retained release must still work offline.
func registryStuck(t *testing.T, m *machine) {
	m.clearOfTick(t, 60)
	old := m.must(t, "echo "+buildOf("two"))
	before := savedRelease(t, m, "two")
	broken := m.push(t, "two", "broken")
	a := ask{who: "asker", app: "two"}
	going := m.meanwhile(a)
	m.must(t, until(15, `[[ `+buildOf("two")+` == `+broken+` ]]`, "the failed trial starts"))
	m.must(t, "in-zone apps podman image prune -f && in-zone apps podman image exists "+before.Current+" && systemctl stop hive-test-registry.service")
	got := <-going
	m.told(t, "prune during promotion", a, got, 1, rolledBackWords)
	m.runs(t, "after fallback without a registry", "two", old)
	m.must(t, "systemctl start hive-test-registry.service")
	registryFixed(t, m)
}

// The last step of a chain that measures updates: in the whole chain,
// Podman's own update unit never ran in the zone apps. Then the record of
// the chain, whole.
func registryMeasured(t *testing.T, m *machine) {
	if own := m.must(t, fmt.Sprintf(`journalctl --no-pager -o cat _UID=%d | grep -c 'Starting podman-auto-update' || true`, appsID)); own != "0" {
		t.Errorf("Podman's own update unit was started %s times in the zone apps", own)
	}
	t.Log("what the chain measured:\n" + strings.Join(m.measured, "\n"))
}
