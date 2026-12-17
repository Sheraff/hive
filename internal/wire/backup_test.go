package wire

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

// quick shortens the timing of the sessions of one test.
func quick(t *testing.T, ping, stall time.Duration) {
	t.Helper()
	oldPing, oldStall := BackupPing, BackupStall
	BackupPing, BackupStall = ping, stall
	t.Cleanup(func() { BackupPing, BackupStall = oldPing, oldStall })
}

// pair is two ends of one session over a real Unix socket pair.
func pair(t *testing.T) (a, b *Link, ca, cb net.Conn) {
	t.Helper()
	ca, cb = sockets(t)
	a, b = NewLink(t.Context(), ca, ca), NewLink(t.Context(), cb, cb)
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b, ca, cb
}

func sockets(t *testing.T) (net.Conn, net.Conn) {
	t.Helper()
	l, err := net.Listen("unix", t.TempDir()+"/s")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		c, _ := l.Accept()
		accepted <- c
	}()
	ca, err := net.Dial("unix", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	cb := <-accepted
	t.Cleanup(func() { ca.Close(); cb.Close() })
	return ca, cb
}

// within fails the test if the session's context has not ended in time,
// with the cause wanted.
func within(t *testing.T, l *Link, d time.Duration, want error) {
	t.Helper()
	select {
	case <-l.Context().Done():
		if !errors.Is(l.Err(), want) {
			t.Fatalf("the session ended with %v, want %v", l.Err(), want)
		}
	case <-time.After(d):
		t.Fatalf("the session is still going after %v, want %v", d, want)
	}
}

// Every byte value, in an artifact far larger than a frame, arrives as it
// was sent; both ends agree that it was kept.
func TestAnArtifactCrossesWhole(t *testing.T) {
	a, b, _, _ := pair(t)
	artifact := make([]byte, 5<<20+3)
	rand.Read(artifact)
	for i := range 256 {
		artifact[i] = byte(i)
	}
	sent := make(chan error, 1)
	go func() {
		out := a.Outgoing()
		sent <- out.Close(func() error { _, err := io.Copy(out, bytes.NewReader(artifact)); return err }())
	}()
	in := b.Incoming()
	got := sha256.New()
	_, err := io.Copy(got, in)
	if err := in.Close(err); err != nil {
		t.Fatal(err)
	}
	if err := <-sent; err != nil {
		t.Fatal(err)
	}
	if want := sha256.Sum256(artifact); !bytes.Equal(got.Sum(nil), want[:]) {
		t.Fatal("the artifact changed on the way")
	}
	// An empty artifact is one too.
	go func() { sent <- a.Outgoing().Close(nil) }()
	in = b.Incoming()
	n, _ := io.Copy(io.Discard, in)
	if err := in.Close(nil); err != nil || n != 0 || <-sent != nil {
		t.Fatal("an empty artifact", err, n)
	}
}

// A receiver that fails stops an endless sender at once, and both ends
// carry on with the session afterwards.
func TestAFailedReceiverStopsTheSender(t *testing.T) {
	a, b, _, _ := pair(t)
	sent := make(chan error, 1)
	go func() {
		out := a.Outgoing()
		chunk := make([]byte, 64<<10)
		var err error
		for err == nil {
			_, err = out.Write(chunk)
		}
		sent <- out.Close(err)
	}()
	in := b.Incoming()
	disk := errors.New("the disk is full")
	io.CopyN(io.Discard, in, 1<<20)
	if err := in.Close(disk); err != disk {
		t.Fatalf("the receiver's failure became %v", err)
	}
	select {
	case err := <-sent:
		if !errors.Is(err, ErrRefused) {
			t.Fatalf("the sender stopped with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sender did not stop")
	}
	// The session goes on.
	go func() { sent <- a.Send(FrameDone, nil) }()
	if err := b.Result(); err != nil || <-sent != nil {
		t.Fatal(err)
	}
}

// A sender that fails mid-way: the receiver reads ErrAborted, and what it
// read is not an artifact.
func TestAnAbortedArtifactIsNotKept(t *testing.T) {
	a, b, _, _ := pair(t)
	broke := errors.New("podman save failed")
	sent := make(chan error, 1)
	go func() {
		out := a.Outgoing()
		out.Write(make([]byte, 300<<10))
		sent <- out.Close(broke)
	}()
	in := b.Incoming()
	_, err := io.Copy(io.Discard, in)
	if !errors.Is(err, ErrAborted) {
		t.Fatalf("the receiver read %v", err)
	}
	// A taker that ignores the error still does not keep it.
	if err := in.Close(nil); !errors.Is(err, ErrAborted) {
		t.Fatalf("an aborted artifact was answered with %v", err)
	}
	if err := <-sent; err != broke {
		t.Fatalf("the sender's failure became %v", err)
	}
}

// A taker that returns before the end keeps nothing.
func TestAnArtifactIsReadToItsEnd(t *testing.T) {
	a, b, _, _ := pair(t)
	sent := make(chan error, 1)
	go func() {
		out := a.Outgoing()
		_, err := out.Write(make([]byte, 1<<20))
		sent <- out.Close(err)
	}()
	in := b.Incoming()
	io.CopyN(io.Discard, in, 1000)
	if err := in.Close(nil); !errors.Is(err, ErrUnconsumed) {
		t.Fatalf("half an artifact was answered with %v", err)
	}
	if err := <-sent; !errors.Is(err, ErrRefused) {
		t.Fatalf("the sender was told %v", err)
	}
	// Exactly to the end, without seeing io.EOF, is whole.
	go func() {
		out := a.Outgoing()
		_, err := out.Write([]byte("exact"))
		sent <- out.Close(err)
	}()
	in = b.Incoming()
	if _, err := io.ReadFull(in, make([]byte, 5)); err != nil {
		t.Fatal(err)
	}
	if err := in.Close(nil); err != nil || <-sent != nil {
		t.Fatal(err)
	}
}

// A peer that goes away is seen at once, while this end sends nothing and
// waits for nothing: the service, while it stops apps.
func TestAPeerThatGoesAwayEndsTheSession(t *testing.T) {
	quick(t, time.Hour, time.Hour)
	a, b, _, cb := pair(t)
	a.Quiet(true)
	cb.Close()
	within(t, a, 5*time.Second, ErrClosed)
	b.Close()
	// What is sent after is refused, without blocking.
	if err := a.Send(FrameDone, nil); err == nil {
		t.Fatal("a frame was sent on an ended session")
	}
}

// An idle session is kept by its pings; a peer that is silent, or that
// takes nothing, is given up after the stall time.
func TestStalls(t *testing.T) {
	quick(t, 20*time.Millisecond, 300*time.Millisecond)

	t.Run("pings keep an idle session", func(t *testing.T) {
		a, b, _, _ := pair(t)
		time.Sleep(time.Second)
		if a.Err() != nil || b.Err() != nil {
			t.Fatal(a.Err(), b.Err())
		}
	})

	t.Run("a silent peer", func(t *testing.T) {
		ca, _ := sockets(t)
		a := NewLink(t.Context(), ca, ca)
		defer a.Close()
		within(t, a, 5*time.Second, ErrStalled)
	})

	t.Run("a peer that reads nothing", func(t *testing.T) {
		ca, cb := sockets(t)
		a := NewLink(t.Context(), ca, ca)
		defer a.Close()
		// The peer pings, so it is alive, but never reads.
		go func() {
			for a.Err() == nil {
				WriteFrame(cb, FramePing, nil)
				time.Sleep(10 * time.Millisecond)
			}
		}()
		blocked := make(chan error, 1)
		go func() {
			out := a.Outgoing()
			var err error
			for err == nil {
				_, err = out.Write(make([]byte, 1<<20))
			}
			blocked <- err
		}()
		select {
		case err := <-blocked:
			if !errors.Is(err, ErrStalled) {
				t.Fatalf("a blocked writer ended with %v", err)
			}
		case <-time.After(10 * time.Second):
			ca.Close() // let the writer go
			t.Fatal("a writer stayed blocked on a peer that reads nothing")
		}
		within(t, a, time.Second, ErrStalled)
	})

	t.Run("this end takes nothing", func(t *testing.T) {
		// Fill the queue and give the reader one more frame. Keep the
		// peer open without a competing write deadline.
		ca, cb := sockets(t)
		b := NewLink(t.Context(), cb, cb)
		defer b.Close()
		for range queued + 1 {
			if err := WriteFrame(ca, FrameData, []byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		within(t, b, 5*time.Second, ErrStalled)
	})
}

// The parent context ends the session and closes its connection.
func TestCancel(t *testing.T) {
	ca, cb := sockets(t)
	ctx, cancel := testContext(t)
	a := NewLink(ctx, ca, ca)
	defer a.Close()
	b := NewLink(t.Context(), cb, cb)
	defer b.Close()
	cancel()
	within(t, b, 5*time.Second, ErrClosed)
	if _, err := a.Next(); err == nil {
		t.Fatal("a frame from a cancelled session")
	}
}

// Frames that a session does not have, or of a size their kind cannot
// have, end it before anything is kept of them.
func TestStrictFrames(t *testing.T) {
	quick(t, time.Hour, 5*time.Second)
	head := func(kind byte, n uint32) []byte {
		b := []byte{kind, 0, 0, 0, 0}
		binary.BigEndian.PutUint32(b[1:], n)
		return b
	}
	frame := func(kind byte, payload string) []byte {
		return append(head(kind, uint32(len(payload))), payload...)
	}
	for name, raw := range map[string][]byte{
		"a shell frame":              frame(FrameStdout, "x"),
		"an unknown kind":            frame(99, ""),
		"an empty data frame":        frame(FrameData, ""),
		"a data frame too long":      append(head(FrameData, dataMax+1), make([]byte, dataMax+1)...),
		"a huge announced length":    head(FrameData, 1<<31),
		"a JSON part too long":       head(FrameJSON, jsonPart+1),
		"an end with a payload":      frame(FrameEnd, "x"),
		"a fail with an error":       frame(FrameFail, "private"),
		"a ping with a payload":      frame(FramePing, "x"),
		"a checkpoint of no zone":    frame(FrameCheckpoint, ""),
		"a checkpoint of a path":     frame(FrameCheckpoint, "zone/volume/a"),
		"an answer with a path":      frame(FrameDone, "../a"),
		"an answer too long":         head(FrameDone, idMax+1),
		"an absolute path for an ID": frame(FrameOpen, "/etc/shadow"),
		"a relative path for an ID":  frame(FrameLocal, "zone/volume/../../x"),
		"an empty ID":                frame(FrameOpen, ""),
		"an ID with a newline":       frame(FrameOpen, "zone/volume/a\nb"),
		"an ID too long":             frame(FrameOpen, strings.Repeat("a", idMax+1)),
		"a refusal that is not text": frame(FrameRefusal, "\xff\xfe"),
		"an empty refusal":           frame(FrameRefusal, ""),
	} {
		t.Run(name, func(t *testing.T) {
			ca, cb := sockets(t)
			a := NewLink(t.Context(), ca, ca)
			defer a.Close()
			go cb.Write(raw)
			within(t, a, 5*time.Second, ErrProtocol)
			if _, err := a.Next(); !errors.Is(err, ErrProtocol) {
				t.Fatalf("a broken frame was given: %v", err)
			}
		})
	}
}

// A quiet end expects nothing: a frame that nothing asked for ends it,
// however busy the end is, while pings do not.
func TestQuiet(t *testing.T) {
	quick(t, 10*time.Millisecond, 5*time.Second)
	a, b, _, _ := pair(t)
	a.Quiet(true)
	time.Sleep(100 * time.Millisecond)
	if a.Err() != nil {
		t.Fatal(a.Err())
	}
	b.Send(FrameData, []byte("unasked"))
	within(t, a, 5*time.Second, ErrProtocol)
}

// Only the answer that names its zone lets a checkpoint pass.
func TestCheckpointAnswers(t *testing.T) {
	quick(t, 10*time.Millisecond, time.Minute)
	for name, tc := range map[string]struct {
		kind    byte
		payload string
		want    error
	}{
		"passed":              {FrameDone, "notes", nil},
		"refused":             {FrameFail, "", ErrRefused},
		"an artifact's":       {FrameDone, "", ErrProtocol},
		"an earlier zone's":   {FrameDone, "books", ErrProtocol},
		"not an answer":       {FrameEnd, "", ErrProtocol},
		"a checkpoint itself": {FrameCheckpoint, "notes", ErrProtocol},
	} {
		t.Run(name, func(t *testing.T) {
			a, b, _, _ := pair(t)
			got := make(chan error, 1)
			go func() { got <- a.Checkpoint("notes") }()
			f, err := b.Next()
			if err != nil || f.Kind != FrameCheckpoint || string(f.Payload) != "notes" {
				t.Fatal(f, err)
			}
			b.Send(tc.kind, []byte(tc.payload))
			if err := <-got; !errors.Is(err, tc.want) {
				t.Fatal(err)
			}
			if tc.want == ErrProtocol {
				within(t, a, time.Second, ErrProtocol)
			} else if a.Err() != nil {
				t.Fatal(a.Err())
			}
		})
	}

	t.Run("not for an artifact", func(t *testing.T) {
		a, b, _, _ := pair(t)
		b.Send(FrameDone, []byte("notes"))
		if err := a.Result(); !errors.Is(err, ErrProtocol) {
			t.Fatal(err)
		}
	})

	t.Run("no zone", func(t *testing.T) {
		a, _, _, _ := pair(t)
		for _, name := range []string{"", "..", "zone/volume/a", "a\nb"} {
			if err := a.Checkpoint(name); err == nil {
				t.Errorf("%q passed", name)
			}
		}
		if a.Err() != nil {
			t.Fatal(a.Err())
		}
	})
}

// The wait for a checkpoint ends by itself, whatever pings arrive, and with
// its session.
func TestCheckpointWaits(t *testing.T) {
	quick(t, 10*time.Millisecond, time.Minute)
	old := BackupCheckpoint
	t.Cleanup(func() { BackupCheckpoint = old })
	ask := func(t *testing.T, a, b *Link) chan error {
		t.Helper()
		got := make(chan error, 1)
		go func() { got <- a.Checkpoint("notes") }()
		if _, err := b.Next(); err != nil {
			t.Fatal(err)
		}
		return got
	}
	result := func(t *testing.T, got chan error, want error) {
		t.Helper()
		select {
		case err := <-got:
			if !errors.Is(err, want) {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the checkpoint still waits")
		}
	}

	t.Run("pings", func(t *testing.T) {
		BackupCheckpoint = 300 * time.Millisecond
		a, b, _, _ := pair(t)
		began := time.Now()
		result(t, ask(t, a, b), ErrCheckpoint)
		if took := time.Since(began); took < 300*time.Millisecond {
			t.Fatalf("gave up after %s", took)
		}
		// The session can still carry the report.
		if a.Err() != nil {
			t.Fatal(a.Err())
		}
	})
	t.Run("the owner goes away", func(t *testing.T) {
		BackupCheckpoint = time.Hour
		a, b, _, _ := pair(t)
		got := ask(t, a, b)
		b.Close()
		result(t, got, ErrClosed)
	})
	t.Run("the service ends", func(t *testing.T) {
		BackupCheckpoint = time.Hour
		ca, cb := sockets(t)
		ctx, cancel := testContext(t)
		defer cancel()
		a, b := NewLink(ctx, ca, ca), NewLink(t.Context(), cb, cb)
		defer a.Close()
		defer b.Close()
		got := ask(t, a, b)
		cancel()
		result(t, got, context.Canceled)
	})
}

// A JSON document crosses in parts, and is read strictly: one document of
// known fields, never quoted back.
func TestJSONDocuments(t *testing.T) {
	type doc struct {
		Name  string `json:"name"`
		Bytes []byte `json:"bytes"`
	}
	a, b, _, _ := pair(t)
	want := doc{Name: "zone/volume/data", Bytes: make([]byte, 400<<10)}
	rand.Read(want.Bytes)
	go a.SendJSON(want)
	var got doc
	if err := b.ReadJSON(nil, &got); err != nil || got.Name != want.Name || !bytes.Equal(got.Bytes, want.Bytes) {
		t.Fatal(err)
	}
	for _, raw := range []string{`{"name":"x","private":1}`, `{"name":"x"}{"name":"private"}`, `{"name":"private`, `[]`} {
		go func() { a.Send(FrameJSON, []byte(raw)); a.Send(FrameJSONEnd, nil) }()
		var got doc
		if err := b.ReadJSON(nil, &got); err != ErrDocument {
			t.Errorf("%s: %v", raw, err)
		}
	}
	// The session survives a document it could not read.
	if b.Err() != nil {
		t.Fatal(b.Err())
	}
	// A document is bounded.
	go func() {
		part := bytes.Repeat([]byte(" "), jsonPart)
		for range jsonMax/jsonPart + 1 {
			if a.Send(FrameJSON, part) != nil {
				return
			}
		}
	}()
	if err := b.ReadJSON(nil, &got); !errors.Is(err, ErrProtocol) {
		t.Fatalf("an endless document: %v", err)
	}
}

func TestArtifactIDs(t *testing.T) {
	for id, want := range map[string]bool{
		"media/volume/library":                    true,
		"media/shared/photos":                     true,
		"media/bind/app/var/lib/data":             true,
		"media/bind/app/with space/é":             true,
		"image/sha256:" + strings.Repeat("a", 64): true,
		"":                           false,
		"/media/volume/x":            false,
		"media/volume/x/":            false,
		"media//volume":              false,
		"media/./volume":             false,
		"media/../etc":               false,
		"..":                         false,
		"media\\volume":              false,
		"media/volume/\x00":          false,
		"media/volume/\t":            false,
		"media/volume/‮":             false,
		"\xff":                       false,
		strings.Repeat("a", idMax+1): false,
	} {
		if ValidArtifactID(id) != want {
			t.Errorf("%q: valid %v", id, !want)
		}
	}
}

func TestMessage(t *testing.T) {
	if got := string(Message("bad\x1b[31m\xff\nline")); got != "bad?[31m?\nline" {
		t.Errorf("%q", got)
	}
	if got := Message(strings.Repeat("é", messageMax)); len(got) > messageMax || !strings.HasSuffix(string(got), "...") {
		t.Errorf("%d bytes", len(got))
	}
	if string(Message("")) == "" {
		t.Error("an empty message")
	}
}

func testContext(t *testing.T) (context.Context, context.CancelFunc) {
	return context.WithCancel(t.Context())
}
