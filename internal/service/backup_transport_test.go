package service

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// The synthetic generation of these tests: one zone with a cold volume, a
// cold shared folder of the owner's, a files bind mount that the external
// backup takes, a disposable volume, and two running images.
const (
	imageA      = "1111111111111111111111111111111111111111111111111111111111111111"
	imageB      = "2222222222222222222222222222222222222222222222222222222222222222"
	volumeID    = "media/volume/library"
	sharedStore = "media/shared/photos"
	bindStore   = "media/bind/tunes/srv/music"
	scratchID   = "media/volume/scratch"
)

func transferPlan() backup.Plan {
	return backup.Plan{
		Apps: []backup.App{
			{Zone: "media", Name: "tunes", ImageID: imageA, ContainerID: "c1", State: "running"},
			{Zone: "media", Name: "gallery", ImageID: imageB, ContainerID: "c2", State: "running"},
		},
		Stores: []backup.Store{
			{ID: bindStore, Zone: "media", Kind: backup.StoreBind, Name: "tunes/srv/music", Path: "/srv/music", Policy: backup.PolicyFiles, External: true},
			{ID: volumeID, Zone: "media", Kind: backup.StoreVolume, Name: "library", Policy: backup.PolicyCold},
			{ID: scratchID, Zone: "media", Kind: backup.StoreVolume, Name: "scratch", Policy: backup.PolicyDisposable},
			{ID: sharedStore, Zone: "media", Kind: backup.StoreShared, Name: "photos", Path: "/home/owner/photos", Policy: backup.PolicyCold},
		},
		Stops: []backup.Stop{{Zone: "media", Apps: []string{"gallery", "tunes"}}},
	}
}

// operations stand for the capture, the restore and the release that the
// sessions serve.
type operations struct {
	capture func(context.Context, backup.CaptureRequest, backup.Sink) (backup.CaptureReport, error)
	restore func(context.Context, backup.RestoreRequest, backup.Source) (backup.RecoveryResult, error)
	release func(context.Context) (backup.RecoveryResult, error)
	preview func(context.Context) (backup.RecoveryResult, error)
}

type transport struct {
	server *Server
	client *client.Client
	log    *syncBuffer
	socket string
}

// serveTransport serves the backup routes, without rights (the routes'
// rights are tested on the service itself), over a real Unix socket.
func serveTransport(t *testing.T, ops *operations) *transport {
	t.Helper()
	buf := &syncBuffer{}
	s := &Server{Log: log.New(buf, "", 0), base: t.Context()}
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+wire.BackupCapture, func(w http.ResponseWriter, r *http.Request) { serveCapture(s, w, r, ops.capture) })
	mux.HandleFunc("POST "+wire.BackupRestore, func(w http.ResponseWriter, r *http.Request) { serveRestore(s, w, r, ops.restore) })
	mux.HandleFunc("POST "+wire.RecoveryRelease, func(w http.ResponseWriter, r *http.Request) { serveRelease(w, r, ops.release) })
	if ops.preview != nil {
		mux.HandleFunc("GET "+wire.RecoveryRelease, func(w http.ResponseWriter, r *http.Request) { serveRelease(w, r, ops.preview) })
	}
	socket := filepath.Join(t.TempDir(), "hive.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: mux, BaseContext: func(net.Listener) context.Context { return t.Context() }}
	go server.Serve(l)
	t.Cleanup(func() { server.Close() })
	return &transport{server: s, client: client.New(socket), log: buf, socket: socket}
}

// quickly shortens the pings and the stall time of the sessions of a test.
func quickly(t *testing.T, ping, stall time.Duration) {
	oldPing, oldStall := wire.BackupPing, wire.BackupStall
	wire.BackupPing, wire.BackupStall = ping, stall
	t.Cleanup(func() { wire.BackupPing, wire.BackupStall = oldPing, oldStall })
}

func random(n int) []byte {
	b := make([]byte, n)
	rand.Read(b)
	for i := range min(n, 256) {
		b[i] = byte(i)
	}
	return b
}

// owner is the owner's side of a capture: what it was given, by ID.
type owner struct {
	mu    sync.Mutex
	got   map[string][]byte
	local []string
}

func (o *owner) sink(id string, produce func(io.Writer) error) error {
	if produce == nil {
		o.mu.Lock()
		o.local = append(o.local, id)
		o.mu.Unlock()
		return nil
	}
	var buf bytes.Buffer
	if err := produce(&buf); err != nil {
		return err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.got == nil {
		o.got = map[string][]byte{}
	}
	o.got[id] = buf.Bytes()
	return nil
}

// A capture: the request arrives whole, each binary artifact arrives as
// produced, the shared folder is asked of the owner with a nil producer,
// and the report comes back.
func TestCaptureSession(t *testing.T) {
	artifacts := map[string][]byte{
		backup.ImageKey(imageA): random(3<<20 + 17),
		backup.ImageKey(imageB): random(1),
		volumeID:                random(700 << 10),
	}
	want := backup.CaptureReport{Restarted: []backup.App{{Zone: "media", Name: "tunes", ImageID: imageA, ContainerID: "c3", StartedAt: 9, State: "running"}}}
	var asked backup.CaptureRequest
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		asked = req
		for _, id := range []string{backup.ImageKey(imageA), volumeID, backup.ImageKey(imageB)} {
			if err := sink(id, func(w io.Writer) error { _, err := w.Write(artifacts[id]); return err }); err != nil {
				return backup.CaptureReport{}, err
			}
		}
		if err := sink(sharedStore, nil); err != nil {
			return backup.CaptureReport{}, err
		}
		return want, nil
	}})
	req := backup.CaptureRequest{Plan: transferPlan(), AllowStop: true, Available: 1 << 40}
	var o owner
	report, err := tr.client.Capture(t.Context(), req, o.sink)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(report, want) || !reflect.DeepEqual(asked, req) {
		t.Fatalf("report %+v, request %+v", report, asked)
	}
	for id, b := range artifacts {
		if sha256.Sum256(o.got[id]) != sha256.Sum256(b) {
			t.Errorf("%s changed on the way", id)
		}
	}
	if !slices.Equal(o.local, []string{sharedStore}) || len(o.got) != len(artifacts) {
		t.Fatalf("local %q, got %d", o.local, len(o.got))
	}
}

// Calls of the sink from several goroutines take turns on the session.
func TestConcurrentSinksTakeTurns(t *testing.T) {
	a, b := random(2<<20), random(2<<20)
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		errs := make(chan error, 3)
		for id, data := range map[string][]byte{backup.ImageKey(imageA): a, backup.ImageKey(imageB): b} {
			go func() {
				errs <- sink(id, func(w io.Writer) error {
					for chunk := range slices.Chunk(data, 1000) {
						if _, err := w.Write(chunk); err != nil {
							return err
						}
					}
					return nil
				})
			}()
		}
		go func() { errs <- sink(sharedStore, nil) }()
		return backup.CaptureReport{}, errors.Join(<-errs, <-errs, <-errs)
	}})
	var o owner
	if _, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, o.sink); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(o.got[backup.ImageKey(imageA)], a) || !bytes.Equal(o.got[backup.ImageKey(imageB)], b) || len(o.local) != 1 {
		t.Fatal("interleaved artifacts")
	}
}

// A restore: the service reads each binary artifact it asks for, and asks
// the owner to restore the shared folder with a nil consumer.
func TestRestoreSession(t *testing.T) {
	data := map[string][]byte{backup.ImageKey(imageA): random(2<<20 + 5), volumeID: random(128 << 10)}
	m := backup.Manifest{Schema: 2, Generation: "g1", Plan: transferPlan()}
	want := backup.RecoveryResult{Phase: "ready", Generation: "g1", ManifestSHA256: strings.Repeat("a", 64), Stores: []string{volumeID}, Apps: []string{"media/tunes"}}
	read := map[string][32]byte{}
	tr := serveTransport(t, &operations{restore: func(ctx context.Context, req backup.RestoreRequest, src backup.Source) (backup.RecoveryResult, error) {
		if !reflect.DeepEqual(req.Manifest, m) || !req.DryRun {
			return backup.RecoveryResult{}, errors.New("not the request")
		}
		for _, id := range []string{volumeID, backup.ImageKey(imageA)} {
			err := src(id, func(r io.Reader) error {
				h := sha256.New()
				_, err := io.Copy(h, r)
				read[id] = [32]byte(h.Sum(nil))
				return err
			})
			if err != nil {
				return backup.RecoveryResult{}, err
			}
		}
		return want, src(sharedStore, nil)
	}})
	var local []string
	result, err := tr.client.Restore(t.Context(), backup.RestoreRequest{Manifest: m, DryRun: true}, func(id string, consume func(io.Reader) error) error {
		if consume == nil {
			local = append(local, id)
			return nil
		}
		return consume(bytes.NewReader(data[id]))
	})
	if err != nil || !reflect.DeepEqual(result, want) {
		t.Fatal(err, result)
	}
	for id, b := range data {
		if read[id] != sha256.Sum256(b) {
			t.Errorf("%s changed on the way", id)
		}
	}
	if !slices.Equal(local, []string{sharedStore}) {
		t.Fatal(local)
	}
}

// The owner's command takes only what its own plan says, and only that
// way: anything else ends the session, and the service's operation with
// it.
func TestTheOwnerTakesOnlyThePlan(t *testing.T) {
	for _, tt := range []struct {
		name  string
		ids   []string
		local bool
	}{
		{"a store outside the plan", []string{"media/volume/other"}, false},
		{"another zone's image", []string{backup.ImageKey(strings.Repeat("3", 64))}, false},
		{"an external store", []string{bindStore}, false},
		{"an external store, locally", []string{bindStore}, true},
		{"a disposable store", []string{scratchID}, false},
		{"a volume, locally", []string{volumeID}, true},
		{"an image, locally", []string{backup.ImageKey(imageA)}, true},
		{"twice", []string{volumeID, volumeID}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ended := make(chan error, 1)
			tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
				var err error
				for _, id := range tt.ids {
					if tt.local {
						err = sink(id, nil)
					} else {
						err = sink(id, func(w io.Writer) error { _, err := w.Write([]byte("x")); return err })
					}
				}
				<-ctx.Done()
				ended <- err
				return backup.CaptureReport{}, err
			}})
			var o owner
			_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, o.sink)
			if err == nil || !strings.Contains(err.Error(), "which the plan does not have") {
				t.Fatalf("the owner took it: %v", err)
			}
			select {
			case err := <-ended:
				if err == nil {
					t.Fatal("the service was not told")
				}
			case <-time.After(5 * time.Second):
				t.Fatal("the service's operation did not end")
			}
			if len(o.local)+len(o.got) > len(tt.ids)-1 {
				t.Fatalf("given to the sink: %q %d", o.local, len(o.got))
			}
		})
	}
}

func TestAbandonedLocalCopyEndsSession(t *testing.T) {
	a, b := net.Pipe()
	l := wire.NewLink(t.Context(), a, a)
	peer := wire.NewLink(t.Context(), b, b)
	defer l.Close()
	defer peer.Close()
	x := &exchange{l: l}
	copied := make(chan error, 1)
	go func() { copied <- x.sink(sharedStore, nil) }()
	if frame, err := peer.Next(); err != nil || frame.Kind != wire.FrameLocal {
		t.Fatal(frame.Kind, err)
	}
	// The owner never answers. An expired capture window must close the
	// connection and return without waiting for the owner's process.
	done := make(chan struct{})
	go func() { x.close(); close(done) }()
	select {
	case <-time.After(2 * time.Second):
		t.Fatal("a stalled owner copy kept the service session open")
	case <-done:
	}
	select {
	case <-time.After(2 * time.Second):
		t.Fatal("closing the session did not release its callback")
	case err := <-copied:
		if !errors.Is(err, errSessionOver) {
			t.Fatal(err)
		}
	}
}

// The service learns that the artifact was refused. Only the owner sees
// the local reason and path.
func TestAFailureOfTheOwnersStaysTheOwners(t *testing.T) {
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		err := sink(volumeID, func(w io.Writer) error {
			for {
				if _, err := w.Write(make([]byte, 64<<10)); err != nil {
					return err
				}
			}
		})
		if !errors.Is(err, wire.ErrRefused) {
			return backup.CaptureReport{}, fmt.Errorf("unexpected %v", err)
		}
		if err := sink(sharedStore, nil); !errors.Is(err, wire.ErrRefused) {
			return backup.CaptureReport{}, fmt.Errorf("unexpected %v", err)
		}
		return backup.CaptureReport{}, &problem{http.StatusConflict, "The capture stopped: the owner did not keep an artifact."}
	}})
	_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, func(id string, produce func(io.Writer) error) error {
		if produce == nil {
			return errors.New("/home/owner/private-folder: permission denied")
		}
		full := errors.New("/home/owner/backups/private.tmp: no space left on device")
		written := 0
		produce(writerFunc(func(p []byte) (int, error) {
			if written += len(p); written > 1<<20 {
				return 0, full
			}
			return len(p), nil
		}))
		return full
	})
	var refused *client.Refused
	if !errors.As(err, &refused) || refused.Message != "The capture stopped: the owner did not keep an artifact." || !strings.Contains(err.Error(), "private.tmp: no space") {
		t.Fatalf("%v", err)
	}
	if strings.Contains(tr.log.String(), "private") {
		t.Fatalf("the service learned the owner's failure: %s", tr.log.String())
	}
}

func TestCaptureFailureIncludesTheObservedInterruptions(t *testing.T) {
	timings := &backup.Timings{ImagesMS: 103, ImageBytes: 326, Zones: []backup.ZoneTiming{{
		Zone: "media", Apps: []string{"gallery", "tunes"}, Stop: "confirmed", StopMS: 3, Restart: "pending", StartMS: 201,
	}}, DiskImages: []backup.DiskImage{{ImageID: imageA, Reason: "unavailable"}}}
	tr := serveTransport(t, &operations{capture: func(context.Context, backup.CaptureRequest, backup.Sink) (backup.CaptureReport, error) {
		return backup.CaptureReport{Timings: timings, Restarted: transferPlan().Apps}, &backup.Failure{
			Code: "restart_pending", Phase: "start", Zone: "media", App: "gallery",
			Cause: fmt.Errorf("the zone's manager could not be reached"),
		}
	}})
	report, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, func(string, func(io.Writer) error) error {
		t.Fatal("unexpected artifact")
		return nil
	})
	fail, ok := errors.AsType[*backup.Failure](err)
	if !ok || fail.Code != "restart_pending" || fail.Phase != "start" || fail.Zone != "media" || fail.App != "gallery" ||
		!strings.Contains(err.Error(), "manager could not be reached") {
		t.Fatal(fail, err)
	}
	if !reflect.DeepEqual(report.Timings, timings) || len(report.Restarted) != 0 {
		t.Fatal(report)
	}
}

// A client that predates diskImages rejects any unfamiliar JSON field,
// losing even the restart information. Use its original handshake here.
func TestDiskImagesOnlyForClientsThatKnowThem(t *testing.T) {
	images := []backup.DiskImage{{ImageID: imageB, Reason: "full"}}
	timings := &backup.Timings{ImageBytes: 512, DiskImages: images, Zones: []backup.ZoneTiming{}}
	tr := serveTransport(t, &operations{capture: func(context.Context, backup.CaptureRequest, backup.Sink) (backup.CaptureReport, error) {
		return backup.CaptureReport{Timings: timings}, nil
	}})
	req := backup.CaptureRequest{Plan: transferPlan()}
	conn, err := net.Dial("unix", tr.socket)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	reader := bufio.NewReader(conn)
	fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: hive\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", wire.BackupCapture, wire.BackupProtocol)
	resp, err := http.ReadResponse(reader, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatal(resp, err)
	}
	resp.Body.Close()
	link := wire.NewLink(t.Context(), conn, reader)
	defer link.Close()
	if err := link.SendJSON(req); err != nil {
		t.Fatal(err)
	}
	var old backup.CaptureReply
	if err := link.ReadJSON(nil, &old); err != nil || old.Timings == nil || old.Timings.DiskImages != nil ||
		old.Timings.ImageBytes != timings.ImageBytes || old.Timings.Zones == nil {
		t.Fatal(old.Timings, err)
	}
	got, err := tr.client.Capture(t.Context(), req, new(owner).sink)
	if err != nil || got.Timings == nil || !slices.Equal(got.Timings.DiskImages, images) {
		t.Fatal(got.Timings, err)
	}
}

// A producer of the service that fails: the owner keeps nothing, and is
// told why by the service's answer.
func TestAFailedProducerIsNotKept(t *testing.T) {
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		err := sink(volumeID, func(w io.Writer) error {
			w.Write(make([]byte, 300<<10))
			return errors.New("the volume could not be read")
		})
		return backup.CaptureReport{}, err
	}})
	var kept bool
	_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, func(id string, produce func(io.Writer) error) error {
		if err := produce(io.Discard); err == nil {
			kept = true
		}
		return nil
	})
	var refused *client.Refused
	if kept || !errors.As(err, &refused) || refused.Message != "the volume could not be read" {
		t.Fatalf("kept %v: %v", kept, err)
	}
}

// A sink that returns without writing, or a source that returns without
// reading, keeps nothing.
func TestCallbacksThatDoNothing(t *testing.T) {
	tr := serveTransport(t, &operations{
		capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
			return backup.CaptureReport{}, sink(volumeID, func(w io.Writer) error { _, err := w.Write([]byte("x")); return err })
		},
		restore: func(ctx context.Context, req backup.RestoreRequest, src backup.Source) (backup.RecoveryResult, error) {
			return backup.RecoveryResult{}, src(volumeID, func(r io.Reader) error { _, err := io.Copy(io.Discard, r); return err })
		},
	})
	_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, func(string, func(io.Writer) error) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "not written") {
		t.Fatal(err)
	}
	_, err = tr.client.Restore(t.Context(), backup.RestoreRequest{Manifest: backup.Manifest{Plan: transferPlan()}}, func(string, func(io.Reader) error) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "not read") {
		t.Fatal(err)
	}
}

// The owner's command goes away while the service stops apps, and sends
// nothing and waits for nothing: the service's operation is cancelled at
// once, without waiting for a stall.
func TestTheOwnerGoesAwayDuringStops(t *testing.T) {
	quickly(t, time.Hour, time.Hour)
	stopping := make(chan struct{})
	cancelled := make(chan error, 1)
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		close(stopping)
		<-ctx.Done()
		cancelled <- context.Cause(ctx)
		return backup.CaptureReport{}, ctx.Err()
	}})
	ctx, cancel := context.WithCancel(t.Context())
	go func() { <-stopping; cancel() }()
	if _, err := tr.client.Capture(ctx, backup.CaptureRequest{Plan: transferPlan()}, new(owner).sink); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	select {
	case cause := <-cancelled:
		if !errors.Is(cause, wire.ErrClosed) {
			t.Fatal(cause)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the capture went on without its owner")
	}
}

// Long stops are not stalls: the pings of both ends keep the session.
func TestLongStopsAreNotStalls(t *testing.T) {
	quickly(t, 20*time.Millisecond, 300*time.Millisecond)
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
			return backup.CaptureReport{}, ctx.Err()
		}
		// The owner copies its shared folder for longer than a stall too.
		return backup.CaptureReport{}, sink(sharedStore, nil)
	}})
	_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, func(id string, produce func(io.Writer) error) error {
		time.Sleep(time.Second)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// An owner whose writer hangs: the service's producer is blocked, and is
// let go when the stall time is over, its operation cancelled.
func TestABlockedWriterIsGivenUp(t *testing.T) {
	quickly(t, 20*time.Millisecond, 300*time.Millisecond)
	cancelled := make(chan error, 1)
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		err := sink(volumeID, func(w io.Writer) error {
			for {
				if _, err := w.Write(make([]byte, 1<<20)); err != nil {
					return err
				}
			}
		})
		cancelled <- context.Cause(ctx)
		return backup.CaptureReport{}, err
	}})
	hung := make(chan struct{})
	defer close(hung)
	done := make(chan error, 1)
	go func() {
		_, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, func(id string, produce func(io.Writer) error) error {
			return produce(writerFunc(func(p []byte) (int, error) { <-hung; return 0, io.ErrClosedPipe }))
		})
		done <- err
	}()
	select {
	case cause := <-cancelled:
		// Either end may see the stall first: the service's write, or the
		// command, whose sink takes nothing, which then closes.
		if !errors.Is(cause, wire.ErrStalled) && !errors.Is(cause, wire.ErrClosed) {
			t.Fatal(cause)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the producer stayed blocked")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

// The service's operation hangs while it reads an artifact: the owner's
// command is let go when the stall time is over, and the operation is
// cancelled.
func TestAHungReaderIsGivenUp(t *testing.T) {
	quickly(t, 20*time.Millisecond, 300*time.Millisecond)
	cancelled := make(chan error, 1)
	tr := serveTransport(t, &operations{restore: func(ctx context.Context, req backup.RestoreRequest, src backup.Source) (backup.RecoveryResult, error) {
		err := src(volumeID, func(r io.Reader) error {
			r.Read(make([]byte, 10))
			// podman load hangs, and reads no more
			<-ctx.Done()
			cancelled <- context.Cause(ctx)
			return ctx.Err()
		})
		return backup.RecoveryResult{}, err
	}})
	_, err := tr.client.Restore(t.Context(), backup.RestoreRequest{Manifest: backup.Manifest{Plan: transferPlan()}}, func(id string, consume func(io.Reader) error) error {
		return consume(io.LimitReader(rand.Reader, 1<<30))
	})
	if err == nil {
		t.Fatal("a restore succeeded")
	}
	select {
	case cause := <-cancelled:
		if !errors.Is(cause, wire.ErrStalled) {
			t.Fatal(cause)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the hung reader was not cancelled")
	}
}

// A request is a strict document that follows the upgrade, and nothing
// else: no option, no body, no unknown field. A bad one never reaches the
// operation, and the answer does not quote it.
func TestStrictRequests(t *testing.T) {
	called := false
	tr := serveTransport(t, &operations{
		capture: func(context.Context, backup.CaptureRequest, backup.Sink) (backup.CaptureReport, error) {
			called = true
			return backup.CaptureReport{}, nil
		},
		release: func(context.Context) (backup.RecoveryResult, error) {
			called = true
			return backup.RecoveryResult{}, nil
		},
	})
	for _, path := range []string{wire.BackupCapture, wire.RecoveryRelease} {
		err := tr.client.JSON(t.Context(), "POST", path, url.Values{"output": {"/root"}}, new(any))
		var refused *client.Refused
		if !errors.As(err, &refused) || refused.Status != http.StatusBadRequest {
			t.Errorf("%s with an option: %v", path, err)
		}
	}
	for _, doc := range []string{`{"plan":{},"private":true}`, `{"plan":{}}{"private":1}`, `"private"`} {
		conn, err := net.Dial("unix", tr.socket)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "POST %s HTTP/1.1\r\nHost: hive\r\n\r\n", wire.BackupCapture)
		head := make([]byte, len("HTTP/1.1 101"))
		io.ReadFull(conn, head)
		// Skip the rest of the answer's head.
		for buf := make([]byte, 1); !bytes.HasSuffix(head, []byte("\r\n\r\n")); head = append(head, buf...) {
			if _, err := conn.Read(buf); err != nil {
				t.Fatal(err)
			}
		}
		wire.WriteFrame(conn, wire.FrameJSON, []byte(doc))
		wire.WriteFrame(conn, wire.FrameJSONEnd, nil)
		kind, payload, err := wire.ReadFrame(conn)
		conn.Close()
		if err != nil || kind != wire.FrameRefusal || strings.Contains(string(payload), "private") {
			t.Errorf("%s: %d %q %v", doc, kind, payload, err)
		}
	}
	if called {
		t.Fatal("a bad request reached its operation")
	}
}

// A sink kept after its session is over sends nothing.
func TestASinkAfterTheSession(t *testing.T) {
	var kept backup.Sink
	tr := serveTransport(t, &operations{capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
		kept = sink
		return backup.CaptureReport{}, nil
	}})
	if _, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, new(owner).sink); err != nil {
		t.Fatal(err)
	}
	if err := kept(volumeID, func(io.Writer) error { return nil }); !errors.Is(err, errSessionOver) {
		t.Fatal(err)
	}
}

func TestRelease(t *testing.T) {
	want := backup.RecoveryResult{Phase: "released", Generation: "g1", ManifestSHA256: strings.Repeat("b", 64), Apps: []string{"media/tunes"}}
	tr := serveTransport(t, &operations{release: func(context.Context) (backup.RecoveryResult, error) { return want, nil }})
	if got, err := tr.client.ReleaseRecovery(t.Context(), false); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatal(got, err)
	}
	tr = serveTransport(t, &operations{release: func(context.Context) (backup.RecoveryResult, error) {
		return backup.RecoveryResult{}, &problem{http.StatusConflict, "No recovery is held."}
	}})
	var refused *client.Refused
	if _, err := tr.client.ReleaseRecovery(t.Context(), false); !errors.As(err, &refused) || refused.Message != "No recovery is held." {
		t.Fatal(err)
	}
}

func TestReleasePreviewHasNoFallbackToRelease(t *testing.T) {
	ops := &operations{release: func(context.Context) (backup.RecoveryResult, error) {
		t.Error("preview requested a real release")
		return backup.RecoveryResult{}, errors.New("unexpected release")
	}}
	// A service with no preview must fail without falling back to POST.
	old := serveTransport(t, ops)
	if _, err := old.client.ReleaseRecovery(t.Context(), true); err == nil {
		t.Fatal("preview was accepted on a service without preview support")
	}
	for _, phase := range []string{"ready", "releasing", "released", ""} {
		want := backup.RecoveryResult{Phase: phase, Mounts: []string{"notes/inbox"}, Generation: "g1"}
		tr := serveTransport(t, &operations{release: ops.release, preview: func(context.Context) (backup.RecoveryResult, error) { return want, nil }})
		got, err := tr.client.ReleaseRecovery(t.Context(), true)
		if phase == "ready" || phase == "releasing" {
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Fatal(got, err)
			}
		} else if err == nil {
			t.Errorf("preview accepted phase %q", phase)
		}
	}
}

func TestReleaseFailureReturnsTheRecoveryPhase(t *testing.T) {
	for _, phase := range []string{"ready", "releasing"} {
		op := func(context.Context) (backup.RecoveryResult, error) {
			return backup.RecoveryResult{Phase: phase}, &problem{http.StatusConflict, "a view is missing"}
		}
		tr := serveTransport(t, &operations{release: op, preview: op})
		for _, dryRun := range []bool{false, true} {
			res, err := tr.client.ReleaseRecovery(t.Context(), dryRun)
			why, ok := errors.AsType[*client.Refused](err)
			if !ok || why.Status != http.StatusConflict || why.Message != "a view is missing" || res.Phase != phase {
				t.Fatal(res, err)
			}
		}
	}
}

// The backup routes are the owner's alone: root, a zone, a user inside a
// zone's container and anybody else are refused before anything is read
// or run, whatever the zones' table says. The owner reaches the handler.
func TestABackupIsTheOwnersAlone(t *testing.T) {
	w := start(t)
	w.install("sso = update\nshared = update\n")
	inside, _ := zone.SubIDs(ssoID)
	c := client.New(w.socket)
	plan := backup.CaptureRequest{Plan: transferPlan()}
	for _, uid := range []int{rootID, ssoID, inside + 7, sharedID, otherID, 4242} {
		w.caller.Store(int64(uid))
		sinkCalled := false
		_, errCapture := c.Capture(t.Context(), plan, func(string, func(io.Writer) error) error { sinkCalled = true; return nil })
		_, errRestore := c.Restore(t.Context(), backup.RestoreRequest{Manifest: backup.Manifest{Plan: plan.Plan}}, func(string, func(io.Reader) error) error { sinkCalled = true; return nil })
		_, errRelease := c.ReleaseRecovery(t.Context(), false)
		_, errPreview := c.ReleaseRecovery(t.Context(), true)
		for _, err := range []error{errCapture, errRestore, errRelease, errPreview} {
			var refused *client.Refused
			if !errors.As(err, &refused) || refused.Status != http.StatusForbidden || !strings.Contains(refused.Message, "hive refuses") {
				t.Errorf("ID %d: %v", uid, err)
			}
		}
		if sinkCalled {
			t.Errorf("ID %d: a callback ran", uid)
		}
	}
	if !strings.Contains(w.log.String(), `hive refuses root`) && !strings.Contains(w.log.String(), "REFUSED root: POST /v2/backup/capture") {
		t.Errorf("root's refusal is not in the log:\n%s", w.log.String())
	}
	// The owner passes the rights and meets the handler, which takes no
	// option.
	w.caller.Store(ownerID)
	for _, path := range []string{wire.BackupCapture, wire.BackupRestore, wire.RecoveryRelease} {
		var refused *client.Refused
		if err := c.JSON(t.Context(), "POST", path, url.Values{"x": {"1"}}, new(any)); !errors.As(err, &refused) || refused.Status == http.StatusForbidden || refused.Status == http.StatusNotFound {
			t.Errorf("the owner, %s: %v", path, err)
		}
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Errorf("commands were run in zones: %q", ran)
	}
	if len(w.changer.Done) != 0 || len(w.changer.Deleted) != 0 {
		t.Errorf("the machine was changed: %+v", w.changer)
	}
}

// The previous image that a release promises crosses like the running one,
// both ways; an image that no app names still does not.
func TestAPreviousImageCrosses(t *testing.T) {
	previous := strings.Repeat("4", 64)
	p := transferPlan()
	p.Apps[0].PreviousImageID = previous
	image := random(1<<20 + 3)
	tr := serveTransport(t, &operations{
		capture: func(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
			return backup.CaptureReport{}, sink(backup.ImageKey(previous), func(w io.Writer) error { _, err := w.Write(image); return err })
		},
		restore: func(ctx context.Context, req backup.RestoreRequest, src backup.Source) (backup.RecoveryResult, error) {
			return backup.RecoveryResult{}, src(backup.ImageKey(previous), func(r io.Reader) error {
				got, err := io.ReadAll(r)
				if err == nil && !bytes.Equal(got, image) {
					err = errors.New("the previous image changed on the way")
				}
				return err
			})
		},
	})
	var o owner
	if _, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: p}, o.sink); err != nil || !bytes.Equal(o.got[backup.ImageKey(previous)], image) {
		t.Fatal(err)
	}
	if _, err := tr.client.Restore(t.Context(), backup.RestoreRequest{Manifest: backup.Manifest{Plan: p}}, func(id string, consume func(io.Reader) error) error {
		return consume(bytes.NewReader(image))
	}); err != nil {
		t.Fatal(err)
	}
	// Without the promise, the same image is outside the plan.
	if _, err := tr.client.Capture(t.Context(), backup.CaptureRequest{Plan: transferPlan()}, new(owner).sink); err == nil || !strings.Contains(err.Error(), "which the plan does not have") {
		t.Fatal(err)
	}
}
