package service

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// grant installs the table of the zones' rights, as "hive apply" would,
// for the zones that are named: each may ask for an update.
func (w *world) grant(zones ...string) {
	w.t.Helper()
	var grants []rights.Grant
	for _, name := range zones {
		grants = append(grants, rights.Grant{Zone: name, May: []rights.Action{rights.Update}, Apps: []string{"an-app"}})
	}
	w.install(string(rights.FormatTable(grants)))
}

func (w *world) install(table string) {
	w.t.Helper()
	if err := os.WriteFile(w.rights, []byte(table), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

// A zone that the installed table gives "update" may ask for the update of
// any app of the machine, also one of another zone, as the zone's user and
// as a user inside one of its containers. Everything else is refused as it
// is for a zone without a right, with what the zone may ask.
func TestAZoneWithTheRight(t *testing.T) {
	inside, _ := zone.SubIDs(ssoID)
	for _, uid := range []int{ssoID, inside, inside + 1000} {
		w := releaseWorld(t)
		w.grant("sso")
		w.caller.Store(int64(uid))
		out, errOut, status := w.hive("release", "update", "--signal", "--app", "demo-clock")
		if status != 0 || errOut != "" || out != "demo-clock: up to date\n" {
			t.Fatal(uid, status, out, errOut)
		}
		if !slices.Equal(w.pulls(), []string{"demo-clock"}) {
			t.Fatal(w.pulls())
		}
		asked := w.zones.commands()
		// The log has who asked, and for which app.
		testkit.Wants(t, "the service's log", w.log.String(), "the zone sso (ID "+fmt.Sprint(uid), "POST /v2/update/signal?app=demo-clock")

		// Every other way to ask.
		for _, test := range everything {
			if test.action == rights.Update {
				continue
			}
			message := w.refusal(test.command)
			want := fmt.Sprintf("the zone sso may not ask for %q. It may ask for: update.", test.action)
			if !strings.Contains(message, "hive refuses the zone sso (ID ") || !strings.Contains(message, want) {
				t.Errorf("ID %d, hive %s: %q, want %q", uid, test.command, message, want)
			}
		}
		if ran := w.zones.commands(); !reflect.DeepEqual(ran, asked) {
			t.Errorf("ID %d: commands were run in zones for what was refused: %q", uid, ran)
		}
		if len(w.changer.Done) != 0 || len(w.changer.Deleted) != 0 || w.changer.Checked != 0 {
			t.Errorf("ID %d: the machine was changed for a zone: %+v", uid, w.changer)
		}
	}
}

// The right of one zone is not the right of another, and a table that
// names a zone gives nothing to an ID that no zone has.
func TestTheRightIsOneZones(t *testing.T) {
	w := start(t)
	w.grant("sso")
	for _, uid := range []int{sharedID, 2500} {
		w.caller.Store(int64(uid))
		_, errOut, status := w.hive("release", "update", "--signal", "--app", "sso")
		if status != 1 || !strings.Contains(errOut, `may not ask for "update". No right on hive is given to it.`) {
			t.Errorf("ID %d: status %d, stderr %q", uid, status, errOut)
		}
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("commands were run in zones: %q", ran)
	}
}

// Detailed diagnostics belong to the owner, even on failure.
func TestAZoneIsAnsweredBriefly(t *testing.T) {
	w := releaseWorld(t, "worker")
	w.grant("sso")
	w.caller.Store(ssoID)
	for _, tt := range []struct {
		name, reply string
		app         fakeApp
	}{
		{"worker", "skipped, manual updates", up},
		{"demo-clock", "update failed", stopped_},
		{"demo-clock", "update failed", fakeApp{active: "active", health: "unhealthy"}},
	} {
		w.zones.set(tt.name, tt.app)
		out, msg, code := w.hive("release", "update", "--signal", "--app", tt.name)
		if code != 1 || msg != "" || out != tt.name+": "+tt.reply+"\n" {
			t.Fatal(code, out, msg)
		}
	}
	if len(w.pulls()) != 0 {
		t.Fatal(w.pulls())
	}
}

// A zone that names an app that is not there learns that, and nothing
// else: the owner's answer lists the apps of the machine and names the
// config folder.
func TestAZoneIsNotToldTheApps(t *testing.T) {
	w := start(t)
	w.grant("sso")
	w.caller.Store(ssoID)
	_, errOut, status := w.hive("release", "update", "--signal", "--app", "nothing")
	if status != 1 || errOut != "There is no app nothing.\n" {
		t.Errorf("a zone: status %d, stderr %q", status, errOut)
	}
	// A name that cannot be an app's is answered with the rule for names,
	// which is hive's and not this machine's. (The hive command refuses
	// such a name itself; this is the service's answer to another client.)
	var refused *client.Refused
	_, err := client.New(w.socket).Stream(context.Background(), "POST", wire.Signal, url.Values{"app": {"No_Such"}}, io.Discard, io.Discard)
	if !asRefused(err, &refused) || refused.Message != "A deployment signal must name exactly one app." {
		t.Errorf("a zone, a name that no app can have: %v", err)
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("commands were run in zones: %q", ran)
	}

	w.caller.Store(ownerID)
	_, errOut, status = w.hive("release", "update", "--app", "nothing")
	if status != 1 || !strings.Contains(errOut, "\nThere is no app nothing in <config>. The apps are: demo-clock, demo-graph, sso, worker.\n") || !strings.Contains(errOut, "No zone fallback") {
		t.Errorf("the owner: status %d, stderr %q", status, errOut)
	}
}

// When the machine is not as the config says, or the config cannot be
// read, the owner is told what is wrong and where. A zone is told that it
// cannot be done now.
func TestAZoneIsNotToldWhatIsWrong(t *testing.T) {
	const brief = "hive cannot update demo-clock now. The owner of this machine sees why, with: hive apply --all --dry-run\n"

	t.Run("the app's zone is not created", func(t *testing.T) {
		d := desired(t, fixture)
		f, err := statetest.Converged(d)
		if err != nil {
			t.Fatal(err)
		}
		f.UserList = slices.DeleteFunc(f.UserList, func(u state.User) bool { return u.Name == "hive-shared" })
		f.GroupList = slices.DeleteFunc(f.GroupList, func(g state.Group) bool { return g.Name == "hive-shared" })
		w := startOn(t, f, d)
		w.grant("sso")
		w.caller.Store(ssoID)
		if _, errOut, status := w.hive("release", "update", "--signal", "--app", "demo-clock"); status != 1 || errOut != brief {
			t.Errorf("a zone: status %d, stderr %q", status, errOut)
		}
		w.caller.Store(ownerID)
		_, errOut, _ := w.hive("release", "update", "--app", "demo-clock")
		testkit.Wants(t, "the owner's answer", errOut, "The zone shared of the app demo-clock is not created. User hive-shared is missing. Preview zone creation with hive apply --zone shared --dry-run.")
	})

	t.Run("the config has a problem", func(t *testing.T) {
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
		w.grant("sso")
		if err := os.WriteFile(dir+"/zones/sso/worker/notes.txt", []byte("to do\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		w.caller.Store(ssoID)
		if _, errOut, status := w.hive("release", "update", "--signal", "--app", "demo-clock"); status != 1 || errOut != brief {
			t.Errorf("a zone: status %d, stderr %q", status, errOut)
		}
		w.caller.Store(ownerID)
		_, errOut, _ := w.hive("release", "update", "--app", "demo-clock")
		testkit.Wants(t, "the owner's answer", errOut, "zones/sso/worker/notes.txt", "hive does not read this file")
		if ran := w.zones.commands(); len(ran) != 0 {
			t.Errorf("commands were run in zones: %q", ran)
		}
	})
}

// asks sends an ask for the update of an app on a connection that stays
// open, and returns the first line of the answer.
func asks(c *call, app string) string {
	c.t.Helper()
	c.got = nil
	c.send(updateOf(app))
	// The end of an answer: the last piece of a stream, or the end of
	// the sentence of a refusal.
	head := c.until("\r\n\r\n")
	if strings.HasPrefix(head, "HTTP/1.1 200 ") {
		c.until("0\r\n\r\n")
	} else {
		c.until("\"}\n")
	}
	line, _, _ := strings.Cut(head, "\r\n")
	return line
}

// The table is read for every request: a right that an apply took away is
// gone at the next request, also on a connection that was open before (a
// container that still has the socket, until its zone is restarted without
// it), and a right that an apply gave is there. The caller is still read
// once per connection.
func TestARightIsTakenAwayAtOnce(t *testing.T) {
	w := releaseWorld(t)
	w.grant("sso")
	w.caller.Store(ssoID)
	conn := w.dial()
	if got := asks(conn, "demo-clock"); got != "HTTP/1.1 200 OK" {
		t.Fatalf("with the right: %s", got)
	}

	// An apply of a config where the app's hive.conf has no "may" line any
	// more: the table is the first thing that such an apply installs.
	w.grant()
	if got := asks(conn, "demo-clock"); got != "HTTP/1.1 403 Forbidden" {
		t.Errorf("after the right was taken away, on the same connection: %s", got)
	}
	_, errOut, status := w.hive("release", "update", "--signal", "--app", "demo-clock")
	if status != 1 || !strings.Contains(errOut, `the zone sso may not ask for "update". No right on hive is given to it.`) {
		t.Errorf("after the right was taken away: status %d, stderr %q", status, errOut)
	}
	if !slices.Equal(w.pulls(), []string{"demo-clock"}) {
		t.Fatal(w.pulls())
	}
	// The right is given to another zone: still nothing for this one.
	w.grant("shared")
	if got := asks(conn, "demo-clock"); got != "HTTP/1.1 403 Forbidden" {
		t.Errorf("with the right of another zone: %s", got)
	}
	// And given again.
	w.grant("shared", "sso")
	if got := asks(conn, "demo-clock"); got != "HTTP/1.1 200 OK" {
		t.Errorf("after the right was given again, on the same connection: %s", got)
	}
	// One connection of the test's own, and one of the command.
	if got := w.asked.Load(); got != 2 {
		t.Errorf("the callers of two connections were read %d times", got)
	}
}

// Without a table no zone has a right, and a table that cannot be read
// gives none either, whatever its other lines say. The log says why.
func TestATableThatGivesNothing(t *testing.T) {
	tests := []struct {
		name, table, log string
	}{
		{"no table", "", ""},
		{"an action that no config can give", "sso = update shell\n", `"shell" is not an action that a zone can be given.`},
		{"a line that is no line of the table", "sso = update\neveryone\n", `line 2: a line is "zone = actions".`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := start(t)
			if tt.table != "" {
				w.install(tt.table)
			}
			w.caller.Store(ssoID)
			_, errOut, status := w.hive("release", "update", "--signal", "--app", "sso")
			if status != 1 || !strings.Contains(errOut, `the zone sso may not ask for "update". No right on hive is given to it.`) {
				t.Errorf("status %d, stderr %q", status, errOut)
			}
			if ran := w.zones.commands(); len(ran) != 0 {
				t.Errorf("commands were run in zones: %q", ran)
			}
			if tt.log == "" {
				if strings.Contains(w.log.String(), "cannot be read") {
					t.Errorf("the log speaks of a table on a machine that has none:\n%s", w.log.String())
				}
				return
			}
			testkit.Wants(t, "the service's log", w.log.String(), "the rights of the zones in "+w.rights+" cannot be read, so no zone has any: ", tt.log)
		})
	}
	// The table says nothing of root and the owner: they do not need it.
	w := start(t)
	w.install("everyone\n")
	if _, errOut, status := w.hive("status"); status != 0 || errOut != "" {
		t.Errorf("the owner, with a table that cannot be read: status %d, stderr %q", status, errOut)
	}
}

// seen is a writer that says when a sentence has come through it.
type seen struct {
	mu     sync.Mutex
	text   bytes.Buffer
	words  string
	once   sync.Once
	passed chan struct{}
}

func sees(words string) *seen { return &seen{words: words, passed: make(chan struct{})} }

func (s *seen) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.text.Write(p)
	if strings.Contains(s.text.String(), s.words) {
		s.once.Do(func() { close(s.passed) })
	}
	return len(p), nil
}

func (s *seen) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.text.String()
}

// An authorization check for an enqueued receiver is repeated before
// the pull. An intervening revocation wins, even on an open connection.
func TestQueuedSignalLosesPermission(t *testing.T) {
	w := releaseWorld(t)
	w.grant("sso")
	podman := w.slowUpdates()
	first := w.hiveTo(io.Discard, "release", "update", "--app", "sso")
	podman.begins(t, "the first check")
	w.caller.Store(ssoID)
	pending := w.dial().send(updateOf("worker"))
	pending.head(200)
	w.queued(ssoID, "worker", 1)
	w.grant()
	podman.ends(t)
	if code := ending(t, "the first check", first); code != 0 {
		t.Fatal(code)
	}
	if answer := pending.until(`"exit":`); !strings.Contains(answer, `"exit":1`) || !strings.Contains(answer, "worker: update failed") {
		t.Fatal(answer)
	}
	if !slices.Equal(w.pulls(), []string{"sso"}) {
		t.Fatal(w.pulls())
	}
}

// A config where one app asks hive: its hive.conf gives it the right, and
// its container has the folder of hive's socket.
var askingConfig = map[string]string{
	"Caddyfile": "(site) {\n\tlog\n}\n\nimport sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n",
	"zones/hooks/receiver/receiver.container": `[Container]
ContainerName=receiver
Image=registry.example/receiver:main
PublishPort=127.0.0.1:20000:8080
Volume=/run/hive:/run/hive:ro

[Install]
WantedBy=default.target
`,
	"zones/hooks/receiver/hive.conf": "[rights]\nmay = update\n",
	"zones/web/site/site.container": `[Container]
ContainerName=site
Image=registry.example/site:main
PublishPort=127.0.0.1:20100:8080

[Install]
WantedBy=default.target
`,
}

// "hive check" wants the folder of hive's socket to be there in the zone
// of an app that asks hive, and in no other zone.
func TestCheckOfAZoneThatAsks(t *testing.T) {
	dir := t.TempDir()
	for name, content := range askingConfig {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	w.zones.apps = map[string]fakeApp{"receiver": up, "site": up}
	w.zones.listeners = []look.Listener{listener("127.0.0.1", 20000, 2000), listener("127.0.0.1", 20100, 2001), listener("0.0.0.0", 22, 0)}
	goodVerdicts(w.zones, d)

	// The fake zones answer every zone alike, so the two halves are looked
	// at one after the other. With the folder of the socket in view: right
	// for the zone that asks, wrong for the other.
	w.zones.verdicts["path//run/hive"] = "present"
	out, _, status := w.hive("check")
	if status != 1 {
		t.Errorf("with the folder of the socket in a zone that has no app with a right: status %d", status)
	}
	testkit.Wants(t, "the report", out,
		"ok    rights: what each zone may ask of hive's service is installed as the config has it (/etc/hive/zone-rights)\n",
		"ok    hooks: as the zone's user, this machine and the home network cannot be reached (tcp/127.0.0.1/22 tcp/127.0.0.1/20000 udp/::1/22 tcp/192.0.2.15/22 udp/2001:db8::15/22 tcp/192.168.7.1/80)\n",
		"ok    hooks: as the zone's user, names resolve, the internet is reached, and the folder of hive's socket is there for the app that asks hive (dns/registry.example tcp/registry.example/443 path//run/hive)\n",
		"ok    hooks: as a user inside a container (one of the zone's sub-IDs), names resolve, the internet is reached, and the folder of hive's socket is there for the app that asks hive (",
		"FAIL  web: as the zone's user, this machine, the home network and hive's socket cannot be reached (",
		"path//run/hive: present, want absent",
		"ok    web: as the zone's user, names resolve and the internet is reached (dns/registry.example tcp/registry.example/443)\n",
	)

	// Without it: right for the other zone, and the zone that asks lacks
	// it (its user manager was not restarted with its new settings, for
	// one).
	w.zones.verdicts["path//run/hive"] = "absent"
	out, _, status = w.hive("check")
	if status != 1 {
		t.Errorf("without the folder of the socket in the zone that asks: status %d", status)
	}
	testkit.Wants(t, "the report", out,
		"FAIL  hooks: as the zone's user, names resolve, the internet is reached, and the folder of hive's socket is there",
		"path//run/hive: absent, want present",
		"ok    web: as the zone's user, this machine, the home network and hive's socket cannot be reached (")
}
