package service

import (
	"context"
	"errors"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/wire"
)

// answeredWithin shortens the wait for the answer to a checkpoint.
func answeredWithin(t *testing.T, d time.Duration) {
	old := wire.BackupCheckpoint
	wire.BackupCheckpoint = d
	t.Cleanup(func() { wire.BackupCheckpoint = old })
}

// notedJournal remembers every interruption that was ever recorded.
type notedJournal struct {
	captureJournal
	mu    sync.Mutex
	zones []string
}

func (j *notedJournal) Begin(entry execute.CaptureStop) error {
	j.mu.Lock()
	j.zones = append(j.zones, entry.Zone)
	j.mu.Unlock()
	return j.captureJournal.Begin(entry)
}

func (j *notedJournal) noted() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	return strings.Join(j.zones, " ")
}

// streamedWorld is a machine in memory behind the real protocol: the owner's
// client, a Unix socket, the service's session and its capture.
type streamedWorld struct {
	*captureWorld
	client  *client.Client
	owner   *captureClient
	journal *notedJournal
	ended   chan error // the failure of the service's capture, once it is over
}

func serveWorld(t *testing.T) *streamedWorld {
	w := newCaptureWorld(t)
	s := &streamedWorld{captureWorld: w, owner: newCaptureClient(w), journal: &notedJournal{captureJournal: w.journal}, ended: make(chan error, 1)}
	s.client = serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		c := testCapturer(w, io.Discard)
		c.journal = s.journal
		report, err := c.run(ctx, req, sink)
		s.ended <- err
		return report, err
	}}).client
	return s
}

// over waits for the service's capture and leaves its failure for others.
func (s *streamedWorld) over() error {
	select {
	case err := <-s.ended:
		s.ended <- err
		return err
	case <-time.After(30 * time.Second):
		return errors.New("the capture of the service did not end")
	}
}

// streamed is a request of an owner that keeps no archive.
func (s *streamedWorld) streamed(checkpoint func(zone string) error) backup.CaptureRequest {
	req := s.request(true)
	req.Available, req.Stream = 0, true
	req.Checkpoint = func(zone string) error {
		s.log("checkpoint %s", zone)
		return checkpoint(zone)
	}
	return req
}

func (s *streamedWorld) running(zone string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, a := range s.zones[zone].apps {
		if !a.active || a.health != "healthy" {
			return false
		}
	}
	return true
}

// The service asks before each zone, and for the second one when the first
// runs again. It asks for nothing after the last.
func TestStreamedCaptureAsksBeforeEachZone(t *testing.T) {
	s := serveWorld(t)
	report, err := s.client.Capture(t.Context(), s.streamed(func(zone string) error {
		for _, name := range []string{"books", "notes"} {
			if !s.running(name) {
				t.Errorf("%s is not running at the checkpoint of %s", name, zone)
			}
		}
		if _, found := s.recorded(); found {
			t.Errorf("an interruption is recorded at the checkpoint of %s", zone)
		}
		return nil
	}), s.owner.sink)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"save image 1111", "save image 2222", "save image 3333", "save image 4444", "save image 5555",
		"save volume books/media cold=false",
		"checkpoint books",
		"stop books indexer.service shelf.service",
		"save volume books/settings cold=true",
		"start books indexer.service shelf.service",
		"checkpoint notes",
		"stop notes ledger.service sync.service",
		"client copies notes/shared/vault",
		"save volume notes/journal cold=true",
		"start notes ledger.service sync.service",
	}
	if got := s.logged(); !slices.Equal(got, want) {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if got := interruptions(t, report); got != "books(indexer,shelf) confirmed/confirmed; notes(ledger,sync) confirmed/confirmed" || len(report.Restarted) != 4 {
		t.Fatal(got, report.Restarted)
	}
	checkRestarted(t, s.captureWorld)
}

// Whatever keeps a checkpoint from passing, its zone and the later ones are
// neither recorded nor stopped, and the zone before runs again.
func TestACheckpointThatDoesNotPassStopsNothing(t *testing.T) {
	local := errors.New("/home/owner/upload: the receiver failed")
	// Give the checkpoint several ping intervals. The late callback waits
	// for the service to give up, so it needs no estimate of the copy time.
	late := func(t *testing.T) {
		quickly(t, 20*time.Millisecond, time.Minute)
		answeredWithin(t, 200*time.Millisecond)
	}
	for name, tc := range map[string]struct {
		code string
		// answer is the owner's at the checkpoint that does not pass.
		answer func(s *streamedWorld, leave func()) error
		// local: the owner's own failure comes back too.
		local bool
		setup func(t *testing.T)
	}{
		"refused": {code: "checkpoint_refused", local: true, answer: func(*streamedWorld, func()) error { return local }},
		// The permission comes, when the service has given up.
		"allowed too late": {code: "checkpoint_timeout", answer: func(s *streamedWorld, _ func()) error { s.over(); return nil },
			setup: late},
		"refused too late": {code: "checkpoint_timeout", local: true, answer: func(s *streamedWorld, _ func()) error { s.over(); return local },
			setup: late},
		// The service no longer lingers either: its report was read ahead.
		"allowed after the session": {code: "checkpoint_timeout", answer: func(s *streamedWorld, _ func()) error {
			s.over()
			time.Sleep(2 * wire.BackupStall)
			return nil
		}, setup: func(t *testing.T) {
			quickly(t, 20*time.Millisecond, 400*time.Millisecond)
			answeredWithin(t, 200*time.Millisecond)
		}},
		"the owner leaves":               {code: "canceled", answer: func(_ *streamedWorld, leave func()) error { leave(); return context.Canceled }},
		"the owner leaves and allows it": {code: "canceled", answer: func(_ *streamedWorld, leave func()) error { leave(); return nil }},
	} {
		for _, at := range []string{"books", "notes"} {
			t.Run(name+" at "+at, func(t *testing.T) {
				if tc.setup != nil {
					tc.setup(t)
				}
				s := serveWorld(t)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				report, err := s.client.Capture(ctx, s.streamed(func(zone string) error {
					if zone == at {
						return tc.answer(s, cancel)
					}
					return nil
				}), s.owner.sink)
				wantFailure(t, s.over(), tc.code, "before_stop", at, "")
				if tc.code == "canceled" {
					if !errors.Is(err, context.Canceled) {
						t.Fatal(err)
					}
				} else {
					wantFailure(t, err, tc.code, "before_stop", at, "")
					if errors.Is(err, local) != tc.local {
						t.Fatal(err)
					}
				}

				events := s.logged()
				journal, done := "", ""
				if at == "notes" {
					journal, done = "books", "books(indexer,shelf) confirmed/confirmed"
					if indexOf(events, "start books") < 0 {
						t.Fatal(events)
					}
				}
				if events[len(events)-1] != "checkpoint "+at || indexOf(events, "stop "+at) >= 0 || indexOf(events, "stop notes") >= 0 {
					t.Fatal("something was done after the checkpoint", events)
				}
				if got := s.journal.noted(); got != journal {
					t.Fatalf("recorded interruptions of %q, want %q", got, journal)
				}
				if tc.code != "canceled" {
					if got := interruptions(t, report); got != done {
						t.Fatalf("reported %q, want %q", got, done)
					}
				}
				checkRestarted(t, s.captureWorld)
				if !s.running("books") || !s.running("notes") {
					t.Fatal("an app is not healthy")
				}
			})
		}
	}
}

// A zone can change while its checkpoint waits: it is looked at again.
func TestAZoneIsCheckedAgainAfterItsCheckpoint(t *testing.T) {
	for zone, app := range map[string]string{"books": "shelf", "notes": "ledger"} {
		t.Run(zone, func(t *testing.T) {
			s := serveWorld(t)
			_, err := s.client.Capture(t.Context(), s.streamed(func(name string) error {
				if name == zone {
					s.mu.Lock()
					defer s.mu.Unlock()
					s.zones[zone].apps[app].health = "unhealthy"
				}
				return nil
			}), s.owner.sink)
			wantFailure(t, err, "app_unhealthy", "before_stop", zone, app)
			if events := s.logged(); indexOf(events, "stop "+zone) >= 0 || strings.Contains(s.journal.noted(), zone) {
				t.Fatal(events, s.journal.noted())
			}
			checkRestarted(t, s.captureWorld)
		})
	}
}

// A zone with nothing to stop has a checkpoint too, before its copies.
func TestAZoneWithoutActiveAppsHasACheckpoint(t *testing.T) {
	for _, allowed := range []bool{true, false} {
		s := serveWorld(t)
		for _, a := range s.zones["notes"].apps {
			a.active = false
		}
		_, err := s.client.Capture(t.Context(), s.streamed(func(zone string) error {
			if zone == "notes" && !allowed {
				return errors.New("no")
			}
			return nil
		}), s.owner.sink)
		if allowed && err != nil {
			t.Fatal(err)
		}
		if !allowed {
			wantFailure(t, err, "checkpoint_refused", "before_stop", "notes", "")
		}
		events := s.logged()
		asked, copied := indexOf(events, "checkpoint notes"), indexOf(events, "client copies notes/shared/vault")
		if asked < 0 || (copied > asked) != allowed || !allowed && copied >= 0 || indexOf(events, "stop notes") >= 0 || s.journal.noted() != "books" {
			t.Fatal(allowed, events, s.journal.noted())
		}
	}
}

// What fails while a zone is stopped starts it again, and no checkpoint of
// a later zone is asked for.
func TestNoCheckpointAfterAFailedZone(t *testing.T) {
	for name, change := range map[string]func(s *streamedWorld){
		"copy": func(s *streamedWorld) {
			s.owner.take["books/volume/settings"] = func(produce func(io.Writer) error) error {
				produce(io.Discard)
				return errors.New("the buffer failed")
			}
		},
		"restart": func(s *streamedWorld) { s.zones["books"].apps["shelf"].failStart = true },
	} {
		t.Run(name, func(t *testing.T) {
			s := serveWorld(t)
			change(s)
			_, err := s.client.Capture(t.Context(), s.streamed(func(string) error { return nil }), s.owner.sink)
			if err == nil {
				t.Fatal("a failed zone went unnoticed")
			}
			if events := s.logged(); indexOf(events, "start books") < 0 || indexOf(events, "checkpoint notes") >= 0 || indexOf(events, "stop notes") >= 0 {
				t.Fatal(events)
			}
		})
	}
}

// The free space counts only for an owner that keeps the archives. What can
// overflow is refused either way.
func TestStreamedCaptureNeedsNoSpace(t *testing.T) {
	for name, tc := range map[string]struct {
		size   int64
		stream bool
		code   string
	}{
		"streamed":           {1 << 50, true, ""},
		"directory":          {1 << 50, false, "insufficient_space"},
		"streamed, overflow": {math.MaxInt64 / 4, true, "capture_refused"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCaptureWorld(t)
			c := testCapturer(w, io.Discard)
			c.m = sizedImages{w, tc.size, nil}
			req := w.request(true)
			if tc.stream {
				req.Available, req.Stream = 0, true
				req.Checkpoint = func(string) error { return nil }
			}
			_, err := c.run(t.Context(), req, newCaptureClient(w).sink)
			if tc.code == "" {
				if err != nil {
					t.Fatal(err)
				}
				checkRestarted(t, w)
				return
			}
			wantFailure(t, err, tc.code, "preflight", "", "")
			if len(w.logged()) != 0 {
				t.Fatal(w.logged())
			}
		})
	}

	progress := &captureProgress{limit: math.MaxInt64, full: errTooLong}
	progress.written.Store(math.MaxInt64 - 3)
	g := &guarded{w: io.Discard, ctx: t.Context(), progress: progress}
	if _, err := g.Write(make([]byte, 4)); !errors.Is(err, errTooLong) {
		t.Fatal(err)
	}
	if n, err := g.Write(make([]byte, 3)); n != 3 || err != nil {
		t.Fatal(n, err)
	}
}

func TestStreamAndCheckpointGoTogether(t *testing.T) {
	w := newCaptureWorld(t)
	req := w.request(true)
	req.Stream = true
	_, err := testCapturer(w, io.Discard).run(t.Context(), req, newCaptureClient(w).sink)
	wantFailure(t, err, "invalid_request", "preflight", "", "")
	if len(w.logged()) != 0 {
		t.Fatal(w.logged())
	}

	// The owner's command refuses before it connects.
	c := client.New(filepath.Join(t.TempDir(), "nobody.sock"))
	for _, req := range []backup.CaptureRequest{
		{Plan: transferPlan(), Stream: true},
		{Plan: transferPlan(), Checkpoint: func(string) error { return nil }},
	} {
		if _, err := c.Capture(t.Context(), req, new(owner).sink); err == nil || !strings.Contains(err.Error(), "checkpoint") {
			t.Fatal(err)
		}
	}

	// Without the request for it, a capture of the service has none.
	tr := serveTransport(t, &operations{capture: func(_ context.Context, req backup.CaptureRequest, _ backup.Sink) (backup.CaptureReport, error) {
		if req.Checkpoint != nil || req.Stream {
			return backup.CaptureReport{}, errors.New("a directory capture has checkpoints")
		}
		return backup.CaptureReport{}, nil
	}})
	if _, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, new(owner).sink); err != nil {
		t.Fatal(err)
	}
}

// serveSession serves captures by run alone, for a service that is older,
// or wrong.
func serveSession(t *testing.T, run func(context.Context, *wire.Link, *exchange) (any, error)) *client.Client {
	t.Helper()
	s := &Server{Log: log.New(io.Discard, "", 0), base: t.Context()}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+wire.BackupCapture, func(w http.ResponseWriter, r *http.Request) { s.backupSession(w, r, "capture", run) })
	socket := filepath.Join(t.TempDir(), "hive.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux}
	go server.Serve(l)
	t.Cleanup(func() { server.Close() })
	return client.New(socket)
}

// A service from before the streams refuses one before it does anything,
// and still takes the request of a directory capture.
func TestAnOlderServiceRefusesAStream(t *testing.T) {
	ran := make(chan bool, 2)
	c := serveSession(t, func(_ context.Context, l *wire.Link, _ *exchange) (any, error) {
		var req struct {
			Plan        backup.Plan      `json:"plan"`
			AllowStop   bool             `json:"allowStop"`
			Available   int64            `json:"available"`
			SharedBytes map[string]int64 `json:"sharedBytes,omitempty"`
		}
		if err := l.ReadJSON(nil, &req); err != nil {
			return nil, err
		}
		ran <- true
		return backup.CaptureReport{}, nil
	})
	req := backup.CaptureRequest{Plan: transferPlan(), AllowStop: true, Stream: true, Checkpoint: func(string) error {
		t.Error("asked for a checkpoint")
		return nil
	}}
	report, err := c.Capture(t.Context(), req, new(owner).sink)
	wantFailure(t, err, "stream_unsupported", "preflight", "", "")
	if report.Timings == nil || report.Timings.Zones == nil || len(report.Timings.Zones) != 0 {
		t.Fatal("request refused before any stop, want an empty list of interruptions")
	}
	if len(ran) != 0 {
		t.Fatal("the older service went on")
	}
	req.Stream, req.Checkpoint = false, nil
	if _, err := c.Capture(t.Context(), req, new(owner).sink); err != nil || len(ran) != 1 {
		t.Fatal(err)
	}
}

// The owner's command takes checkpoints and artifacts only in the order of
// a streamed capture. Anything else ends the session before the sink, or
// the checkpoint, is asked.
func TestTheOwnerTakesOnlyTheOrderOfAStream(t *testing.T) {
	const other = "notes/volume/journal"
	plan := transferPlan()
	plan.Stores = append(plan.Stores, backup.Store{ID: other, Zone: "notes", Kind: backup.StoreVolume, Name: "journal", Policy: backup.PolicyCold})
	for name, tc := range map[string]struct {
		steps []string // "?ZONE" is a checkpoint, anything else an artifact
		want  string
		asked int
		taken int
	}{
		"no checkpoint":             {[]string{backup.ImageKey(imageA), volumeID}, "without the checkpoint", 0, 1},
		"no checkpoint, locally":    {[]string{sharedStore}, "without the checkpoint", 0, 0},
		"another zone's checkpoint": {[]string{"?media", other}, "without the checkpoint", 1, 0},
		"the zone before":           {[]string{"?media", volumeID, "?notes", sharedStore}, "without the checkpoint", 2, 1},
		"a late image":              {[]string{"?media", backup.ImageKey(imageA)}, "out of turn", 1, 0},
		"an unknown zone":           {[]string{"?games"}, "which this backup does not have", 0, 0},
		"a zone twice":              {[]string{"?media", "?media"}, "which this backup does not have", 1, 0},
	} {
		t.Run(name, func(t *testing.T) {
			ended := make(chan error, 1)
			tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
				var err error
				for _, step := range tc.steps {
					if zone, ok := strings.CutPrefix(step, "?"); ok {
						err = req.Checkpoint(zone)
					} else if step == sharedStore {
						err = sink(step, nil)
					} else {
						err = sink(step, func(w io.Writer) error { _, err := w.Write([]byte("x")); return err })
					}
				}
				ended <- err
				<-ctx.Done()
				return backup.CaptureReport{}, err
			}})
			asked := 0
			var o owner
			_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: plan, Stream: true, Checkpoint: func(string) error { asked++; return nil }}, o.sink)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatal(err)
			}
			if err := <-ended; err == nil {
				t.Fatal("the service was not told")
			}
			if asked != tc.asked || len(o.got)+len(o.local) != tc.taken {
				t.Fatalf("asked %d times, took %d artifacts", asked, len(o.got)+len(o.local))
			}
		})
	}

	t.Run("in a directory capture", func(t *testing.T) {
		c := serveSession(t, func(ctx context.Context, l *wire.Link, _ *exchange) (any, error) {
			var req backup.CaptureRequest
			if err := l.ReadJSON(nil, &req); err != nil {
				return nil, err
			}
			err := l.Checkpoint("media")
			if err == nil {
				t.Error("a directory capture passed a checkpoint")
			}
			return backup.CaptureReport{}, err
		})
		if _, err := c.Capture(t.Context(), backup.CaptureRequest{Plan: plan}, new(owner).sink); err == nil || !strings.Contains(err.Error(), "which this backup does not have") {
			t.Fatal(err)
		}
	})
}

// Once the owner failed, its checkpoint is not asked any more: the answer
// is no, even to a service that goes on.
func TestNoPermissionAfterAFailureOfTheOwner(t *testing.T) {
	full := errors.New("the upload ended")
	answered := make(chan error, 1)
	tr := serveTransport(t, &operations{capture: func(_ context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		sink(backup.ImageKey(imageA), func(w io.Writer) error { _, err := w.Write([]byte("x")); return err })
		err := req.Checkpoint("media")
		answered <- err
		return backup.CaptureReport{}, err
	}})
	_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan(), Stream: true, Checkpoint: func(string) error {
		t.Error("asked for a checkpoint")
		return nil
	}}, func(string, func(io.Writer) error) error { return full })
	if !errors.Is(err, full) {
		t.Fatal(err)
	}
	if err := <-answered; !errors.Is(err, wire.ErrRefused) {
		t.Fatal(err)
	}
}

// An answer that was sent twice is never the permission for a later zone,
// whenever its second copy is read.
func TestAStaleAnswerIsNoPermission(t *testing.T) {
	for name, ask := range map[string]func(x *exchange) error{
		"of an artifact":         func(x *exchange) error { return x.sink(sharedStore, nil) },
		"of an earlier zone":     func(x *exchange) error { return x.checkpoint("books") },
		"of both, one after one": func(x *exchange) error { return errors.Join(x.sink(sharedStore, nil), x.checkpoint("books")) },
	} {
		t.Run(name, func(t *testing.T) {
			for range 50 {
				a, b := net.Pipe()
				l, peer := wire.NewLink(t.Context(), a, a), wire.NewLink(t.Context(), b, b)
				go func() {
					for {
						f, err := peer.Next()
						if err != nil {
							return
						}
						var payload []byte
						if f.Kind == wire.FrameCheckpoint {
							if string(f.Payload) == "notes" {
								continue // only the stale answers are there
							}
							payload = f.Payload
						}
						peer.Send(wire.FrameDone, payload)
						peer.Send(wire.FrameDone, payload)
					}
				}()
				x := &exchange{l: l}
				ask(x) // may already fail on the second copy
				if err := x.checkpoint("notes"); err == nil {
					t.Fatal("a stale answer let the zone stop")
				}
				if err := x.sink(sharedStore, nil); err == nil {
					t.Fatal("the session went on")
				}
				l.Close()
				peer.Close()
			}
		})
	}
}

// After a checkpoint that timed out, its late answer neither ends the
// session, which still carries the report, nor answers anything else.
func TestALateAnswerIsHarmless(t *testing.T) {
	answeredWithin(t, 50*time.Millisecond)
	a, b := net.Pipe()
	l, peer := wire.NewLink(t.Context(), a, a), wire.NewLink(t.Context(), b, b)
	defer l.Close()
	defer peer.Close()
	x := &exchange{l: l}
	if err := x.checkpoint("books"); !errors.Is(err, wire.ErrCheckpoint) {
		t.Fatal(err)
	}
	if err := peer.Send(wire.FrameDone, []byte("books")); err != nil {
		t.Fatal(err)
	}
	for _, err := range []error{x.checkpoint("notes"), x.sink(sharedStore, nil), x.sink(volumeID, func(io.Writer) error { return nil })} {
		if !errors.Is(err, errSessionOver) {
			t.Fatal(err)
		}
	}
	if f, err := l.Next(); err != nil || f.Kind != wire.FrameDone {
		t.Fatal(f, err)
	}
	if err := l.Err(); err != nil {
		t.Fatal(err)
	}
}
