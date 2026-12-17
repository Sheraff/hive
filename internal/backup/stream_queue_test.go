package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// queueReceiver is the far end of a queue under test.
type queueReceiver struct {
	// hold runs within each send, the nth from zero. It may take time.
	hold func(n int, kind byte) error

	mu    sync.Mutex
	calls int
	got   []queueRecord // those whose send succeeded
}

type queueRecord struct {
	kind    byte
	payload string
}

func (r *queueReceiver) send(kind byte, payload []byte) error {
	r.mu.Lock()
	n := r.calls
	r.calls++
	r.mu.Unlock()
	before := string(payload)
	if r.hold != nil {
		if err := r.hold(n, kind); err != nil {
			return err
		}
	}
	if string(payload) != before {
		return errors.New("the payload changed during its send")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, queueRecord{kind, before})
	return nil
}

func (r *queueReceiver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// text is everything received: data as it is, control records in brackets.
func (r *queueReceiver) text() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var b strings.Builder
	for _, x := range r.got {
		if x.kind == 'D' {
			b.WriteString(x.payload)
		} else {
			fmt.Fprintf(&b, "<%c%s>", x.kind, x.payload)
		}
	}
	return b.String()
}

// slowData makes every data record take d to send.
func slowData(d time.Duration) func(int, byte) error {
	return func(_ int, kind byte) error {
		if kind == 'D' {
			time.Sleep(d)
		}
		return nil
	}
}

// frozen blocks every send until open is called.
func frozen() (hold func(int, byte) error, open func()) {
	gate := make(chan struct{})
	return func(int, byte) error { <-gate; return nil }, sync.OnceFunc(func() { close(gate) })
}

func queueWrite(t *testing.T, q *streamQueue, data string) {
	t.Helper()
	if n, err := q.Write([]byte(data)); n != len(data) || err != nil {
		t.Fatalf("wrote %d of %d bytes: %v", n, len(data), err)
	}
}

// queueWriteFails wants a Write that queues n bytes of data, then fails.
func queueWriteFails(t *testing.T, q *streamQueue, data string, n int, want error) {
	t.Helper()
	if got, err := q.Write([]byte(data)); got != n || !errors.Is(err, want) {
		t.Fatalf("wrote %d bytes: %v; want %d: %v", got, err, n, want)
	}
}

func queueControl(t *testing.T, q *streamQueue, kind byte, payload string) {
	t.Helper()
	if err := q.control(kind, []byte(payload)); err != nil {
		t.Fatal(err)
	}
}

func queueDrain(t *testing.T, q *streamQueue) {
	t.Helper()
	if err := q.drain(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func queueWaited(t *testing.T, q *streamQueue, want time.Duration) {
	t.Helper()
	if got := q.waited(); got != want {
		t.Fatalf("waited %s, want %s", got, want)
	}
}

func tookExactly(t *testing.T, start time.Time, want time.Duration) {
	t.Helper()
	if got := time.Since(start); got != want {
		t.Fatalf("took %s, want %s", got, want)
	}
}

// queueFailed wants every call to report the queue's failure.
func queueFailed(t *testing.T, q *streamQueue, want error) {
	t.Helper()
	queueWriteFails(t, q, "x", 0, want)
	queueWriteFails(t, q, "", 0, want)
	if err := q.control('E', nil); !errors.Is(err, want) {
		t.Fatalf("control: %v, want %v", err, want)
	}
	if err := q.drain(context.Background()); !errors.Is(err, want) {
		t.Fatalf("drain: %v, want %v", err, want)
	}
}

// Every split of archives below, at, just over and far over the capacity
// arrives whole and in order, with the control records between the same
// bytes.
func TestStreamQueueKeepsOrder(t *testing.T) {
	const letters = "abcdefghijklmnopqrstuvwxyz"
	for _, capacity := range []int{1, 2, 7, 8, 9} {
		for split := 1; split <= 10; split++ {
			t.Run(fmt.Sprintf("capacity %d split %d", capacity, split), func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					sizes := []int{1, 7, 8, 9, 16, 17, 60}
					r := &queueReceiver{hold: func(int, byte) error { time.Sleep(time.Millisecond); return nil }}
					q := newStreamQueue(context.Background(), make([]byte, capacity), 2*len(sizes), 0, r.send)
					defer q.close()
					var want strings.Builder
					for i, size := range sizes {
						name := fmt.Sprint(i)
						data := strings.Repeat(letters, 1+size/len(letters))[:size]
						fmt.Fprintf(&want, "<B%s>%s<E%s>", name, data, name)
						queueControl(t, q, 'B', name)
						for part := range slices.Chunk([]byte(data), split) {
							queueWrite(t, q, string(part))
						}
						queueControl(t, q, 'E', name)
					}
					queueDrain(t, q)
					if got := r.text(); got != want.String() {
						t.Fatalf("got  %s\nwant %s", got, want.String())
					}
					if q.peak() != capacity {
						t.Fatalf("peak %d, want %d", q.peak(), capacity)
					}
				})
			})
		}
	}
}

// Short writes are sent together, in chunks of at most 128 KiB that also
// end where the ring does.
func TestStreamQueueChunks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const k = 1 << 10
		gate := make(chan struct{})
		r := &queueReceiver{hold: func(_ int, kind byte) error {
			if kind == 'H' {
				<-gate
			}
			return nil
		}}
		q := newStreamQueue(context.Background(), make([]byte, 300*k), 3, 0, r.send)
		defer q.close()
		for _, size := range []int{300 * k, 40 * k, 300 * k} {
			queueControl(t, q, 'H', "")
			for range size / 512 {
				queueWrite(t, q, strings.Repeat("x", 512))
			}
			gate <- struct{}{}
			queueDrain(t, q)
		}
		var sizes []int
		for _, x := range r.got {
			if x.kind == 'D' {
				sizes = append(sizes, len(x.payload)/k)
			}
		}
		if want := []int{128, 128, 44, 40, 128, 128, 4, 40}; !slices.Equal(sizes, want) {
			t.Fatalf("chunks of %v KiB, want %v", sizes, want)
		}
	})
}

// With real concurrency, for the race detector.
func TestStreamQueueConcurrent(t *testing.T) {
	random := rand.New(rand.NewPCG(1, 2))
	var got bytes.Buffer
	var ends []int
	q := newStreamQueue(context.Background(), make([]byte, 200_001), 20, 0, func(kind byte, payload []byte) error {
		if kind != 'D' {
			ends = append(ends, got.Len())
		} else if len(payload) == 0 || len(payload) > streamChunk {
			return fmt.Errorf("a data record of %d bytes", len(payload))
		}
		if kind == 'D' {
			got.Write(payload)
		}
		return nil
	})
	defer q.close()
	var want []byte
	var wantEnds []int
	for range 20 {
		for range 8 {
			part := make([]byte, 1+random.IntN(100_000))
			for i := range part {
				part[i] = byte(random.Uint32())
			}
			want = append(want, part...)
			if n, err := q.Write(part); n != len(part) || err != nil {
				t.Fatal(n, err)
			}
			clear(part) // the queue has its own copy
			q.waited()
		}
		queueControl(t, q, 'E', "")
		wantEnds = append(wantEnds, len(want))
	}
	queueDrain(t, q)
	q.close()
	if !bytes.Equal(got.Bytes(), want) || !slices.Equal(ends, wantEnds) {
		t.Fatalf("got %d bytes, want %d, or their content or archive ends differ", got.Len(), len(want))
	}
	if q.peak() > 200_001 {
		t.Fatal("peak", q.peak())
	}
}

// With the receiver frozen, archives that fill the buffer to the last byte
// are taken without a wait, with their last end record. So the app can
// restart at once, and what is queued still arrives later.
func TestStreamQueueExactFitNeedsNoReceiver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold, open := frozen()
		r := &queueReceiver{hold: hold}
		q := newStreamQueue(context.Background(), make([]byte, 8), 4, 5*time.Second, r.send)
		defer q.close()
		defer open()
		start := time.Now()
		queueControl(t, q, 'B', "a")
		queueWrite(t, q, "1")
		queueWrite(t, q, "23")
		queueControl(t, q, 'E', "a")
		queueControl(t, q, 'B', "b")
		queueWrite(t, q, "4567")
		queueWrite(t, q, "8")
		queueWrite(t, q, "")
		queueControl(t, q, 'E', "b")
		tookExactly(t, start, 0)
		if r.text() != "" {
			t.Fatalf("received %q from a frozen receiver", r.text())
		}

		// The app runs again. Time is no longer charged.
		time.Sleep(time.Hour)
		open()
		queueDrain(t, q)
		if got := r.text(); got != "<Ba>123<Ea><Bb>45678<Eb>" {
			t.Fatal(got)
		}
		queueWaited(t, q, 0)
		if q.peak() != 8 {
			t.Fatal("peak", q.peak())
		}
	})
}

// One byte more has to wait, until the receiver has finished with some.
func TestStreamQueueOneByteOver(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold, open := frozen()
		r := &queueReceiver{hold: hold}
		q := newStreamQueue(context.Background(), make([]byte, 8), 1, 5*time.Second, r.send)
		defer q.close()
		defer open()
		queueWrite(t, q, "12345678")
		returned := make(chan error, 1)
		go func() {
			n, err := q.Write([]byte("9"))
			if err == nil && n != 1 {
				err = fmt.Errorf("wrote %d bytes", n)
			}
			returned <- err
		}()
		time.Sleep(2 * time.Second)
		synctest.Wait()
		select {
		case err := <-returned:
			t.Fatal("the write did not wait:", err)
		default:
		}
		queueWaited(t, q, 2*time.Second) // the wait that still goes on
		open()
		if err := <-returned; err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Minute)
		queueWaited(t, q, 2*time.Second)
		queueDrain(t, q)
		if got := r.text(); got != "123456789" || q.peak() != 8 {
			t.Fatal(got, q.peak())
		}
	})
}

// One large Write whose receiver always makes some progress still ends
// when its waits add up to the limit.
func TestStreamQueueLimitIsCumulativeInOneWrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: slowData(time.Second)}
		q := newStreamQueue(context.Background(), make([]byte, 3), 0, 5*time.Second, r.send)
		defer q.close()
		start := time.Now()
		// Three bytes at once, then three after each of four waits.
		queueWriteFails(t, q, strings.Repeat("x", 100), 15, errBufferWait)
		tookExactly(t, start, 5*time.Second)
		queueWaited(t, q, 5*time.Second)
		queueFailed(t, q, errBufferWait)
		queueWaited(t, q, 5*time.Second)
	})
}

// Neither a byte that gets through, nor a new Write, nor a new archive
// starts the limit afresh.
func TestStreamQueueLimitSpansArchives(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: slowData(time.Second)}
		q := newStreamQueue(context.Background(), make([]byte, 4), 100, 5*time.Second, r.send)
		defer q.close()
		start := time.Now()
		for i := range 8 { // four that fit, then four that wait a second each
			queueControl(t, q, 'B', "")
			queueWrite(t, q, "x")
			queueControl(t, q, 'E', "")
			queueWaited(t, q, time.Duration(max(0, i-3))*time.Second)
		}
		queueControl(t, q, 'B', "")
		queueWriteFails(t, q, "x", 0, errBufferWait)
		tookExactly(t, start, 5*time.Second)
		queueWaited(t, q, 5*time.Second)
	})
}

// The producer's other work costs nothing, and gives nothing back.
func TestStreamQueueChargesOnlyWaits(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: slowData(2 * time.Second)}
		q := newStreamQueue(context.Background(), make([]byte, 4), 2, 5*time.Second, r.send)
		defer q.close()
		queueWrite(t, q, "1111")
		queueWrite(t, q, "2222")
		queueWaited(t, q, 2*time.Second)

		time.Sleep(time.Second) // during a send
		queueWaited(t, q, 2*time.Second)
		time.Sleep(time.Hour) // with nothing to send
		queueControl(t, q, 'E', "")
		queueControl(t, q, 'B', "")
		queueWaited(t, q, 2*time.Second)

		queueWrite(t, q, "3333")
		queueWrite(t, q, "4444")
		queueWaited(t, q, 4*time.Second)

		start := time.Now()
		queueDrain(t, q)
		tookExactly(t, start, 2*time.Second)
		queueWaited(t, q, 4*time.Second)

		queueWrite(t, q, "5555")
		start = time.Now()
		queueWriteFails(t, q, "6666", 0, errBufferWait)
		tookExactly(t, start, time.Second)
		queueWaited(t, q, 5*time.Second)
	})
}

// A slow receiver that the buffer keeps ahead of costs nothing at all.
func TestStreamQueueSlowReceiverWithRoom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: slowData(time.Hour)}
		q := newStreamQueue(context.Background(), make([]byte, 8), 0, time.Nanosecond, r.send)
		defer q.close()
		for range 3 {
			queueWrite(t, q, "12345678")
			queueDrain(t, q)
		}
		queueWaited(t, q, 0)
	})
}

// Space that comes back is usable in full and without a wait, but only
// what was left of the limit remains.
func TestStreamQueueRecoveredSpace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := make(chan struct{})
		r := &queueReceiver{hold: func(n int, _ byte) error {
			switch n {
			case 0:
				time.Sleep(4 * time.Second)
			case 1:
			default:
				<-gate
			}
			return nil
		}}
		q := newStreamQueue(context.Background(), make([]byte, 8), 1, 5*time.Second, r.send)
		defer q.close()
		defer close(gate)
		queueWrite(t, q, "12345678")
		queueWrite(t, q, "abcdefgh")
		queueWaited(t, q, 4*time.Second)
		queueDrain(t, q)

		start := time.Now()
		queueWrite(t, q, "ABC")
		queueWrite(t, q, "DEFGH")
		queueControl(t, q, 'E', "")
		tookExactly(t, start, 0)
		queueWaited(t, q, 4*time.Second)

		queueWriteFails(t, q, "I", 0, errBufferWait)
		tookExactly(t, start, time.Second)
		queueWaited(t, q, 5*time.Second)
	})
}

// The outcome around each limit is exact. When space and the deadline come
// at the same instant, the deadline wins, whichever goroutine runs first.
func TestStreamQueueDeadlines(t *testing.T) {
	const s = time.Second
	for _, tc := range []struct {
		name          string
		limit         time.Duration
		first, second time.Duration // how long the two waits would take
		want          error
		waited        time.Duration
	}{
		{"just in time", 5 * s, 3 * s, 2*s - 1, nil, 5*s - 1},
		{"at the limit", 5 * s, 3 * s, 2 * s, errBufferWait, 5 * s},
		{"just late", 5 * s, 3 * s, 2*s + 1, errBufferWait, 5 * s},
		{"no limit, progress in time", 0, 89 * s, 90*s - 1, nil, 179*s - 1},
		{"no limit, stall", 0, 89 * s, 90 * s, errReceiverStalled, 179 * s},
		{"long limit, stall first", 600 * s, 89 * s, 90 * s, errReceiverStalled, 179 * s},
		{"long limit, limit first", 120 * s, 89 * s, 31 * s, errBufferWait, 120 * s},
		{"both at once", 179 * s, 89 * s, 90 * s, errBufferWait, 179 * s},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for range 50 {
				synctest.Test(t, func(t *testing.T) {
					r := &queueReceiver{hold: func(n int, _ byte) error {
						time.Sleep([]time.Duration{tc.first, tc.second, 0}[n])
						return nil
					}}
					q := newStreamQueue(context.Background(), make([]byte, 4), 0, tc.limit, r.send)
					defer q.close()
					start := time.Now()
					queueWrite(t, q, "1111")
					queueWrite(t, q, "2222")
					queueWaited(t, q, tc.first)
					if tc.want == nil {
						queueWrite(t, q, "3333")
						queueDrain(t, q)
						if got := r.text(); got != "111122223333" {
							t.Fatal(got)
						}
					} else {
						queueWriteFails(t, q, "3333", 0, tc.want)
					}
					tookExactly(t, start, tc.waited)
					queueWaited(t, q, tc.waited)
				})
			}
		})
	}
}

// A wait that reaches its limit is reported as such, even when the sender
// fails or the run is cancelled at that instant.
func TestStreamQueueDeadlineOutranksOtherFailures(t *testing.T) {
	boom := errors.New("boom")
	for _, name := range []string{"sender", "cancel"} {
		t.Run(name, func(t *testing.T) {
			for range 50 {
				synctest.Test(t, func(t *testing.T) {
					ctx, cancel := context.WithCancelCause(context.Background())
					defer cancel(nil)
					r := &queueReceiver{hold: func(int, byte) error {
						time.Sleep(5 * time.Second)
						if name == "sender" {
							return boom
						}
						cancel(boom)
						return nil
					}}
					q := newStreamQueue(ctx, make([]byte, 4), 0, 5*time.Second, r.send)
					defer q.close()
					queueWriteFails(t, q, "12345", 4, errBufferWait)
					queueWaited(t, q, 5*time.Second)
				})
			}
		})
	}
}

// Without a limit, waits may add up to any time while bytes keep leaving.
func TestStreamQueueWithoutLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: slowData(80 * time.Second)}
		q := newStreamQueue(context.Background(), make([]byte, 4), 0, 0, r.send)
		defer q.close()
		queueWrite(t, q, strings.Repeat("x", 44))
		queueWaited(t, q, 800*time.Second)
		queueDrain(t, q)
		if got := r.text(); len(got) != 44 {
			t.Fatalf("received %d bytes", len(got))
		}
	})
}

// Control records that get through free no space, so they do not put off a
// stall.
func TestStreamQueueControlRecordsAreNoProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: func(int, byte) error { time.Sleep(60 * time.Second); return nil }}
		q := newStreamQueue(context.Background(), make([]byte, 4), 1, 0, r.send)
		defer q.close()
		queueControl(t, q, 'B', "")
		start := time.Now()
		queueWriteFails(t, q, "12345", 4, errReceiverStalled)
		tookExactly(t, start, 90*time.Second)
		if r.text() != "<B>" {
			t.Fatal(r.text())
		}
	})
}

// A negative limit, such as a miscounted remainder, allows no wait. It
// must not mean no limit.
func TestStreamQueueNegativeLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: slowData(time.Second)}
		q := newStreamQueue(context.Background(), make([]byte, 4), 0, -1, r.send)
		defer q.close()
		start := time.Now()
		queueWrite(t, q, "1234")
		queueWriteFails(t, q, "5", 0, errBufferWait)
		tookExactly(t, start, 0)
	})
}

func TestStreamQueueSenderError(t *testing.T) {
	boom := errors.New("boom")
	fails := func(int, byte) error { time.Sleep(2 * time.Second); return boom }

	// The producer waits for space.
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: fails}
		q := newStreamQueue(context.Background(), make([]byte, 4), 1, 5*time.Second, r.send)
		defer q.close()
		start := time.Now()
		queueWriteFails(t, q, "123456", 4, boom)
		tookExactly(t, start, 2*time.Second)
		queueWaited(t, q, 2*time.Second)
		queueFailed(t, q, boom)
		time.Sleep(time.Hour)
		if r.count() != 1 {
			t.Fatalf("%d sends after a failed one", r.count()-1)
		}
	})

	// It is seen with room in the buffer too, also from a control record.
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: fails}
		q := newStreamQueue(context.Background(), make([]byte, 8), 2, 5*time.Second, r.send)
		defer q.close()
		queueControl(t, q, 'B', "")
		queueWrite(t, q, "1234")
		time.Sleep(3 * time.Second)
		queueFailed(t, q, boom)
		queueWaited(t, q, 0)
		if r.count() != 1 {
			t.Fatalf("%d sends after a failed one", r.count()-1)
		}
	})

	// And by a drain under way.
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: fails}
		q := newStreamQueue(context.Background(), make([]byte, 8), 0, 5*time.Second, r.send)
		defer q.close()
		start := time.Now()
		queueWrite(t, q, "1234")
		if err := q.drain(context.Background()); !errors.Is(err, boom) {
			t.Fatal(err)
		}
		tookExactly(t, start, 2*time.Second)
	})
}

// Cancelling releases the producer at once, even while a send is blocked
// that nobody has interrupted yet.
func TestStreamQueueCancel(t *testing.T) {
	gone := errors.New("the receiver is gone")

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		hold, open := frozen()
		r := &queueReceiver{hold: hold}
		q := newStreamQueue(ctx, make([]byte, 4), 2, 5*time.Second, r.send)
		defer q.close()
		defer open()
		time.AfterFunc(3*time.Second, func() { cancel(gone) })
		start := time.Now()
		queueWriteFails(t, q, "123456", 4, gone)
		tookExactly(t, start, 3*time.Second)
		queueWaited(t, q, 3*time.Second)
		queueFailed(t, q, gone)
		open()
		q.close()
		if r.count() != 1 {
			t.Fatalf("%d sends after the cancel", r.count()-1)
		}
	})

	// A cancel counts for the very next call, and for a drain under way.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancelCause(context.Background())
		defer cancel(nil)
		hold, open := frozen()
		r := &queueReceiver{hold: hold}
		q := newStreamQueue(ctx, make([]byte, 4), 1, 5*time.Second, r.send)
		defer q.close()
		defer open()
		queueWrite(t, q, "1")
		drained := make(chan error, 1)
		go func() { drained <- q.drain(context.Background()) }()
		synctest.Wait()
		cancel(gone)
		queueFailed(t, q, gone)
		if err := <-drained; !errors.Is(err, gone) {
			t.Fatal(err)
		}
	})

	// Nothing is sent if it came first.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := &queueReceiver{}
		q := newStreamQueue(ctx, make([]byte, 4), 1, 5*time.Second, r.send)
		defer q.close()
		queueFailed(t, q, context.Canceled)
		synctest.Wait()
		if r.count() != 0 {
			t.Fatalf("%d sends", r.count())
		}
	})

	// The end of the copy window is a cancel too.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 7*time.Second)
		defer cancel()
		r := &queueReceiver{hold: slowData(2 * time.Second)}
		q := newStreamQueue(ctx, make([]byte, 4), 0, 0, r.send)
		defer q.close()
		start := time.Now()
		queueWriteFails(t, q, strings.Repeat("x", 100), 16, context.DeadlineExceeded)
		tookExactly(t, start, 7*time.Second)
	})
}

// A drain that gives up leaves the queue at work.
func TestStreamQueueDrainDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold, open := frozen()
		r := &queueReceiver{hold: hold}
		q := newStreamQueue(context.Background(), make([]byte, 8), 1, 5*time.Second, r.send)
		defer q.close()
		defer open()
		queueWrite(t, q, "1234")
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		start := time.Now()
		if err := q.drain(ctx); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		tookExactly(t, start, time.Minute)
		queueWrite(t, q, "5678")
		queueControl(t, q, 'E', "")
		open()
		queueDrain(t, q)
		if got := r.text(); got != "12345678<E>" {
			t.Fatal(got)
		}
		// With nothing left to wait for, its deadline does not matter.
		if err := q.drain(ctx); err != nil {
			t.Fatal(err)
		}
		queueWaited(t, q, 0)
	})
}

// A drain also waits for the last control record, and for the end of its
// send.
func TestStreamQueueDrainWaitsForControlRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := &queueReceiver{hold: func(int, byte) error { time.Sleep(time.Second); return nil }}
		q := newStreamQueue(context.Background(), make([]byte, 8), 2, 5*time.Second, r.send)
		defer q.close()
		start := time.Now()
		queueDrain(t, q) // nothing yet
		tookExactly(t, start, 0)
		queueControl(t, q, 'B', "")
		queueControl(t, q, 'E', "")
		queueDrain(t, q)
		tookExactly(t, start, 2*time.Second)
		if got := r.text(); got != "<B><E>" {
			t.Fatal(got)
		}
	})
}

// close releases the producer at once and returns only when the sender
// has. The pool is not touched again.
func TestStreamQueueClose(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold, open := frozen()
		r := &queueReceiver{hold: hold}
		pool := make([]byte, 4)
		q := newStreamQueue(context.Background(), pool, 1, 5*time.Second, r.send)
		defer q.close()
		defer open()
		queueWrite(t, q, "1234")
		queueControl(t, q, 'E', "")
		type result struct {
			n   int
			err error
		}
		wrote := make(chan result, 1)
		go func() {
			n, err := q.Write([]byte("5678"))
			wrote <- result{n, err}
		}()
		time.Sleep(time.Second)
		closed := make(chan struct{})
		go func() { q.close(); close(closed) }()
		if got := <-wrote; got.n != 0 || !errors.Is(got.err, errQueueClosed) {
			t.Fatal(got)
		}
		queueWaited(t, q, time.Second)
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("close returned during a send")
		default:
		}
		open()
		<-closed
		queueFailed(t, q, errQueueClosed)
		q.close()
		if r.text() != "1234" || r.count() != 1 || string(pool) != "1234" {
			t.Fatalf("received %q in %d sends, pool %q", r.text(), r.count(), pool)
		}
	})
}

// Control records have storage of their own: they fit next to a full pool,
// do not count as data and never wait. Their number is fixed for the life
// of the queue, so a wrong count fails every time and not only when the
// receiver is slow.
func TestStreamQueueControlRecords(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		hold, open := frozen()
		r := &queueReceiver{hold: hold}
		q := newStreamQueue(context.Background(), make([]byte, 1), 3, 5*time.Second, r.send)
		defer q.close()
		defer open()
		start := time.Now()
		queueWrite(t, q, "1")
		payload := []byte("one")
		for _, text := range []string{"one", "two", "six"} {
			copy(payload, text)
			if err := q.control('E', payload); err != nil {
				t.Fatal(err)
			}
		}
		clear(payload)
		tookExactly(t, start, 0)
		queueWaited(t, q, 0)
		if q.peak() != 1 {
			t.Fatal("peak", q.peak())
		}
		open()
		queueDrain(t, q)
		if got := r.text(); got != "1<Eone><Etwo><Esix>" {
			t.Fatal(got)
		}
		err := q.control('E', nil)
		if err == nil || !strings.Contains(err.Error(), "more than the 3 ") {
			t.Fatal(err)
		}
		queueFailed(t, q, err)
	})

	for _, tc := range []struct {
		name string
		kind byte
		size int
		want string
	}{
		{"largest", 'M', streamChunk, ""},
		{"too large", 'M', streamChunk + 1, "the limit is"},
		{"data", 'D', 1, "data kind"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := &queueReceiver{}
				q := newStreamQueue(context.Background(), make([]byte, 1), 1, 5*time.Second, r.send)
				defer q.close()
				err := q.control(tc.kind, make([]byte, tc.size))
				if tc.want == "" {
					if err != nil {
						t.Fatal(err)
					}
					queueDrain(t, q)
					return
				}
				if err == nil || !strings.Contains(err.Error(), tc.want) {
					t.Fatal(err)
				}
				queueFailed(t, q, err)
				synctest.Wait()
				if r.count() != 0 {
					t.Fatal("it was sent")
				}
			})
		})
	}
}
