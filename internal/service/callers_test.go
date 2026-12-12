package service

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// call is a connection to the service that a test makes by hand, for what
// the hive command never does: a request that is not finished, a
// connection that is left open, a caller that goes away.
type call struct {
	t *testing.T
	net.Conn
	got []byte
}

// dial connects to the service, and returns when the service has read who
// the caller is: the test may name another caller for the next connection.
func (w *world) dial() *call {
	w.t.Helper()
	w.turn.Lock()
	defer w.turn.Unlock()
	before := w.asked.Load()
	conn, err := net.Dial("unix", w.socket)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { conn.Close() })
	for w.asked.Load() == before {
		w.accepted.Wait()
	}
	return &call{t: w.t, Conn: conn}
}

// send sends a request, or a part of one. What was read of an answer
// before is forgotten.
func (c *call) send(text string) *call {
	c.t.Helper()
	c.got = nil
	if _, err := io.WriteString(c.Conn, text); err != nil {
		c.t.Fatalf("the request could not be sent: %v", err)
	}
	return c
}

// until reads the answer up to some words, and returns all of it so far.
func (c *call) until(words string) string {
	c.t.Helper()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 4096)
	for !bytes.Contains(c.got, []byte(words)) {
		n, err := c.Read(buf)
		c.got = append(c.got, buf[:n]...)
		if err != nil && !bytes.Contains(c.got, []byte(words)) {
			c.t.Fatalf("the answer ended before %q: %v\n%s", words, err, c.got)
		}
	}
	return string(c.got)
}

// head reads the head of the answer, which must have this status.
func (c *call) head(status int) string {
	c.t.Helper()
	head := c.until("\r\n\r\n")
	if !strings.HasPrefix(head, fmt.Sprintf("HTTP/1.1 %d ", status)) {
		c.t.Fatalf("the answer is not a %d:\n%s", status, head)
	}
	return head
}

// end reads until the service closes the connection, and returns all of
// the answer.
func (c *call) end() string {
	c.t.Helper()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	rest, err := io.ReadAll(c.Conn)
	c.got = append(c.got, rest...)
	if err != nil {
		c.t.Fatalf("the service did not close the connection: %v\n%s", err, c.got)
	}
	return string(c.got)
}

// post and get are whole requests.
func post(path string) string {
	return fmt.Sprintf("POST %s HTTP/1.1\r\nHost: hive\r\n\r\n", path)
}

func get(path string) string {
	return fmt.Sprintf("GET %s HTTP/1.1\r\nHost: hive\r\n\r\n", path)
}

func updateOf(app string) string {
	return post(wire.Update + "?app=" + url.QueryEscape(app))
}

// unfinished is the head of a request that announces a body, and the
// first byte of it. The rest never comes.
func unfinished(method, path string) string {
	return fmt.Sprintf("%s %s HTTP/1.1\r\nHost: hive\r\nContent-Type: application/json\r\nContent-Length: 1000\r\n\r\n{", method, path)
}

// The requests that change something, each with what it asks about.
var posts = []string{wire.Apply + "?intent=all", wire.PreviewApply + "?intent=all", wire.Apply + "?intent=refresh&scope=sso", wire.Prune + "?zone=old", wire.Restart + "?app=sso", wire.Update + "?app=sso", wire.Shell + "?app=sso"}

// Who may ask is decided before anything else: a caller that is refused
// is refused as ever when its request announces a body, at once, and the
// connection is closed.
func TestACallerIsJudgedBeforeAnythingElse(t *testing.T) {
	w := start(t)
	for _, uid := range []int{otherID, 4242, sharedID} {
		w.caller.Store(int64(uid))
		for _, path := range posts {
			answer := w.dial().send(unfinished("POST", path)).end()
			if !strings.HasPrefix(answer, "HTTP/1.1 403 ") || !strings.Contains(answer, "hive refuses") || !strings.Contains(answer, "Connection: close") {
				t.Errorf("ID %d, %s with a body that never comes:\n%s", uid, path, answer)
			}
		}
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("commands were run in zones: %q", ran)
	}
}

// No request has a body. A caller that may ask and sends one is refused,
// whether the body comes or not, and the connection is closed: nothing
// waits for the body, and nothing reads it.
func TestARequestWithABodyIsRefused(t *testing.T) {
	w := start(t)
	w.grant("sso")
	const refusal = `{"error":"This request of hive's service has no body."}`
	refused := func(what, answer string) {
		t.Helper()
		if !strings.HasPrefix(answer, "HTTP/1.1 400 ") || !strings.Contains(answer, refusal) || !strings.Contains(answer, "Connection: close") {
			t.Errorf("%s:\n%s", what, answer[:min(len(answer), 300)])
		}
	}
	w.caller.Store(ssoID)
	refused("a zone, an update with a body that never comes", w.dial().send(unfinished("POST", wire.Update+"?app=sso")).end())
	w.caller.Store(ownerID)
	for _, path := range posts {
		refused(path+" with a body that never comes", w.dial().send(unfinished("POST", path)).end())
	}
	refused("a GET with a body that never comes", w.dial().send(unfinished("GET", wire.Status)).end())

	// A body that is all there.
	body := `{"app":"sso"}`
	refused("a body that is there", w.dial().send(fmt.Sprintf("POST %s HTTP/1.1\r\nHost: hive\r\nContent-Length: %d\r\n\r\n%s", wire.Update, len(body), body)).end())

	// A body that comes in pieces, with no end: the answer comes while
	// the caller is still sending.
	c := w.dial().send(fmt.Sprintf("POST %s?app=sso HTTP/1.1\r\nHost: hive\r\nTransfer-Encoding: chunked\r\n\r\n", wire.Update))
	piece := fmt.Sprintf("%x\r\n%s\r\n", 64<<10, strings.Repeat("a", 64<<10))
	go func() {
		// Until the service closes the connection.
		for {
			if _, err := io.WriteString(c.Conn, piece); err != nil {
				return
			}
		}
	}()
	refused("a body with no end", c.until(refusal))
	c.Close()

	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("commands were run in zones: %q", ran)
	}
	if len(w.changer.Done) != 0 || w.changer.Checked != 0 {
		t.Errorf("something was begun for a request with a body:\n%s", w.log.String())
	}
	// The owner's commands are answered as ever.
	if _, errOut, status := w.hive("status"); status != 0 || errOut != "" {
		t.Errorf("hive status: status %d, stderr %q", status, errOut)
	}
}

// One caller has a number of connections at most. A zone's user and the
// users inside its containers are one caller. A connection beyond the
// number is closed without a word, and without a line in the log; other
// callers are served as ever.
func TestTheConnectionsOfOneCaller(t *testing.T) {
	w := releaseWorld(t)
	w.grant("sso")
	inside, _ := zone.SubIDs(ssoID)

	// As many as it may have, half of them from inside a container. They
	// send nothing.
	var open []*call
	for n := range most(true) {
		w.caller.Store(int64(ssoID))
		if n%2 == 1 {
			w.caller.Store(int64(inside + n))
		}
		open = append(open, w.dial())
	}
	for _, uid := range []int{ssoID, inside + 1000, ssoID} {
		w.caller.Store(int64(uid))
		c := w.dial()
		// What it sends may arrive or not: nobody reads it.
		io.WriteString(c.Conn, updateOf("sso"))
		c.SetReadDeadline(time.Now().Add(10 * time.Second))
		if answer, err := io.ReadAll(c.Conn); len(answer) != 0 || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Errorf("ID %d, one connection too many: answered %q, %v", uid, answer, err)
		}
	}
	if log := w.log.String(); log != "" {
		t.Errorf("the log has lines for connections that were closed:\n%s", log)
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("commands were run in zones for a connection too many: %q", ran)
	}

	// Another zone, and the owner, are served.
	w.caller.Store(sharedID)
	w.dial().send(get(wire.Status)).head(403)
	w.caller.Store(ownerID)
	if _, errOut, status := w.hive("status"); status != 0 || errOut != "" {
		t.Errorf("the owner, while a zone has all its connections: status %d, stderr %q", status, errOut)
	}

	// One of the zone's connections ends: there is room for one again.
	w.caller.Store(ssoID)
	open[0].send("GET " + wire.Status + " HTTP/1.1\r\nHost: hive\r\nConnection: close\r\n\r\n").end()
	c := w.dial().send(updateOf("sso"))
	c.head(200)
	if answer := c.until(`"exit":`); !strings.Contains(answer, "sso: no newer image") || !strings.Contains(answer, `"exit":0`) {
		t.Errorf("an update after a connection was closed:\n%s", answer)
	}
}

// Every connection of a zone may hold an ask for an update that waits for
// another update to end. Only identical queued checks are shared.
func TestEveryConnectionOfACallerMayWait(t *testing.T) {
	w := releaseWorld(t)
	w.grant("sso")
	podman := w.slowUpdates()

	w.caller.Store(ssoID)
	first := w.dial().send(updateOf("sso"))
	podman.begins(t, "the update")
	first.head(200)
	var waiting []*call
	for range most(true) - 1 {
		c := w.dial().send(updateOf("worker"))
		c.head(200)
		waiting = append(waiting, c)
	}
	w.caller.Store(ownerID)
	w.queued(ssoID, "worker", len(waiting))
	if _, msg, code := w.hive("release", "update", "--app", "sso"); code != 1 || !strings.Contains(msg, recoveryBusy) {
		t.Fatal(code, msg)
	}
	podman.ends(t)
	first.until(`"exit":0`)
	podman.begins(t, "the run that was waited for")
	podman.ends(t)
	for _, c := range waiting {
		if answer := c.until(`"exit":`); !strings.Contains(answer, "worker: no newer image") || !strings.Contains(answer, `"exit":0`) {
			t.Errorf("an ask that waited:\n%s", answer)
		}
	}
	if ran := podman.runs.Load(); ran != 2 {
		t.Errorf("Podman was run %d times for all of them, not twice", ran)
	}
}

// What is counted for a caller, without the service.
func TestCallersAreCounted(t *testing.T) {
	var c callers
	var closed []func()
	for range most(true) {
		done, ok := c.connect(2001, true)
		if !ok {
			t.Fatal("a connection within the most was not taken")
		}
		closed = append(closed, done)
	}
	if _, ok := c.connect(2001, true); ok {
		t.Error("a connection beyond the most was taken")
	}
	// Another caller is not counted with it, and a caller that is no zone
	// has more.
	if _, ok := c.connect(2002, true); !ok {
		t.Error("a caller was counted with another")
	}
	for range most(false) {
		if _, ok := c.connect(1001, false); !ok {
			t.Fatal("a connection of a user within the most was not taken")
		}
	}
	if _, ok := c.connect(1001, false); ok {
		t.Error("a user has no most")
	}
	// One ends: one more is taken, and no more than one.
	closed[0]()
	if _, ok := c.connect(2001, true); !ok {
		t.Error("after a connection had ended, the next one was not taken")
	}
	if _, ok := c.connect(2001, true); ok {
		t.Error("after one connection had ended, two more were taken")
	}
	for _, done := range closed[1:] {
		done()
	}
	if c.open[2001] != 1 {
		t.Errorf("the caller is counted for %d connections, with one open", c.open[2001])
	}
}

// countedUsers counts how often the users of the machine are listed.
type countedUsers struct {
	state.Reader
	listed atomic.Int64
	fails  atomic.Bool
}

func (c *countedUsers) Users() ([]state.User, error) {
	c.listed.Add(1)
	if c.fails.Load() {
		return nil, errors.New("getent did not answer")
	}
	return c.Reader.Users()
}

// The list of the machine's users is kept for a short time, and what was
// not there when it was read is known when that time is over.
func TestTheUsersAreKeptForAShortTime(t *testing.T) {
	f := statetest.Debian()
	reader := &countedUsers{Reader: f}
	at := now
	a := accounts{clock: func() time.Time { return at }}
	read := func() int {
		t.Helper()
		users, _, err := a.read(reader, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		return len(users)
	}
	there := read()
	f.UserList = append(f.UserList, oldZone)
	at = at.Add(4 * time.Second)
	if got := read(); got != there || reader.listed.Load() != 1 {
		t.Errorf("within the time: %d users, listed %d times", got, reader.listed.Load())
	}
	at = at.Add(time.Second)
	if got := read(); got != there+1 || reader.listed.Load() != 2 {
		t.Errorf("when the time was over: %d users, listed %d times", got, reader.listed.Load())
	}

	// Nothing is kept while the setup is being changed, and what was kept
	// before is not used after.
	a.changing()
	f.UserList = append(f.UserList, state.User{Name: "hive-new", UID: 2006, GID: 2006})
	if got := read(); got != there+2 || reader.listed.Load() != 3 {
		t.Errorf("during a change: %d users, listed %d times", got, reader.listed.Load())
	}
	f.UserList = f.UserList[:there]
	if got := read(); got != there || reader.listed.Load() != 4 {
		t.Errorf("during a change, once more: %d users, listed %d times", got, reader.listed.Load())
	}
	a.changed()
	if got := read(); got != there || reader.listed.Load() != 5 {
		t.Errorf("after a change: %d users, listed %d times", got, reader.listed.Load())
	}
	if got := read(); got != there || reader.listed.Load() != 5 {
		t.Errorf("after a change, once more: %d users, listed %d times", got, reader.listed.Load())
	}

	// A list that could not be read is not kept, and nor is anything when
	// nothing is to be kept.
	at = at.Add(time.Minute)
	reader.fails.Store(true)
	if _, _, err := a.read(reader, 5*time.Second); err == nil {
		t.Error("a list that could not be read was given")
	}
	reader.fails.Store(false)
	if got := read(); got != there || reader.listed.Load() != 7 {
		t.Errorf("after a list that could not be read: %d users, listed %d times", got, reader.listed.Load())
	}
	var none accounts
	for range 3 {
		none.read(reader, 0)
	}
	if reader.listed.Load() != 10 {
		t.Errorf("with nothing kept, three reads listed the users %d times", reader.listed.Load()-7)
	}
}

// Through the service: the users are not listed when a connection comes
// in, and once for many requests. A zone that "hive apply" creates is known
// at once.
func TestTheServiceKeepsTheUsers(t *testing.T) {
	d := desired(t, fixture)
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	w := startOn(t, f, d)
	goodVerdicts(w.zones, w.desired)
	reader := &countedUsers{Reader: f}
	w.set(func(s *Server) {
		s.State = reader
		s.UsersFor = time.Hour
	})

	// Connections that send nothing.
	w.caller.Store(otherID)
	for range 20 {
		w.dial()
	}
	w.caller.Store(ssoID)
	if got := reader.listed.Load(); got != 0 {
		t.Errorf("the users were listed %d times for connections that asked nothing", got)
	}
	// A zone that is not created yet is nobody's.
	w.grant("sso")
	if _, errOut, status := w.hive("release", "update", "--signal", "--app", "sso"); status != 1 || !strings.Contains(errOut, "hive refuses an ID of the zones' range that no zone has (ID 2001)") {
		t.Errorf("a zone that is not created: status %d, stderr %q", status, errOut)
	}
	w.caller.Store(ownerID)
	for range 5 {
		if _, errOut, status := w.hive("status"); status != 0 || errOut != "" {
			t.Fatalf("hive status: status %d, stderr %q", status, errOut)
		}
	}
	if got := reader.listed.Load(); got != 1 {
		t.Errorf("the users were listed %d times for six requests", got)
	}

	// The apply creates the zones. The next request knows them, with the
	// hour far from over.
	if out, errOut, status := w.hive("apply", "--all"); status != 0 {
		t.Fatalf("hive apply: status %d\n%s%s", status, out, errOut)
	}
	w.caller.Store(ssoID)
	if out, errOut, status := w.hive("release", "update", "--signal", "--app", "sso"); status != 1 || out != "sso: skipped, no Hive update policy\n" {
		t.Errorf("the new zone, right after the apply: status %d, stdout %q, stderr %q", status, out, errOut)
	}
	testkit.Wants(t, "the service's log", w.log.String(), "the zone sso (ID 2001): POST /v2/update/signal?app=sso")
	before := reader.listed.Load()
	w.caller.Store(ownerID)
	for range 5 {
		w.hive("status")
	}
	if got := reader.listed.Load(); got != before {
		t.Errorf("the users were listed %d more times after the apply, for requests within the hour", got-before)
	}
}

// What a caller chose is cut in the log: the first line of its request,
// which is all of it.
func TestTheLogIsCut(t *testing.T) {
	w := start(t)
	w.grant("sso")
	long := strings.Repeat("a", 5000)
	w.dial().send(get(wire.Status + "?" + long)).head(200)
	w.caller.Store(ssoID)
	w.dial().send(get(wire.Status + "?" + long)).head(403)
	// A name that cannot be an app's, with a line for the log in it.
	w.dial().send(updateOf(long + "\nroot: POST /v1/apply")).head(400)
	log := w.log.String()
	testkit.Wants(t, "the service's log", log,
		"the owner, ada (ID 1001): GET /v1/status?aaaa", "... (5015 bytes, cut)\n",
		"REFUSED the zone sso (ID 2001): GET /v1/status?aaaa",
		"the zone sso (ID 2001): POST /v1/update?app=aaaa", "... (5049 bytes, cut)\n")
	lines := strings.Split(strings.TrimSuffix(log, "\n"), "\n")
	if len(lines) != 3 {
		t.Errorf("the log has %d lines for three requests:\n%s", len(lines), log)
	}
	for _, line := range lines {
		if len(line) > 300 {
			t.Errorf("a line of the log has %d bytes:\n%s", len(line), line)
		}
	}
}

// A table of rights that cannot be read at all gives no zone anything: a
// folder in its place, or a file that the service may not read.
func TestATableThatCannotBeOpened(t *testing.T) {
	tests := []struct {
		name string
		make func(path string) error
	}{
		{"a folder", func(path string) error { return os.Mkdir(path, 0o755) }},
		{"a file that may not be read", func(path string) error { return os.WriteFile(path, []byte("sso = update\n"), 0o000) }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if os.Geteuid() == 0 && tt.name != "a folder" {
				t.Skip("root reads every file")
			}
			w := start(t)
			if err := tt.make(w.rights); err != nil {
				t.Fatal(err)
			}
			w.caller.Store(ssoID)
			_, errOut, status := w.hive("release", "update", "--signal", "--app", "sso")
			if status != 1 || !strings.Contains(errOut, `the zone sso may not ask for "update". No right on hive is given to it.`) {
				t.Errorf("status %d, stderr %q", status, errOut)
			}
			if ran := w.zones.commands(); len(ran) != 0 {
				t.Errorf("commands were run in zones: %q", ran)
			}
			testkit.Wants(t, "the service's log", w.log.String(), "the rights of the zones cannot be read, so no zone has any: ", w.rights)
			// The owner does not need the table.
			w.caller.Store(ownerID)
			if _, errOut, status := w.hive("status"); status != 0 || errOut != "" {
				t.Errorf("the owner: status %d, stderr %q", status, errOut)
			}
		})
	}
}
