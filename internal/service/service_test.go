package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/cli"
	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// These tests run the real service and the real hive command, joined by a
// real local socket. What is replaced is the machine: its files and users
// (state.Fake), what changes it (statetest.Machine), and its zones, which
// answer from memory (fakeZones) with texts in the form systemd and Podman
// use. Who calls is chosen by the test, where the kernel says it on a real
// machine.

func TestMain(m *testing.M) {
	// Times are printed as the machine's clock shows them.
	time.Local = time.UTC
	os.Exit(m.Run())
}

const fixture = "../../testdata/basic"

// The users of the fake machine (statetest.Debian), and one more: the owner.
const (
	rootID  = 0
	otherID = 1000 // an ordinary user who is not the owner
	ownerID = 1001
	// The zones of the fixture.
	sharedID = 2000
	ssoID    = 2001
)

var now = time.Unix(1796863000, 0).UTC()

// fakeApp is one app as its zone would describe it.
type fakeApp struct {
	active, sub, result string
	exit                int
	// health is Podman's word; "none" for a container without a health
	// check, "" for no container at all.
	health string
	// started is when it came up, in seconds before now.
	started int64
	version string
	// start names the start of the unit that is going or was the last
	// (systemd's InvocationID); every app has the same when nothing is
	// said. limit is the unit's time to start, as systemd prints it; a
	// minute when nothing is said.
	start, limit string
	// restarts is how many times systemd started the unit by itself after
	// a failure (NRestarts).
	restarts int
}

var (
	up       = fakeApp{active: "active", sub: "running", result: "success", health: "healthy", started: 3700}
	stopped_ = fakeApp{active: "inactive", sub: "dead", result: "success"}
)

// fakeZones is the zones of the machine. It answers what the service asks
// inside a zone, and remembers every question.
type fakeZones struct {
	mu   sync.Mutex
	apps map[string]fakeApp // by app name
	down map[int]bool       // zones whose user manager does not run
	ran  []string           // every command, as "<uid>: <words>"
	// Answers of commands that are not about the state of the apps.
	journal  string               // what journalctl prints
	restart  func() (int, string) // what "systemctl restart" does
	exec     func(ctx context.Context, r Run) (int, error)
	verdicts map[string]string // what the probe finds, by target
	follow   chan struct{}     // closed when a followed command was stopped
	looked   func(uid int)     // called at every look at a zone, before its answer
	// On the machine itself.
	listeners []look.Listener
	// dials says how a connection from the service itself ends, by
	// "<address>:<port>". Without a word here, it ends as the listeners
	// say (Dial).
	dials map[string]string
	// knocks says how a knock from the service ends at the port where a
	// zone listens for "hive check". Without a word here, no answer comes:
	// the zones' table has dropped it.
	knocks map[int]string
	// memory is what the kernel holds a zone to, as "<memory.max>
	// <memory.swap.max>", by the zone's ID. Without a word here, it is
	// what the settings of the tests give a zone: 4G and no swap.
	memory map[int]string
	// The web proxy: what it answers for a hostname, or for a hostname at
	// one address ("<address>:<port> <hostname>"; 200 when nothing is
	// said), every question it was asked, and how often Caddy was asked
	// how it reads the proxy's files.
	sites   map[string]func() (int, string)
	asked   []string
	adapted int
	// tailnet are the Tailscale addresses of the machine, when it has some.
	tailnet []string
}

func (z *fakeZones) commands() []string {
	z.mu.Lock()
	defer z.mu.Unlock()
	return append([]string{}, z.ran...)
}

func (z *fakeZones) set(name string, app fakeApp) {
	z.mu.Lock()
	defer z.mu.Unlock()
	z.apps[name] = app
}

func id(name string) string {
	return (fmt.Sprintf("%x", []byte(name)) + strings.Repeat("0", 64))[:64]
}

func (z *fakeZones) InZone(ctx context.Context, uid int, r Run) (int, error) {
	z.mu.Lock()
	words := strings.Join(r.Command, " ")
	if r.Command[0] == "sh" {
		// A script: its name and arguments say enough.
		words = strings.Join(r.Command[3:], " ")
	}
	z.ran = append(z.ran, fmt.Sprintf("%d: %s", uid, words))
	down := z.down[uid]
	z.mu.Unlock()
	if down {
		return -1, ErrZoneStopped
	}
	out := func(text string) {
		if r.Stdout != nil {
			io.WriteString(r.Stdout, text)
		}
	}
	c := r.Command
	switch {
	case c[0] == "sh" && c[3] == "hive-status":
		if z.looked != nil {
			z.looked(uid)
		}
		z.mu.Lock()
		defer z.mu.Unlock()
		out(z.status(c[4], c[5:]))
	case c[0] == "sh" && c[3] == "hive-detail":
		out("[]\n" + separator + "\n[]\n" + separator + "\n")
		if strings.Contains(c[2], "journalctl ") {
			out(z.journal)
		}
	case c[0] == "journalctl":
		out(z.journal)
		if slices.Contains(c, "--follow") {
			<-ctx.Done()
			close(z.follow)
			return -1, ctx.Err()
		}
	case c[0] == "systemctl" && c[2] == "restart", c[0] == "sh" && c[3] == "hive-restart-zone":
		status, said := z.restart()
		if r.Stderr != nil {
			io.WriteString(r.Stderr, said)
		}
		return status, nil
	case c[0] == "systemctl" && c[2] == "is-active", c[0] == "podman" && slices.Contains([]string{"pull", "image", "tag", "healthcheck", "container"}, c[1]):
		text, code := z.answerRelease(c)
		out(text)
		return code, nil
	case c[0] == "podman" && c[1] == "exec":
		return z.exec(ctx, r)
	case slices.Contains(c, "probe"):
		at := 0
		for i, word := range c {
			if word == "probe" {
				at = i
			}
		}
		for _, target := range c[at+1:] {
			out(target + " " + z.verdicts[target] + "\n")
		}
	default:
		return 127, fmt.Errorf("the fake zone does not know the command %q", c)
	}
	return 0, nil
}

// isUpdate identifies the pull that checks for a new build.
func isUpdate(r Run) bool {
	return len(r.Command) == 4 && slices.Equal(r.Command[:3], []string{"podman", "pull", "--quiet"})
}

// status answers the status script: a first measurement when there is a
// pause, the units, the containers, a measurement.
func (z *fakeZones) status(pause string, units []string) string {
	var show, ps, stats []string
	for _, unit := range units {
		name := strings.TrimSuffix(unit, ".service")
		app, known := z.apps[name]
		if !known {
			show = append(show, "Id="+unit+"\nLoadState=not-found\nActiveState=inactive\nSubState=dead\nResult=success\nNRestarts=0\nActiveEnterTimestamp=\nExecMainStartTimestamp=\nExecMainStatus=0\nMainPID=0\nTimeoutStartUSec=1min 30s\nInvocationID=\nMemoryPeak=[not set]\n")
			continue
		}
		since := now.Unix() - app.started
		start, limit := app.start, app.limit
		if start == "" {
			start = "0123"
		}
		if limit == "" {
			limit = "1min"
		}
		show = append(show, fmt.Sprintf("Id=%s\nLoadState=loaded\nActiveState=%s\nSubState=%s\nResult=%s\nNRestarts=%d\nActiveEnterTimestamp=@%d\nExecMainStartTimestamp=@%d\nExecMainStatus=%d\nMainPID=4242\nTimeoutStartUSec=%s\nInvocationID=%s\nMemoryPeak=41484288\n",
			unit, app.active, app.sub, app.result, app.restarts, since, since, app.exit, limit, start))
		if app.health == "" {
			continue
		}
		health := " (" + app.health + ")"
		if app.health == "none" {
			health = ""
		}
		labels := ""
		if app.version != "" {
			labels = `"org.opencontainers.image.version":"` + app.version + `"`
		}
		ps = append(ps, fmt.Sprintf(`{"Names":[%q],"Id":%q,"State":"running","Status":"Up About an hour%s","StartedAt":%d,"ExitCode":0,"Image":"registry.example/%s:latest","ImageID":%q,"Labels":{%s}}`,
			name, id(name+app.start), health, since, name, id("image of "+name), labels))
		stats = append(stats, fmt.Sprintf("%s|%s|%d|%d|2069430272|3|%d", name, id(name+app.start), 5_000_000_000, 24536678, now.UnixNano()))
	}
	measured := strings.Join(stats, "\n") + "\n" + separator + "\n"
	text := strings.Join(show, "\n") + separator + "\n[" + strings.Join(ps, ",") + "]\n" + separator + "\n" + measured
	if pause == "none" {
		return strings.TrimSuffix(text, measured)
	}
	if pause != "0" {
		// The measurement before: 0.4 seconds earlier, 4 ms of processor less.
		var before []string
		for _, line := range stats {
			f := strings.Split(line, "|")
			before = append(before, fmt.Sprintf("%s|%s|%d|%s|%s|%s|%d", f[0], f[1], 5_000_000_000-4_000_000, f[3], f[4], f[5], now.UnixNano()-400_000_000))
		}
		text = strings.Join(before, "\n") + "\n" + separator + "\n" + text
	}
	return text
}

func (z *fakeZones) Listeners() ([]look.Listener, error) { return z.listeners, nil }
func (z *fakeZones) Network() (Network, error) {
	return Network{Own: append([]string{"192.0.2.15", "2001:db8::15"}, z.tailnet...), Gateway: "192.168.7.1"}, nil
}

// Dial answers as the kernel would from the listeners: a connection to the
// loopback is accepted, and one to another address of the machine only by
// a socket that listens there or on every address.
func (z *fakeZones) Dial(address string, port int) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	if said, ok := z.dials[fmt.Sprintf("%s:%d", address, port)]; ok {
		return said
	}
	if address == "127.0.0.1" {
		return probe.Open
	}
	for _, l := range z.listeners {
		if l.Port == port && !l.UDP && (l.Everywhere() || l.Address.String() == address) {
			return probe.Open
		}
	}
	return probe.Refused
}
func (z *fakeZones) Knock(port int) string {
	z.mu.Lock()
	defer z.mu.Unlock()
	if said, ok := z.knocks[port]; ok {
		return said
	}
	return probe.Timeout
}
func (z *fakeZones) Memory(uid int) (string, string, error) {
	z.mu.Lock()
	defer z.mu.Unlock()
	if said, ok := z.memory[uid]; ok {
		memory, swap, _ := strings.Cut(said, " ")
		if memory == "" {
			return "", "", errors.New("open memory.max: no such file or directory")
		}
		return memory, swap, nil
	}
	return "4294967296", "0", nil
}
func (z *fakeZones) Self() string { return "/usr/local/bin/hive" }

// Adapt stands in for Caddy (package proxytest says how far).
func (z *fakeZones) Adapt(set proxy.Set) ([]byte, error) {
	z.mu.Lock()
	z.adapted++
	z.mu.Unlock()
	return proxytest.Adapt(set)
}

// Site answers as the proxy: 200 for every hostname, and 403 for the one
// that is nobody's, unless the test says otherwise.
func (z *fakeZones) Site(address, host string, withTLS bool) (int, string) {
	z.mu.Lock()
	defer z.mu.Unlock()
	how := "http"
	if withTLS {
		how = "https"
	}
	z.asked = append(z.asked, fmt.Sprintf("%s %s %s", address, how, host))
	if answer, said := z.sites[address+" "+host]; said {
		return answer()
	}
	if answer, said := z.sites[host]; said {
		return answer()
	}
	if host == unknownHost {
		return 403, ""
	}
	return 200, ""
}

// world is one fake machine with the service running on it.
type world struct {
	t       *testing.T
	server  *Server
	zones   *fakeZones
	state   *state.Fake
	changer *statetest.Machine
	desired *plan.Desired
	folder  string // the config folder
	socket  string
	// rights is the file that the service reads the zones' rights from.
	// It is not there until a test writes it (grant).
	rights string
	// caller is the user ID that the next connections come from.
	caller atomic.Int64
	// asked counts how many times the service asked who a caller is.
	asked atomic.Int64
	// turn is taken by a test before it calls the service, and by the
	// service when a connection comes in. Nothing ever waits for it: it
	// only tells the race detector what a socket hides from it, that
	// what a test set before a call is set when the call is served.
	turn sync.Mutex
	// accepted is told, under turn, each time the service has read who
	// the caller of a new connection is (dial waits for it).
	accepted *sync.Cond
	log      *syncBuffer
	stop     context.CancelFunc
	done     chan error
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	// waits are closed when the text holds their words that many times.
	waits []*awaited
}

type awaited struct {
	words string
	times int
	there chan struct{}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n, err := b.buf.Write(p)
	b.waits = slices.DeleteFunc(b.waits, func(a *awaited) bool {
		if strings.Count(b.buf.String(), a.words) < a.times {
			return false
		}
		close(a.there)
		return true
	})
	return n, err
}

// when returns a channel that is closed once the text holds words that
// many times: a test waits for a line of the service's log with it, and
// for nothing else.
func (b *syncBuffer) when(words string, times int) <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	a := &awaited{words, times, make(chan struct{})}
	if strings.Count(b.buf.String(), words) >= times {
		close(a.there)
	} else {
		b.waits = append(b.waits, a)
	}
	return a.there
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// The DNS servers that zones may ask on the machine of these tests: the
// "dns" line of its settings file. The addresses are kept for examples.
const testDNS = "192.0.2.53 2001:db8::53"

func desired(t *testing.T, folder string) *plan.Desired {
	t.Helper()
	cfg, problems := config.Load(os.DirFS(folder))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	_, d, problems := reconcile.Desired(cfg, "", nil, nil, []netip.Addr{netip.MustParseAddr("192.0.2.53"), netip.MustParseAddr("2001:db8::53")}, "4G", nil, "")
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	return d
}

// start runs the service on a machine where everything of the fixture is
// in place and every app runs. The caller is the owner.
func start(t *testing.T) *world {
	t.Helper()
	d := desired(t, fixture)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	return startOn(t, f, d)
}

func startOn(t *testing.T, f *state.Fake, d *plan.Desired) *world {
	t.Helper()
	return startIn(t, fixture, f, d)
}

// startIn is startOn for a machine whose settings name another config
// folder than the fixture. The apps and listeners of the fake zones are
// still the fixture's: the test says what its own zones have.
func startIn(t *testing.T, folder string, f *state.Fake, d *plan.Desired) *world {
	t.Helper()
	f.UserList = append(f.UserList, state.User{Name: "ada", UID: ownerID, GID: ownerID, Home: "/home/ada", Shell: "/bin/bash"})
	// What "hive setup" has done on the machine: its timer runs.
	f.Units[plan.UpdateTimer] = state.Unit{Enabled: true, Active: true}
	abs, err := filepath.Abs(folder)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	settingsPath := filepath.Join(dir, "hive.conf")
	if err := os.WriteFile(settingsPath, []byte("config = "+abs+"\nowner = ada\ndns = "+testDNS+"\nmemory = 4G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w := &world{t: t, state: f, desired: d, folder: abs, socket: filepath.Join(dir, "hive.sock"), rights: filepath.Join(dir, "zone-rights"), log: &syncBuffer{}, done: make(chan error, 1)}
	w.accepted = sync.NewCond(&w.turn)
	w.caller.Store(ownerID)
	w.zones = &fakeZones{
		apps:   map[string]fakeApp{"demo-clock": up, "demo-graph": up, "sso": up, "worker": up},
		down:   map[int]bool{},
		follow: make(chan struct{}),
		listeners: []look.Listener{
			listener("127.0.0.1", 20000, sharedID), listener("127.0.0.1", 20001, sharedID), listener("127.0.0.1", 20100, ssoID),
			listener("0.0.0.0", 22, 0),
		},
		verdicts: map[string]string{},
		dials:    map[string]string{},
		knocks:   map[int]string{},
		memory:   map[int]string{},
		sites:    map[string]func() (int, string){},
	}
	w.zones.restart = func() (int, string) { return 0, "" }
	w.changer = statetest.NewMachine(f, d)
	w.server = &Server{
		SettingsPath: settingsPath,
		RightsPath:   w.rights,
		State:        f,
		Machine:      w.zones,
		Changer:      w.changer,
		PeerUID: func(net.Conn) (int, error) {
			w.turn.Lock()
			defer w.turn.Unlock()
			w.asked.Add(1)
			w.accepted.Broadcast()
			return int(w.caller.Load()), nil
		},
		Log: log.New(w.log, "", 0),
		Now: func() time.Time { return now },
		// The apps of the fixture have no wait for their health check:
		// each is looked at twice after a restart or an update, and no
		// test waits three seconds for the second look.
		stayWait: time.Millisecond,
	}
	l, err := net.Listen("unix", w.socket)
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	w.stop = stop
	go func() { w.done <- w.server.Serve(ctx, l) }()
	t.Cleanup(func() {
		stop()
		select {
		case <-w.done:
		case <-time.After(5 * time.Second):
			t.Error("the service did not stop")
		}
	})
	return w
}

func listener(address string, port, uid int) look.Listener {
	l := look.ParseListeners("header\n"+fmt.Sprintf("0: %s:%04X 00000000:0000 0A 0 0 0 %d 0 0\n", hexAddress(address), port, uid), false)
	return l[0]
}

// hexAddress writes an IPv4 address as /proc/net/tcp does.
func hexAddress(address string) string {
	ip := net.ParseIP(address).To4()
	return fmt.Sprintf("%02X%02X%02X%02X", ip[3], ip[2], ip[1], ip[0])
}

// hive runs the hive command against the service, with nothing to read.
func (w *world) hive(args ...string) (stdout, stderr string, status int) {
	return w.hiveWith("", args...)
}

// set changes something of the service that its requests read, before the
// connections that the test makes next. (The lock is the one that the
// service takes for every new connection: see turn.)
func (w *world) set(change func(s *Server)) {
	w.turn.Lock()
	defer w.turn.Unlock()
	change(w.server)
}

// hiveTo runs the hive command against the service in the background,
// with everything it prints written to out as it comes. The exit status
// comes on the channel.
func (w *world) hiveTo(out io.Writer, args ...string) <-chan int {
	w.turn.Lock()
	w.turn.Unlock()
	settings := filepath.Join(w.t.TempDir(), "the-command-reads-no-settings")
	ended := make(chan int, 1)
	go func() {
		ended <- cli.Run(args, cli.Env{Stdout: out, Stderr: out, Stdin: strings.NewReader(""), SettingsPath: settings, Socket: w.socket})
	}()
	return ended
}

func (w *world) hiveWith(stdin string, args ...string) (stdout, stderr string, status int) {
	w.t.Helper()
	w.turn.Lock()
	w.turn.Unlock()
	var out, errOut bytes.Buffer
	status = cli.Run(args, cli.Env{
		Stdout: &out, Stderr: &errOut, Stdin: strings.NewReader(stdin),
		SettingsPath: filepath.Join(w.t.TempDir(), "the-command-reads-no-settings"),
		Socket:       w.socket,
	})
	// Whatever the test is about: no answer of the service, and no line of
	// its log, holds what a secret file holds.
	if shown := statetest.Shown(out.String() + errOut.String() + w.log.String()); shown != "" {
		w.t.Errorf("hive %s showed the content of a secret file (%q), in what it printed or in the service's log", strings.Join(args, " "), shown)
	}
	clean := func(s string) string { return strings.ReplaceAll(s, w.folder, "<config>") }
	return clean(out.String()), clean(errOut.String()), status
}

// Keep the permission separate from the CLI spelling. The same release
// command can ask for either an owner action or a delegated signal.
var everything = []struct {
	action  rights.Action
	command string
}{
	{rights.Hello, "version --service"},
	{rights.Status, "status"},
	{rights.Status, "status --app sso --json"},
	{rights.Storage, "storage --live"},
	{rights.Logs, "logs --app sso"},
	{rights.History, "history --app sso"},
	{rights.Check, "check"},
	{rights.Restart, "restart --app sso"},
	{rights.Update, "release update --signal --app sso"},
	{rights.Recovery, "release update --app sso"},
	{rights.Recovery, "release update --zone sso"},
	{rights.Recovery, "release update --all"},
	{rights.Shell, "shell --app sso -- id"},
	{rights.DryRun, "apply --all --dry-run"},
	{rights.Apply, "apply --all"},
	{rights.Prune, "prune"},
	{rights.Prune, "prune --zone old"},
}

// A usage error would never reach the service. Require the actual
// refusal, on stderr for text or in a single JSON document on stdout.
func (w *world) refusal(command string) string {
	w.t.Helper()
	args := strings.Fields(command)
	out, diag, code := w.hive(args...)
	if slices.Contains(args, "--json") {
		var result struct {
			OK                  *bool
			Outcome, Error, App string
		}
		if code == 1 && diag == "" && json.Unmarshal([]byte(out), &result) == nil &&
			result.OK != nil && !*result.OK && result.Outcome == "refused" && result.App == "sso" {
			return result.Error
		}
	} else if code == 1 && out == "" {
		return diag
	}
	w.t.Errorf("hive %s: expected refusal, got %d, stdout %q, stderr %q", command, code, out, diag)
	return ""
}

// Check the reason as well as the exit code so a stale selector cannot
// conceal the failure under test. Invalid input must stay off the socket.
func (w *world) usageError(want string, args ...string) {
	w.t.Helper()
	before := w.asked.Load()
	out, diag, code := w.hive(args...)
	if code != 2 || out != "" || !strings.Contains(diag, want) || w.asked.Load() != before {
		w.t.Errorf("hive %v: want usage error %q before dispatch, got %d, stdout %q, stderr %q", args, want, code, out, diag)
	}
}

// Root and the owner may ask everything. Everyone else is refused, with a
// sentence that says who they are; a zone is named by its name, whether the
// caller is the zone's user or a user inside one of its containers. Nothing
// is asked of the machine for a caller who is refused.
func TestWhoMayAsk(t *testing.T) {
	first, _ := zone.SubIDs(ssoID)
	refused := []struct {
		uid  int
		says string
		log  string
	}{
		{otherID, "hive refuses the user sam (ID 1000): only root and the owner of this machine's hive may use it.", "REFUSED the user sam (ID 1000)"},
		{4242, "hive refuses the user with ID 4242: only root and the owner", "REFUSED the user with ID 4242"},
		{sharedID, `hive refuses the zone shared (ID 2000): the zone shared may not ask for`, "REFUSED the zone shared (ID 2000)"},
		{first + 33, fmt.Sprintf("hive refuses the zone sso (ID %d, a user inside one of its containers): the zone sso may not ask for", first+33), "REFUSED the zone sso"},
		// A zone's range of IDs that no zone has yet.
		{2500, "hive refuses", "REFUSED"},
	}
	w := start(t)
	for _, tt := range refused {
		w.caller.Store(int64(tt.uid))
		for _, test := range everything {
			if message := w.refusal(test.command); !strings.Contains(message, tt.says) {
				t.Errorf("ID %d, hive %s: %q, want %q", tt.uid, test.command, message, tt.says)
			}
		}
		testkit.Wants(t, "the service's log", w.log.String(), tt.log)
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("commands were run in zones for callers who were refused: %q", ran)
	}
	if len(w.changer.Done) != 0 || len(w.changer.Deleted) != 0 || w.changer.Checked != 0 {
		t.Errorf("the machine was changed for a caller who was refused: %+v", w.changer)
	}

	for _, uid := range []int{rootID, ownerID} {
		w.caller.Store(int64(uid))
		if out, errOut, status := w.hive("status"); status != 0 || errOut != "" || !strings.Contains(out, "demo-clock") {
			t.Errorf("ID %d, hive status: status %d, stderr %q, stdout:\n%s", uid, status, errOut, out)
		}
	}
	testkit.Wants(t, "the service's log", w.log.String(), "root: GET /v1/status", "the owner, ada (ID 1001): GET /v1/status")
}

// The kernel peer identity is fixed. The owner's designation and the rights
// of that peer are checked again on every request.
func TestOwnerRevokedOnOpenConnection(t *testing.T) {
	w := start(t)
	conn := w.dial()
	defer conn.Close()
	conn.send(get(wire.Prune)).head(200)
	set := w.server.SettingsPath
	b, err := os.ReadFile(set)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(set, bytes.ReplaceAll(b, []byte("owner = ada"), []byte("owner = sam")), 0644); err != nil {
		t.Fatal(err)
	}
	conn.send(get(wire.Prune)).head(403)
	if w.asked.Load() != 1 {
		t.Fatal("expected the same kernel peer")
	}
}

func TestTheCallerIsReadOncePerConnection(t *testing.T) {
	w := start(t)
	w.caller.Store(ownerID)
	conn, err := net.Dial("unix", w.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	for i := range 3 {
		fmt.Fprintf(conn, "GET /v1/prune HTTP/1.1\r\nHost: hive\r\n\r\n")
		buf := make([]byte, 4096)
		conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		if n, err := conn.Read(buf); err != nil || !strings.HasPrefix(string(buf[:n]), "HTTP/1.1 200") {
			t.Fatalf("request %d: %v, %q", i, err, buf[:n])
		}
	}
	if got := w.asked.Load(); got != 1 {
		t.Errorf("the caller of one connection was read %d times", got)
	}
}

func TestStatus(t *testing.T) {
	w := start(t)
	w.zones.set("sso", fakeApp{active: "active", sub: "running", result: "success", health: "healthy", started: 90000, version: "1.4.2"})
	// Stopped with "systemctl stop": failed for systemd, stopped for hive.
	w.zones.set("worker", fakeApp{active: "failed", sub: "failed", result: "exit-code", exit: 143})
	// The end of every start: the container is healthy, and its unit waits
	// five more seconds before it counts as started. Nothing to say.
	w.zones.set("demo-clock", fakeApp{active: "activating", sub: "start-post", result: "success", health: "healthy", started: 3})
	delete(w.zones.apps, "demo-graph")

	out, errOut, status := w.hive("status")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Golden(t, "status", out)

	out, _, status = w.hive("status", "--json")
	testkit.Wants(t, "the JSON", out, `"name": "demo-clock"`, `"state": "starting"`, `"active": "activating"`, `"sub": "start-post"`, `"cpuPercent": 1`, `"memoryBytes": 24536678`,
		`"version": "1.4.2"`, `"host": 20100`, `"time": "2026-12-10T00:36:40Z"`)
	if status != 0 {
		t.Errorf("status %d", status)
	}

	w.zones.mu.Lock()
	w.zones.journal = `{"MESSAGE":"Started sso.service - sso.","SYSLOG_IDENTIFIER":"systemd","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796773000000000"}
{"MESSAGE":"listening on 4000\n","CONTAINER_ID":"0123456789ab","SYSLOG_IDENTIFIER":"sso","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796773001000000"}
`
	w.zones.mu.Unlock()
	out, errOut, status = w.hive("status", "--app", "sso")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Golden(t, "status-one", out)

	// One zone is asked for one app, and each zone once per picture.
	ran := w.zones.commands()
	want := []string{
		"2000: hive-status 0.4 demo-clock.service demo-graph.service", "2001: hive-status 0.4 sso.service worker.service",
		"2000: hive-status 0.4 demo-clock.service demo-graph.service", "2001: hive-status 0.4 sso.service worker.service",
		"2001: hive-status 0.4 sso.service worker.service", "2001: hive-detail sso " + id("sso") + " " + id("image of sso"),
	}
	sortPairs(ran)
	if !reflect.DeepEqual(ran, want) {
		t.Errorf("asked in zones:\n%s", strings.Join(ran, "\n"))
	}
}

// sortPairs puts the two zones of each picture in order: they are asked at
// the same time.
func sortPairs(ran []string) {
	for i := 0; i+1 < len(ran) && i < 4; i += 2 {
		if ran[i] > ran[i+1] {
			ran[i], ran[i+1] = ran[i+1], ran[i]
		}
	}
}

func TestStatusOfWhatDoesNotRun(t *testing.T) {
	w := start(t)
	w.zones.down[ssoID] = true
	out, errOut, status := w.hive("status")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Wants(t, "the table", out, "sso     sso         stopped", "sso     worker      stopped",
		`Zone sso is stopped. The user manager user@2001.service is not running.`)

	_, errOut, status = w.hive("status", "--app", "nothing")
	if status != 1 || errOut != "There is no app nothing in <config>. The apps are: demo-clock, demo-graph, sso, worker.\n" {
		t.Errorf("an app that does not exist: status %d, stderr %q", status, errOut)
	}
	w.usageError(`Invalid --app name "Not_A_Name"`, "status", "--app", "Not_A_Name")
	w.usageError("--app APP", "status", "--app", "a", "b")
	w.usageError("--interval goes with --watch", "status", "--interval", "2")
	for _, value := range []string{"0", "NaN"} {
		w.usageError("--interval takes a number", "status", "--watch", "--interval", value)
	}
	w.usageError("no option -f", "status", "--follow")
}

// A zone that hive has not created yet is not asked.
func TestStatusOfAMachineBeforeApply(t *testing.T) {
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	out, errOut, status := w.hive("status")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Wants(t, "the table", out, "shared  demo-clock  missing", "Zone shared has no account hive-shared. Preview zone creation with hive apply --zone shared --dry-run.", "hive apply --zone sso --dry-run")
	if out, diag, code := w.hive("status", "--app", "demo-clock", "--json"); code != 0 || !strings.Contains(out, "hive apply --zone shared --dry-run") {
		t.Fatal(out, diag, code)
	}
	if out, diag, code := w.hive("check"); code != 1 || !strings.Contains(out, "The zone has no account hive-shared. Preview zone creation with hive apply --zone shared --dry-run.") {
		t.Fatal(out, diag, code)
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("asked in zones that do not exist: %q", ran)
	}
	if _, errOut, status := w.hive("restart", "--app", "sso"); status != 1 || !strings.Contains(errOut, "The zone sso of the app sso is not created") {
		t.Errorf("restart: status %d, stderr %q", status, errOut)
	}
}

func TestLogs(t *testing.T) {
	w := start(t)
	w.zones.journal = `{"MESSAGE":"listening on 4000\n","CONTAINER_ID":"0123456789ab","SYSLOG_IDENTIFIER":"sso","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862000000000"}
{"MESSAGE":"warning: slow\n","CONTAINER_ID":"0123456789ab","SYSLOG_IDENTIFIER":"sso","PRIORITY":"3","__REALTIME_TIMESTAMP":"1796862001000000"}
{"MESSAGE":"listening on 4000\n","CONTAINER_ID":"ba9876543210","SYSLOG_IDENTIFIER":"sso","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862900000000"}
`
	out, errOut, status := w.hive("logs", "--app", "sso")
	if status != 0 {
		t.Errorf("status %d", status)
	}
	// The app's two outputs stay apart, and a new container is marked.
	if want := "2026-12-10 00:20:00 listening on 4000\n2026-12-10 00:35:00 listening on 4000\n"; out != want {
		t.Errorf("stdout:\n%s", out)
	}
	if want := "2026-12-10 00:20:01 warning: slow\n-- a new container of sso: ba9876543210 --\n"; errOut != want {
		t.Errorf("stderr:\n%s", errOut)
	}

	w.hive("logs", "--app", "sso", "-n", "5")
	w.hive("logs", "-n20", "--since=-1h", "--app", "sso")
	w.hive("logs", "--app", "sso", "--since", "2026-12-10 08:00")
	w.hive("logs", "--app", "sso", "--lines", "all")
	journal := "journalctl --user --no-pager --quiet -o json --output-fields=MESSAGE,PRIORITY,CONTAINER_ID,SYSLOG_IDENTIFIER"
	want := []string{
		"2001: " + journal + " --lines=100 CONTAINER_NAME=sso",
		"2001: " + journal + " --lines=5 CONTAINER_NAME=sso",
		"2001: " + journal + " --lines=20 --since=-1h CONTAINER_NAME=sso",
		"2001: " + journal + " --lines=all --since=2026-12-10 08:00 CONTAINER_NAME=sso",
		"2001: " + journal + " --lines=all CONTAINER_NAME=sso",
	}
	if ran := w.zones.commands(); !reflect.DeepEqual(ran, want) {
		t.Errorf("asked in zones:\n%s", strings.Join(ran, "\n"))
	}

	w.zones.journal = ""
	if _, errOut, status := w.hive("logs", "--app", "sso"); status != 0 || errOut != "The journal of the zone sso has no output of sso for what was asked.\n" {
		t.Errorf("an app that wrote nothing: status %d, stderr %q", status, errOut)
	}
	w.zones.down[ssoID] = true
	if _, errOut, status := w.hive("logs", "--app", "sso"); status != 1 || !strings.Contains(errOut, "The zone sso is stopped") {
		t.Errorf("a zone that is stopped: status %d, stderr %q", status, errOut)
	}
	w.usageError("requires --app", "logs")
	w.usageError("--app APP", "logs", "--app", "a", "b")
	w.usageError("-n takes a number", "logs", "--app", "sso", "-n", "many")
	w.usageError("-n needs a value", "logs", "--app", "sso", "-n")
	w.usageError("no option --watch", "logs", "--app", "sso", "--watch")
}

func TestRestart(t *testing.T) {
	w := start(t)
	out, errOut, status := w.hive("restart", "--app", "sso")
	if status != 0 || errOut != "" || out != "RESTARTED   sso/sso   Running and healthy after 0s.\n" {
		t.Errorf("status %d, stderr %q, stdout %q", status, errOut, out)
	}
	// The zone is asked nothing while systemd restarts the unit, and nothing
	// before it. After it: a look, and a second one a moment later, because
	// the file of this app has no wait for its health check.
	want := []string{"2001: systemctl --user restart sso.service", "2001: hive-status none sso.service worker.service", "2001: hive-detail sso " + id("sso") + " " + id("image of sso"), "2001: hive-status none sso.service worker.service"}
	if ran := w.zones.commands(); !reflect.DeepEqual(ran, want) {
		t.Errorf("asked in zones:\n%s", strings.Join(ran, "\n"))
	}

	// A restart that does not come up: what systemd said, and the state.
	w.zones.restart = func() (int, string) {
		w.zones.set("sso", fakeApp{active: "failed", sub: "failed", result: "exit-code", exit: 1})
		return 1, "Job for sso.service failed because the control process exited with error code.\n"
	}
	w.zones.journal = `{"MESSAGE":"sso.service: Main process exited, code=exited, status=1/FAILURE","SYSLOG_IDENTIFIER":"systemd","PRIORITY":"5","__REALTIME_TIMESTAMP":"1796862999000000"}
`
	out, errOut, status = w.hive("restart", "--app", "sso")
	if status != 1 || out != "" {
		t.Errorf("status %d, stdout %q", status, out)
	}
	testkit.Wants(t, "the report", errOut, "FAILED   sso/sso   systemctl returned status 1. The app's current state is failed.", "its main process ended with status 1.",
		"systemd output\n  Job for sso.service failed", "2026-12-10 00:36:39 [systemd] sso.service: Main process exited", "hive status --app sso", "hive logs --app sso -n 50")

	// An app whose file has Notify=healthy, and whose journal shows what a
	// lost message of Podman looks like: that is said, and that it is not
	// the app's fault. Of an app without that line it is never said: there
	// the same journal does not show that the container was healthy.
	w.zones.restart = func() (int, string) {
		w.zones.set("sso", fakeApp{active: "activating", sub: "auto-restart", result: "timeout"})
		return 1, "Job for sso.service failed because a timeout was exceeded.\n"
	}
	w.zones.journal = `{"MESSAGE":"Starting sso.service - sso...","SYSLOG_IDENTIFIER":"systemd","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862930000000"}
{"MESSAGE":"` + id("sso") + `","SYSLOG_IDENTIFIER":"sso","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862931000000"}
{"MESSAGE":"sso.service: start operation timed out. Terminating.","SYSLOG_IDENTIFIER":"systemd","PRIORITY":"4","__REALTIME_TIMESTAMP":"1796862990000000"}
`
	const lost = "With Notify=healthy, systemd appears to have missed Podman's startup notification."
	_, errOut, status = w.hive("restart", "--app", "sso")
	testkit.Wants(t, "the report", errOut, "FAILED   sso/sso   systemctl returned status 1. The app's current state is restarting.", "start operation timed out")
	if status != 1 || strings.Contains(errOut, "Notify=healthy") {
		t.Errorf("an app without Notify=healthy: status %d, stderr:\n%s", status, errOut)
	}
	var said, errSaid bytes.Buffer
	old := &plan.App{Name: "sso", Unit: "sso.service", Start: config.Start{NotifyHealthy: true, HealthTimeout: 5}}
	if status := w.server.afterRestart(context.Background(), &said, &errSaid, &looker{s: w.server}, &plan.Zone{Name: "sso", UID: ssoID}, old, "", 1, now, nil); status != 1 || !strings.Contains(errSaid.String(), lost) {
		t.Errorf("an app with Notify=healthy: status %d, stderr:\n%s", status, errSaid.String())
	}

	// The app has no health check: said, and not a failure.
	w.zones.journal = ""
	w.zones.restart = func() (int, string) { return 0, "" }
	w.zones.set("worker", fakeApp{active: "active", sub: "running", result: "success", health: "none", started: 1})
	if out, _, status := w.hive("restart", "--app", "worker"); status != 0 || !strings.Contains(out, "RESTARTED   sso/worker   Running after 0s. No health check is configured.") {
		t.Errorf("status %d, stdout %q", status, out)
	}

	w.zones.down[ssoID] = true
	if _, errOut, status := w.hive("restart", "--app", "sso"); status != 1 || !strings.Contains(errOut, "The zone sso is stopped") {
		t.Errorf("a zone that is stopped: status %d, stderr %q", status, errOut)
	}
	if _, errOut, status := w.hive("restart", "--app", "nothing"); status != 1 || !strings.Contains(errOut, "There is no app nothing") {
		t.Errorf("an app that does not exist: status %d, stderr %q", status, errOut)
	}
	w.usageError("requires --app", "restart")
}

func TestUpdate(t *testing.T) {
	w := releaseWorld(t, "worker")
	for _, name := range []string{"sso", "worker"} {
		out, msg, code := w.hive("release", "update", "--app", name, "--json")
		if code != 0 || msg != "" || !strings.Contains(out, `"outcome": "up_to_date"`) || !strings.Contains(out, "sha256:"+id(name)) {
			t.Fatalf("%s: %d %q %q", name, code, out, msg)
		}
	}
	if got := w.pulls(); !slices.Equal(got, []string{"sso", "worker"}) {
		t.Fatal(got)
	}
}

func TestShellJournalOmitsCommand(t *testing.T) {
	w := start(t)
	w.zones.exec = func(_ context.Context, r Run) (int, error) {
		if !slices.Contains(r.Command, "sensitive-argument") {
			t.Error("shell argument lost")
		}
		return 0, nil
	}
	for _, uid := range []int{ownerID, otherID} {
		w.caller.Store(int64(uid))
		_, diag, code := w.hive("shell", "--app", "sso", "--", "echo", "sensitive-argument")
		if (code == 0) != (uid == ownerID) {
			t.Fatalf("unexpected result for uid %d: %d %q", uid, code, diag)
		}
	}
	logged := w.log.String()
	if strings.Count(logged, "POST /v1/shell?app=sso") != 2 || !strings.Contains(logged, "REFUSED") ||
		strings.Contains(logged, "arg=") || strings.Contains(logged, "sensitive-argument") {
		t.Fatal(logged)
	}
}

func TestRootOnlyShell(t *testing.T) {
	dir := t.TempDir()
	if err := os.CopyFS(dir, os.DirFS(fixture)); err != nil {
		t.Fatal(err)
	}
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	goodVerdicts(w.zones, d)
	var calls atomic.Int32
	w.zones.exec = func(context.Context, Run) (int, error) {
		calls.Add(1)
		return 0, nil
	}
	command := func(want int, contains string, args ...string) {
		t.Helper()
		out, diag, code := w.hive(args...)
		if code != want || !strings.Contains(out+diag, contains) {
			t.Fatalf("%v: exit %d, stdout %q, stderr %q", args, code, out, diag)
		}
	}
	path := filepath.Join(dir, "zones/sso/zone.conf")
	if err := os.WriteFile(path, []byte("shell = root-only\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	command(0, plan.RootOnlyShellFile, "apply", "--zone", "sso", "--dry-run")
	command(0, "", "shell", "--app", "sso")
	command(1, "outside", "apply", "--app", "sso")
	command(0, "", "apply", "--zone", "sso")
	if len(w.changer.Done) != 1 || !strings.Contains(w.changer.Done[0], plan.RootOnlyShellFile) {
		t.Fatalf("expected just the policy install, got %v", w.changer.Done)
	}
	const denied = "REFUSED   sso\n\nShell access to this zone requires root."
	command(1, denied, "shell", "--app", "sso")
	command(1, "Ask the owner for explicit permission", "shell", "--app", "worker", "--", "private-argument")
	w.dial().send("POST " + wire.Shell + "?app=sso&tty=1&arg=private-argument HTTP/1.1\r\nHost: hive\r\n\r\n").head(403)
	if calls.Load() != 1 || strings.Contains(w.log.String(), "private-argument") {
		t.Fatal("a refused command reached the zone or appeared in the service log")
	}
	command(0, "", "shell", "--app", "demo-clock", "--", "id")
	// The draft can be broken or rolled back without opening shell access.
	if err := os.WriteFile(path, []byte("shell = invalid\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	command(1, denied, "shell", "--app", "worker")
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	const requiresRoot = "Only root can remove shell = root-only"
	command(1, requiresRoot, "apply", "--zone", "sso", "--dry-run")
	command(1, requiresRoot, "apply", "--all")
	command(1, denied, "shell", "--app", "sso")
	w.caller.Store(rootID)
	command(0, "", "shell", "--app", "worker", "--", "id")
	command(0, "", "apply", "--zone", "sso")
	w.caller.Store(ownerID)
	command(0, "", "shell", "--app", "sso")
	if calls.Load() != 4 || len(w.changer.Done) != 2 {
		t.Fatalf("got %d execs and changes %v", calls.Load(), w.changer.Done)
	}
}

func TestShell(t *testing.T) {
	w := start(t)
	var got Run
	w.zones.exec = func(ctx context.Context, r Run) (int, error) {
		got = r
		input, _ := io.ReadAll(r.Stdin)
		fmt.Fprintf(r.Stdout, "read %q\n", input)
		io.WriteString(r.Stderr, "a warning\n")
		// More than one frame.
		r.Stdout.Write(bytes.Repeat([]byte("x"), 100_000))
		return 7, nil
	}
	out, errOut, status := w.hiveWith("typed in\n", "shell", "--app", "sso", "--", "sh", "-c", "cat; exit 7", "--help")
	if status != 7 {
		t.Errorf("status %d, want the command's own, 7", status)
	}
	if want := "read \"typed in\\n\"\n" + strings.Repeat("x", 100_000); out != want {
		t.Errorf("stdout: %d bytes, starts with %q", len(out), out[:min(len(out), 40)])
	}
	if errOut != "a warning\n" {
		t.Errorf("stderr %q", errOut)
	}
	// Hive forwards the arguments after "--" verbatim. Podman also gets
	// a separator so the child cannot supply options to Podman.
	want := []string{"podman", "exec", "--interactive", "--", "sso", "sh", "-c", "cat; exit 7", "--help"}
	if !reflect.DeepEqual(got.Command, want) || got.Terminal != nil {
		t.Errorf("ran %q, terminal %v", got.Command, got.Terminal)
	}

	// Without a command: a shell.
	w.zones.exec = func(ctx context.Context, r Run) (int, error) { got = r; return 0, nil }
	if _, _, status := w.hive("shell", "--app", "sso"); status != 0 || !reflect.DeepEqual(got.Command, []string{"podman", "exec", "--interactive", "--", "sso", "sh"}) {
		t.Errorf("status %d, ran %q", status, got.Command)
	}
	// Drop the separator once. A second "--" belongs to the child.
	if w.hive("shell", "--app", "sso", "--", "ls", "--", "-l"); !reflect.DeepEqual(got.Command, []string{"podman", "exec", "--interactive", "--", "sso", "ls", "--", "-l"}) {
		t.Errorf("ran %q", got.Command)
	}

	w.zones.down[ssoID] = true
	if _, errOut, status := w.hive("shell", "--app", "sso", "--", "ls"); status != 1 || !strings.Contains(errOut, "The zone sso is stopped") {
		t.Errorf("a zone that is stopped: status %d, stderr %q", status, errOut)
	}
	if _, errOut, status := w.hive("shell", "--app", "nothing", "--", "ls"); status != 1 || !strings.Contains(errOut, "There is no app nothing") {
		t.Errorf("an app that does not exist: status %d, stderr %q", status, errOut)
	}
	w.usageError("requires --app", "shell")
}

// A command whose caller goes away is stopped: the service ends what it
// had started in the zone. Here the zone is a fake that waits to be told;
// that the real one then leaves nothing running is tested in the test
// machine (test/vm).
func TestTheCallerGoesAway(t *testing.T) {
	stoppedWithin := func(t *testing.T, stopped <-chan struct{}) {
		t.Helper()
		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("what the caller had started was not stopped")
		}
	}

	t.Run("a followed log", func(t *testing.T) {
		w := start(t)
		ctx, leave := context.WithCancel(context.Background())
		ended := make(chan error, 1)
		reading := &signalWriter{seen: make(chan struct{})}
		w.zones.journal = `{"MESSAGE":"one line\n","CONTAINER_ID":"0123456789ab","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862000000000"}` + "\n"
		go func() {
			_, err := client.New(w.socket).Stream(ctx, "GET", wire.Logs, map[string][]string{"app": {"sso"}, "follow": {"1"}}, reading, io.Discard)
			ended <- err
		}()
		// The first line has arrived: the log is being followed.
		stoppedWithin(t, reading.seen)
		leave()
		stoppedWithin(t, w.zones.follow)
		if err := <-ended; err == nil {
			t.Error("the stream ended as if the command had finished")
		}
	})

	t.Run("a watched status", func(t *testing.T) {
		w := start(t)
		ctx, leave := context.WithCancel(context.Background())
		pictures := make(chan struct{}, 100)
		ended := make(chan error, 1)
		go func() {
			ended <- client.New(w.socket).Watch(ctx, wire.Status, map[string][]string{"watch": {"1"}, "interval": {"0.5"}}, func([]byte) error {
				pictures <- struct{}{}
				return nil
			})
		}()
		for range 2 {
			select {
			case <-pictures:
			case <-time.After(5 * time.Second):
				t.Fatal("no picture came")
			}
		}
		leave()
		<-ended
		// The service stops looking: the zones are asked nothing more.
		time.Sleep(200 * time.Millisecond)
		before := len(w.zones.commands())
		time.Sleep(1200 * time.Millisecond)
		if after := len(w.zones.commands()); after != before {
			t.Errorf("the zones were asked %d more times after the caller left", after-before)
		}
		// A later picture measures once, and compares with the one before.
		testkit.Wants(t, "what was asked", strings.Join(w.zones.commands(), "\n"), "2001: hive-status 0 sso.service worker.service")
	})

	t.Run("a shell", func(t *testing.T) {
		w := start(t)
		running, stopped := make(chan struct{}), make(chan struct{})
		w.zones.exec = func(ctx context.Context, r Run) (int, error) {
			close(running)
			<-ctx.Done()
			close(stopped)
			return -1, ctx.Err()
		}
		conn, err := net.Dial("unix", w.socket)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "POST %s?app=sso&arg=sleep&arg=300 HTTP/1.1\r\nHost: hive\r\n\r\n", wire.Shell)
		stoppedWithin(t, running)
		conn.Close()
		stoppedWithin(t, stopped)
	})

	t.Run("the service is stopped", func(t *testing.T) {
		w := start(t)
		reading := &signalWriter{seen: make(chan struct{})}
		w.zones.journal = `{"MESSAGE":"one line\n","CONTAINER_ID":"0123456789ab","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796862000000000"}` + "\n"
		type end struct {
			status int
			err    error
		}
		ended := make(chan end, 1)
		go func() {
			status, err := client.New(w.socket).Stream(context.Background(), "GET", wire.Logs, map[string][]string{"app": {"sso"}, "follow": {"1"}}, reading, io.Discard)
			ended <- end{status, err}
		}()
		stoppedWithin(t, reading.seen)
		w.stop()
		stoppedWithin(t, w.zones.follow)
		select {
		case e := <-ended:
			// The caller is told, one way or the other: the connection is
			// cut, or the last line says that the logs stopped.
			if e.err == nil && e.status == 0 {
				t.Error("the stream ended as if the command had finished well")
			}
		case <-time.After(5 * time.Second):
			t.Error("the caller was left waiting")
		}
	})
}

// An update is the exception, with "hive apply": Podman is not stopped
// half way through replacing a container because the caller left.
func TestAnUpdateOutlivesItsCaller(t *testing.T) {
	w := releaseWorld(t)
	began, release, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	inner := w.zones
	w.server.Machine = machineFunc{inner, func(ctx context.Context, uid int, r Run) (int, error) {
		if !isUpdate(r) {
			return inner.InZone(ctx, uid, r)
		}
		close(began)
		select {
		case <-release:
			ended <- nil
		case <-ctx.Done():
			ended <- ctx.Err()
		}
		return 0, nil
	}}
	ctx, leave := context.WithCancel(context.Background())
	go client.New(w.socket).Stream(ctx, "POST", wire.UpdateOnly, url.Values{"app": {"sso"}}, io.Discard, io.Discard)
	select {
	case <-began:
	case <-time.After(5 * time.Second):
		t.Fatal("the update did not begin")
	}
	leave()
	select {
	case err := <-ended:
		t.Fatalf("the update was stopped when its caller left: %v", err)
	case <-time.After(500 * time.Millisecond):
	}
	close(release)
	if err := <-ended; err != nil {
		t.Errorf("the update ended with %v", err)
	}
}

// machineFunc is a machine whose zones run commands through a function.
type machineFunc struct {
	Machine
	inZone func(ctx context.Context, uid int, r Run) (int, error)
}

func (m machineFunc) InZone(ctx context.Context, uid int, r Run) (int, error) {
	return m.inZone(ctx, uid, r)
}

// signalWriter says when something was first written to it.
type signalWriter struct {
	once sync.Once
	seen chan struct{}
}

func (s *signalWriter) Write(p []byte) (int, error) {
	s.once.Do(func() { close(s.seen) })
	return len(p), nil
}

// "hive apply" through the service is the same command, carried out by the
// service: the same words, and the machine is changed by the service's
// executor.
func TestApply(t *testing.T) {
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	goodVerdicts(w.zones, w.desired)

	out, errOut, status := w.hive("apply", "--all", "--dry-run")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Wants(t, "the dry run", out, "Config folder: <config>", "Planned changes (", "firewall: install /etc/hive/zones.nft", "PREVIEW   HOST   No changes made.")
	if len(w.changer.Done) != 0 {
		t.Fatalf("a dry run changed the machine: %q", w.changer.Done)
	}

	// Another folder, for a dry run only.
	other := t.TempDir()
	if err := os.MkdirAll(filepath.Join(other, "zones"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "Caddyfile"), []byte("import sites/*.caddy\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out, _, status = w.hive("apply", "--all", "--dry-run", "--config", other)
	if status != 0 || !strings.Contains(out, "Config folder: "+other) {
		t.Errorf("status %d, stdout:\n%s", status, out)
	}
	if _, errOut, status := w.hive("apply", "--all", "--config", other); status != 2 || !strings.Contains(errOut, "hive apply takes no --config: it changes this machine") {
		t.Errorf("a real apply of another folder: status %d, stderr %q", status, errOut)
	}
	// The service holds the rule too, whatever the command sends.
	var refusal *client.Refused
	_, err := client.New(w.socket).Stream(context.Background(), "POST", wire.Apply, url.Values{"intent": {"all"}, "config": {other}}, io.Discard, io.Discard)
	if !asRefused(err, &refusal) || !strings.Contains(refusal.Message, "hive apply takes no --config") {
		t.Errorf("the service was sent a folder to apply: %v", err)
	}
	if len(w.changer.Done) != 0 {
		t.Fatalf("the machine was changed: %q", w.changer.Done)
	}

	out, errOut, status = w.hive("apply", "--all")
	if status != 0 {
		t.Fatalf("status %d, stderr:\n%s\nstdout:\n%s", status, errOut, out)
	}
	// It ends with the checks of "hive check", in one line when all hold.
	testkit.Wants(t, "the apply", out, "Making ", "shared: create the user hive-shared", "proxy: reload Caddy", "The machine matches the config.\nChecked: ", " checks, all hold.\n")
	if len(w.changer.Done) == 0 || w.changer.Checked != 2 {
		t.Errorf("the service's executor made %d changes and checked %d times", len(w.changer.Done), w.changer.Checked)
	}
	testkit.Wants(t, "what the proxy was asked after the apply", strings.Join(w.zones.asked, "\n"), "127.0.0.1:443 https sso.example.com", "127.0.0.1:80 http "+unknownHost)
	if out, _, status := w.hive("apply", "--all"); status != 0 || !strings.Contains(out, "Nothing to change.\nChecked: ") {
		t.Errorf("a second apply: status %d, stdout:\n%s", status, out)
	}

	// An apply whose machine matches the config and does not work says
	// what does not hold, and only that, and ends with status 1.
	w.zones.set("worker", stopped_)
	out, errOut, status = w.hive("apply", "--all")
	if status != 1 || !strings.Contains(out, "Nothing to change.\n") || strings.Contains(out, "Checked") {
		t.Errorf("an apply on a machine with a stopped app: status %d, stdout:\n%s", status, out)
	}
	testkit.Wants(t, "an apply on a machine with a stopped app", errOut, "The machine matches the config. Some host checks failed.\nFAIL  sso/worker: it runs and is healthy\n      It is stopped.", " checks, 1 FAILED.\n\nInspect all host checks before making more changes.\n  hive check\n")
	if strings.Contains(errOut, "ok  ") {
		t.Errorf("the checks that hold are listed:\n%s", errOut)
	}
	w.zones.set("worker", up)

	// --no-dns-check reaches the executor, through the service.
	if w.changer.Options.NoDNSCheck {
		t.Error("the DNS was left out without being asked")
	}
	if _, errOut, status := w.hive("apply", "--all", "--no-dns-check"); status != 0 || !w.changer.Options.NoDNSCheck {
		t.Errorf("hive apply --all --no-dns-check: status %d, the DNS left out: %v\n%s", status, w.changer.Options.NoDNSCheck, errOut)
	}

	// One change of the setup at a time; an app is not restarted meanwhile.
	if _, _, ok := w.server.gate.change(); !ok {
		t.Fatal("the machine is being changed, and no command runs")
	}
	for _, args := range [][]string{{"apply", "--all"}, {"prune", "--zone", "old"}, {"restart", "--app", "sso"}, {"release", "update", "--signal", "--app", "sso"}} {
		if _, errOut, status := w.hive(args...); status != 1 || !strings.Contains(errOut, "is changing this machine right now") {
			t.Errorf("hive %v while the machine is being changed: status %d, stderr %q", args, status, errOut)
		}
	}
	// What only reads is not kept waiting.
	if _, _, status := w.hive("apply", "--all", "--dry-run"); status != 0 {
		t.Errorf("a dry run while the machine is being changed: status %d", status)
	}
	w.server.gate.changed()
}

// The service reads the settings file for every request. A "dns" line that
// the owner edits by hand counts for the next command, with the service
// running all along: the dry run shows the firewall file as changed, "hive
// check" says that the machine is behind, and the apply installs the table.
func TestAnEditedDNSLineCountsWithoutARestart(t *testing.T) {
	w := start(t)
	goodVerdicts(w.zones, w.desired)
	edit := func(from, to string) {
		t.Helper()
		content, err := os.ReadFile(w.server.SettingsPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(content), from) {
			t.Fatalf("the settings file has no %q:\n%s", from, content)
		}
		if err := os.WriteFile(w.server.SettingsPath, []byte(strings.Replace(string(content), from, to, 1)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	table := func() string { return string(w.state.Nodes["/etc/hive/zones.nft"].Content) }
	const (
		replace = "  firewall: replace /etc/hive/zones.nft: its content differs\n"
		reload  = "  firewall: load the firewall table of the zones again\n"
		accept  = " meta l4proto { tcp, udp } th dport 53 accept\n"
	)
	if out, errOut, status := w.hive("apply", "--all", "--dry-run"); status != 0 || !strings.Contains(out, "Nothing to change.") {
		t.Fatalf("before the edit: status %d\n%s%s", status, out, errOut)
	}

	edit("dns = "+testDNS+"\n", "dns = 192.0.2.99 "+testDNS+"\n")
	out, errOut, status := w.hive("apply", "--all", "--dry-run")
	if status != 0 || errOut != "" || !strings.Contains(out, "Planned changes (2)\n"+replace+reload) {
		t.Errorf("the dry run after the edit: status %d\n%s%s", status, out, errOut)
	}
	// Another folder is compared with the same servers: they are the
	// machine's, not the folder's.
	if out, _, _ = w.hive("apply", "--all", "--dry-run", "--config", fixture); !strings.Contains(out, replace+reload) {
		t.Errorf("the dry run of a folder named on the command line:\n%s", out)
	}
	out, _, status = w.hive("check")
	if status != 1 || !strings.Contains(out, "FAIL  firewall: the table's file and its unit are installed as hive has them\n      The machine differs from the config. \"hive apply\" would:\n        replace /etc/hive/zones.nft: its content differs") {
		t.Errorf("hive check after the edit: status %d\n%s", status, out)
	}
	out, errOut, status = w.hive("apply", "--all")
	if status != 0 || !strings.Contains(out, "Making 2 changes:\n"+replace+reload+"APPLIED   HOST   Made 2 changes. The machine matches the config.\nChecked: ") {
		t.Errorf("the apply after the edit: status %d\n%s%s", status, out, errOut)
	}
	if got := table(); !strings.Contains(got, "\t\tip daddr { 192.0.2.53, 192.0.2.99 }"+accept+"\t\tip6 daddr 2001:db8::53"+accept) {
		t.Errorf("the installed table does not have the servers of the edited line:\n%s", got)
	}
	if out, _, status = w.hive("check"); status != 0 {
		t.Errorf("hive check after the apply: status %d\n%s", status, out)
	}

	// The service was never restarted: the one that was started answered
	// every time.
	select {
	case err := <-w.done:
		t.Fatalf("the service stopped: %v", err)
	default:
	}
}

// A hostname that the proxy was just given gets time: Caddy needs a moment
// to obtain its certificate. A hostname it already served is asked once.
func TestANewHostnameGetsTime(t *testing.T) {
	w := start(t)
	goodVerdicts(w.zones, w.desired)
	w.server.newSiteWait, w.server.newSiteStep = time.Minute, time.Millisecond
	tries := map[string]int{}
	notYet := func(host string, failures int) func() (int, string) {
		return func() (int, string) {
			tries[host]++
			if tries[host] <= failures {
				return 0, "the proxy has no certificate for " + host + " (it ended the TLS handshake: internal error)."
			}
			return 200, ""
		}
	}
	w.zones.sites["sso.example.com"] = notYet("sso.example.com", 3)
	w.zones.sites["demo-clock.example.com"] = notYet("demo-clock.example.com", 3)

	report, err := w.server.runChecks(context.Background(), []string{"sso.example.com"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var failed []string
	for _, c := range report.Checks {
		if !c.OK {
			failed = append(failed, c.Part+": "+c.Problem)
		}
	}
	testkit.Lines(t, "the checks that do not hold", failed, []string{
		"shared/demo-clock: The proxy has no certificate for demo-clock.example.com (it ended the TLS handshake: internal error).",
	})
	if tries["sso.example.com"] != 4 || tries["demo-clock.example.com"] != 1 {
		t.Errorf("the proxy was asked %d times for the new hostname and %d times for the old one, want 4 and 1", tries["sso.example.com"], tries["demo-clock.example.com"])
	}

	// The time is up: the failure says that it was waited for.
	w.server.newSiteWait = 0
	w.server.newSiteStep = 0
	// The sites are asked at the same time, so the clock has a lock.
	var tick sync.Mutex
	clock := now
	w.server.Now = func() time.Time {
		tick.Lock()
		defer tick.Unlock()
		clock = clock.Add(20 * time.Second)
		return clock
	}
	w.zones.sites["sso.example.com"] = notYet("never.example.com", 1000)
	w.server.newSiteWait, w.server.newSiteStep = time.Minute, time.Millisecond
	report, err = w.server.runChecks(context.Background(), []string{"sso.example.com"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	said := ""
	for _, c := range report.Checks {
		if c.Part == "sso/sso" && !c.OK {
			said = c.Problem
		}
	}
	if !strings.Contains(said, "(asked again for 1m0s, as the hostname is new)") {
		t.Errorf("the check of a new hostname that never answers says %q", said)
	}
}

// An app that is starting when the checks look is looked at again until it
// has started, for a minute and a half at most. An app in any other bad
// state fails at the first look.
func TestAStartingAppGetsTime(t *testing.T) {
	starting := fakeApp{active: "activating", sub: "start-post", result: "success", health: "healthy", started: 3}
	// run makes the checks on a machine whose clock moves 20 seconds every
	// time it is read, and returns the checks that do not hold and how
	// often the zone of sso was looked at.
	run := func(t *testing.T, prepare func(w *world, looks *atomic.Int32)) (failed []string, looks int32) {
		t.Helper()
		w := start(t)
		goodVerdicts(w.zones, w.desired)
		w.server.startWait, w.server.startStep = startWait, time.Millisecond
		// The zones are asked at the same time, so the clock has a lock.
		var tick sync.Mutex
		clock := now
		w.server.Now = func() time.Time {
			tick.Lock()
			defer tick.Unlock()
			clock = clock.Add(20 * time.Second)
			return clock
		}
		var count atomic.Int32
		prepare(w, &count)
		previous := w.zones.looked
		w.zones.looked = func(uid int) {
			if uid == ssoID {
				count.Add(1)
			}
			if previous != nil {
				previous(uid)
			}
		}
		report, err := w.server.runChecks(context.Background(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range report.Checks {
			if !c.OK {
				failed = append(failed, c.Part+": "+c.Problem)
			}
		}
		return failed, count.Load()
	}

	t.Run("it starts and then has started", func(t *testing.T) {
		failed, looks := run(t, func(w *world, looks *atomic.Int32) {
			w.zones.set("sso", starting)
			// Until it has started, the proxy gets no answer from it.
			var started atomic.Bool
			w.zones.sites["sso.example.com"] = func() (int, string) {
				if !started.Load() {
					return 502, ""
				}
				return 200, ""
			}
			w.zones.looked = func(uid int) {
				if uid == ssoID && looks.Load() == 3 {
					w.zones.set("sso", up)
					started.Store(true)
				}
			}
		})
		testkit.Lines(t, "the checks that do not hold", failed, nil)
		if looks != 3 {
			t.Errorf("the zone was looked at %d times, want 3", looks)
		}
	})

	t.Run("it stays starting", func(t *testing.T) {
		failed, looks := run(t, func(w *world, looks *atomic.Int32) {
			w.zones.set("sso", starting)
			w.zones.set("worker", stopped_)
		})
		testkit.Lines(t, "the checks that do not hold", failed, []string{
			"sso/sso: It is still starting after a wait of 1m30s.",
			"sso/worker: It is stopped.",
		})
		if looks < 2 {
			t.Errorf("the zone was looked at %d times, want more than once", looks)
		}
	})

	t.Run("it failed", func(t *testing.T) {
		failed, looks := run(t, func(w *world, looks *atomic.Int32) {
			w.zones.set("sso", fakeApp{active: "failed", sub: "failed", result: "exit-code", exit: 1})
		})
		testkit.Lines(t, "the checks that do not hold", failed, []string{
			"sso/sso: It is failed.\nits main process ended with status 1.",
		})
		if looks != 1 {
			t.Errorf("the zone was looked at %d times, want 1: nothing is starting", looks)
		}
	})

	// The caller goes away: the wait ends with it.
	t.Run("the caller goes away", func(t *testing.T) {
		w := start(t)
		goodVerdicts(w.zones, w.desired)
		w.zones.set("sso", starting)
		w.server.startWait, w.server.startStep = startWait, time.Hour
		ctx, cancel := context.WithCancel(context.Background())
		// The clock is read once more after each look, and then the wait
		// begins: an hour, unless the caller's leaving ends it.
		var read atomic.Int32
		w.server.Now = func() time.Time {
			if read.Add(1) == 3 {
				cancel()
			}
			return now
		}
		if _, err := w.server.runChecks(ctx, nil, nil); !errors.Is(err, context.Canceled) {
			t.Errorf("the checks of a caller who went away: %v, want %v", err, context.Canceled)
		}
	})
}

// "hive status --app APP" names the app's secret files, and shows nothing of
// what they hold: not as text, and not in the JSON.
func TestStatusNamesTheSecretsOnly(t *testing.T) {
	w := start(t)
	out, _, status := w.hive("status", "--app", "sso")
	if status != 0 {
		t.Fatalf("status %d", status)
	}
	testkit.Wants(t, "hive status --app sso", out, "  secrets    .env, signing.key (declared in config, from /etc/hive/secrets/sso)")
	out, _, _ = w.hive("status", "--app", "sso", "--json")
	testkit.Wants(t, "hive status --app sso --json", out, `"secrets": [`, `".env"`, `"signing.key"`, `"secretsFrom": "/etc/hive/secrets/sso"`)
	// An app without secrets says so with an empty list.
	out, _, _ = w.hive("status", "--app", "worker", "--json")
	testkit.Wants(t, "hive status --app worker --json", out, `"secrets": []`)
	for _, args := range [][]string{{"status", "--json"}, {"check", "--json"}, {"apply", "--all", "--dry-run"}} {
		w.hive(args...) // hiveWith looks at what comes back
	}
}

// The status names every app's hostnames as Caddy reads the proxy's files
// of the config, and Caddy is asked again only when one of them changes.
func TestStatusHostnames(t *testing.T) {
	w := start(t)
	out, _, status := w.hive("status", "--json")
	if status != 0 {
		t.Fatalf("status %d", status)
	}
	var picture look.Status
	if err := json.Unmarshal([]byte(out), &picture); err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, z := range picture.Zones {
		for _, a := range z.Apps {
			got[a.Name] = a.Hostnames
		}
	}
	want := map[string][]string{"demo-clock": {"demo-clock.example.com"}, "demo-graph": {"demo-graph.example.com"}, "sso": {"sso.example.com"}, "worker": {}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("the hostnames are %v, want %v", got, want)
	}
	asked := w.zones.adapted
	for range 3 {
		w.hive("status")
	}
	w.hive("check")
	if w.zones.adapted != asked {
		t.Errorf("Caddy was asked %d more times about files that did not change", w.zones.adapted-asked)
	}
}

// The check before an apply takes Caddy's reading of the config's files
// from the service (execute.Real's Sites): the one the status keeps, as
// long as the files are the same.
func TestTheReadingForAnApplyIsTheOneTheStatusKeeps(t *testing.T) {
	w := start(t)
	if _, _, status := w.hive("status"); status != 0 {
		t.Fatalf("status %d", status)
	}
	set := w.desired.Proxy.Set()
	asked := w.zones.adapted
	kept, err := w.server.Sites(set)
	if err != nil || len(kept.Sites) == 0 || len(kept.Problems) > 0 {
		t.Fatalf("the reading: %+v, %v", kept, err)
	}
	if w.zones.adapted != asked {
		t.Errorf("Caddy was asked %d more times about files that did not change", w.zones.adapted-asked)
	}
	// Files with another content are read by Caddy.
	other := proxy.Set{Caddyfile: set.Caddyfile, Sites: slices.Clone(set.Sites)}
	other.Sites[0].Content = []byte(strings.Replace(string(other.Sites[0].Content), ".example.com", ".example.org", 1))
	changed, err := w.server.Sites(other)
	if err != nil || w.zones.adapted == asked {
		t.Fatalf("files that changed: Caddy was asked %d times, %v", w.zones.adapted-asked, err)
	}
	if reflect.DeepEqual(changed.Sites, kept.Sites) {
		t.Errorf("the reading of files that changed is the one of the files before: %+v", changed.Sites)
	}
}

func asRefused(err error, to **client.Refused) bool {
	r, ok := err.(*client.Refused)
	*to = r
	return ok
}

// When the caller of an apply goes away, the change that is being made is
// finished and no other is begun.
func TestApplyStopsBetweenChanges(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	inner := &countingChanger{}
	m := whileCalled{Machine: inner, ctx: ctx}
	if err := m.Do(diffChange("one")); err != nil {
		t.Fatal(err)
	}
	leave()
	if err := m.Do(diffChange("two")); err == nil || !strings.Contains(err.Error(), "the caller went away") {
		t.Errorf("a change was begun after the caller left: %v", err)
	}
	if err := m.WaitForUnit(&plan.Zone{}, "x.service"); err == nil {
		t.Error("a unit was waited for after the caller left")
	}
	if err := m.Proxy([]diff.Change{diffChange("three")}); err == nil {
		t.Error("the proxy's files were changed after the caller left")
	}
	if err := m.DeleteZone(state.User{Name: "hive-old"}); err == nil {
		t.Error("a zone was deleted after the caller left")
	}
	if inner.done != 1 {
		t.Errorf("%d changes were made, want the one before the caller left", inner.done)
	}
}

func TestPrune(t *testing.T) {
	w := start(t)
	out, errOut, status := w.hive("prune")
	if status != 0 || errOut != "" || out != "Nothing to delete: every zone on this machine has its folder in <config>/zones.\n" {
		t.Errorf("status %d, stderr %q, stdout %q", status, errOut, out)
	}
}

func TestPruneBatch(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		stdin   string
		fail    string // the user whose deletion fails
		status  int
		deleted []string
		out     []string // parts of stdout
		errOut  []string // parts of stderr
	}{
		{
			name:    "a named zone is deleted without a question",
			args:    []string{"prune", "--zone", "old"},
			deleted: []string{"hive-old"},
			out:     []string{"Deleted the zone old: the user hive-old (ID 2005), its containers, its settings and /var/lib/hive/zones/old.\n"},
		},
		{
			name:    "several zones can be named",
			args:    []string{"prune", "--zone", "old", "--zone", "older"},
			deleted: []string{"hive-old", "hive-older"},
		},
		{
			name:   "a repeated zone triggers no deletions",
			args:   []string{"prune", "--zone", "old", "--zone", "older", "--zone", "old"},
			status: 2,
			errOut: []string{`Zone "old" was given twice`},
		},
		{
			name:   "a zone that has its folder is never deleted",
			args:   []string{"prune", "--zone", "old", "--zone", "shared"},
			status: 1,
			errOut: []string{"hive prune refuses, for 1 reason:", "The zone shared has its folder, <config>/zones/shared. Only removed zones can be pruned. Review hive storage --live and backups before removing a zone.", "Nothing was deleted."},
		},
		{
			name:   "a name that is no zone",
			args:   []string{"prune", "--zone", "nothing"},
			status: 1,
			errOut: []string{"There is no zone nothing: no user hive-nothing with an ID from 2000 to 2999.", "Nothing was deleted."},
		},
		{
			name:   "a user that hive did not make cannot be named",
			args:   []string{"prune", "--zone", "someone"},
			status: 1,
			errOut: []string{"There is no zone someone"},
		},
		{
			name:   "a word that cannot be a zone",
			args:   []string{"prune", "--zone", "../etc"},
			status: 2,
			errOut: []string{`Invalid --zone name "../etc"`},
		},
		{
			name:    "without a name, each zone is asked about, lowest ID first",
			args:    []string{"prune"},
			stdin:   "older\n\n",
			deleted: []string{"hive-older"},
			out: []string{
				"hive-older (ID 2003) has no folder zones/older any more.\nDeleting it deletes its containers, images and volumes, and its home, /var/lib/hive/zones/older. This cannot be undone.\nType the zone's name to delete it, or nothing to keep it: ",
				"hive-old (ID 2005) has no folder zones/old any more.",
				"old was kept.\n",
				"Deleted the zone older: ",
			},
		},
		{
			name:  "only the zone's own name deletes it",
			args:  []string{"prune"},
			stdin: "yes\nolder\n",
			out:   []string{"older was kept.\n", "old was kept.\n"},
		},
		{
			name: "no answer keeps the zone, and says how to delete it from a script",
			args: []string{"prune"},
			out:  []string{"No answer: older was kept. Review backups before running hive prune again.\n", "No answer: old was kept."},
		},
		{
			name:    "a deletion that fails is said, and the others go on",
			args:    []string{"prune", "--zone", "older", "--zone", "old"},
			fail:    "hive-older",
			status:  1,
			deleted: []string{"hive-old"},
			errOut:  []string{"FAILED: the zone older was not deleted, or not all of it: userdel said no\nLook at what is left of hive-older, then run \"hive prune --zone older\" again.\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := start(t)
			f, m := w.state, w.changer
			for _, u := range []state.User{
				{Name: "hive-old", UID: 2005, GID: 2005, Home: "/var/lib/hive/zones/old", Shell: "/usr/sbin/nologin"},
				{Name: "hive-older", UID: 2003, GID: 2003, Home: "/var/lib/hive/zones/older", Shell: "/usr/sbin/nologin"},
				{Name: "someone", UID: 2010, GID: 2010, Home: "/home/someone"},
			} {
				f.UserList = append(f.UserList, u)
				f.PutDir(u.Home, 0o700, u.UID, u.GID)
			}
			if tt.fail != "" {
				m.Fail["delete "+tt.fail] = "userdel said no"
			}
			out, errOut, status := w.hiveWith(tt.stdin, tt.args...)
			if status != tt.status {
				t.Errorf("status %d, want %d; stderr:\n%s", status, tt.status, errOut)
			}
			if !reflect.DeepEqual(m.Deleted, tt.deleted) {
				t.Errorf("deleted %v, want %v", m.Deleted, tt.deleted)
			}
			for _, want := range tt.out {
				if !strings.Contains(out, want) {
					t.Errorf("stdout does not say %q:\n%s", want, out)
				}
			}
			for _, want := range tt.errOut {
				if !strings.Contains(errOut, want) {
					t.Errorf("stderr does not say %q:\n%s", want, errOut)
				}
			}
			if len(tt.errOut) == 0 && errOut != "" {
				t.Errorf("stderr: %s", errOut)
			}
			// Whatever happens, the zones of the config and the user that
			// is no zone stay.
			for _, name := range []string{"hive-shared", "hive-sso", "someone"} {
				found := false
				for _, u := range f.UserList {
					found = found || u.Name == name
				}
				if !found {
					t.Errorf("the user %s is gone", name)
				}
			}
		})
	}
}

// goodVerdicts is what the probe finds in a zone that is isolated, and
// what it says as a listener on a port that is not the zone's.
func goodVerdicts(z *fakeZones, d *plan.Desired) {
	for i := range d.Zones {
		z.verdicts[probe.Listen("127.0.0.1", answerPorts(d.Zones[i].UID, z.listeners)[0])] = probe.Unreached
		network, _ := z.Network()
		refused, allowed := isolationTargets(&d.Zones[i], network)
		for _, target := range refused {
			z.verdicts[target] = probe.Prohibited
			if strings.HasPrefix(target, "path/") {
				z.verdicts[target] = probe.Absent
			}
		}
		for _, target := range allowed {
			z.verdicts[target] = probe.Open
			switch {
			case strings.HasPrefix(target, "dns/"):
				z.verdicts[target] = probe.Resolved
			case strings.HasPrefix(target, "path/"):
				z.verdicts[target] = probe.Present
			}
		}
	}
}

func TestCheck(t *testing.T) {
	w := start(t)
	goodVerdicts(w.zones, w.desired)
	out, errOut, status := w.hive("check")
	if status != 0 || errOut != "" {
		t.Errorf("status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	testkit.Golden(t, "check", out)
	if len(w.changer.Done) != 0 || w.changer.Checked != 0 {
		t.Error("hive check changed the machine")
	}
	// The proxy is asked for every hostname, on the machine itself, and for
	// one that is nobody's.
	slices.Sort(w.zones.asked)
	testkit.Lines(t, "what the proxy was asked", w.zones.asked, []string{
		"127.0.0.1:443 https demo-clock.example.com",
		"127.0.0.1:443 https demo-graph.example.com",
		"127.0.0.1:443 https sso.example.com",
		"127.0.0.1:80 http " + unknownHost,
	})
	// The probe runs as the zone's user, and as a user inside a container.
	// The zones are probed at the same time, so the order of the lines is
	// not one order.
	ran := strings.Join(w.zones.commands(), "\n") + "\n"
	testkit.Wants(t, "what ran in the zones", ran,
		"2001: /usr/local/bin/hive probe tcp/127.0.0.1/22 tcp/127.0.0.1/20100 udp/::1/22 tcp/192.0.2.15/22 udp/2001:db8::15/22 tcp/192.168.7.1/80 path//run/hive dns/",
		"2001: podman unshare setpriv --reuid 1000 --regid 1000 --clear-groups /usr/local/bin/hive probe tcp/127.0.0.1/22",
		// And as a listener on a port that is not the zone's.
		"2000: /usr/local/bin/hive probe listen/127.0.0.1/61000\n",
		"2001: /usr/local/bin/hive probe listen/127.0.0.1/61001\n")

	out, _, status = w.hive("check", "--json")
	testkit.Wants(t, "the JSON", out, `"ok": true`, `"part": "firewall"`, `"what": "it runs and is healthy"`)
	if status != 0 {
		t.Errorf("status %d", status)
	}

	failing := []struct {
		name   string
		break_ func(w *world)
		says   []string
	}{
		{"the firewall table is not loaded", func(w *world) { w.state.Chain = "" },
			[]string{"FAIL  firewall: the zones' table is loaded", "The table inet hive_zones is not loaded: nothing keeps a zone off the home network. Review the host changes with hive apply --all --dry-run."}},
		{"the table does not name the zones' IDs", func(w *world) { w.state.Chain = statetest.Chain("2000-2010") },
			[]string{"FAIL  firewall: the zones' table is loaded", `its chain "output" does not name these IDs`}},
		{"a zone reaches the machine", func(w *world) { w.zones.verdicts["tcp/127.0.0.1/22"] = probe.Open },
			[]string{"FAIL  shared: as the zone's user, this machine, the home network and hive's socket cannot be reached", "NOT REFUSED AS EXPECTED:\n        tcp/127.0.0.1/22: open, want prohibited",
				"FAIL  sso: as a user inside a container (one of the zone's sub-IDs)"}},
		// A port where nothing listens answers "refused": that is not the
		// firewall's answer, so it proves nothing and fails.
		{"the firewall's own answer is not the one that came", func(w *world) { w.zones.verdicts["tcp/192.168.7.1/80"] = probe.Refused },
			[]string{"tcp/192.168.7.1/80: refused, want prohibited"}},
		{"a zone sees hive's socket", func(w *world) { w.zones.verdicts["path//run/hive"] = probe.Present },
			[]string{"path//run/hive: present, want absent"}},
		// The second wall: a zone answers from its own ports only.
		{"a listener of a zone on a port that is not its own gets a connection", func(w *world) {
			w.zones.knocks[61001] = probe.Open
			w.zones.verdicts["listen/127.0.0.1/61001"] = probe.Reached
		}, []string{"FAIL  sso: as the zone's user, a listener on a port that is not the zone's gets no connection: the zones' table drops its answer (listen/127.0.0.1/61001)\n" +
			"      A CONNECTION WAS MADE to a listener of the zone's user on port 61001, which is not a port of the zone: the listener says reached, and the knock from hive's service open. See: sudo nft list table inet hive_zones",
			"ok    shared: as the zone's user, a listener on a port that is not the zone's gets no connection"}},
		{"the knock got through and the listener says nothing of it", func(w *world) { w.zones.knocks[61000] = probe.Open },
			[]string{"FAIL  shared: as the zone's user, a listener on a port that is not the zone's gets no connection", "A CONNECTION WAS MADE", "the listener says unreached, and the knock from hive's service open"}},
		// "refused" is what a port says where nothing listens: it proves
		// nothing about the table, so it fails.
		{"the knock found no listener", func(w *world) { w.zones.knocks[61000] = probe.Refused },
			[]string{"FAIL  shared: as the zone's user, a listener on a port that is not the zone's gets no connection",
				"The test could not be made: the listener says unreached (want unreached), and the knock from hive's service refused (want timeout)."}},
		// What the kernel holds a zone to, not what its unit was asked for.
		{"a zone has no limit of memory", func(w *world) { w.zones.memory[ssoID] = "max max" },
			[]string{"FAIL  sso: the kernel holds everything the zone runs to 4G of memory together, and to no swap\n" +
				"      The kernel has memory.max = max and memory.swap.max = max for the zone's user manager, and the settings give a zone 4G (4294967296 bytes) and no swap (0). They are set when the user manager starts. See: systemctl show user@2001.service -p MemoryMax -p MemorySwapMax",
				"ok    shared: the kernel holds everything the zone runs to 4G of memory together, and to no swap (memory.max 4294967296, memory.swap.max 0)"}},
		{"a zone has another limit of memory", func(w *world) { w.zones.memory[sharedID] = "8589934592 0" },
			[]string{"FAIL  shared: the kernel holds everything the zone runs to 4G of memory together", "The kernel has memory.max = 8589934592 and memory.swap.max = 0 for"}},
		{"a zone may swap", func(w *world) { w.zones.memory[sharedID] = "4294967296 max" },
			[]string{"FAIL  shared: the kernel holds everything the zone runs to 4G of memory together", "The kernel has memory.max = 4294967296 and memory.swap.max = max for"}},
		{"a zone's limits cannot be read", func(w *world) { w.zones.memory[sharedID] = "" },
			[]string{"FAIL  shared: the kernel holds everything the zone runs to 4G of memory together", "The limits of the zone's user manager could not be read: open memory.max: no such file or directory"}},
		{"a zone cannot resolve names", func(w *world) {
			for target := range w.zones.verdicts {
				if strings.HasPrefix(target, "dns/") {
					w.zones.verdicts[target] = probe.Failed
				}
			}
		}, []string{"names resolve and the internet is reached", "This must work and does not:\n        dns/"}},
		{"an app is stopped", func(w *world) { w.zones.set("worker", stopped_) },
			[]string{"FAIL  sso/worker: it runs and is healthy\n      It is stopped."}},
		{"an app is unhealthy", func(w *world) {
			w.zones.set("sso", fakeApp{active: "active", sub: "running", result: "success", health: "unhealthy", started: 60})
		}, []string{"FAIL  sso/sso: it runs and is healthy\n      It runs, and its health check says: unhealthy."}},
		{"an app listens on every address", func(w *world) { w.zones.listeners = append(w.zones.listeners, listener("0.0.0.0", 20100, ssoID)) },
			[]string{"FAIL  sso/sso: its port 20100 answers on this machine itself (127.0.0.1) and on no other address", "The port also listens on 0.0.0.0",
				"FAIL  sso: nothing of the zone listens on an address that the home network can reach", "TCP port 20100 on 0.0.0.0"}},
		{"a process in a container of the zone listens on the network", func(w *world) {
			first, _ := zone.SubIDs(sharedID)
			w.zones.listeners = append(w.zones.listeners, listener("192.0.2.15", 9000, first+1000))
		}, []string{"FAIL  shared: nothing of the zone listens on an address that the home network can reach", "TCP port 9000 on 192.0.2.15"}},
		{"nothing listens on an app's port", func(w *world) { w.zones.listeners = w.zones.listeners[1:] },
			[]string{"FAIL  shared/demo-graph: its port 20000 answers", "Nothing listens on 127.0.0.1 port 20000."}},
		{"a zone is stopped", func(w *world) { w.zones.down[sharedID] = true },
			[]string{"FAIL  shared: the zone runs\n      The zone is stopped"}},
		{"a zone runs a container that the config does not have", func(w *world) {
			// Podman's list is what the fake answers for the units asked
			// about; a stray is added to it by hand.
			w.zones.set("demo-graph", fakeApp{active: "inactive", sub: "dead", result: "success", health: "none"})
		}, []string{"FAIL  shared/demo-graph: it runs and is healthy\n      It is stopped.\n      its unit is stopped, but a container of that name runs."}},
		// The web proxy.
		{"the proxy is stopped", func(w *world) { w.state.Units[plan.ProxyUnit] = state.Unit{Enabled: true} },
			[]string{"FAIL  proxy: caddy.service, the web proxy, is running and enabled\n      caddy.service is not running: no site is served. hive does not start it. Run: sudo systemctl enable --now caddy"}},
		{"the proxy will not start at the next boot", func(w *world) { w.state.Units[plan.ProxyUnit] = state.Unit{Active: true} },
			[]string{"FAIL  proxy: caddy.service, the web proxy, is running and enabled\n      caddy.service runs, but is not enabled: no site would be served after the next boot. hive does not enable it. Run: sudo systemctl enable caddy"}},
		{"a hostname has no valid certificate", func(w *world) {
			w.zones.sites["sso.example.com"] = func() (int, string) {
				return 0, "the certificate for sso.example.com has expired, or is not valid yet."
			}
		}, []string{"FAIL  sso/sso: https://sso.example.com answers on this machine (port 443) with a valid certificate for its name\n      The certificate for sso.example.com has expired, or is not valid yet.",
			"ok    shared/demo-clock: https://demo-clock.example.com answers"}},
		{"the proxy cannot reach an app", func(w *world) {
			w.zones.sites["demo-graph.example.com"] = func() (int, string) { return 502, "" }
		}, []string{"FAIL  shared/demo-graph: https://demo-graph.example.com answers on this machine (port 443) with a valid certificate for its name\n      The proxy answers with status 502: what it passes the requests to does not answer."}},
		{"the proxy answers a hostname that no site has", func(w *world) {
			w.zones.sites[unknownHost] = func() (int, string) { return 200, "" }
		}, []string{"FAIL  proxy: a request for a hostname that no site has is refused", "The proxy answered it with status 200"}},
		{"an installed proxy file differs from the config", func(w *world) {
			w.state.PutFile("/etc/caddy/sites/sso.caddy", 0o644, 0, 0, []byte("sso.example.com {\n}\n"))
		}, []string{"FAIL  proxy: the proxy's files are installed as the config has them", "The machine differs from the config. \"hive apply\" would:\n        replace /etc/caddy/sites/sso.caddy: its content differs\n        reload Caddy"}},
		{"a file of another app is among the proxy's", func(w *world) {
			w.state.PutFile("/etc/caddy/sites/gone.caddy", 0o644, 0, 0, []byte("gone.example.com {\n}\n"))
		}, []string{"FAIL  proxy: the proxy's files are installed as the config has them", "remove /etc/caddy/sites/gone.caddy: no app has this proxy block"}},
		{"a secret was changed and not applied", func(w *world) {
			w.state.PutFile("/etc/hive/secrets/sso/.env", 0o600, 0, 0, []byte("KEY=changed\n"))
		}, []string{"FAIL  sso: its settings are in place", "store the secret sso:.env again: /etc/hive/secrets/sso/.env has changed"}},
		{"an installed file differs from the config", func(w *world) {
			w.state.PutFile(w.desired.Zones[0].Apps[0].Container.Path, 0o644, 0, 0, []byte("[Container]\nImage=other\n"))
		}, []string{"FAIL  shared: its settings are in place", "The machine differs from the config. \"hive apply\" would:"}},
	}
	for _, tt := range failing {
		t.Run(tt.name, func(t *testing.T) {
			w := start(t)
			goodVerdicts(w.zones, w.desired)
			tt.break_(w)
			out, _, status := w.hive("check")
			if status != 1 {
				t.Errorf("status %d, want 1", status)
			}
			testkit.Wants(t, "the report", out, tt.says...)
			testkit.Wants(t, "the report", out, " FAILED.\n")
		})
	}
}

// The checks that end an apply read the comparison the apply gives them,
// and do not compare the machine themselves: here it is one that the
// machine does not have.
func TestChecksReadTheComparisonTheyAreGiven(t *testing.T) {
	w := start(t)
	goodVerdicts(w.zones, w.desired)
	m, err := w.server.load()
	if err != nil {
		t.Fatal(err)
	}
	given, err := diff.Compare(m.desired, w.state)
	if err != nil {
		t.Fatal(err)
	}
	given.Changes = append(given.Changes, diff.Change{Scope: diff.Firewall, Text: "a change that only the given comparison has"})
	report, err := w.server.runChecks(context.Background(), nil, given)
	if err != nil {
		t.Fatal(err)
	}
	var said string
	for _, check := range report.Checks {
		if check.Part == diff.Firewall && !check.OK {
			said += check.Problem
		}
	}
	testkit.Wants(t, "the check of the firewall's files", said, "a change that only the given comparison has")
	if report, err = w.server.runChecks(context.Background(), nil, nil); err != nil || !report.OK {
		t.Errorf("with no comparison given, the machine is compared and matches: OK %v, error %v", report.OK, err)
	}
}

// The port where a zone listens for the check is one that nothing listens
// on: the zone's own of 61000 to 61999, or the same 1000 higher. One that
// was taken in the meantime is not a failure either: the next is tried.
func TestCheckListensOnAFreePort(t *testing.T) {
	w := start(t)
	goodVerdicts(w.zones, w.desired)
	w.zones.listeners = append(w.zones.listeners, listener("0.0.0.0", 61000, 0))
	delete(w.zones.verdicts, "listen/127.0.0.1/61000")
	w.zones.verdicts["listen/127.0.0.1/62000"] = "error: listen tcp 127.0.0.1:62000: bind: address already in use"
	w.zones.verdicts["listen/127.0.0.1/63000"] = probe.Unreached
	out, _, status := w.hive("check")
	if status != 0 {
		t.Errorf("status %d:\n%s", status, out)
	}
	testkit.Wants(t, "the report", out,
		"ok    shared: as the zone's user, a listener on a port that is not the zone's gets no connection: the zones' table drops its answer (listen/127.0.0.1/63000)\n",
		"ok    sso: as the zone's user, a listener on a port that is not the zone's gets no connection: the zones' table drops its answer (listen/127.0.0.1/61001)\n")
	ran := strings.Join(w.zones.commands(), "\n")
	testkit.Wants(t, "what ran in the zones", ran, "2000: /usr/local/bin/hive probe listen/127.0.0.1/62000", "2000: /usr/local/bin/hive probe listen/127.0.0.1/63000")
	if strings.Contains(ran, "listen/127.0.0.1/61000") {
		t.Errorf("a zone was made to listen on a port that is taken:\n%s", ran)
	}

	// Every port taken: said, and a failure.
	w = start(t)
	goodVerdicts(w.zones, w.desired)
	for port := 61000; port < 65000; port += 1000 {
		w.zones.listeners = append(w.zones.listeners, listener("127.0.0.1", port, 0))
	}
	out, _, status = w.hive("check")
	if status != 1 {
		t.Errorf("status %d, want 1", status)
	}
	testkit.Wants(t, "the report", out, "FAIL  shared: as the zone's user, a listener on a port that is not the zone's gets no connection: the zones' table drops its answer\n      No port from 61000 on is free on 127.0.0.1 for the listener.")
}

// What the service runs inside a zone, word for word. A change here is a
// change of what root has a zone's user run: it is made on purpose.
func TestTheCommandsRunInZones(t *testing.T) {
	var text strings.Builder
	show := func(name string, command []string) {
		fmt.Fprintf(&text, "== %s\n", name)
		for _, word := range command {
			fmt.Fprintf(&text, "  %s\n", strings.ReplaceAll(word, "\n", "\n    | "))
		}
	}
	show("hive status, a first look", statusCommand("0.4", []string{"web.service", "api.service"}))
	show("hive status --app APP, on top", detailCommand("web", "container-id", "image-id", true))
	show("hive wait and diagnose --app APP", detailCommand("web", "container-id", "image-id", false))
	show("hive logs --app web", logsCommand("web", "100", "", false))
	show("hive logs --app web -n 20 --since=-1h -f", logsCommand("web", "20", "-1h", true))
	show("hive restart --app web", restartCommand("web.service"))
	show("hive restart --zone alpha", restartZoneCommand(&plan.Zone{Apps: []plan.App{{Unit: "api.service"}, {Unit: "web.service"}}}))
	show("hive shell --app web", shellCommand("web", nil, true))
	show("hive shell --app web -- ls -l (no terminal)", shellCommand("web", []string{"ls", "-l"}, false))
	show("hive check, as the zone's user", probeCommand("/usr/local/bin/hive", false, []string{"tcp/127.0.0.1/22"}))
	show("hive check, as a user inside a container", probeCommand("/usr/local/bin/hive", true, []string{"tcp/127.0.0.1/22"}))
	show("hive check, a listener on a port that is not the zone's", listenCommand("/usr/local/bin/hive", 61000))
	testkit.Golden(t, "commands", text.String())
}

func TestRegistryOf(t *testing.T) {
	for content, want := range map[string]string{
		"[Container]\nImage=ghcr.io/someone/app:latest\n":           "ghcr.io",
		"[Container]\n  Image = quay.io/x/y\n":                      "",
		"[Container]\nImage=quay.io/prometheus/busybox:latest\n":    "quay.io",
		"[Container]\nImage=localhost/app:latest\n":                 "",
		"[Container]\nImage=busybox\n":                              "",
		"[Container]\nImage=registry.example:5000/app\n":            "",
		"[Container]\nExec=sleep 1\n":                               "",
		"[Container]\nImage=docker.io/library/busybox@sha256:abc\n": "docker.io",
	} {
		if got := registryOf([]byte(content)); got != want {
			t.Errorf("%q: got %q, want %q", content, got, want)
		}
	}
}

func TestStatusWithoutCounters(t *testing.T) {
	units := []string{"notes.service"}
	for _, mode := range []string{"none", "0", "0.4"} {
		script := statusCommand(mode, units)[2]
		if !strings.Contains(script, "systemctl --user show") || !strings.Contains(script, "podman ps") {
			t.Fatal(script)
		}
		if (mode == "none") == strings.Contains(script, "podman stats") {
			t.Fatalf("mode %q %s", mode, script)
		}
		if mode == "none" && strings.Contains(script, "sleep ") {
			t.Fatalf("unmeasured status still waits for a second sample: %s", script)
		}
	}
}

// Wait and diagnose need the same inspection as status, without its log.
// With no container to inspect this saves the entire second zone call.
func TestStatusWithoutJournal(t *testing.T) {
	w := start(t)
	w.zones.set("sso", up)
	w.zones.set("worker", fakeApp{active: "inactive", sub: "dead"})
	w.zones.journal = `{"MESSAGE":"ready","SYSLOG_IDENTIFIER":"systemd","PRIORITY":"6","__REALTIME_TIMESTAMP":"1796773000000000"}` + "\n"
	for _, name := range []string{"sso", "worker"} {
		before := len(w.zones.commands())
		q := url.Values{"app": {name}, "stats": {"0"}, "recent": {"0"}}
		var p look.Status
		if err := client.New(w.socket).JSON(t.Context(), "GET", wire.Status, q, &p); err != nil {
			t.Fatal(err)
		}
		if log := p.Zones[0].Apps[0].Detail.Recent; log == nil || len(log) != 0 {
			t.Errorf("%s: recent = %#v, want an empty list", name, log)
		}
		want := []string{"2001: hive-status none sso.service worker.service"}
		if name == "sso" {
			want = append(want, "2001: hive-detail sso "+id("sso")+" "+id("image of sso"))
		}
		if ran := w.zones.commands()[before:]; !slices.Equal(ran, want) {
			t.Errorf("%s: ran %q, want %q", name, ran, want)
		}
		if log := w.statusJSON("--app", name).Zones[0].Apps[0].Detail.Recent; len(log) != 1 {
			t.Errorf("status --app %s lost its log: %v", name, log)
		}
	}
}

func TestPruneRefusesAmbiguousBatch(t *testing.T) {
	w := start(t)
	old := state.User{Name: "hive-old", UID: 2005, GID: 2005, Home: "/var/lib/hive/zones/old", Shell: "/usr/sbin/nologin"}
	other := state.User{Name: "hive-other", UID: 2006, GID: 2006, Home: old.Home, Shell: old.Shell}
	w.state.UserList = append(w.state.UserList, old, other)
	for _, args := range [][]string{{"prune", "--zone", "old", "--zone", "other"}, {"prune", "--zone", "old"}, {"prune", "--zone", "other"}, {"prune"}} {
		out, diag, status := w.hiveWith("old\nother\n", args...)
		if status != 1 || !strings.Contains(diag, "Nothing was deleted") || strings.Contains(out, "Type the zone") || len(w.changer.Deleted) != 0 {
			t.Fatalf("%v: %d %q %q", args, status, out, diag)
		}
	}
}
