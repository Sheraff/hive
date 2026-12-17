package backup

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Hand one end to the real owner code, which closes it. Keep a deadline
// at the test end so a protocol deadlock always fails the test.
func streamPair(t *testing.T) (int, *os.File) {
	t.Helper()
	pair, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	f := os.NewFile(uintptr(pair[1]), "receiver")
	t.Cleanup(func() { f.Close() })
	if err := f.SetDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	return pair[0], f
}

func readRecord(t *testing.T, f *os.File) (byte, []byte) {
	t.Helper()
	var header [5]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		t.Fatal(err)
	}
	size := binary.BigEndian.Uint32(header[1:])
	if size == 0 || size > maxManifest {
		t.Fatalf("bad record size %d", size)
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(f, b); err != nil {
		t.Fatal(err)
	}
	return header[0], b
}

func answerRecord(t *testing.T, f *os.File, kind byte, data []byte) {
	t.Helper()
	sum := sumOf(append([]byte{kind}, data...))
	if _, err := f.Write(append([]byte{'A', 0, 0, 0, 64}, sum...)); err != nil {
		t.Fatal(err)
	}
}

func TestStreamChecksLockLimitBeforeExport(t *testing.T) {
	const n = 512 << 20
	if lockAllowance(n) == nil {
		t.Skip("the full trial buffer fits in this process's allowance")
	}
	f := newFixture(t)
	fd, peer := streamPair(t)
	result, err := PrepareStream(t.Context(), f.plan, fd, n, true, f, accept)
	wantFailure(t, err, "buffer_unavailable", PhasePlan, "", "")
	if f.captures != 0 || result.Timings == nil || result.Timings.Zones == nil || len(result.Timings.Zones) != 0 {
		t.Fatalf("capture attempted despite inadequate memory limit: %+v", result)
	}
	var b [1]byte
	if n, err := peer.Read(b[:]); n != 0 || err != io.EOF {
		t.Fatalf("the receiver should only see EOF, got %d bytes, %v", n, err)
	}
}

func TestStreamThroughSocket(t *testing.T) {
	if lockAllowance(os.Getpagesize()) != nil {
		t.Skip("no allowance to lock one page")
	}
	f := newFixture(t)
	f.streams(nil, nil)
	fd, peer := streamPair(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var result Result
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		result, err = PrepareStream(ctx, f.plan, fd, os.Getpagesize(), true, f, accept)
	}()

	var hello streamHello
	var controls []byte
	var ends, zone []streamEnd
	var manifest []byte
	var current streamBegin
	var payload bytes.Buffer
	nonces := map[string]bool{}
	for {
		kind, data := readRecord(t, peer)
		switch kind {
		case 'H':
			if json.Unmarshal(data, &hello) != nil || hello.Version != 1 || hello.PlanSHA256 != f.plan.SHA256() || hello.BufferBytes != os.Getpagesize() {
				t.Fatalf("bad hello: %s", data)
			}
			nonces[hello.Nonce] = true
			ends = []streamEnd{}
		case 'B':
			current = streamBegin{}
			if json.Unmarshal(data, &current) != nil || current.ID == "" {
				t.Fatalf("bad archive header: %s", data)
			}
			payload.Reset()
			continue
		case 'D':
			if len(data) > streamChunk {
				t.Fatalf("oversized data frame: %d", len(data))
			}
			payload.Write(data)
			continue
		case 'E':
			var got streamEnd
			if json.Unmarshal(data, &got) != nil || got != (streamEnd{current.ID, int64(payload.Len()), sumOf(payload.Bytes())}) {
				t.Fatalf("wrong archive summary: %s", data)
			}
			ends = append(ends, got)
			zone = append(zone, got)
			continue
		case 'L', 'Z', 'C':
			var r streamSummary
			if json.Unmarshal(data, &r) != nil || r.Generation != hello.Generation || r.PlanSHA256 != hello.PlanSHA256 ||
				r.Seq != len(controls) || r.Nonce == "" || nonces[r.Nonce] {
				t.Fatalf("bad checkpoint: %s", data)
			}
			nonces[r.Nonce] = true
			switch kind {
			case 'L':
				if len(ends) != 5 || !slices.Equal(r.Archives, ends) || r.NextZone != "notes" {
					t.Fatalf("live: %+v", r)
				}
				ends = ends[:0]
			case 'Z':
				if len(zone) != 1 || !slices.Equal(r.Archives, zone) || r.Zone != "notes" || r.NextZone != "tunes" {
					t.Fatalf("between zones: %+v", r)
				}
			case 'C':
				if len(ends) != 2 || !slices.Equal(r.Archives, ends) || r.NextZone != "" {
					t.Fatalf("cold: %+v", r)
				}
			}
			zone = nil
		case 'M':
			manifest = data
			continue
		case 'K':
			if !bytes.Equal(data, checksumLine(sumOf(manifest))) {
				t.Fatal("wrong manifest checksum line")
			}
		default:
			t.Fatalf("unexpected frame %q", kind)
		}
		controls = append(controls, kind)
		answerRecord(t, peer, kind, data)
		if kind == 'K' {
			break
		}
	}
	<-done
	if err != nil || string(controls) != "HLZCK" || result.Generation != hello.Generation || result.Directory != "" || result.ManifestSHA256 != sumOf(manifest) {
		t.Fatalf("controls %s, result %+v, error %v", controls, result, err)
	}
	m, decodeErr := decodeManifest(manifest, streamed)
	if decodeErr != nil || !reflect.DeepEqual(result.Artifacts, m.Artifacts) {
		t.Fatalf("invalid manifest: %v", decodeErr)
	}
}

func TestReceiverCannotReplayOrInventApproval(t *testing.T) {
	for _, fault := range []string{"reject", "replay", "too long", "truncated", "disconnect"} {
		t.Run(fault, func(t *testing.T) {
			f := newFixture(t)
			// A live-only run still needs confirmation. No locked pool.
			f.plan.Apps, f.plan.Mounts, f.plan.Stores = f.plan.Apps[:1], f.plan.Mounts[:1], f.plan.Stores[:1]
			f.plan.Stops, f.plan.Scope = []Stop{}, Scope{Zone: "logs"}
			f.capture = func(_ context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return CaptureReport{}, sink(ImageKey(imgC), image(imgC))
			}
			fd, peer := streamPair(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := PrepareStream(ctx, f.plan, fd, 512<<20, false, f, accept)
				done <- err
			}()
			kind, hello := readRecord(t, peer)
			if kind != 'H' {
				t.Fatal("missing hello")
			}
			answerRecord(t, peer, kind, hello)
			for kind != 'L' {
				kind, _ = readRecord(t, peer)
			}
			switch fault {
			case "reject":
				peer.Write([]byte{'X', 0, 0, 0, 0})
			case "replay":
				answerRecord(t, peer, 'H', hello)
			case "too long":
				peer.Write([]byte{'A', 255, 255, 255, 255})
			case "truncated":
				peer.Write([]byte{'A', 0, 0, 0, 64, '0'})
				peer.Close()
			case "disconnect":
				peer.Close()
			}
			err := <-done
			if why, ok := errors.AsType[*Failure](err); !ok || why.Code != "receiver_failed" {
				t.Fatalf("wanted receiver failure, got %v", err)
			}
		})
	}
}

// Exercise the real socket and both production paths. The queue tests
// separately check the exact arithmetic with a synthetic clock. Here a
// regression to the 90-second stall timeout must fail in seconds.
func TestPrepareStreamBoundsAStoppedZone(t *testing.T) {
	if lockAllowance(os.Getpagesize()) != nil {
		t.Skip("no allowance to lock one page")
	}
	template := newFixture(t)
	for _, root := range []string{template.vault, template.pg} {
		writeTree(t, root, map[string]string{"full": string(bytes.Repeat([]byte{'a'}, 1<<20))})
	}
	for _, tc := range []struct {
		after byte
		id    string
		zones []string
	}{
		{'L', "notes/shared/vault", []string{"notes"}},
		{'Z', "tunes/volume/pg", []string{"notes", "tunes"}},
	} {
		t.Run(tc.id, func(t *testing.T) {
			t.Parallel()
			f := *template
			f.streams(nil, nil)
			var zones []string
			capture := f.capture
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				check := req.Checkpoint
				req.Checkpoint = func(zone string) error {
					if err := check(zone); err != nil {
						return err
					}
					zones = append(zones, zone)
					return nil
				}
				report, err := capture(ctx, req, sink)
				report.Timings = &Timings{}
				for _, z := range zones {
					report.Timings.Zones = append(report.Timings.Zones, ZoneTiming{Zone: z})
				}
				return report, err
			}
			fd, peer := streamPair(t)
			if err := unix.SetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_SNDBUF, 16<<10); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			done := make(chan struct{})
			var r Result
			var err error
			go func() {
				defer close(done)
				r, err = PrepareStream(ctx, f.plan, fd, os.Getpagesize(), true, &f, accept)
			}()
			// Leave the socket open and take no byte of this zone.
			for {
				kind, data := readRecord(t, peer)
				if kind == 'H' || kind == 'L' || kind == 'Z' {
					answerRecord(t, peer, kind, data)
				}
				if kind == tc.after {
					break
				}
			}
			<-done
			i := len(tc.zones) - 1
			wantFailure(t, err, "buffer_wait_exceeded", "copy", tc.zones[i], tc.id)
			if r.Generation != "" || !slices.Equal(zones, tc.zones) || len(r.Timings.Zones) != len(zones) {
				t.Fatalf("zones %v, result %+v", zones, r)
			}
			if z := r.Timings.Zones[i]; z.BufferWaitMS < 5000 || z.BufferWaitMS >= 10000 || z.PeakBufferedBytes != int64(os.Getpagesize()) {
				t.Fatalf("wrong budget or buffer size: %+v", z)
			}
		})
	}
}

// A failure draining an already restarted zone blocks the next stop or,
// for the last zone, the final confirmation. The copy itself succeeded.
func TestStreamDrainFailurePhase(t *testing.T) {
	for _, tc := range []struct{ next, phase string }{{"tunes", phaseBeforeStop}, {"", phaseVerify}} {
		t.Run(tc.phase, func(t *testing.T) {
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			q := newStreamQueue(ctx, make([]byte, 8), 0, zoneBufferWait, func(byte, []byte) error {
				return errPeerGone
			})
			defer q.close()
			s := streamCapture{peer: &streamChannel{ctx: ctx, cancel: cancel}, zone: "notes", queue: q}
			if _, err := q.Write([]byte("last")); err != nil {
				t.Fatal(err)
			}
			err := s.confirm(tc.next)
			wantFailure(t, err, "receiver_failed", tc.phase, tc.next, "")
			if !errors.Is(err, errPeerGone) {
				t.Fatal(err)
			}
		})
	}
}

// Even if the sender is in the middle of a frame, a refusal in the
// opposite direction must release it without waiting for the socket timeout.
func TestReceiverRefusalInterruptsBlockedWrite(t *testing.T) {
	fd, f := streamPair(t)
	file, err := streamSocket(fd)
	if err != nil {
		t.Fatal(err)
	}
	c := newStreamChannel(t.Context(), file)
	defer c.close()
	done := make(chan error, 1)
	go func() { done <- c.send('M', make([]byte, 2<<20)) }()
	var b [6]byte
	if _, err := io.ReadFull(f, b[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Write([]byte{'X', 0, 0, 0, 0}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errPeerRefused) {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("receiver refusal left a write blocked")
	}
}
