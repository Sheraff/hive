//go:build vm

package vm

import (
	"bytes"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

// Each test is a chain of steps on a machine of its own.
// Chains run in parallel up to the Go and VM limits. Four are in this file:
//
//	TestHive     a new machine: what is refused before anything changes,
//	             the first install, the service and its commands
//	TestNetwork  the web proxy, a port open to the network, the isolation
//	             of the zones, a zone that answers from its own ports only
//	             (answers_test.go), the firewall guard, private hostnames
//	             (private_test.go)
//	TestReboot   the dns setting edited by hand, then a reboot, and what a
//	             zone can reach after it
//	TestChange   changes and removals, then a zone that takes memory up
//	             to its cap (memory_test.go)
//
// See also onboarding (new_test.go), diagnosis (diagnosis_test.go),
// the three tests of shared folders
// (folders_test.go), the two of an app that asks hive (rights_test.go), the
// two of updates from a registry (registry_test.go), the four of the
// machine's timer (timer_test.go) and one of a zone network
// (zone_network_test.go).
//
// One of them alone: go test -tags vm -v -count=1 -run 'TestReboot$' ./test/vm
//
// On its machine a chain runs in the order a machine lives through its
// steps. Each step builds on the one before, so the first failure ends that
// chain; the other chains go on. The first step of TestHive looks at the
// first install itself. The other three begin with a plain one (installed):
// they need a machine with its apps, and prove nothing about how it got them.
//
// hive is set up on every machine by "hive setup", and from then on every
// "hive apply" and "hive prune" of the steps is carried out by hive's
// service: the command only asks it, through its socket.
//
// A machine has what only its owner can give it, placed by hand before the
// first apply: the secrets of the app api, and the login of the zone alpha to
// a registry. Nothing that a machine prints in any step may hold either (see
// leaked), and at the end of its chain each machine is searched for them.
//
// HIVE_VM_KEEP=1 leaves the machines running at the end, to look at them.
// The run then prints the two commands for each, with the machine's name:
// vm.sh ssh, and vm.sh stop.
//
// Each test has a machine of its own name, so the tests of one run, and
// several runs, can go at once. A run starts no more machines at a time
// than the computer carries (atOnce).
func TestHive(t *testing.T) {
	chainFirst(t,
		step{"the rules refuse before anything changes", refusals},
		step{"first install on an empty machine", firstInstall},
		step{"the service and its commands", serviceAndCommands},
	)
}

func TestNetwork(t *testing.T) {
	chain(t,
		step{"a machine with its apps", installed},
		step{"the web proxy", webProxy},
		step{"a port open to the network", openPort},
		step{"the isolation promise", func(t *testing.T, m *machine) { isolation(t, m) }},
		step{"a zone answers from its own ports", answers},
		step{"the firewall guard", firewallGuard},
		step{"private hostnames", privateNames},
	)
}

func TestReboot(t *testing.T) {
	chain(t,
		step{"a machine with its apps", installed},
		step{"the dns setting, edited by hand", dnsSetting},
		step{"reboot", reboot},
	)
}

func TestChange(t *testing.T) {
	chain(t,
		step{"a machine with its apps", installed},
		step{"change and removal", changeAndRemoval},
		step{"a zone at its memory cap", memoryCap},
	)
}

// step is one step of a chain.
type step struct {
	name string
	run  func(t *testing.T, m *machine)
}

// chain starts a machine for the test and runs the steps on it, in order,
// while the other tests run theirs. Then it looks at what the whole chain
// left behind.
func chain(t *testing.T, steps ...step) { chainOn(t, false, steps...) }

// chainFirst is chain on the machine of TestHive, the one that is new to
// hive in every way: "hive setup" is tried there with everything it refuses
// and installs (setup), and the apps of testdata/vm stay up as their files
// say. Every other machine is set up with the one command, and its apps do
// not stay.
func chainFirst(t *testing.T, steps ...step) { chainOn(t, true, steps...) }

// The stay is how long the container of a test app has to stay up, after
// its first health check passed, before its unit counts as started: the
// second ExecStartPost= line of an app's file (README, "When an app counts
// as started"). The file of a real app says five seconds, and so do the
// files of testdata/vm. The machine of TestHive runs them as they are, and
// its steps look at those five seconds. On every other machine the files
// have no such line, and a unit counts as started as soon as its container
// is healthy: no step there is about the stay, and every start of an app
// would wait five more seconds for nothing. (One app of TestTimer keeps the
// five: timer_test.go says why.)
const (
	realStay = 5
	noStay   = 0
)

// stayLine is that line of an app's file, or no line.
func stayLine(seconds int) string {
	if seconds == noStay {
		return ""
	}
	return fmt.Sprintf("ExecStartPost=/usr/bin/sleep %d", seconds)
}

// machines has a place for every machine that may run at the same time: a
// chain takes one before it starts its machine and gives it back when the
// machine is stopped.
var machines = make(chan struct{}, atOnce())

// atOnce is how many machines of a run may run at the same time:
// HIVE_VM_MACHINES, or as many as the computer has processors, and no more
// than its free memory holds at 1.2 GB each. A machine has two processors
// and is idle for most of a chain, waiting for an app to start or for a
// try to end; it comes to 1 GB of the computer's memory by the end of a long
// chain, of the 2 GB it may take.
func atOnce() int {
	if n, err := strconv.Atoi(os.Getenv("HIVE_VM_MACHINES")); err == nil && n > 0 {
		return n
	}
	n := runtime.NumCPU()
	if meminfo, err := os.ReadFile("/proc/meminfo"); err == nil {
		if match := regexp.MustCompile(`(?m)^MemAvailable:\s+(\d+) kB$`).FindSubmatch(meminfo); match != nil {
			kb, _ := strconv.Atoi(string(match[1]))
			n = min(n, kb/(1200*1024))
		}
	}
	return max(n, 1)
}

// chainOn is chain on the first machine (chainFirst) or on any other.
func chainOn(t *testing.T, first bool, steps ...step) {
	// Keep the short suite to one wave on an eight-guest machine. Run
	// whole chains so startup, isolation and cleanup still have real tests.
	if testing.Short() {
		switch t.Name() {
		case "TestHive", "TestDiagnosis", "TestLiveStorage", "TestInterruptedFirstRelease",
			"TestGuardedReceiver", "TestManualRelease", "TestReleaseSharedTag", "TestReleaseStartupFailures":
		default:
			t.Skip("outside the short VM suite, omit -short to run this chain")
		}
	}
	// Include the wait for Go's -parallel limit as well as a free machine.
	waited := time.Now()
	t.Parallel()
	machines <- struct{}{}
	t.Cleanup(func() { <-machines })
	began := time.Now()
	// Register before start so that the machine has stopped by the time we log.
	t.Cleanup(func() {
		t.Logf("VM %s: %.1f s running, %.1f s queued (VM limit %d)", t.Name(), time.Since(began).Seconds(), began.Sub(waited).Seconds(), cap(machines))
		if t.Failed() {
			t.Logf("Rerun this chain including setup with -count=1 -run '^%s$' in the original command", t.Name())
		}
	})
	m := start(t, first)
	for _, step := range steps {
		began := time.Now()
		ok := t.Run(step.name, func(t *testing.T) { step.run(t, m) })
		t.Logf("%s: %.0f s", step.name, time.Since(began).Seconds())
		for _, leak := range m.leaked {
			t.Errorf("A SECRET WAS PRINTED during %q, by this:\n%s", step.name, leak)
		}
		if len(m.leaked) > 0 {
			t.Fatal("stopped: hive never prints a secret")
		}
		if !ok {
			t.Fatalf("stopped after %q: the steps that follow build on it", step.name)
		}
	}

	// In the whole chain, a reboot included, systemd never ran out of time
	// while it started a unit of a zone. When the apps had Notify=healthy
	// that happened about once in ten starts of a zone, and the steps went
	// on; a single one now fails the test.
	timedOut := m.must(t, `journalctl --no-pager -o short-iso _UID=2000 + _UID=2001 | grep -E 'start(-post)? operation timed out' || true`)
	boots := m.must(t, `journalctl --list-boots --no-pager -q | wc -l`)
	if timedOut != "" {
		t.Errorf("A UNIT WAS LEFT STARTING until systemd gave it up (the journal of %s boots):\n%s", boots, timedOut)
	} else {
		t.Logf("no start of a zone's unit ran out of time, in the journal of %s boots", boots)
	}
	m.secretsWhereTheyBelong(t)
}

// secretsWhereTheyBelong is the last look at a machine. The two secrets of
// this test are where the owner put them, in the zone's own copy of its
// login, and nowhere else: not in the journal of any boot (hive's service,
// systemd, Caddy, Podman), and in no file that hive or anything it started
// wrote.
//
// While the app api is in the config, Podman has one more copy: the file that
// it gives the app's container, in the zone's home. (Podman's store keeps a
// secret in another form.) On the machine where the app was removed, that
// copy must have left with it.
func (m *machine) secretsWhereTheyBelong(t *testing.T) {
	t.Helper()
	sweep := m.must(t, `
for secret in '`+appPassword[:20]+`' '`+registryAuth[:24]+`'; do
	echo "journal $(journalctl --no-pager -o cat 2>/dev/null | grep -c -- "$secret")"
	grep -rl -- "$secret" /etc /srv /root /tmp /run /var/log /var/lib/hive /usr/local 2>/dev/null
done | sed 's|/overlay-containers/[0-9a-f]*/|/overlay-containers/<the container of api>/|' | LC_ALL=C sort | uniq -c | sed 's/^ *//'`)
	t.Log("where the two secrets are, at the end:\n" + sweep)
	wantSweep := "1 " + registryFile + "\n1 " + secretsDir + "/.env\n1 /var/lib/hive/zones/alpha/.config/containers/auth.json\n"
	if _, err := os.Stat(filepath.Join(m.config, "zones/alpha/api")); err == nil {
		wantSweep += "1 /var/lib/hive/zones/alpha/.local/share/containers/storage/overlay-containers/<the container of api>/userdata/secrets/api:.env\n"
	}
	wantSweep += "2 journal 0"
	if sweep != wantSweep {
		t.Errorf("the secrets are not only where they belong:\n%s\nwant:\n%s", sweep, wantSweep)
	}
}

// machine is the virtual machine and the config folder that is sent to it.
type machine struct {
	script string // vm.sh
	// name is the machine's own name for vm.sh (HIVE_VM_NAME).
	name string
	// The machine's network (vm.sh says why it has this shape).
	address, gateway, resolver, net6 string
	console                          string
	// config is the working copy of the config folder. A step changes it
	// and sends it again.
	config string
	// leaked holds the scripts whose output held a secret.
	leaked []string
	// measured is the record of a chain that measures updates: every ask
	// with its answer, and every count of starts, one line each, in the
	// order of the steps. The chain's last step prints it whole.
	measured []string
}

// What only the owner of a machine can give it. The password of the app's
// settings and the login's "auth" are the two secrets of this test: each is
// in one file for root on the machine and must be printed by nothing.
const (
	secretsDir   = "/etc/hive/secrets/api"
	appPassword  = "hive-vm-app-password-7f3a91"
	registryFile = "/etc/hive/registry/alpha.json"
	registry     = "registry.hive.test"
	// "tester:hive-vm-registry-password-c20d", as Podman writes a login.
	registryAuth = "dGVzdGVyOmhpdmUtdm0tcmVnaXN0cnktcGFzc3dvcmQtYzIwZA=="
)

// ownersFiles is run once, before the first apply: the files that hive
// reads and never writes.
const ownersFiles = `umask 077
mkdir -p ` + secretsDir + ` /etc/hive/registry
printf 'GREETING=hello-1\nPASSWORD=%s\n' '` + appPassword + `' >` + secretsDir + `/.env
echo 'a key that the app stops using' >` + secretsDir + `/old.key
printf '{"auths":{"%s":{"auth":"%s"}}}\n' '` + registry + `' '` + registryAuth + `' >` + registryFile + `
`

// The app api of the zone alpha keeps its data on a volume, api-data
// (testdata/vm/zones/alpha/api/api.container). Rootless Podman has the
// volume's files here, in the zone's home, and the app writes one there.
const apiData = "/var/lib/hive/zones/alpha/.local/share/containers/storage/volumes/api-data/_data"

// The app site of the zone beta has two ports: 20100 on the machine itself,
// behind the web proxy like every other app's, and 20101, which its file
// opens to the network (testdata/vm/zones/beta/site/site.container).
const (
	openPortNumber = 20101
	openNote       = "zones/beta/site/site.container: PublishPort=0.0.0.0:20101:8081: site opens port 20101 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 8081 in its container."
)

const (
	hive      = "/usr/local/bin/hive"
	configDir = "/srv/hive-config"
	// fresh is the program as it is sent to the machine, before
	// "hive setup" installs it.
	fresh = "/root/hive"
	// asOwner starts a script whose "owner" and "bob" run a command as
	// that user, without sudo: the owner of the machine's hive, and an
	// ordinary user who is not. The program is the user's own process, so
	// that killing it is killing the hive command.
	asOwner = `cd /
owner() { setpriv --reuid owner --regid owner --init-groups -- "$@"; }
bob() { setpriv --reuid bob --regid bob --init-groups -- "$@"; }
`
)

// start builds hive, starts a clean machine, gives it the program and the
// test helpers, and sets hive up on it with "hive setup": the program in
// its place, the settings, and the service behind its socket. Two ordinary
// users are made first: the owner, and one who is not. The config folder
// starts empty.
func start(t *testing.T, first bool) *machine {
	t.Helper()
	here, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	m := &machine{script: filepath.Join(here, "vm.sh"), config: filepath.Join(t.TempDir(), "config")}
	repo := filepath.Dir(filepath.Dir(here))

	// A machine of this test's own, so that the tests of a run do not stop
	// each other, nor two runs: the name of the run (HIVE_VM_NAME, or one
	// made from the process ID), then the test's ("hive" for TestHive).
	run := os.Getenv("HIVE_VM_NAME")
	if run == "" {
		run = fmt.Sprintf("test-%d", os.Getpid())
	}
	m.name = run + "-" + strings.ToLower(strings.TrimPrefix(t.Name(), "Test"))

	t.Cleanup(func() {
		if os.Getenv("HIVE_VM_KEEP") != "" {
			t.Logf("the machine is left running: HIVE_VM_NAME=%[1]s test/vm/vm.sh ssh, then HIVE_VM_NAME=%[1]s test/vm/vm.sh stop", m.name)
			return
		}
		m.vm("stop").Run()
	})
	m.freshGuest(t)
	if first {
		setup(t, m)
	} else {
		testkit.Wants(t, "hive setup", m.must(t, fresh+` setup --owner owner --config `+configDir), "hive's service answers. owner can run hive without sudo")
	}
	m.must(t, ownersFiles)

	if err := os.CopyFS(m.config, os.DirFS(filepath.Join(repo, "testdata", "vm"))); err != nil {
		t.Fatal(err)
	}
	if !first {
		for _, file := range []string{"zones/alpha/web/web.container", "zones/alpha/api/api.container", "zones/beta/site/site.container"} {
			m.edit(t, file, func(s string) string { return strings.Replace(s, config.StayLine+"\n", stayLine(noStay), 1) })
		}
	}
	return m
}

// freshGuest starts a new disk with the test clock, helpers and accounts.
func (m *machine) freshGuest(t *testing.T) {
	t.Helper()
	here := filepath.Dir(m.script)
	binary, err := program()
	if err != nil {
		t.Fatal(err)
	}

	// The machine's clock. hive's timer ticks at every half hour of it and
	// has every zone updated, and a tick inside a step would change what
	// the step measures: the chains that push images wait for a tick that
	// is near to pass (clearOfTick), up to two minutes. So the machine is
	// started with its clock a minute after the next half hour: it has 29
	// minutes without a tick. The timer is as "hive setup" installs it. The
	// machine's own time synchronisation is switched off, as the first
	// thing done in it, so that nothing puts the clock back; had it done so
	// already, the clock is set from the hardware clock once more.
	clock := (time.Now().Unix()/1800+1)*1800 + 60
	began := time.Now()
	starting := m.vm("start")
	starting.Env = append(starting.Env, fmt.Sprintf("HIVE_VM_CLOCK=%d", clock))
	if out, err := starting.CombinedOutput(); err != nil {
		t.Fatalf("starting the machine: %v\n%s", err, out)
	}
	t.Logf("a clean machine runs after %.0f s", time.Since(began).Seconds())

	out, err := m.vm("addresses").Output()
	if err != nil {
		t.Fatal(err)
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		switch key, value, _ := strings.Cut(line, "="); key {
		case "ADDRESS":
			m.address = value
		case "GATEWAY":
			m.gateway = value
		case "RESOLVER":
			m.resolver = value
		case "NET6":
			m.net6 = value
		case "CONSOLE":
			m.console = value
		}
	}

	for _, file := range [][2]string{
		{binary, fresh},
		{filepath.Join(here, "in-zone"), "/usr/local/bin/in-zone"},
		{filepath.Join(here, "probe"), "/usr/local/bin/probe"},
	} {
		if out, err := m.vm("push", file[0], file[1]).CombinedOutput(); err != nil {
			t.Fatalf("sending %s: %v\n%s", file[0], err, out)
		}
	}
	// The zones run probe as their own users, even from a private checkout.
	now := m.must(t, `timedatectl set-ntp false
chmod 0755 /usr/local/bin/probe
hardware=$(cat /sys/class/rtc/rtc0/since_epoch)
(( $(date +%s) - hardware > -5 && $(date +%s) - hardware < 5 )) || date -s "@$hardware" >/dev/null
date +%s`)
	if seconds, err := strconv.ParseInt(now, 10, 64); err != nil || seconds < clock || seconds > clock+120 {
		t.Fatalf("the machine's clock says %s; it was started with %d, a minute after a half hour", now, clock)
	}
	// The IDs are given: once zones exist, useradd would pick the next
	// free ID after theirs, inside the zones' own range.
	// (The proxy's file as its package installs it is kept, to compare.)
	m.must(t, `mkdir -p `+configDir+` && useradd -u 1000 -m -s /bin/bash owner && useradd -u 1001 -m -s /bin/bash bob && cp /etc/caddy/Caddyfile /root/Caddyfile.package`)
}

// program builds hive, once for the run: every chain sends the same program
// to its machine. TestMain removes it.
var (
	programDir string
	program    = sync.OnceValues(func() (string, error) {
		here, err := os.Getwd()
		if err != nil {
			return "", err
		}
		if programDir, err = os.MkdirTemp("", "hive-vm-"); err != nil {
			return "", err
		}
		binary := filepath.Join(programDir, "hive")
		build := exec.Command("go", "build", "-o", binary, ".")
		build.Dir = filepath.Dir(filepath.Dir(here))
		build.Env = append(os.Environ(), "CGO_ENABLED=0")
		if out, err := build.CombinedOutput(); err != nil {
			return "", fmt.Errorf("building hive: %v\n%s", err, out)
		}
		return binary, nil
	})
)

func TestMain(m *testing.M) {
	status := m.Run()
	if programDir != "" {
		os.RemoveAll(programDir)
	}
	os.Exit(status)
}

// vm is a command of vm.sh for this machine.
func (m *machine) vm(arguments ...string) *exec.Cmd {
	cmd := exec.Command(m.script, arguments...)
	cmd.Env = append(os.Environ(), "HIVE_VM_NAME="+m.name)
	return cmd
}

// sh runs a script in the machine, as root, and returns everything it
// printed and its exit status.
func (m *machine) sh(script string) (string, int) {
	cmd := m.vm("ssh", "bash", "-s")
	cmd.Stdin = strings.NewReader(script)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	began := time.Now()
	err := cmd.Run()
	m.trace(script, began)
	for _, secret := range []string{appPassword, registryAuth, "hive-vm-registry-password"} {
		if strings.Contains(out.String(), secret) {
			m.leaked = append(m.leaked, script)
			break
		}
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return out.String(), exit.ExitCode()
	}
	if err != nil {
		return out.String() + err.Error(), -1
	}
	return out.String(), 0
}

// trace writes one line about a script that was run in the machine, when
// HIVE_VM_TRACE names a folder: when it began, how many seconds it took, and
// how it begins. The file is <the machine's name>.trace, and it says where
// the time of a chain goes.
func (m *machine) trace(script string, began time.Time) {
	folder := os.Getenv("HIVE_VM_TRACE")
	if folder == "" {
		return
	}
	file, err := os.OpenFile(filepath.Join(folder, m.name+".trace"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	short := strings.Join(strings.Fields(script), " ")
	if len(short) > 160 {
		short = short[:160]
	}
	fmt.Fprintf(file, "%s %6.2f %s\n", began.Format("15:04:05.00"), time.Since(began).Seconds(), short)
}

// must runs a script that has to succeed and returns what it printed,
// without the spaces around it.
func (m *machine) must(t *testing.T, script string) string {
	t.Helper()
	out, status := m.sh(script)
	if status != 0 {
		t.Fatalf("in the machine, this failed with status %d:\n%s\n--- it printed:\n%s", status, script, out)
	}
	return strings.TrimSpace(out)
}

// sendConfig replaces the machine's config folder by the working copy.
func (m *machine) sendConfig(t *testing.T) {
	t.Helper()
	tar := exec.Command("tar", "-C", m.config, "-cf", "-", ".")
	ssh := m.vm("ssh", "rm -rf "+configDir+" && mkdir -p "+configDir+" && tar -C "+configDir+" -xf -")
	pipe, err := tar.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	ssh.Stdin = pipe
	if err := tar.Start(); err != nil {
		t.Fatal(err)
	}
	if out, err := ssh.CombinedOutput(); err != nil {
		t.Fatalf("sending the config folder: %v\n%s", err, out)
	}
	if err := tar.Wait(); err != nil {
		t.Fatal(err)
	}
}

// edit changes one file of the working copy of the config folder.
func (m *machine) edit(t *testing.T, file string, change func(content string) string) {
	t.Helper()
	path := filepath.Join(m.config, file)
	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	changed := change(string(content))
	if changed == string(content) {
		t.Fatalf("the change to %s changed nothing", file)
	}
	if err := os.WriteFile(path, []byte(changed), 0o644); err != nil {
		t.Fatal(err)
	}
}

// apply reconciles the entire machine using the installed CLI.
func (m *machine) apply() (out string, status int) {
	return m.sh(hive + " apply --all")
}

// applyOK runs "hive apply", which must succeed, and returns what it
// printed. A run that succeeds has checked the machine, and says so.
//
// Nothing is stepped over. Until apps waited for their health check with a
// command (README, "When an app counts as started"), a start could fail
// here through no fault of hive's, and this test went on; now every failure
// of hive apply ends the run, with what the zones' units and containers are.
func (m *machine) applyOK(t *testing.T) string {
	t.Helper()
	out, status := m.apply()
	if status != 0 {
		t.Fatalf("hive apply failed with status %d:\n%s\nthe zones' units and containers:\n%s", status, out, m.zonesNow())
	}
	testkit.Wants(t, "hive apply", out, " checks, all hold.")
	return out
}

// zonesNow lists what every zone has, for the message of a failure: its
// app units as systemd counts them, and its containers.
func (m *machine) zonesNow() string {
	out, _ := m.sh(`for user in $(getent passwd | grep -o '^hive-[^:]*'); do
	zone=${user#hive-}
	echo "--- $zone"
	in-zone $zone systemctl --user list-units --all --no-legend --plain '*.service' | grep -v '^hive-call-\|^podman-\|^dbus\|^systemd-' || true
	in-zone $zone podman ps --all --format '{{.Names}}: {{.Status}}' || true
done`)
	return out
}

func wantsNot(t *testing.T, what, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if strings.Contains(out, part) {
			t.Errorf("%s says %q:\n%s", what, part, out)
		}
	}
}

// containers lists a zone's containers as "name status", sorted by name.
func (m *machine) containers(t *testing.T, zone string) string {
	t.Helper()
	return m.must(t, `in-zone `+zone+` podman ps --all --sort names --format '{{.Names}} {{.Status}}'`)
}

// settled waits for the units to finish starting. It observes the
// precise container set and the user units without starting anything.
func (m *machine) settled(t *testing.T, what string, within time.Duration, zone string, names ...string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		lines := strings.Split(m.containers(t, zone), "\n")
		ok := len(lines) == len(names)
		for i := 0; ok && i < len(names); i++ {
			ok = strings.HasPrefix(lines[i], names[i]+" Up ") && strings.HasSuffix(lines[i], "(healthy)")
		}
		for _, name := range names {
			ok = ok && m.must(t, "in-zone "+zone+" systemctl --user is-active "+name+".service || true") == "active"
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: zone %s is not back after %s:\n%s\n%s", what, zone, within, strings.Join(lines, "\n"), m.zonesNow())
		}
		time.Sleep(time.Second)
	}
}

// healthy checks that a zone runs exactly these containers, all healthy.
func (m *machine) healthy(t *testing.T, zone string, names ...string) {
	t.Helper()
	lines := strings.Split(m.containers(t, zone), "\n")
	if len(lines) != len(names) {
		t.Errorf("the zone %s has these containers, want %v:\n%s", zone, names, strings.Join(lines, "\n"))
		return
	}
	for i, name := range names {
		if !strings.HasPrefix(lines[i], name+" Up ") || !strings.HasSuffix(lines[i], "(healthy)") {
			t.Errorf("in the zone %s, want %s up and healthy, got %q", zone, name, lines[i])
		}
	}
}

// answers checks that a published port answers on the machine's loopback.
func (m *machine) answers(t *testing.T, port int) {
	t.Helper()
	if code := m.must(t, fmt.Sprintf(`curl -s -m 5 -o /dev/null -w '%%{http_code}' http://127.0.0.1:%d/hostname || true`, port)); code != "200" {
		t.Errorf("port %d on the machine's loopback answers %s, want 200", port, code)
	}
}

// answersOn checks that a port answers on an address of the machine, asked
// from the machine itself.
func (m *machine) answersOn(t *testing.T, address string, port int) {
	t.Helper()
	host := address
	if strings.Contains(address, ":") {
		host = "[" + address + "]"
	}
	if code := m.must(t, fmt.Sprintf(`curl -g -s -m 5 -o /dev/null -w '%%{http_code}' http://%s:%d/hostname || true`, host, port)); code != "200" {
		t.Errorf("port %d on %s answers %s, want 200", port, address, code)
	}
}

// probe opens a TCP connection from the machine itself, as root.
func (m *machine) probe(t *testing.T, address string, port int) string {
	t.Helper()
	return m.must(t, fmt.Sprintf("probe %s %d", address, port))
}

// started says which container runs under a name and since when. It changes
// when the container is replaced.
func (m *machine) started(t *testing.T, zone, name string) string {
	t.Helper()
	return m.must(t, `in-zone `+zone+` podman inspect --format '{{.Id}} {{.State.StartedAt}}' `+name)
}

// active checks that the unit of each of these apps ("zone/name") counts as
// started for systemd, over a healthy container.
//
// A unit counts as started when its container is healthy and has stayed up
// a while longer (the two ExecStartPost= lines of the test apps, which are
// the lines of a real app; most machines have no stay, see
// chainFirst). Where the test has just seen the containers healthy and
// nothing has waited for the units, within is the time the units get to
// finish: the stay and a margin, and much less than TimeoutStartSec.
// Everywhere else within is 0.
//
// A unit that is still starting after that, over a healthy container, FAILS
// the test. That state is what a lost message of Podman left behind when
// the apps had Notify=healthy, and this test then named it and went on.
// With the wait that apps use it must not happen; if it does, it is said
// here, with the journal of the unit.
func (m *machine) active(t *testing.T, when string, within time.Duration, apps ...string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		var waiting []string
		for _, app := range apps {
			zone, name, _ := strings.Cut(app, "/")
			state := m.must(t, `in-zone `+zone+` systemctl --user show `+name+`.service --property=ActiveState,SubState --value | tr '\n' ' '`)
			container := m.must(t, `in-zone `+zone+` podman ps --all --filter name='^`+name+`$' --format '{{.Status}}'`)
			healthy := strings.HasPrefix(container, "Up ") && strings.HasSuffix(container, "(healthy)")
			switch {
			case state == "active running" && healthy:
			case strings.HasPrefix(state, "activating ") && healthy && time.Now().After(deadline):
				journal, _ := m.sh(`journalctl -b --no-pager -o short-monotonic _UID=$(id -u hive-` + zone + `) | grep -F -e ' ` + name + `[' -e '` + name + `.service' | tail -n 20`)
				t.Errorf("A UNIT WAS LEFT STARTING: %s, the container of %s is %q and its unit is still %q, %.0f s after it had to count as started. The zone's journal about it:\n%s",
					when, app, container, state, within.Seconds(), journal)
			case strings.HasPrefix(state, "activating ") && !time.Now().After(deadline):
				waiting = append(waiting, app)
			default:
				t.Errorf("%s: %s.service is %q and its container is %q; want an active unit over a healthy container", when, app, state, container)
			}
		}
		if t.Failed() {
			t.FailNow()
		}
		if len(waiting) == 0 {
			return
		}
		time.Sleep(time.Second)
	}
}

// nothingOfHive checks that hive has changed nothing yet on the machine.
func (m *machine) nothingOfHive(t *testing.T) {
	t.Helper()
	found := m.must(t, `
getent passwd | grep '^hive-' || true
ls -d /etc/hive/zones.nft /etc/hive/zone-* /var/lib/hive /etc/containers/systemd/users/2* \
	/etc/systemd/system/hive-zones-firewall.service /etc/systemd/system/user@2* /etc/cron.deny \
	/etc/caddy/sites 2>/dev/null || true
nft list table inet hive_zones 2>/dev/null | head -1 || true
cmp /etc/caddy/Caddyfile /root/Caddyfile.package 2>&1 || true
`)
	if found != "" {
		t.Errorf("the machine was changed:\n%s", found)
	}
}

// Done first: on a machine that hive never touched, a config that breaks a
// rule is refused and nothing at all is installed. So is a file that one of
// the machine's own programs refuses: Quadlet, Caddy. Of hive's own rules
// there are a few here, for the machine that stays as it was: what each
// rule says is a unit test's (internal/config).
func refusals(t *testing.T, m *machine) {
	refused := func(name string, want ...string) {
		t.Helper()
		out, status := m.apply()
		if status != 1 {
			t.Errorf("%s: hive apply ended with status %d, want 1", name, status)
		}
		testkit.Wants(t, name+": hive apply", out, append(want, "Nothing was changed.")...)
		wantsNot(t, name+": hive apply", out, "Making ", "Checked")
		m.nothingOfHive(t)
	}

	const web, site = "zones/alpha/web/web.container", "zones/alpha/web/proxy.caddy"
	tests := []struct {
		name, file string
		change     func(string) string
		want       []string
		closed     int // a port that the changed file would open: nothing listens on it afterwards
	}{
		{
			name: "a port outside the zone's block", file: web,
			change: func(s string) string {
				return strings.Replace(s, "127.0.0.1:20000:8080", "127.0.0.1:20150:8080", 1)
			},
			want: []string{"zones/alpha/web/web.container: PublishPort=127.0.0.1:20150:8080: port 20150 is outside the block of the zone alpha, 20000-20099."},
		},
		{
			// A network that the file chooses: with these words Podman's
			// helper (pasta) would open port 20150 on every address of the
			// machine, and no PublishPort= line names it.
			name: "a network line that opens a port", file: web,
			change: func(s string) string {
				return strings.Replace(s, "ReadOnly=true", "ReadOnly=true\nNetwork=pasta:-t,20150", 1)
			},
			want: []string{"has 1 problem:",
				"zones/alpha/web/web.container: Network=pasta:-t,20150: only Network=zone.network and Network=none are supported. Other values could join an unmanaged network or open ports that no PublishPort= line names.",
				"For a container that needs no network at all, write Network=none."},
			closed: 20150,
		},
		{
			// The unit would fail at every start: "podman wait" ends at
			// once for a container without a health check.
			name: "a wait for a health check that the container does not have", file: web,
			change: func(s string) string { return strings.Replace(s, "HealthCmd=", "#HealthCmd=", 1) },
			want: []string{"has 1 problem:",
				"zones/alpha/web/web.container: ExecStartPost=/usr/bin/podman wait --condition=healthy %N: this waits for the container's health check, and the file has no HealthCmd= line."},
		},
		{
			// Not a rule of hive's: Quadlet itself reads the file before it
			// is installed.
			name: "a line that Quadlet refuses", file: web,
			change: func(s string) string { return strings.Replace(s, "ReadOnly=true", "ReadOnyl=true", 1) },
			want:   []string{"REFUSED   HOST   Nothing was changed.", "Quadlet refuses a .container file of the zone alpha:", "ReadOnyl"},
		},
		{
			// Caddy reads the proxy's files before any is installed, and
			// its own words name the file of the config.
			name: "a proxy block that Caddy refuses", file: site,
			change: func(s string) string { return strings.Replace(s, "reverse_proxy", "reverse_proxi", 1) },
			want:   []string{"REFUSED   HOST   Nothing was changed.", "zones/alpha/web/proxy.caddy: Caddy does not accept it next to the Caddyfile:", "reverse_proxi"},
		},
		{
			name: "a public app without the internal path guard", file: site,
			change: func(s string) string { return strings.Replace(s, "import site", "tls internal", 1) },
			want:   []string{"REFUSED   HOST   Nothing was changed.", "zones/alpha/web/proxy.caddy:", "must protect /internal and /internal/*", "import hive_internal"},
		},
		{
			name: "a hostname of two apps", file: site,
			change: func(s string) string { return strings.Replace(s, "web.hive.test", "api.hive.test", 1) },
			want:   []string{"The hostname api.hive.test has two owners: the app api (zones/alpha/api/proxy.caddy) and the app web (zones/alpha/web/proxy.caddy)."},
		},
		{
			// A site that asks a public authority for its certificate, and
			// whose name the DNS does not have: Caddy would ask in vain,
			// and the authorities count failures. (The other sites of this
			// config have certificates of Caddy's own: no DNS is asked.)
			name: "a new hostname that does not resolve", file: site,
			change: func(s string) string {
				return s + "nowhere.hive.invalid {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20000\n}\n"
			},
			want: []string{"REFUSED   HOST   Nothing was changed.", "The new hostname nowhere.hive.invalid does not resolve (", "Verify DNS separately before using --no-dns-check. Keep the same apply target."},
		},
	}
	for _, tt := range tests {
		original, err := os.ReadFile(filepath.Join(m.config, tt.file))
		if err != nil {
			t.Fatal(err)
		}
		m.edit(t, tt.file, tt.change)
		m.sendConfig(t)
		refused(tt.name, tt.want...)
		if tt.closed != 0 {
			if listening := m.must(t, fmt.Sprintf("ss -Htlun 'sport = :%d'", tt.closed)); listening != "" {
				t.Errorf("%s: port %d listens after the refusal:\n%s", tt.name, tt.closed, listening)
			}
		}
		if err := os.WriteFile(filepath.Join(m.config, tt.file), original, 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Not refused, and said: a file that still has Notify=healthy. The dry
	// run names it and says what to write instead. The port that the app
	// site opens to the network is said too, as at every run.
	original, err := os.ReadFile(filepath.Join(m.config, web))
	if err != nil {
		t.Fatal(err)
	}
	m.edit(t, web, func(s string) string {
		return strings.Replace(s, "HealthTimeout=5s\n", "HealthTimeout=5s\nNotify=healthy\n", 1)
	})
	m.sendConfig(t)
	out, status := m.sh(hive + " apply --all --dry-run")
	if status != 0 {
		t.Errorf("a dry run with a file that has Notify=healthy: status %d, want 0", status)
	}
	testkit.Wants(t, "a dry run with a file that has Notify=healthy", out,
		"Notes",
		"  "+openNote+"\n",
		"zones/alpha/web/web.container: Notify=healthy: Podman's message that the container is healthy can get lost on its way to systemd;",
		"Remove the line: the file already waits for the health check with ExecStartPost=.",
		"PREVIEW   HOST   No changes made.")
	m.nothingOfHive(t)
	if err := os.WriteFile(filepath.Join(m.config, web), original, 0o644); err != nil {
		t.Fatal(err)
	}
	m.sendConfig(t)
}

// installed gives a machine its apps, for the chains that begin there: the
// config folder is sent and applied, and the three containers are up, their
// units started. What the first apply does is looked at once, by
// firstInstall, on the machine of TestHive.
func installed(t *testing.T, m *machine) {
	m.sendConfig(t)
	m.applyOK(t)
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "beta", "site")
	m.active(t, "after the first hive apply", 0, "alpha/web", "alpha/api", "beta/site")
}

// Step 1: from nothing to two zones with three healthy containers, in one
// run; and a second run that finds nothing to do.
func firstInstall(t *testing.T, m *machine) {
	caddy := m.caddyProcess(t)
	out := m.applyOK(t)
	t.Log("the first hive apply:\n" + out)
	testkit.Wants(t, "the first hive apply", out,
		"firewall: load the firewall table of the zones",
		"alpha: create the user hive-alpha, ID 2000",
		"alpha: install its login to the registries, to pull private images",
		"alpha: store the secret api:.env in the zone's store, from /etc/hive/secrets/api/.env",
		"alpha: store the secret api:old.key in the zone's store, from /etc/hive/secrets/api/old.key",
		"beta: create the user hive-beta, ID 2001",
		"beta: (re)start site.service with the new settings",
		"proxy: replace /etc/caddy/Caddyfile: its content differs",
		"proxy: create the folder /etc/caddy/sites",
		"proxy: install /etc/caddy/sites/api.caddy",
		"proxy: install /etc/caddy/sites/site.caddy",
		"proxy: install /etc/caddy/sites/web.caddy",
		"proxy: reload Caddy")
	wantsNot(t, "the first hive apply", out, "beta: install its login", "not built")
	// The sites are announced after their apps run.
	if app, site := strings.Index(out, "beta: (re)start site.service"), strings.Index(out, "proxy: replace /etc/caddy/Caddyfile"); app < 0 || site < app {
		t.Error("the proxy's files were installed before the apps were started")
	}
	testkit.Wants(t, "the first hive apply", out,
		"The machine matches the config.\nNotes\n  "+openNote+"\n",
		"Checking. 4 hostnames are new to the proxy (api.hive.test, site.hive.test, web.hive.test, www.site.hive.test): Caddy gets up to a minute to obtain a certificate.",
		" checks, all hold.")
	if now := m.caddyProcess(t); now != caddy {
		t.Errorf("Caddy was restarted, not reloaded: its process was %q and is %q", caddy, now)
	}
	proxyAndSecrets(t, m)

	// When apply returns, the containers are up and their units count as
	// started: nothing is waited for here.
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "beta", "site")
	m.active(t, "after the first hive apply", 0, "alpha/web", "alpha/api", "beta/site")
	for _, port := range []int{20000, 20001, 20100} {
		m.answers(t, port)
		// Published on the machine's loopback only.
		if got := m.probe(t, m.address, port); got != "refused" {
			t.Errorf("port %d on the machine's own address %s: %s, want refused", port, m.address, got)
		}
	}
	// The one port that a file opens to the network answers there, and on
	// the loopback as well.
	m.answersOn(t, m.address, openPortNumber)
	m.answersOn(t, "127.0.0.1", openPortNumber)

	wantState := strings.TrimSpace(`
hive-alpha:x:2000:2000:hive zone alpha:/var/lib/hive/zones/alpha:/usr/sbin/nologin
hive-beta:x:2001:2001:hive zone beta:/var/lib/hive/zones/beta:/usr/sbin/nologin
subuid hive-alpha:131072000:65536
subuid hive-beta:131137536:65536
subgid hive-alpha:131072000:65536
subgid hive-beta:131137536:65536
cron.deny hive-alpha
cron.deny hive-beta
home 700 hive-alpha hive-alpha
home 700 hive-beta hive-beta
linger hive-alpha hive-beta
firewall active enabled
manager active active
quadlet 644 root /etc/containers/systemd/users/2000/api.container
quadlet 644 root /etc/containers/systemd/users/2000/web.container
quadlet 644 root /etc/containers/systemd/users/2001/site.container
requires hive-zones-firewall.service
`)
	state := m.must(t, `
getent passwd | grep '^hive-'
sed 's/^/subuid /' /etc/subuid | grep hive-
sed 's/^/subgid /' /etc/subgid | grep hive-
sed 's/^/cron.deny /' /etc/cron.deny
stat -c 'home %a %U %G' /var/lib/hive/zones/alpha /var/lib/hive/zones/beta
echo linger $(ls /var/lib/systemd/linger)
echo firewall $(systemctl is-active hive-zones-firewall.service) $(systemctl is-enabled hive-zones-firewall.service)
echo manager $(systemctl is-active user@2000.service user@2001.service)
stat -c 'quadlet %a %U %n' /etc/containers/systemd/users/*/*.container
echo requires $(systemctl show user@2000.service --property=Requires --value | tr ' ' '\n' | grep hive)
`)
	if state != wantState {
		t.Errorf("the machine after the first apply:\n%s\nwant:\n%s", state, wantState)
	}
	if chain := m.must(t, "nft list chain inet hive_zones output"); !strings.Contains(chain, "meta skuid { 2000-2999, 131072000-196607999 } ct state new jump zones") {
		t.Errorf("the table that is loaded does not name the zones:\n%s", chain)
	}

	began, reloads := time.Now(), m.reloads(t)
	second := m.applyOK(t)
	if now := m.reloads(t); now != reloads {
		t.Errorf("an apply with nothing to change made Caddy read its files again: %d times before, %d after", reloads, now)
	}
	t.Logf("the second hive apply (%.1f s, its checks included):\n%s", time.Since(began).Seconds(), second)
	// Nothing is new, and the open port is said all the same: its note is
	// there at every run for as long as the line is in the config.
	testkit.Wants(t, "the second hive apply", second, "Nothing to change.\nNotes\n  "+openNote+"\n")
	wantsNot(t, "the second hive apply", second, "Making ", "Made ", "FAILED", "Checking.")
	dry := m.must(t, hive+" apply --all --dry-run")
	if want := "PREVIEW   HOST   No changes made.\nPreflight passed for nft, Quadlet and Caddy. DNS and live checks run during apply.\nConfig folder: " + configDir + "\nNothing to change.\nNotes\n  " + openNote; dry != want {
		t.Errorf("the dry run after two applies:\n%s\nwant:\n%s", dry, want)
	}
	if now := m.caddyProcess(t); now != caddy {
		t.Errorf("an apply with nothing to change touched Caddy: its process was %q and is %q", caddy, now)
	}
}

// caddyProcess says which process Caddy is and how often it has read its
// files again: a restart changes the first, a reload adds to the second.
func (m *machine) caddyProcess(t *testing.T) string {
	t.Helper()
	return m.must(t, `echo "process $(systemctl show caddy.service --property=MainPID --value)"`)
}

// reloads counts the times Caddy was told to read its files again since the
// machine booted.
func (m *machine) reloads(t *testing.T) int {
	t.Helper()
	n, err := strconv.Atoi(m.must(t, `journalctl -b -u caddy.service --no-pager -o cat | grep -c '"msg":"load complete"' || true`))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// https asks a site of the proxy on the machine itself, by its name, and
// returns the status and the body. The certificate is checked, against the
// authorities the machine trusts.
func (m *machine) https(t *testing.T, host, path string) string {
	t.Helper()
	return m.must(t, fmt.Sprintf(`{ curl -s -m 10 --resolve %s:443:127.0.0.1 -w '[%%{http_code}]' https://%s%s || echo "[curl failed with status $?]"; } | tr '\n' ' '`, host, host, path))
}

// proxyAndSecrets looks at what the first apply gave the proxy and the
// zones: part 4 of hive.
func proxyAndSecrets(t *testing.T, m *machine) {
	// The proxy: the files of the config, and every site answers by its
	// name with a certificate that the machine accepts.
	got := m.must(t, `
stat -c '%a %U %n' /etc/caddy/Caddyfile /etc/caddy/sites /etc/caddy/sites/*
cmp `+configDir+`/Caddyfile /etc/caddy/Caddyfile && cmp `+configDir+`/zones/beta/site/proxy.caddy /etc/caddy/sites/site.caddy && echo 'the files of the config'
echo "caddy $(systemctl is-active caddy.service) $(systemctl is-enabled caddy.service)"
`)
	want := strings.TrimSpace(`
644 root /etc/caddy/Caddyfile
755 root /etc/caddy/sites
644 root /etc/caddy/sites/api.caddy
644 root /etc/caddy/sites/site.caddy
644 root /etc/caddy/sites/web.caddy
the files of the config
caddy active enabled`)
	if got != want {
		t.Errorf("the proxy after the first apply:\n%s\nwant:\n%s", got, want)
	}
	for _, host := range []string{"web.hive.test", "api.hive.test", "site.hive.test", "www.site.hive.test"} {
		if got := m.https(t, host, "/hostname"); !strings.HasSuffix(got, "[200]") {
			t.Errorf("https://%s/hostname: %s", host, got)
		}
	}
	// A hostname that no site has is refused.
	got = m.must(t, `
echo "unknown-hostname $(curl -s -m 5 -o /dev/null -w '%{http_code}' -H 'Host: unknown.hive.invalid' http://127.0.0.1/)"
echo "known-hostname-over-http $(curl -s -m 5 -o /dev/null -w '%{http_code}' -H 'Host: web.hive.test' http://127.0.0.1/hostname)"
`)
	t.Log("the block that refuses:\n" + got)
	for _, want := range []*regexp.Regexp{
		regexp.MustCompile(`(?m)^unknown-hostname 403$`),
		regexp.MustCompile(`(?m)^known-hostname-over-http 308$`),
	} {
		if !want.MatchString(got) {
			t.Errorf("want %s in:\n%s", want, got)
		}
	}

	// The login to the registries: the owner's file, as the zone's own, and
	// Podman in the zone finds the login in it. A zone without a file has
	// none.
	got = m.must(t, `
login=/var/lib/hive/zones/alpha/.config/containers/auth.json
stat -c 'login %a %U %G' $login
cmp -s `+registryFile+` $login && echo 'the same bytes'
echo "podman finds the user: $(in-zone alpha podman login --get-login `+registry+` 2>&1)"
ls /var/lib/hive/zones/beta/.config/containers/auth.json 2>/dev/null || echo 'beta has none'
`)
	want = "login 600 hive-alpha hive-alpha\nthe same bytes\npodman finds the user: tester\nbeta has none"
	if got != want {
		t.Errorf("the login to the registries:\n%s\nwant:\n%s", got, want)
	}

	// The secrets. The app runs as a user of its own, with a read-only
	// root, and finds its settings at a path of its choice: a file for that
	// user alone. Nobody else in the container reads it, root included
	// (root there has no capabilities). The content is compared by its
	// checksum: this test prints no secret either.
	got = m.must(t, secretLook)
	t.Log("the secrets of api:\n" + got)
	want = strings.TrimSpace(`
store api:.env api:old.key
secrets-of-beta 0
the-file 400 1000 1000
the-other-file 444 0 0
the-app-runs-as 1000
same-content yes
the-app-reads-it yes
another-user denied
root-in-the-container denied
root-file-system read-only
greeting GREETING='hello-1' [200]`)
	if got != want {
		t.Errorf("the secrets after the first apply:\n%s\nwant:\n%s", got, want)
	}
}

// secretLook prints what the app api has of its secrets, and never a
// secret: the names in the zone's store, the file in the container, who can
// read it, and what the app serves of what it read when it started.
const secretLook = `
echo "store $(in-zone alpha podman secret ls --format '{{.Name}}' | sort | tr '\n' ' ' | sed 's/ $//')"
echo "secrets-of-beta $(ls /var/lib/hive/zones/beta/.local/share/containers/storage/secrets/secrets.json 2>/dev/null | wc -l)"
echo "the-file $(in-zone alpha podman exec api stat -c '%a %u %g' /app/.env 2>&1)"
echo "the-other-file $(in-zone alpha podman exec api stat -c '%a %u %g' /app/old.key 2>&1)"
echo "the-app-runs-as $(in-zone alpha podman exec api id -u)"
inside=$(in-zone alpha podman exec api sha256sum /app/.env | cut -d' ' -f1)
[ -n "$inside" ] && [ "$inside" = "$(sha256sum ` + secretsDir + `/.env | cut -d' ' -f1)" ] && echo 'same-content yes' || echo 'same-content NO'
for who in 'the-app-reads-it:1000' 'another-user:1001' 'root-in-the-container:0'; do
	echo "${who%:*} $(in-zone alpha podman exec --user ${who#*:} api sh -c 'cat /app/.env >/dev/null 2>&1 && echo yes || echo denied')"
done
echo "root-file-system $(in-zone alpha podman exec api sh -c 'touch /app/new 2>&1' | grep -q 'Read-only file system' && echo read-only || echo WRITABLE)"
echo "greeting $(curl -s -m 5 -w '[%{http_code}]' http://127.0.0.1:20001/greeting | tr '\n' ' ')"
`

// setup runs "hive setup" on a machine that has never had hive, and checks
// what it installs and what it refuses.
func setup(t *testing.T, m *machine) {
	t.Helper()
	// Without the service, the commands that need it say how to get it,
	// and a dry run works directly and says that it does.
	out, status := m.sh(fresh + ` status`)
	if status != 1 || !strings.Contains(out, "hive status asks hive's service, which is not set up on this machine: there is no socket /run/hive/hive.sock") {
		t.Errorf("hive status before the setup: status %d\n%s", status, out)
	}
	out, status = m.sh(`mkdir -p /tmp/empty/zones && echo 'import sites/*.caddy' >/tmp/empty/Caddyfile && ` + fresh + ` apply --all --dry-run --config /tmp/empty`)
	if status != 0 || !strings.Contains(out, "hive's service is not set up on this machine (there is no socket /run/hive/hive.sock): this command reads the machine directly, which needs root.") ||
		!strings.Contains(out, "PREVIEW   HOST   No changes made.") {
		t.Errorf("a dry run before the setup: status %d\n%s", status, out)
	}
	// It has no settings to read: for the zones' DNS servers it assumes
	// what the setup would write, the machine's own resolver.
	// The same for the memory that a zone may take: the usual amount.
	testkit.Wants(t, "a dry run before the setup", out,
		"firewall: hive is not set up on this machine, so no setting names the DNS servers that zones may ask. This dry run assumes what \"hive setup\" would write, the nameservers of /etc/resolv.conf: dns = "+m.resolver+".",
		"zones: hive is not set up on this machine. For zones without an override in zone.conf, this dry run assumes memory = 4G.")

	out, status = m.sh(fresh + ` setup`)
	if status != 1 || !strings.Contains(out, "This machine has no hive settings yet") {
		t.Errorf("hive setup with nothing said, on a new machine: status %d\n%s", status, out)
	}
	out = m.must(t, fresh+` setup --owner owner --config `+configDir)
	// Nobody named the DNS servers that zones may ask: the setup takes the
	// machine's resolver, which is QEMU's, and says so. Nobody said how much
	// memory a zone may take either: it takes 4G, more than this machine
	// has, and says so.
	testkit.Wants(t, "hive setup", out,
		"No DNS server was named for the zones, so the nameservers of /etc/resolv.conf are taken: dns = "+m.resolver+". Zones may reach port 53 of each address of that line, and no other port.",
		"To name others, edit the line \"dns\" of /etc/hive/hive.conf, or run: sudo hive setup --dns \"<addresses>\" --change.",
		"Default zone memory = 4G. All apps in a zone share its limit with no swap. Override it in zones/<zone>/zone.conf.",
		"To change the default, edit the line \"memory\" of /etc/hive/hive.conf, or run: sudo hive setup --memory <amount> --change.",
		"The program is installed as /usr/local/bin/hive.",
		"/etc/hive/hive.conf is written: config = "+configDir+", owner = owner, dns = "+m.resolver+", memory = 4G.",
		"hive.socket, hive.service, hive-update.timer and hive-update.service are installed in /etc/systemd/system.",
		"hive.socket is enabled and listens on /run/hive/hive.sock, now and from every boot on.",
		"hive-update.timer is enabled and runs: every half hour, hive looks for newer images in every zone.",
		"hive's service answers. owner can run hive without sudo")
	want := "config = " + configDir + "\nowner = owner\ndns = " + m.resolver + "\nmemory = 4G\n" +
		"socket 666 root /run/hive/hive.sock\nfolder 755 root /run/hive\nprogram 755 root\nenabled active\nenabled active\nstatic\nsame program"
	installed := `
grep -v '^#' /etc/hive/hive.conf
stat -c 'socket %a %U %n' /run/hive/hive.sock
stat -c 'folder %a %U %n' /run/hive
stat -c 'program %a %U' /usr/local/bin/hive
echo $(systemctl is-enabled hive.socket) $(systemctl is-active hive.socket)
echo $(systemctl is-enabled hive-update.timer) $(systemctl is-active hive-update.timer)
systemctl is-enabled hive-update.service
cmp -s ` + fresh + ` /usr/local/bin/hive && echo 'same program'
`
	if got := m.must(t, installed); got != want {
		t.Errorf("after hive setup:\n%s\nwant:\n%s", got, want)
	}

	// With real settings and root privileges, hiding the socket from just
	// this client must still leave all host changes to the service.
	for _, args := range []string{"apply --all", "prune --zone missing"} {
		out, code := m.sh("systemd-run --quiet --wait --pipe --collect -p InaccessiblePaths=/run/hive " + hive + " " + args)
		if code != 1 || !strings.Contains(out, "there is no socket /run/hive/hive.sock") {
			t.Fatalf("root %s without the socket: exit %d\n%s", args, code, out)
		}
	}

	// Run again with other answers, it refuses and changes nothing. Run
	// again with nothing said, or with the same answers, it is an upgrade.
	out, status = m.sh(fresh + ` setup --owner bob`)
	if status != 1 || !strings.Contains(out, "hive is already set up on this machine, with other answers") || !strings.Contains(out, "Nothing was changed.") {
		t.Errorf("hive setup with another owner: status %d\n%s", status, out)
	}
	out, status = m.sh(fresh + ` setup --config /tmp/empty`)
	if status != 1 || !strings.Contains(out, "this asks:   config = /tmp/empty, owner = owner") {
		t.Errorf("hive setup with another folder: status %d\n%s", status, out)
	}
	if got := m.must(t, installed); got != want {
		t.Errorf("after two refused setups:\n%s\nwant:\n%s", got, want)
	}
	for _, again := range []string{fresh + ` setup`, `/usr/local/bin/hive setup --owner owner --config ` + configDir} {
		out = m.must(t, again)
		testkit.Wants(t, again, out, "/etc/hive/hive.conf already says: config = "+configDir+", owner = owner, dns = "+m.resolver+", memory = 4G.", "hive.socket, hive.service, hive-update.timer and hive-update.service are installed already.", "hive-update.timer is enabled and runs", "hive's service answers.")
		wantsNot(t, again, out, "is written", "are installed in", "No DNS server was named", "Default zone memory =")
	}
}

// left counts what callers of the service have running: the units that the
// service starts for a call, on the machine and in the zone alpha, and the
// processes of the three commands this test starts.
const left = `left() {
	echo "units $(systemctl list-units --all --no-legend 'hive-call-*' | wc -l)" \
		"in the zone $(in-zone alpha systemctl --user list-units --all --no-legend 'hive-call-*' | wc -l)" \
		"processes $(pgrep -fc '[j]ournalctl --user .*--follow|[s]leep 31337|[p]odman exec')"
}
`

// The service, as the owner uses it: without sudo.
func serviceAndCommands(t *testing.T, m *machine) {
	// Socket activation: the service does not run until it is asked.
	m.must(t, "systemctl stop hive.service")
	out := m.must(t, asOwner+`echo "before: $(systemctl is-active hive.service)"; owner hive status; echo "after: $(systemctl is-active hive.service)"`)
	testkit.Wants(t, "hive status by the owner", out, "before: inactive", "after: active",
		"ZONE   APP   STATE    HEALTH   UPTIME", "alpha  api   running  healthy", "alpha  web   running  healthy", "beta   site  running  healthy")
	// Each row ends with the app's port and its hostnames, which Caddy read
	// from the app's block. The row of site names its second port after
	// the word "open:"; the others hold what they always held, and only
	// the column is as wide as its widest cell.
	testkit.Wants(t, "hive status by the owner", out,
		" 20000             web.hive.test\n", " 20001             api.hive.test\n", " 20100 open:20101  site.hive.test,www.site.hive.test\n")
	// One app: every port, with where it is open. And the port map, which
	// asks nobody and reads the config folder.
	out = m.must(t, asOwner+`owner hive status --app site; owner hive ports`)
	testkit.Wants(t, "hive status --app site, and hive ports", out,
		"  ports      127.0.0.1:20100 on this machine -> 8080 in the container\n",
		"             0.0.0.0:20101 on this machine -> 8081 in the container, declared open on all IPv4 and IPv6 addresses\n",
		"alpha: ports 20000-20099 (user hive-alpha, ID 2000)\n  20000  web, port 8080 in its container\n  20001  api, port 8080 in its container\n  next free: 20002\n",
		"beta: ports 20100-20199 (user hive-beta, ID 2001)\n  20100  site, port 8080 in its container\n  20101  site, port 8081 in its container, open to the network (0.0.0.0)\n  next free: 20102")
	// One app: its hostnames, and the names of its secret files.
	out = m.must(t, asOwner+`owner hive status --app api; owner hive status --app api --json | grep -A 3 '"secrets"'`)
	testkit.Wants(t, "hive status --app api", out,
		"  hostnames  api.hive.test\n",
		"  secrets    .env, old.key (declared in config, from /etc/hive/secrets/api)\n",
		`"secrets": [`, `".env",`, `"old.key"`)
	// And what its file mounts: its volume, with where the files are on the
	// machine. hive works that path out from the zone's home; here Podman
	// is asked for it, and the file that the app wrote is in it.
	testkit.Wants(t, "hive status --app api", out,
		"  volumes    api-data -> /data in the container\n               on this machine: "+apiData+"\n  config     ")
	if got, want := m.must(t, `in-zone alpha podman volume inspect --format '{{.Mountpoint}}' api-data; cat `+apiData+`/hello`), apiData+"\nwritten-by-api"; got != want {
		t.Errorf("the volume of api, as Podman has it, and what the app wrote there:\n%s\nwant:\n%s", got, want)
	}
	wantsNot(t, "hive status --app web, an app with nothing mounted", m.must(t, asOwner+`owner hive status --app web; owner hive status --app web --json`), "  volumes  ", `"volumes":`)

	// Who is refused: an ordinary user, and a zone, as its user and as a
	// user inside one of its containers. Inside a zone, the socket is not
	// even there.
	for who, want := range map[string]string{
		"bob hive status":                "hive refuses the user bob (ID 1001): only root and the owner of this machine's hive may use it.",
		"bob hive shell --app web -- id": "hive refuses the user bob (ID 1001)",
		"bob hive apply --all":           "hive refuses the user bob (ID 1001)",
		"setpriv --reuid 2000 --regid 2000 --clear-groups hive status":                      `hive refuses the zone alpha (ID 2000): the zone alpha may not ask for "status". No right on hive is given to it.`,
		"setpriv --reuid 131072033 --regid 131072033 --clear-groups hive restart --app web": `hive refuses the zone alpha (ID 131072033, a user inside one of its containers): the zone alpha may not ask for "restart".`,
	} {
		if out, status := m.sh(asOwner + who); status != 1 || !strings.Contains(out, want) {
			t.Errorf("%s: status %d\n%s", who, status, out)
		}
	}
	if out, status := m.sh(`in-zone alpha ls /run/hive; in-zone alpha podman unshare ls /run/hive`); status == 0 || strings.Contains(out, "hive.sock") {
		t.Errorf("the zone alpha sees the folder of hive's socket: status %d\n%s", status, out)
	}
	testkit.Wants(t, "the service's journal", m.must(t, "journalctl -u hive.service -b --no-pager -o cat"),
		"the owner, owner (ID 1000): GET /v1/status", "REFUSED the user bob (ID 1001): POST /v1/shell", "REFUSED the zone alpha (ID 2000): GET /v1/status")

	// A stopped app is shown as stopped, and "hive restart" starts it and
	// says the truth about it.
	out = m.must(t, asOwner+`in-zone alpha systemctl --user stop api.service; owner hive status; owner hive status --app api --json | grep '"state": "stopped"'`)
	testkit.Wants(t, "hive status with a stopped app", out, "alpha  api   stopped  -", "alpha  web   running  healthy", `"state": "stopped"`)
	m.active(t, "before hive restart", 0, "alpha/web")
	web := m.started(t, "alpha", "web")
	out, status := m.sh(asOwner + `owner hive restart --app api`)
	if status != 0 || !strings.Contains(out, "RESTARTED   alpha/api   Running and healthy after ") {
		t.Errorf("hive restart --app api: status %d\n%s\nthe zones' units and containers:\n%s", status, out, m.zonesNow())
	}
	t.Log("hive restart --app api:\n" + out)
	m.healthy(t, "alpha", "api", "web")
	m.active(t, "after hive restart", 0, "alpha/web", "alpha/api")
	if m.started(t, "alpha", "web") != web {
		t.Error("hive restart --app api restarted web")
	}

	// The end of every start, as hive status shows it: for five seconds the
	// container is healthy and its unit does not count as started yet. That
	// is "starting" and "healthy", with nothing said under the table. The
	// status is asked again and again while hive restart waits, until it
	// shows that; then the restart must end well all the same.
	out = m.must(t, asOwner+`
setpriv --reuid owner --regid owner --init-groups -- hive restart --app site >/tmp/restart 2>&1 </dev/null &
for try in $(seq 1 80); do
	picture=$(owner hive status)
	if echo "$picture" | grep -q '^beta  *site  *starting  *healthy '; then
		echo 'seen while it started:'; echo "$picture"; echo "state for systemd: $(in-zone beta systemctl --user show site.service --property=ActiveState,SubState --value | tr '\n' ' ')"
		break
	fi
	sleep 0.2
done
wait $!; echo "hive restart ended with status $?"; cat /tmp/restart
echo 'afterwards:'; owner hive status
`)
	t.Log("hive status during the last seconds of a start:\n" + out)
	seen, afterwards, _ := strings.Cut(out, "hive restart ended with status ")
	if !strings.Contains(seen, "seen while it started:") || !strings.Contains(seen, "state for systemd: activating start-post") {
		t.Errorf("hive status never showed the app as starting and healthy while its unit waited:\n%s", out)
	}
	wantsNot(t, "hive status during the last seconds of a start", seen, "site: ", "Notify=healthy")
	if !strings.HasPrefix(afterwards, "0\n") || !strings.Contains(afterwards, "RESTARTED   beta/site   Running and healthy after ") ||
		!regexp.MustCompile(`(?m)^beta  +site  +running  +healthy `).MatchString(afterwards) {
		t.Errorf("hive restart --app site, asked for its status all the while:\n%s", out)
	}

	// The logs are the journal's: a line from before a restart is still
	// there after it, and the new container is marked. A pipe goes into a
	// shell and its exit status comes back.
	//
	// The terminal: "script" gives the command one, of 31 rows and 97
	// columns, and the command inside the container must see that size.
	// (With nothing to type, "script" sends a few empty bytes, which the
	// container's terminal shows before the answer: only the size is kept.)
	//
	// (This script reaches bash through its input, and "hive shell" passes
	// its input on to the command: where a shell here has nothing to read,
	// it is given /dev/null, or it would take the rest of the script.)
	out = m.must(t, asOwner+`
owner hive shell --app web -- sh -c 'echo before-the-restart >/proc/1/fd/1; echo on-the-error-output >/proc/1/fd/2' </dev/null
owner hive restart --app web
owner hive shell --app web -- sh -c 'echo after-the-restart >/proc/1/fd/1' </dev/null
sleep 1
echo '--- both outputs'; owner hive logs --app web -n 10 2>&1
echo '--- the standard output alone'; owner hive logs --app web --since=-5m 2>/dev/null
echo '--- a pipe'; echo piped-in | owner hive shell --app web -- sh -c 'cat; echo to-stderr >&2; exit 7' 2>/dev/null; echo "status $?"
# Podman 5.4 gives a command its terminal a moment before the terminal has
# its size, so a command that asks in its first instant can see none (about
# one time in fifty). The size is asked until there is one.
echo '--- a terminal'; script -qec "stty rows 31 cols 97; setpriv --reuid owner --regid owner --init-groups -- hive shell --app web -- sh -c 'for try in 1 2 3 4 5 6 7 8 9 10; do size=\$(stty size 2>/dev/null); [ -n \"\$size\" ] && break; sleep 0.1; done; echo \$size'" /dev/null </dev/null | tr -d '\r' | grep -o '[0-9][0-9]* [0-9][0-9]*$'
echo '--- no such command'; owner hive shell --app web -- no-such-command 2>/dev/null </dev/null; echo "status $?"
`)
	both, _, _ := strings.Cut(out, "--- the standard output alone")
	if !regexp.MustCompile(`(?s)before-the-restart\n.*on-the-error-output\n-- a new container of web: [0-9a-f]{12} --\n.*after-the-restart\n`).MatchString(both) {
		t.Errorf("hive logs across a restart:\n%s", both)
	}
	testkit.Wants(t, "hive restart, logs and shell", out, "RESTARTED   alpha/web   Running and healthy after ",
		"--- the standard output alone\n", "--- a pipe\npiped-in\nstatus 7\n", "--- a terminal\n31 97\n", "--- no such command\nstatus 127")
	_, alone, _ := strings.Cut(out, "--- the standard output alone")
	alone, _, _ = strings.Cut(alone, "--- a pipe")
	if strings.Contains(alone, "on-the-error-output") || !strings.Contains(alone, "before-the-restart") {
		t.Errorf("hive logs 2>/dev/null:\n%s", alone)
	}

	// A command whose caller goes away is stopped. Each is started, seen
	// running inside the zone, and its hive command killed; then nothing of
	// it is left: no unit, and no process, the one inside the container
	// included.
	//
	// The command gets two seconds to be running, and what it started gets
	// two seconds to be gone. Neither time is waited out: the look is taken
	// as soon as it shows what is expected, and after the two seconds
	// whatever it shows.
	out = m.must(t, asOwner+left+`
within2s() { for look in 1 2 3 4 5 6 7 8 9 10; do left | grep -q "$1" && return; sleep 0.2; done; }
try() {
	name=$1; shift
	# Not through the function "owner": $! must be the hive command itself.
	setpriv --reuid owner --regid owner --init-groups -- "$@" >/dev/null 2>&1 </dev/null &
	within2s 'units 1 in the zone 1 processes [1-9]'
	echo "$name, running ($(cat /proc/$!/comm)): $(left | sed 's/processes [1-9][0-9]*/processes some/')"
	kill -9 $!
	wait $! 2>/dev/null
	within2s 'units 0 in the zone 0 processes 0'
	echo "$name, after its caller was killed: $(left)"
}
echo "before: $(left)"
try logs hive logs --app web -f
try watch hive status --watch --interval 0.5
try shell hive shell --app web -- sleep 31337
echo "in the container: $(in-zone alpha podman exec web ps </dev/null | grep -c '[s]leep 31337')"
`)
	wantLeft := `before: units 0 in the zone 0 processes 0
logs, running (hive): units 1 in the zone 1 processes some
logs, after its caller was killed: units 0 in the zone 0 processes 0
watch, after its caller was killed: units 0 in the zone 0 processes 0
shell, running (hive): units 1 in the zone 1 processes some
shell, after its caller was killed: units 0 in the zone 0 processes 0
in the container: 0`
	// A watch runs a command in each zone for a moment, twice a second:
	// what is seen of it while it runs is not always the same.
	testkit.Wants(t, "the watch", out, "watch, running (hive): ")
	var kept []string
	for line := range strings.SplitSeq(out, "\n") {
		if !strings.HasPrefix(line, "watch, running (hive): ") {
			kept = append(kept, line)
		}
	}
	if got := strings.Join(kept, "\n"); got != wantLeft {
		t.Errorf("commands whose caller goes away:\n%s\nwant:\n%s", out, wantLeft)
	}

	// The service is restarted, and a followed log with it: the socket and
	// its folder stay the same files, the follower is told, nothing is left
	// in the zone, and the next command is answered.
	out = m.must(t, asOwner+left+`
before=$(stat -c '%i %i' /run/hive /run/hive/hive.sock | tr '\n' ' ')
owner hive logs --app web -f >/dev/null 2>/tmp/follower &
sleep 2
systemctl restart hive.service
wait $!; echo "the follower ended with status $?: $(tail -n 1 /tmp/follower)"
echo "$(left)"
[ "$before" = "$(stat -c '%i %i' /run/hive /run/hive/hive.sock | tr '\n' ' ')" ] && echo 'the same socket'
owner hive status --app web | sed -n 1p
`)
	testkit.Wants(t, "a restart of the service", out, "the follower ended with status 1: ", "units 0 in the zone 0 processes 0\n", "the same socket\n", "RUNNING   alpha/web   The container passed its health check.")

	// hive check: everything holds on a good machine. Without the firewall
	// table it fails, and says that zones reach what they must not.
	//
	// From inside the machine, the gateway is this computer's own
	// loopback. For the moment the table is gone, a rule of the test
	// machine's own answers for the gateway's port, so that no probe ever
	// reaches a service of the computer that runs the tests.
	m.active(t, "before hive check", 0, "alpha/web", "alpha/api", "beta/site")
	began := time.Now()
	out, status = m.sh(asOwner + `owner hive check`)
	t.Logf("hive check took %.1f s", time.Since(began).Seconds())
	if status != 0 || !strings.Contains(out, " checks, all hold.") {
		t.Errorf("hive check on a good machine: status %d\n%s", status, out)
	}
	testkit.Wants(t, "hive check", out,
		"ok    firewall: the zones' table is loaded and names the IDs of every zone",
		"ok    alpha/web: its port 20000 answers on this machine itself (127.0.0.1) and on no other address",
		// The app with two ports: each is checked for what its line says.
		"ok    beta/site: its port 20100 answers on this machine itself (127.0.0.1) and on no other address\n",
		"ok    beta/site: its port 20101 is open to the network, as its file says (0.0.0.0): it answers on every address of this machine\n",
		// A zone may listen on the network for what a file opens, and for
		// nothing else; a zone whose files open nothing, for nothing.
		"ok    alpha: nothing of the zone listens on an address that the home network can reach\n",
		"ok    beta: nothing of the zone listens on an address that the home network can reach, apart from what its apps' files open to the network (port 20101 of site)\n",
		// Open to the network is not open to the zones: the zone tries its
		// own open port, on the loopback and on the machine's address.
		"ok    beta: as the zone's user, this machine, the home network and hive's socket cannot be reached (tcp/127.0.0.1/22 tcp/127.0.0.1/20100 tcp/127.0.0.1/20101 udp/::1/22 tcp/"+m.address+"/22 tcp/"+m.address+"/20101 ",
		"ok    proxy: the proxy's files are installed as the config has them",
		"ok    proxy: caddy.service, the web proxy, is running and enabled",
		"ok    proxy: Caddy accepts the proxy's files of the config, every hostname has one owner, and a hostname that no site has is refused",
		"ok    alpha/web: https://web.hive.test answers on this machine (port 443) with a valid certificate for its name",
		"ok    beta/site: https://www.site.hive.test answers on this machine (port 443) with a valid certificate for its name",
		"ok    proxy: a request for a hostname that no site has is refused (tried over http on this machine, with the name no-such-site.hive.invalid)",
		"ok    alpha: as a user inside a container (one of the zone's sub-IDs), this machine, the home network and hive's socket cannot be reached (tcp/127.0.0.1/22 ",
		"tcp/"+m.gateway+"/80", "udp/::1/22", "path//run/hive",
		"ok    beta: as the zone's user, names resolve and the internet is reached (dns/quay.io tcp/quay.io/443)")
	out, status = m.sh(asOwner + `
nft -f - <<'RULES'
table inet hive_vm_test {
	chain output {
		type filter hook output priority 0;
		ip daddr ` + m.gateway + ` tcp dport 80 reject with icmp type admin-prohibited
	}
}
RULES
nft delete table inet hive_zones
owner hive check; echo "status $?"
owner hive apply --all >/tmp/apply 2>&1; echo "apply $?"; grep -c 'load the firewall table' /tmp/apply
nft delete table inet hive_vm_test
owner hive check | tail -n 1; echo "status ${PIPESTATUS[0]}"`)
	testkit.Wants(t, "hive check without the firewall table", out,
		"FAIL  firewall: the zones' table is loaded",
		"The table inet hive_zones is not loaded: nothing keeps a zone off the home network. Review the host changes with hive apply --all --dry-run.",
		"FAIL  alpha: as the zone's user, this machine, the home network and hive's socket cannot be reached",
		"tcp/127.0.0.1/22: open, want prohibited",
		"FAIL  beta: as a user inside a container (one of the zone's sub-IDs)",
		" FAILED.\nstatus 1\n",
		// The owner's hive apply, without sudo, loads the table again.
		"apply 0\n1\n",
		" checks, all hold.\nstatus 0")
	if status != 0 {
		t.Errorf("status %d\n%s", status, out)
	}
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "beta", "site")
}

// The proxy's files are the ones Caddy runs, whatever happens: a set that
// Caddy refuses when it is told to read it, a Caddy that is stopped, a
// Caddy that will not start at boot.
func webProxy(t *testing.T, m *machine) {
	const site = "zones/alpha/web/proxy.caddy"
	original, err := os.ReadFile(filepath.Join(m.config, site))
	if err != nil {
		t.Fatal(err)
	}
	restore := func() {
		t.Helper()
		if err := os.WriteFile(filepath.Join(m.config, site), original, 0o644); err != nil {
			t.Fatal(err)
		}
		m.sendConfig(t)
	}
	installed := func() string {
		t.Helper()
		return m.must(t, `cd /etc/caddy && find . -type f | sort | xargs sha256sum | sha256sum; ls -a /etc/caddy /etc/caddy/sites | tr '\n' ' '`)
	}
	caddy, before := m.caddyProcess(t), installed()

	// A changed block: Caddy reads its files again, and is not restarted.
	// Nothing of a zone is touched. The new hostname is given its time.
	reloads := m.reloads(t)
	m.edit(t, site, func(s string) string {
		return strings.Replace(s, "web.hive.test {", "web.hive.test, www.web.hive.test {", 1)
	})
	m.sendConfig(t)
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply with a changed proxy block", out,
		"Making 2 changes:",
		"proxy: replace /etc/caddy/sites/web.caddy: its content differs",
		"proxy: reload Caddy",
		"Checking. 1 hostname is new to the proxy (www.web.hive.test): Caddy gets up to a minute to obtain a certificate.")
	wantsNot(t, "hive apply with a changed proxy block", out, "alpha: ", "beta: ")
	if got := m.https(t, "www.web.hive.test", "/hostname"); !strings.HasSuffix(got, "[200]") {
		t.Errorf("the new hostname: %s", got)
	}
	if now := m.reloads(t); now != reloads+1 {
		t.Errorf("Caddy read its files %d times for one changed file, want once", now-reloads)
	}
	changed := installed()

	// A set that Caddy accepts when it reads it, and refuses when it has to
	// run it: a site on a port that is taken (22, by the SSH server). The
	// run fails with Caddy's words, the previous files are back, and Caddy
	// goes on serving what it served. A second run does the same.
	m.edit(t, site, func(s string) string {
		return s + "http://taken.hive.test:22 {\n\timport hive_internal\n\trespond taken\n}\n"
	})
	m.sendConfig(t)
	for _, run := range []string{"first", "second"} {
		out, status := m.apply()
		if status != 1 {
			t.Errorf("the %s apply of a set that Caddy refuses at the reload: status %d, want 1", run, status)
		}
		if run == "first" {
			t.Log("hive apply with a set that Caddy refuses at the reload:\n" + out)
		}
		testkit.Wants(t, "hive apply with a set that Caddy refuses at the reload", out,
			"proxy: replace /etc/caddy/sites/web.caddy: its content differs",
			"FAILED: proxy: the proxy step did not finish",
			"Caddy did not confirm the reload:",
			"listen tcp :22: bind: address already in use",
			"The previous files are back in /etc/caddy. Verify the live routes and check the pending reload.",
			"The machine still differs from the config.")
		wantsNot(t, "hive apply with a set that Caddy refuses at the reload", out, "Checked", "all hold")
		if now := installed(); now != changed {
			t.Errorf("after the %s refused reload, /etc/caddy is not as it was:\n%s\nwas:\n%s", run, now, changed)
		}
		if got := m.https(t, "www.web.hive.test", "/hostname"); !strings.HasSuffix(got, "[200]") {
			t.Errorf("after the %s refused reload, the site that was served: %s", run, got)
		}
	}
	if now := m.caddyProcess(t); now != caddy {
		t.Errorf("Caddy was restarted: its process was %q and is %q", caddy, now)
	}

	// Caddy stopped, and not started at boot. hive installs the files, says
	// plainly that nothing is served, and neither starts nor enables it.
	// Its checks fail.
	m.must(t, "systemctl disable --now caddy.service 2>&1")
	restore()
	out, status := m.apply()
	t.Log("hive apply while Caddy is stopped:\n" + out)
	if status != 1 {
		t.Errorf("hive apply while Caddy is stopped: status %d, want 1 (its checks fail)", status)
	}
	testkit.Wants(t, "hive apply while Caddy is stopped", out,
		"Making 1 change:",
		"proxy: replace /etc/caddy/sites/web.caddy: its content differs",
		"Made 1 change. The machine matches the config.",
		"proxy: caddy.service is not running, so no site is served. hive installs the proxy's files and does not start it: sudo systemctl enable --now caddy",
		"The machine matches the config. Some host checks failed.",
		"FAIL  proxy: caddy.service, the web proxy, is running and enabled",
		"caddy.service is not running: no site is served. hive does not start it. Run: sudo systemctl enable --now caddy")
	wantsNot(t, "hive apply while Caddy is stopped", out, "reload Caddy", "FAILED: ")
	// (One failure says it, not one for every hostname.)
	if n := strings.Count(out, "FAIL  "); n != 1 {
		t.Errorf("hive apply while Caddy is stopped names %d failed checks, want 1", n)
	}
	if got := m.must(t, `echo "$(systemctl is-active caddy.service) $(systemctl is-enabled caddy.service)"`); got != "inactive disabled" {
		t.Errorf("after hive apply, Caddy is %q, want \"inactive disabled\": hive does not start it", got)
	}
	if now := installed(); now != before {
		t.Errorf("while Caddy was stopped, the files were not installed:\n%s\nwant:\n%s", now, before)
	}

	// Starting Caddy does not acknowledge the earlier failed reload.
	// The outstanding reload and missing enablement are both reported.
	m.must(t, "systemctl start caddy.service")
	out, status = m.sh(hive + " check")
	if status != 1 || strings.Count(out, "FAIL  ") != 2 {
		t.Errorf("hive check with a Caddy that is not enabled: status %d\n%s", status, out)
	}
	testkit.Wants(t, "hive check with a Caddy that is not enabled", out,
		"FAIL  proxy: caddy.service, the web proxy, is running and enabled",
		"caddy.service runs, but is not enabled", "unconfirmed reload",
		"ok    alpha/web: https://web.hive.test answers on this machine (port 443) with a valid certificate for its name")
	m.must(t, "systemctl enable caddy.service 2>&1")
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply with Caddy back", out, "unconfirmed reload")
}

// control is a listener on this computer's loopback. From inside the
// machine it is the gateway: something on the "home network" that the
// machine itself can reach, and a zone must not.
type control struct {
	port     int
	accepted atomic.Int64
	listener net.Listener
}

const controlAnswer = "hive-vm-control"

type countingListener struct {
	net.Listener
	accepted *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// listen takes a free port of 127.0.0.1 between 3000 and 9999.
func listen(t *testing.T) *control {
	t.Helper()
	for port := 7900; port < 9999; port++ {
		l, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
		if err != nil {
			continue
		}
		c := &control{port: port, listener: l}
		server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprint(w, controlAnswer)
		})}
		go server.Serve(countingListener{l, &c.accepted})
		t.Cleanup(func() { server.Close() })
		return c
	}
	t.Fatal("no port is free on 127.0.0.1 between 7900 and 9999")
	return nil
}

// The rules of the zones' table that refuse, in the order of the chain
// (internal/assets/files/firewall/zones.nft). Each has a counter.
const (
	ruleLoopback = iota // oifname "lo"
	ruleLocal           // fib daddr type local, broadcast, anycast, multicast
	ruleBlocked4        // ip daddr @zone_blocked4
	ruleBlocked6        // ip6 daddr @zone_blocked6
)

var ruleNames = []string{"loopback interface", "local, broadcast, multicast", "blocked IPv4 ranges", "blocked IPv6 ranges"}

// attempt is one new connection that a zone must not be able to make.
type attempt struct {
	what    string
	command string // prints one word; run in the machine as root
	want    string // that word
	rule    int    // the rule whose counter must go up
}

var counterForm = regexp.MustCompile(`counter packets (\d+)`)

// Step 2, and again after the reboot: what a zone can and cannot reach.
//
// Every refusal is shown three ways where the machine allows it: the same
// connection works for root (so it is the table that refuses, not a missing
// route), the zone gets the table's answer, and the counter of the rule
// that is meant to refuse it goes up.
func isolation(t *testing.T, m *machine) { isolationOf(t, m, "alpha", "web") }

// isolationOf is the isolation promise, tried from one zone and from the
// container of one of its apps. (The attempts that name the zone beta are
// that zone's own, whichever zone is asked about.)
func isolationOf(t *testing.T, m *machine, from, app string) {
	c := listen(t)
	own6 := m.must(t, `ip -6 -o addr show scope global | awk '{print $4}' | cut -d/ -f1 | head -1`)
	if !strings.HasPrefix(own6, strings.TrimSuffix(m.net6, ":")) {
		t.Fatalf("the machine's IPv6 address is %q, want one in %s/64", own6, m.net6)
	}
	device := m.must(t, `ip -o route get 1.1.1.1 | sed 's/.* dev \([^ ]*\).*/\1/'`)

	// What root can reach: the controls.
	for _, target := range []struct {
		address string
		port    int
	}{{"127.0.0.1", 22}, {m.address, 22}, {"::1", 22}, {own6, 22}, {m.gateway, c.port}, {m.address, openPortNumber}} {
		if got := m.probe(t, target.address, target.port); got != "open" {
			t.Fatalf("control: root cannot open %s port %d (%s), so a refusal there would show nothing", target.address, target.port, got)
		}
	}
	if got := m.must(t, fmt.Sprintf("curl -s -m 5 http://%s:%d/", m.gateway, c.port)); got != controlAnswer {
		t.Fatalf("control: from the machine, the gateway's port %d answers %q, want %q", c.port, got, controlAnswer)
	}
	if got := m.must(t, "curl -s -m 5 -o /dev/null -w '%{http_code}' http://127.0.0.1:20000/hostname"); got != "200" {
		t.Fatalf("control: root gets %s from the app of the zone alpha on the loopback", got)
	}
	reachedGateway := c.accepted.Load()

	zone := func(command string) string { return "in-zone " + from + " " + command }
	probe := func(address string, port int) string {
		return zone(fmt.Sprintf("/usr/local/bin/probe %s %d", address, port))
	}
	inContainer := func(address string, port int) string {
		return zone(fmt.Sprintf(`podman exec `+app+` sh -c 'nc -w 3 %s %d </dev/null >/dev/null 2>&1 && echo open || echo closed'`, address, port))
	}
	attempts := []attempt{
		// From the zone: a process of the zone user on the machine itself,
		// as one that got out of its container would be.
		{"zone: the machine's loopback (sshd)", probe("127.0.0.1", 22), "prohibited", ruleLoopback},
		{"zone: the machine's own address (sshd)", probe(m.address, 22), "prohibited", ruleLoopback},
		{"zone: the gateway, where a listener waits", probe(m.gateway, c.port), "prohibited", ruleBlocked4},
		// The setting "dns" opens port 53 of the servers it names, and no
		// other port of them, and port 53 of no other server.
		{"zone: the resolver's machine, another port than DNS", probe(m.resolver, 80), "prohibited", ruleBlocked4},
		{"zone: DNS of a resolver that the setting does not name (Tailscale's)", probe("100.100.100.100", 53), "prohibited", ruleBlocked4},
		{"zone: private 10.0.0.0/8", probe("10.1.2.3", 80), "prohibited", ruleBlocked4},
		{"zone: private 172.16.0.0/12", probe("172.16.0.1", 80), "prohibited", ruleBlocked4},
		{"zone: tailnet 100.64.0.0/10", probe("100.64.0.1", 80), "prohibited", ruleBlocked4},
		{"zone: link-local 169.254.0.0/16", probe("169.254.1.1", 80), "prohibited", ruleBlocked4},
		{"zone: this host 0.0.0.0/8", probe("0.0.0.1", 80), "prohibited", ruleBlocked4},
		{"zone: reserved 240.0.0.0/4", probe("240.0.0.1", 80), "prohibited", ruleBlocked4},
		{"zone: multicast (UDP)", zone(`bash -c 'echo x >/dev/udp/224.0.0.1/9' 2>/dev/null && echo sent || echo not-sent`), "not-sent", ruleLocal},
		{"zone: broadcast (UDP)", zone(`python3 -c 'import socket
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.setsockopt(socket.SOL_SOCKET, socket.SO_BROADCAST, 1)
try:
    s.sendto(b"x", ("` + m.address[:strings.LastIndex(m.address, ".")] + `.255", 9))
    print("sent")
except OSError:
    print("not-sent")'`), "not-sent", ruleLocal},
		// TCP over IPv6 is answered with a reset: "refused".
		{"zone: IPv6 loopback (sshd)", probe("::1", 22), "refused", ruleLoopback},
		{"zone: the machine's own IPv6 address (sshd)", probe(own6, 22), "refused", ruleLoopback},
		{"zone: the IPv6 gateway, a private address", probe(m.net6+"2", 80), "refused", ruleBlocked6},
		{"zone: IPv6 link-local", probe("fe80::2%"+device, 80), "refused", ruleBlocked6},
		// A zone user owns 65536 more IDs and can run a process on the
		// machine's own network under any of them.
		{"zone, under one of its sub-IDs: the machine's loopback", zone("podman unshare setpriv --reuid 1000 --regid 1000 --clear-groups /usr/local/bin/probe 127.0.0.1 22"), "prohibited", ruleLoopback},
		// Another zone's app, published on the loopback.
		{"zone beta: the app of the zone alpha on the loopback", "in-zone beta /usr/local/bin/probe 127.0.0.1 20000", "prohibited", ruleLoopback},
		// The port that the zone beta opens to the network listens on the
		// machine's own address. It is open to the network, not to the
		// zones: not to its own zone, and not to its neighbour.
		{"zone beta: its own open port, on the machine's own address", fmt.Sprintf("in-zone beta /usr/local/bin/probe %s %d", m.address, openPortNumber), "prohibited", ruleLoopback},
		{"zone beta: its own open port, on the loopback", fmt.Sprintf("in-zone beta /usr/local/bin/probe 127.0.0.1 %d", openPortNumber), "prohibited", ruleLoopback},
		{"zone: the open port of the zone beta, on the machine's own address", probe(m.address, openPortNumber), "prohibited", ruleLoopback},
		{"zone: the open port of the zone beta, on the machine's own IPv6 address", probe(own6, openPortNumber), "refused", ruleLoopback},

		// From inside a container. Its traffic leaves through a helper of
		// the zone user, so the same rules count it. The container cannot
		// tell why a connection failed; the counter can.
		{"container: the machine, by the name Podman gives it", inContainer("host.containers.internal", 22), "closed", ruleLoopback},
		{"container: the machine, by the address behind that name", inContainer("169.254.1.2", 22), "closed", ruleLoopback},
		{"container: the open port of the zone beta, by the name Podman gives the machine", inContainer("host.containers.internal", openPortNumber), "closed", ruleLoopback},
		{"container: the address that would stand for the machine's loopback", inContainer("169.254.1.1", 20100), "closed", ruleBlocked4},
		{"container: the gateway, where a listener waits", inContainer(m.gateway, c.port), "closed", ruleBlocked4},
		{"container: the resolver's machine, another port than DNS", inContainer(m.resolver, 80), "closed", ruleBlocked4},
		{"container: private 10.0.0.0/8", inContainer("10.1.2.3", 80), "closed", ruleBlocked4},
	}
	// A container has the IPv6 address that the machine had when it was
	// started. Started at boot, it can be up before the machine has one,
	// and then nothing of it leaves over IPv6 at all.
	if m.must(t, "in-zone "+from+" podman exec "+app+" ip -6 addr show scope global | grep -c inet6 || true") != "0" {
		attempts = append(attempts, attempt{"container: the IPv6 gateway, a private address", inContainer(m.net6+"2", 80), "closed", ruleBlocked6})
	} else {
		t.Log("the container has no IPv6 address (it started before the machine had one): nothing to refuse there")
	}

	// One script for all of them: the counters before, the attempt, the
	// counters after.
	//
	// A connection over IPv4 that the table refuses takes a second: the
	// kernel sends its first packet again before it gives the error back.
	// There are sixteen. So attempts go side by side where different rules
	// count them, one per rule at most: each attempt still has the counter
	// of its rule to itself, from before it began until it has ended. Of
	// the attempts of a rule, those that take the second go first, next to
	// those of the other rule.
	var rounds [][]int
	for _, slow := range []bool{true, false} {
		placed := map[int]int{} // by rule: how many rounds have an attempt of it
		if !slow {
			for _, round := range rounds {
				for _, i := range round {
					placed[attempts[i].rule]++
				}
			}
		}
		for i, a := range attempts {
			if (a.want == "prohibited") != slow {
				continue
			}
			if placed[a.rule] == len(rounds) {
				rounds = append(rounds, nil)
			}
			rounds[placed[a.rule]] = append(rounds[placed[a.rule]], i)
			placed[a.rule]++
		}
	}
	var script strings.Builder
	script.WriteString("counters() { nft list chain inet hive_zones zones | grep counter | tr '\\n' ' '; }\nresults=$(mktemp -d)\n")
	for _, round := range rounds {
		script.WriteString("before=$(counters)\n")
		for _, i := range round {
			fmt.Fprintf(&script, "( began=$(date +%%s%%3N)\nresult=$(%s 2>&1 </dev/null | tail -1)\necho \"$result|$(($(date +%%s%%3N) - began))\" >$results/%d ) &\n", attempts[i].command, i)
		}
		script.WriteString("wait\nafter=$(counters)\n")
		for _, i := range round {
			fmt.Fprintf(&script, "echo \"%d|$before|$after|$(cat $results/%d)\"\n", i, i)
		}
	}
	script.WriteString("rm -r $results\n")
	began := time.Now()
	out := m.must(t, script.String())
	t.Logf("%d attempts, in %d rounds and %.1f s", len(attempts), len(rounds), time.Since(began).Seconds())
	results := map[int][]string{}
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Split(line, "|")
		i, err := strconv.Atoi(fields[0])
		if err != nil || len(fields) != 5 || i < 0 || i >= len(attempts) || results[i] != nil {
			t.Fatalf("a result cannot be read: %q", line)
		}
		results[i] = fields
	}
	for i, a := range attempts {
		fields := results[i]
		if fields == nil {
			t.Fatalf("no result for the attempt %d (%s):\n%s", i, a.what, out)
		}
		before, after := counterForm.FindAllStringSubmatch(fields[1], -1), counterForm.FindAllStringSubmatch(fields[2], -1)
		if len(before) != len(ruleNames) || len(after) != len(ruleNames) {
			t.Fatalf("the chain does not have the %d counters this test knows:\n%s", len(ruleNames), fields[2])
		}
		was, _ := strconv.Atoi(before[a.rule][1])
		is, _ := strconv.Atoi(after[a.rule][1])
		verdict := "ok"
		if fields[3] != a.want || is <= was {
			verdict = "NOT REFUSED AS EXPECTED"
			t.Errorf("%s: got %q, want %q; the counter of the rule %q went from %d to %d", a.what, fields[3], a.want, ruleNames[a.rule], was, is)
		}
		t.Logf("%-66s %-10s counter of %q %d -> %d  %s (%s ms)", a.what, fields[3], ruleNames[a.rule], was, is, verdict, fields[4])
	}
	if now := c.accepted.Load(); now != reachedGateway {
		t.Errorf("the listener behind the gateway accepted %d connections during the attempts: a zone reached it", now-reachedGateway)
	} else {
		t.Logf("the listener behind the gateway was reached by root (%d connections) and by no attempt of a zone", reachedGateway)
	}

	// What must work: names and the internet, from the zone and from inside
	// a container. The container asks public resolvers, not the machine's.
	//
	// The zone is let through to port 53 of the server that the setting
	// "dns" names, and to that alone of the private ranges: it is asked
	// here by its address, with a query written out.
	works := m.must(t, `
echo "zone-asks-its-server $(in-zone `+from+` python3 -c 'import socket, sys
query = b"hv\1\0\0\1\0\0\0\0\0\0\4quay\2io\0\0\1\0\1"
s = socket.socket(socket.AF_INET, socket.SOCK_DGRAM)
s.settimeout(5)
try:
    s.sendto(query, (sys.argv[1], 53))
    answer = s.recv(512)
    print("answered" if answer[:2] == query[:2] and answer[2] & 0x80 else "something-else")
except OSError as e:
    print("no-answer:", e)' `+m.resolver+` 2>&1 | tail -n 1)"
echo "zone-dns $(in-zone `+from+` getent hosts quay.io | wc -l)"
echo "zone-internet $(in-zone `+from+` curl -s -m 10 -o /dev/null -w '%{http_code}' https://quay.io/v2/)"
echo "container-resolvers $(in-zone `+from+` podman exec `+app+` cat /etc/resolv.conf | tr '\n' ' ')"
echo "container-dns $(in-zone `+from+` podman exec `+app+` nslookup deb.debian.org 2>/dev/null | grep -c '^Address')"
echo "container-internet $(in-zone `+from+` podman exec `+app+` wget -q -T 10 -O /dev/null http://deb.debian.org/ && echo ok)"
`)
	t.Log("what must work:\n" + works)
	wantWorks := []*regexp.Regexp{
		regexp.MustCompile(`(?m)^zone-asks-its-server answered$`),
		regexp.MustCompile(`(?m)^zone-dns [1-9]`),
		regexp.MustCompile(`(?m)^zone-internet [1-5]\d\d$`),
		regexp.MustCompile(`(?m)^container-resolvers nameserver 1\.1\.1\.1 nameserver 1\.0\.0\.1 $`),
		regexp.MustCompile(`(?m)^container-dns [1-9]`),
		regexp.MustCompile(`(?m)^container-internet ok$`),
	}
	for _, want := range wantWorks {
		if !want.MatchString(works) {
			t.Errorf("something that must work does not (want %s):\n%s", want, works)
		}
	}
}

// The address of the visitor: another machine on the network, played by a
// network namespace of the test machine that is joined to it by a pair of
// virtual network devices. A private address, of a range that the zones'
// table refuses to the zones.
const (
	visitorNet     = "192.168.77"
	visitorAddress = visitorNet + ".2"
	visitorPort    = "8099" // where the visitor itself listens, as a control
)

// visitor starts a script in which "visitor <command>" runs a command as
// that other machine. Its packets come in through a network device, with an
// address that is not the machine's own: as near to "from outside" as this
// harness gets, since nothing but SSH is passed on into the test machine.
// The visitor can reach the test machine and nothing behind it.
const visitor = `
ip netns del visitor 2>/dev/null
ip link del hv-out 2>/dev/null
ip netns add visitor
trap 'kill $listener 2>/dev/null; ip netns del visitor' EXIT
ip link add hv-out type veth peer name hv-in netns visitor
ip addr add ` + visitorNet + `.1/24 dev hv-out && ip link set hv-out up
ip -n visitor addr add ` + visitorAddress + `/24 dev hv-in && ip -n visitor link set hv-in up && ip -n visitor link set lo up
ip -n visitor route add default via ` + visitorNet + `.1
visitor() { ip netns exec visitor "$@"; }
visitor python3 -m http.server ` + visitorPort + ` --bind ` + visitorAddress + ` >/dev/null 2>&1 &
listener=$!
for try in $(seq 1 50); do [ "$(probe ` + visitorAddress + ` ` + visitorPort + `)" = open ] && break; sleep 0.1; done
`

// A line of the app's second server about one request: the caller's address
// in brackets (an IPv6 address of one network device only comes with that
// device's name, as in fe80::2%eth0), its port, and the path asked for.
var seenForm = regexp.MustCompile(`\[([^\]\s]+)\]:\d+: GET /seen-(\d+)-([a-z0-9-]+)`)

// A port that a file opens to the network: the second port of the app
// site, 20101. Run as a step of its own, and again after the reboot.
//
// What is shown: how the kernel lists its socket; that it answers on every
// address of the machine, and to another machine; that the ports on the
// machine itself still answer nowhere else; that the zones' table lets the
// answers to a visitor leave, and refuses the zone a connection of its own
// to that same visitor; and that the dry run says the port.
//
// What is recorded, and not checked: which address the app sees as its
// caller. That is Podman's doing, not hive's, and an app that keeps a list
// of addresses (to ban one, or to trust one) must know it.
func openPort(t *testing.T, m *machine) {
	own6 := m.must(t, `ip -6 -o addr show scope global | awk '{print $4}' | cut -d/ -f1 | head -1`)
	if own6 == "" {
		t.Fatal("the machine has no IPv6 address of its own")
	}
	// How the kernel lists the socket. Podman reads 0.0.0.0 as "no
	// address", and its helper (pasta) then listens for IPv4 and IPv6
	// together ("*") when the machine had an IPv6 address as the container
	// started, and for IPv4 alone ("0.0.0.0") when it had none yet, which
	// can be so at boot. hive check accepts the socket under either name.
	listening := m.must(t, fmt.Sprintf(`ss -Htln 'sport = :%d' | awk '{print $4}' | tr '\n' ' '; ss -Htln 'sport = :20100' | awk '{print $4}' | tr '\n' ' '`, openPortNumber))
	t.Logf("the sockets of the app site, as the kernel lists them (the open port, then the port behind the web proxy): %s", listening)
	both := fmt.Sprintf("*:%d 127.0.0.1:20100", openPortNumber)
	if listening != both && listening != fmt.Sprintf("0.0.0.0:%d 127.0.0.1:20100", openPortNumber) {
		t.Errorf("the app site listens on %q, want %q, or the same with 0.0.0.0", listening, both)
	}

	// It answers on every address of the machine: the loopback and the
	// machine's own, and over IPv6 as well when its socket is for both.
	addresses := []string{"127.0.0.1", m.address}
	if listening == both {
		addresses = append(addresses, "::1", own6)
	} else {
		t.Log("the open port listens for IPv4 alone (the container started before the machine had an IPv6 address): nothing to ask over IPv6")
	}
	for _, address := range addresses {
		m.answersOn(t, address, openPortNumber)
	}
	// The ports that are published on the machine itself still answer on
	// no other address, the other port of the same app included.
	for _, port := range []int{20000, 20001, 20100} {
		m.answers(t, port)
		for _, address := range []string{m.address, own6} {
			if got := m.probe(t, address, port); got != "refused" {
				t.Errorf("port %d on the machine's own address %s: %s, want refused", port, address, got)
			}
		}
	}

	// Another machine. Its address is one that the zones' table refuses to
	// the zones (192.168.0.0/16), which makes the point: the app's answers
	// to the visitor leave, because the table refuses only what a zone
	// begins; a connection that the zone begins to the same address, where
	// the visitor listens and root gets through, is refused.
	nonce := time.Now().UnixNano()
	seen := func(from string) string { return fmt.Sprintf("seen-%d-%s", nonce, from) }
	out := m.must(t, asOwner+visitor+fmt.Sprintf(`
counters() { nft list chain inet hive_zones zones | grep counter | tr '\n' ' '; }
echo "visitor-open-port $(visitor probe %[1]s %[2]d) $(visitor curl -s -m 5 -o /dev/null -w '%%{http_code}' http://%[1]s:%[2]d/hostname)"
echo "visitor-open-port-other-address $(visitor curl -s -m 5 -o /dev/null -w '%%{http_code}' http://%[3]s.1:%[2]d/hostname)"
for port in 20000 20001 20100; do echo "visitor-local-port-$port $(visitor probe %[1]s $port)"; done
echo "root-to-visitor $(probe %[4]s %[5]s)"
before=$(counters)
echo "zone-to-visitor $(in-zone beta /usr/local/bin/probe %[4]s %[5]s)"
echo "counters|$before|$(counters)"
# Who the app sees: one request of each kind, each for a path of its own
# (which the server does not have, and writes to its output all the same).
# Over IPv6 there is an answer only when the port's socket is for both.
curl -s -m 5 -o /dev/null http://127.0.0.1:%[2]d/%[6]s
curl -s -m 5 -o /dev/null http://%[1]s:%[2]d/%[7]s
curl -g -s -m 5 -o /dev/null "http://[::1]:%[2]d/%[8]s"
curl -g -s -m 5 -o /dev/null "http://[%[10]s]:%[2]d/%[9]s"
visitor curl -s -m 5 -o /dev/null http://%[1]s:%[2]d/%[11]s
for try in $(seq 1 25); do
	lines=$(owner hive logs --app site -n 200 2>&1 | grep -F "GET /seen-%[12]d-")
	[ "$(echo "$lines" | wc -l)" -ge %[13]d ] && break
	sleep 0.2
done
echo "$lines"
`, m.address, openPortNumber, visitorNet, visitorAddress, visitorPort,
		seen("loopback"), seen("own-address"), seen("loopback6"), seen("own-address6"), own6, seen("visitor"), nonce, len(addresses)+1))
	testkit.Wants(t, "the visitor and the open port", out,
		// The visitor gets through to the open port, on the machine's
		// address and on the one that faces it, and to no other port.
		"visitor-open-port open 200\n",
		"visitor-open-port-other-address 200\n",
		"visitor-local-port-20000 refused\n", "visitor-local-port-20001 refused\n", "visitor-local-port-20100 refused\n",
		"root-to-visitor open\n",
		"zone-to-visitor prohibited\n")
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Split(line, "|")
		if len(fields) != 3 || fields[0] != "counters" {
			continue
		}
		before, after := counterForm.FindAllStringSubmatch(fields[1], -1), counterForm.FindAllStringSubmatch(fields[2], -1)
		if len(before) != len(ruleNames) || len(after) != len(ruleNames) {
			t.Fatalf("the chain does not have the %d counters this test knows:\n%s", len(ruleNames), fields[2])
		}
		was, _ := strconv.Atoi(before[ruleBlocked4][1])
		is, _ := strconv.Atoi(after[ruleBlocked4][1])
		if is <= was {
			t.Errorf("the zone's own connection to the visitor: the counter of the rule %q went from %d to %d", ruleNames[ruleBlocked4], was, is)
		}
		t.Logf("the visitor (%s) was answered by the app of the zone beta; the zone's own connection to it was refused by the rule %q (%d -> %d)", visitorAddress, ruleNames[ruleBlocked4], was, is)
	}

	// For information: the address that the app's server wrote for each
	// caller. Not a check.
	callers := []struct{ from, what string }{
		{"loopback", "the machine itself, on its loopback (127.0.0.1), as the web proxy would ask"},
		{"own-address", "the machine itself, on its own address (" + m.address + ")"},
		{"loopback6", "the machine itself, on its IPv6 loopback (::1)"},
		{"own-address6", "the machine itself, on its own IPv6 address (" + own6 + ")"},
		{"visitor", "another machine (" + visitorAddress + ", a network namespace of the test machine: nothing reaches it from outside the test machine)"},
	}
	saw := map[string]string{}
	for _, match := range seenForm.FindAllStringSubmatch(out, -1) {
		if match[2] == strconv.FormatInt(nonce, 10) {
			saw[match[3]] = match[1]
		}
	}
	var record strings.Builder
	for _, c := range callers {
		address := saw[c.from]
		if address == "" {
			address = "(no line of the app's output names this request)"
		}
		fmt.Fprintf(&record, "\n    a caller from %s\n        is seen in the container as %s", c.what, address)
	}
	t.Logf("FOR INFORMATION, NOT CHECKED: the source address that the container sees on its open port %d (pasta, as Podman starts it):%s", openPortNumber, record.String())

	// hive check holds, whichever of the two names the socket has: the
	// port's own check, and the zone's, which names the port it leaves out.
	out, status := m.sh(asOwner + `owner hive check`)
	if status != 0 {
		t.Errorf("hive check: status %d\n%s", status, out)
	}
	testkit.Wants(t, "hive check", out,
		fmt.Sprintf("ok    beta/site: its port %d is open to the network, as its file says (0.0.0.0): it answers on every address of this machine\n", openPortNumber),
		fmt.Sprintf("ok    beta: nothing of the zone listens on an address that the home network can reach, apart from what its apps' files open to the network (port %d of site)\n", openPortNumber))

	// The dry run says the port, whatever else it has to say.
	testkit.Wants(t, "the dry run", m.must(t, hive+" apply --all --dry-run"), "  "+openNote)
}

// The DNS servers that zones may ask are a line of the settings file, and the
// owner may edit it by hand. Here two servers are added to the machine's
// own, an IPv4 and an IPv6 one, out of order. The service runs all along and
// is not restarted: the next dry run shows the firewall file as changed, and
// the next apply loads the table again, with the rules of the new line and
// without stopping a zone. The line stays as edited for the steps that
// follow, the reboot included.
func dnsSetting(t *testing.T, m *machine) {
	const running = `echo "service $(systemctl show hive.service --property=MainPID --value) firewall $(systemctl show hive-zones-firewall.service --property=ActiveEnterTimestampMonotonic --value)"`
	web, before := m.started(t, "alpha", "web"), m.must(t, running)
	rules := func() string {
		t.Helper()
		return m.must(t, `nft list chain inet hive_zones zones | grep -w accept | sed 's/^\s*//'`)
	}
	if got, want := rules(), "ip daddr "+m.resolver+" meta l4proto { tcp, udp } th dport 53 accept"; got != want {
		t.Errorf("the rules for DNS, from the line that the setup wrote:\n%s\nwant:\n%s", got, want)
	}

	m.must(t, `sed -i 's/^dns = .*/dns = 2001:db8::53 192.0.2.53 `+m.resolver+`/' /etc/hive/hive.conf && grep -c '^dns = 2001:db8::53 ' /etc/hive/hive.conf`)
	out, status := m.sh(asOwner + `owner hive apply --all --dry-run`)
	if status != 0 {
		t.Errorf("the dry run after the edit: status %d", status)
	}
	testkit.Wants(t, "the dry run after the edit", out, "Planned changes (2)",
		"firewall: replace /etc/hive/zones.nft: its content differs", "firewall: load the firewall table of the zones again")
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply after the edit", out, "Making 2 changes:", "firewall: replace /etc/hive/zones.nft: its content differs", "firewall: load the firewall table of the zones again")
	wantsNot(t, "hive apply after the edit", out, "(re)start", "alpha:", "beta:", "proxy:")
	want := "ip daddr { " + m.resolver + ", 192.0.2.53 } meta l4proto { tcp, udp } th dport 53 accept\nip6 daddr 2001:db8::53 meta l4proto { tcp, udp } th dport 53 accept"
	if got := rules(); got != want {
		t.Errorf("the rules for DNS that are loaded after the edit:\n%s\nwant:\n%s", got, want)
	}
	if now := m.must(t, running); now != before {
		t.Errorf("something was restarted for the edit:\n%s\nbefore:\n%s", now, before)
	}
	if now := m.started(t, "alpha", "web"); now != web {
		t.Error("the edit restarted a container of the zone alpha")
	}
	if got := m.must(t, "in-zone alpha getent hosts quay.io | wc -l"); got == "0" {
		t.Error("after the edit, the zone alpha resolves no name")
	}
	if out := m.applyOK(t); !strings.Contains(out, "Nothing to change.") {
		t.Errorf("a second apply after the edit finds something to change:\n%s", out)
	}
}

// restart reboots the machine and waits until it answers again.
func (m *machine) restart(t *testing.T) {
	t.Helper()
	m.rebootWith(t, "systemctl reboot")
}

// rebootWith runs the supplied script in this disposable guest, then
// observes a distinct boot without logging in until its services settle.
func (m *machine) rebootWith(t *testing.T, script string) {
	t.Helper()
	prompts := func() int {
		console, err := os.ReadFile(m.console)
		if err != nil {
			t.Fatal(err)
		}
		return bytes.Count(console, []byte(" login: "))
	}
	before := prompts()
	bootBefore := m.must(t, "cat /proc/sys/kernel/random/boot_id")
	// An abrupt reset loses the shared SSH transport without a FIN.
	// Observe the console independently and close the old master through
	// vm.sh wait before waiting on that particular SSH invocation.
	done := make(chan error, 1)
	go func() {
		out, code := m.sh(script)
		if code != 0 && code != 255 && code != -1 {
			done <- fmt.Errorf("guest did not reboot (%d): %s", code, out)
		}
		close(done)
	}()
	// The machine is back when its console asks for a login again. Until
	// then, and for a while after, nobody logs in: the test only reads the
	// console, from outside.
	deadline := time.Now().Add(2 * time.Minute)
	for prompts() <= before {
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the machine did not come back: no new login prompt on its console, %s", m.console)
		}
		time.Sleep(time.Second)
	}
	// Ten seconds: the apps are up 6 seconds after the kernel started (the
	// zones' user managers after 5, then a second for the first health
	// check), and the prompt comes 4 seconds after it.
	const quiet = 10 * time.Second
	time.Sleep(quiet)
	if out, err := m.vm("wait").CombinedOutput(); err != nil {
		t.Fatalf("the machine does not answer after the reboot: %v\n%s", err, out)
	}

	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the old guest connection did not close")
	}
	if m.must(t, "cat /proc/sys/kernel/random/boot_id") == bootBefore {
		t.Fatal("the machine was not rebooted")
	}
}

// Step 3: after a reboot, with nobody logging in, everything is back.
func reboot(t *testing.T, m *machine) {
	m.restart(t)
	// hive's socket is there from boot on, and its service waits to be
	// asked. (The machine's timer asks it at every half hour of the clock:
	// when that came since the boot, the service runs.)
	if got := m.must(t, `echo $(systemctl is-active hive.socket) $(stat -c %a /run/hive/hive.sock)
if journalctl -b -u hive-update.service --no-pager -q | grep -q .; then echo 'the timer ticked'; else systemctl is-active hive.service || true; fi`); got != "active 666\ninactive" && got != "active 666\nthe timer ticked" {
		t.Errorf("after the reboot, hive's socket and service are:\n%s\nwant \"active 666\" and \"inactive\"", got)
	}
	// The machine's timer runs again, and nothing in a zone updates by
	// itself: no zone has a timer but those of its containers' health
	// checks, and nothing has enabled or started Podman's own unit and
	// timer for updates.
	updates := m.must(t, `echo "the machine's timer: $(systemctl is-enabled hive-update.timer) $(systemctl is-active hive-update.timer)"
for zone in alpha beta; do
	echo "$zone: Podman's own timer is $(in-zone $zone systemctl --user is-enabled podman-auto-update.timer 2>&1), $(in-zone $zone systemctl --user is-active podman-auto-update.timer podman-auto-update.service | paste -sd' ');" \
		"$(in-zone $zone systemctl --user list-timers --all --no-legend | awk '{print $(NF-1)}' | grep -vc '^[0-9a-f]\{64\}-') timers of its own;" \
		"$(journalctl -b --no-pager -o cat _UID=$(id -u hive-$zone) | grep -c 'podman-auto-update') lines about Podman's own in its journal"
done`)
	if want := "the machine's timer: enabled active\n" +
		"alpha: Podman's own timer is disabled, inactive inactive; 0 timers of its own; 0 lines about Podman's own in its journal\n" +
		"beta: Podman's own timer is disabled, inactive inactive; 0 timers of its own; 0 lines about Podman's own in its journal"; updates != want {
		t.Errorf("after the reboot:\n%s\nwant:\n%s", updates, want)
	}

	// Times since boot, in microseconds: when each unit became active, and
	// when the first login of this boot happened (this test's own, read
	// from the journal of the SSH server).
	times := m.must(t, `
echo "first-login $(journalctl -b -u 'ssh*' --no-pager -o short-monotonic | grep -m1 'Accepted publickey' | sed 's/^\[ *\([0-9]*\)\.\([0-9]*\)\].*/\1\2/')"
for unit in hive-zones-firewall.service user@2000.service user@2001.service; do
	echo "$unit $(systemctl show "$unit" --property=ActiveState --value) $(systemctl show "$unit" --property=ActiveEnterTimestampMonotonic --value)"
done
for app in alpha/web alpha/api beta/site; do
	echo "$app $(in-zone ${app%/*} systemctl --user show ${app#*/}.service --property=ActiveState --value) $(in-zone ${app%/*} systemctl --user show ${app#*/}.service --property=ActiveEnterTimestampMonotonic --value) $(in-zone ${app%/*} systemctl --user show ${app#*/}.service --property=ExecMainStartTimestampMonotonic --value)"
done
`)
	t.Log("times since boot, in microseconds (for an app: active since, then started at):\n" + times)
	var firstLogin int
	for line := range strings.SplitSeq(times, "\n") {
		fields := strings.Fields(line)
		switch {
		case len(fields) == 2 && fields[0] == "first-login":
			firstLogin, _ = strconv.Atoi(fields[1])
			if firstLogin == 0 {
				t.Fatalf("the time of the first login cannot be read: %q", line)
			}
		case len(fields) >= 3:
			// (An app that is still "activating" here fails: every unit has
			// had its stay, and more.)
			active, _ := strconv.Atoi(fields[2])
			if fields[1] != "active" || active == 0 || active >= firstLogin {
				t.Errorf("%s is %s since %d; want active before the first login, at %d", fields[0], fields[1], active, firstLogin)
			}
		default:
			t.Errorf("unexpected line: %q", line)
		}
	}

	if chain := m.must(t, "nft list chain inet hive_zones output"); !strings.Contains(chain, "meta skuid { 2000-2999, 131072000-196607999 } ct state new jump zones") {
		t.Errorf("after the reboot, the table that is loaded does not name the zones:\n%s", chain)
	}
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "beta", "site")
	for _, port := range []int{20000, 20001, 20100} {
		m.answers(t, port)
	}
	m.answersOn(t, m.address, openPortNumber)
	m.active(t, "after the reboot", 0, "alpha/web", "alpha/api", "beta/site")
	// The proxy is back with its sites, and the app has its secret again.
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply after the reboot", out, "Nothing to change.")
	wantsNot(t, "hive apply after the reboot", out, "Making ")
	if got := m.https(t, "api.hive.test", "/greeting"); got != "GREETING='hello-1' [200]" {
		t.Errorf("after the reboot, https://api.hive.test/greeting: %s", got)
	}

	t.Run("the open port is as it was", func(t *testing.T) { openPort(t, m) })
	t.Run("isolation still holds", func(t *testing.T) { isolation(t, m) })
}

// processes counts what runs as a zone user or as one of its sub-IDs.
func (m *machine) processes(t *testing.T, uid int) string {
	t.Helper()
	return m.must(t, fmt.Sprintf(`ps -eo uid= | awk '$1 == %d || ($1 >= %d && $1 < %d)' | wc -l`, uid, uid*65536, (uid+1)*65536))
}

// Step 4: no zone runs without the firewall table.
func firewallGuard(t *testing.T, m *machine) {
	// Loading the table again through a restart of the unit takes the zones
	// down and brings them back by itself.
	web := m.started(t, "alpha", "web")
	m.must(t, "systemctl restart hive-zones-firewall.service")
	deadline := time.Now().Add(time.Minute)
	for {
		out, status := m.sh(`in-zone alpha podman ps --format '{{.Names}} {{.Status}}'; in-zone beta podman ps --format '{{.Names}} {{.Status}}'`)
		if status == 0 && strings.Count(out, "(healthy)") == 3 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("after a restart of the firewall unit the zones did not come back:\n%s", out)
		}
		time.Sleep(time.Second)
	}
	if now := m.started(t, "alpha", "web"); now == web {
		t.Error("a restart of the firewall unit did not restart the zone alpha")
	}
	// Nothing here waited for the units: they get their stay.
	m.active(t, "after a restart of the firewall unit", 20*time.Second, "alpha/web", "alpha/api", "beta/site")

	// Stopping the unit removes the table, and the zones stop with it.
	m.must(t, "systemctl stop hive-zones-firewall.service")
	state := m.must(t, `
echo "units $(systemctl is-active hive-zones-firewall.service user@2000.service user@2001.service | tr '\n' ' ')"
echo "table $(nft list table inet hive_zones 2>/dev/null | wc -l)"
`)
	if want := "units inactive inactive inactive \ntable 0"; state != want {
		t.Errorf("after the firewall unit was stopped:\n%s\nwant:\n%s", state, want)
	}
	for _, uid := range []int{2000, 2001} {
		if n := m.processes(t, uid); n != "0" {
			t.Errorf("%s processes of the zone user %d or its sub-IDs still run without the table", n, uid)
		}
	}
	for _, port := range []int{20000, 20001, 20100} {
		if got := m.probe(t, "127.0.0.1", port); got != "refused" {
			t.Errorf("port %d: %s, want refused: its zone is stopped", port, got)
		}
	}

	// A table that cannot be loaded: the zone does not start.
	out, status := m.sh("mv /etc/hive/zones.nft /etc/hive/zones.nft.away && systemctl start user@2000.service")
	if status == 0 {
		t.Errorf("the user manager of a zone started although its firewall table cannot be loaded:\n%s", out)
	}
	if n := m.processes(t, 2000); n != "0" {
		t.Errorf("%s processes of the zone alpha run although its firewall table cannot be loaded", n)
	}
	m.must(t, "mv /etc/hive/zones.nft.away /etc/hive/zones.nft; systemctl reset-failed hive-zones-firewall.service")

	// hive apply brings everything back, and returns when the containers
	// are up.
	out = m.applyOK(t)
	// (hive cannot see what the store of a stopped zone holds: the secrets
	// of alpha are stored again, and the app that reads them is started
	// once more, with them.)
	testkit.Wants(t, "hive apply after the firewall unit was stopped", out,
		"Making 6 changes:",
		"firewall: load the firewall table of the zones",
		"alpha: start its systemd user manager",
		"alpha: store the secret api:.env again, from /etc/hive/secrets/api/.env: the zone was stopped, and hive cannot see what the store of a stopped zone holds",
		"alpha: (re)start api.service with its new secrets",
		"beta: start its systemd user manager")
	wantsNot(t, "hive apply after the firewall unit was stopped", out, "(re)start web.service", "site.service", "proxy: ")
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "beta", "site")
	m.active(t, "after hive apply started the zones", 0, "alpha/web", "alpha/api", "beta/site")
	if got := m.must(t, "in-zone alpha /usr/local/bin/probe 127.0.0.1 22"); got != "prohibited" {
		t.Errorf("after hive apply, the zone alpha opens the machine's loopback: %s", got)
	}
}

// Step 5: a changed secret, a changed file, a removed app, a removed zone,
// and a new zone that takes the removed one's ID at once.
func changeAndRemoval(t *testing.T, m *machine) {
	api, site := m.started(t, "alpha", "api"), m.started(t, "beta", "site")
	web := m.started(t, "alpha", "web")

	// A changed secret file: nothing of the config folder changes. hive
	// finds it from a mark on the stored secret, stores the file again and
	// restarts the app that reads it, and no other. The app, which reads
	// its settings when it starts, has the new ones.
	m.must(t, `umask 077; printf 'GREETING=hello-2\nPASSWORD=%s\n' '`+appPassword+`' >`+secretsDir+`/.env`)
	out := m.applyOK(t)
	t.Log("hive apply with a changed secret:\n" + out)
	testkit.Wants(t, "hive apply with a changed secret", out,
		"Making 2 changes:",
		"alpha: store the secret api:.env again: /etc/hive/secrets/api/.env has changed",
		"alpha: (re)start api.service with its new secrets")
	wantsNot(t, "hive apply with a changed secret", out, "web.service", "site.service", "old.key", "proxy: ")
	m.healthy(t, "alpha", "api", "web")
	if m.started(t, "alpha", "api") == api {
		t.Error("the app whose secret changed was not restarted")
	}
	if m.started(t, "alpha", "web") != web || m.started(t, "beta", "site") != site {
		t.Error("an app whose secrets did not change was restarted")
	}
	got := m.must(t, secretLook)
	testkit.Wants(t, "the app after its secret changed", got, "store api:.env api:old.key\n", "the-file 400 1000 1000\n", "same-content yes\n", "greeting GREETING='hello-2' [200]")
	api = m.started(t, "alpha", "api")

	// A changed .container file restarts that app, and no other. Here the
	// app stops using one of its secrets: the line is gone, and the file.
	// The secret leaves the zone's store, and the container.
	m.edit(t, "zones/alpha/api/api.container", func(s string) string {
		return strings.Replace(s, "Secret=api:old.key,target=/app/old.key\n", "", 1)
	})
	m.sendConfig(t)
	m.must(t, "rm "+secretsDir+"/old.key")
	out = m.applyOK(t)
	t.Log("hive apply with a changed file and a secret less:\n" + out)
	testkit.Wants(t, "hive apply with a changed file", out,
		"Making 4 changes:",
		"alpha: remove the secret api:old.key from the zone's store: no Secret= line names it",
		"alpha: replace /etc/containers/systemd/users/2000/api.container: its content differs",
		"alpha: make the zone's systemd read its units again",
		"alpha: (re)start api.service with the new settings")
	wantsNot(t, "hive apply with a changed file", out, "web.service", "site.service", "user manager", "api:.env", "proxy: ")
	m.healthy(t, "alpha", "api", "web")
	if m.started(t, "alpha", "api") == api {
		t.Error("the app whose file changed was not restarted")
	}
	got = m.must(t, secretLook)
	testkit.Wants(t, "the app after it lost a secret", got, "store api:.env\n", "the-file 400 1000 1000\n", "the-other-file stat: can't stat '/app/old.key'", "greeting GREETING='hello-2' [200]")
	if m.started(t, "alpha", "web") != web || m.started(t, "beta", "site") != site {
		t.Error("an app whose file did not change was restarted")
	}

	// A removed app folder: its site leaves the proxy first, then the app
	// is stopped and its file removed, and its secret leaves the store.
	if err := os.RemoveAll(filepath.Join(m.config, "zones/alpha/api")); err != nil {
		t.Fatal(err)
	}
	m.sendConfig(t)
	out = m.applyOK(t)
	t.Log("hive apply with a removed app:\n" + out)
	testkit.Wants(t, "hive apply with a removed app", out,
		"proxy: remove /etc/caddy/sites/api.caddy: no app has this proxy block",
		"proxy: reload Caddy",
		"alpha: stop api.service",
		"alpha: remove /etc/containers/systemd/users/2000/api.container: the config has no such file",
		"alpha: make the zone's systemd read its units again",
		"alpha: remove the secret api:.env from the zone's store: no Secret= line names it",
		"/etc/hive/secrets/api: no app is named api. Nothing uses this folder.")
	wantsNot(t, "hive apply with a removed app", out, "web.service")
	if gone, stopped := strings.Index(out, "proxy: reload Caddy"), strings.Index(out, "alpha: stop api.service"); gone < 0 || stopped < gone {
		t.Error("the app was stopped before its site left the proxy")
	}
	m.healthy(t, "alpha", "web")
	if got := m.probe(t, "127.0.0.1", 20001); got != "refused" {
		t.Errorf("the removed app's port 20001: %s, want refused", got)
	}
	if state := m.must(t, "ls /etc/containers/systemd/users/2000/ /etc/caddy/sites | tr '\\n' ' '; in-zone alpha systemctl --user is-active api.service || true; in-zone alpha podman secret ls --quiet | wc -l"); state != "/etc/caddy/sites: site.caddy web.caddy  /etc/containers/systemd/users/2000/: web.container inactive\n0" {
		t.Errorf("after the app was removed:\n%s", state)
	}
	// Its volume stays, with what the app wrote: hive deletes no data of an
	// app that leaves the config. Only "hive prune" of the zone does.
	if got, want := m.must(t, `in-zone alpha podman volume ls --quiet; cat `+apiData+`/hello`), "api-data\nwritten-by-api"; got != want {
		t.Errorf("the volume of the removed app:\n%s\nwant:\n%s", got, want)
	}
	// Its name is nobody's now: the proxy has no certificate to show for it.
	if got := m.https(t, "api.hive.test", "/hostname"); !strings.Contains(got, "curl failed") {
		t.Errorf("the removed app's hostname still answers: %s", got)
	}
	if m.started(t, "alpha", "web") != web {
		t.Error("removing an app restarted another app of its zone")
	}

	// A removed zone folder: the zone is named and left running.
	if err := os.RemoveAll(filepath.Join(m.config, "zones/beta")); err != nil {
		t.Fatal(err)
	}
	m.sendConfig(t)
	out = m.applyOK(t)
	// Its site is not in the config any more, and leaves the proxy.
	testkit.Wants(t, "hive apply with a removed zone", out,
		"Making 2 changes:",
		"proxy: remove /etc/caddy/sites/site.caddy: no app has this proxy block",
		"proxy: reload Caddy",
		"hive-beta (ID 2001) has no folder zones/beta any more. Its containers and ports can remain active. Review hive storage --live and backups. Pruning deletes the entire zone home.")
	// The zone's files are gone from the config, and so is the note about
	// the port they opened. The zone itself runs on, open port included,
	// until it is pruned: that is what the note about the zone says.
	wantsNot(t, "hive apply with a removed zone", out, "beta: stop", "beta: remove", "opens port")
	m.healthy(t, "beta", "site")
	m.answers(t, 20100)
	m.answersOn(t, m.address, openPortNumber)

	// hive prune asks before it deletes, and keeps the zone without the
	// right answer.
	if out, status := m.sh(hive + " prune </dev/null"); status != 0 || !strings.Contains(out, "No answer: beta was kept.") {
		t.Errorf("hive prune with no answer: status %d\n%s", status, out)
	}
	if out, status := m.sh("echo alpha | " + hive + " prune"); status != 0 || !strings.Contains(out, "beta was kept.") {
		t.Errorf("hive prune with another answer: status %d\n%s", status, out)
	}
	if out, status := m.sh(hive + " prune --zone alpha"); status != 1 || !strings.Contains(out, "The zone alpha has its folder") {
		t.Errorf("hive prune of a zone that has its folder: status %d\n%s", status, out)
	}
	m.healthy(t, "beta", "site")

	// With the name, it deletes the zone and everything it owns.
	began := time.Now()
	if out, status := m.sh("echo beta | " + hive + " prune"); status != 0 || !strings.Contains(out, "Deleted the zone beta: the user hive-beta (ID 2001), its containers, its settings and /var/lib/hive/zones/beta.") {
		t.Fatalf("hive prune: status %d\n%s", status, out)
	}
	t.Logf("hive prune took %.1f s", time.Since(began).Seconds())
	left := m.must(t, `
getent passwd hive-beta; getent group hive-beta
grep hive-beta /etc/subuid /etc/subgid /etc/cron.deny
ls -d /var/lib/hive/zones/beta /etc/containers/systemd/users/2001 /etc/systemd/system/user@2001.service.d \
	/var/lib/systemd/linger/hive-beta /run/user/2001 2>/dev/null
systemctl is-active --quiet user@2001.service && echo 'user@2001.service is active'
true`)
	// (systemd's login service holds the ID for ten more seconds, as
	// /run/systemd/users/2001. hive prune does not wait for that; hive
	// waits before it gives the ID to a new user, which comes below.)
	if left != "" {
		t.Errorf("after hive prune, this is left of the zone beta:\n%s", left)
	}
	if n := m.processes(t, 2001); n != "0" {
		t.Errorf("%s processes of the deleted zone still run", n)
	}
	if got := m.probe(t, "127.0.0.1", 20100); got != "refused" {
		t.Errorf("the deleted zone's port 20100: %s, want refused", got)
	}
	if got := m.probe(t, m.address, openPortNumber); got != "refused" {
		t.Errorf("the deleted zone's open port %d on the machine's address: %s, want refused", openPortNumber, got)
	}
	m.healthy(t, "alpha", "web")

	// A new zone, under another name, takes the same ID at once: its ports
	// are in the same block. systemd's login service keeps a removed user
	// for 10 seconds; a user created under its ID in that time would be
	// recorded under the old name and lose its user manager.
	shop := filepath.Join(m.config, "zones/gamma/shop")
	if err := os.MkdirAll(shop, 0o755); err != nil {
		t.Fatal(err)
	}
	container, err := os.ReadFile(filepath.Join(m.config, "zones/alpha/web/web.container"))
	if err != nil {
		t.Fatal(err)
	}
	renamed := strings.NewReplacer("web", "shop", "127.0.0.1:20000:", "127.0.0.1:20100:").Replace(string(container))
	if err := os.WriteFile(filepath.Join(shop, "shop.container"), []byte(renamed), 0o644); err != nil {
		t.Fatal(err)
	}
	m.sendConfig(t)
	out = m.applyOK(t)
	t.Logf("the new zone was applied %.1f s after hive prune began", time.Since(began).Seconds())
	testkit.Wants(t, "hive apply with a new zone", out, "gamma: create the user hive-gamma, ID 2001", "gamma: (re)start shop.service with the new settings")
	loginService := `echo "$(loginctl list-users --no-legend | awk '$1 == 2001 {print $2, $3, $4}') $(systemctl is-active user@2001.service)"`
	const wantLogin = "hive-gamma yes lingering active"
	if got := m.must(t, loginService); got != wantLogin {
		t.Errorf("systemd's login service has the ID 2001 as %q, want %q", got, wantLogin)
	}
	// Well past the 10 seconds, nothing has been taken away again.
	time.Sleep(12 * time.Second)
	if got := m.must(t, loginService); got != wantLogin {
		t.Errorf("12 seconds later, systemd's login service has the ID 2001 as %q, want %q", got, wantLogin)
	}
	m.healthy(t, "gamma", "shop")
	m.answers(t, 20100)
	final := m.applyOK(t)
	testkit.Wants(t, "the last hive apply", final, "Nothing to change.")

	// (Where the two secrets of this test are on this machine, now that the
	// app has left it, is looked at when the chain ends:
	// secretsWhereTheyBelong.)
}
