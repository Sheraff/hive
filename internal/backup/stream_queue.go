package backup

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"
)

const (
	// streamData is the kind of every record of archive bytes.
	streamData = 'D'
	// streamChunk bounds the payload of one record.
	streamChunk = 128 << 10
	// receiverStall is how long a full buffer may free no byte at all.
	receiverStall = 90 * time.Second
)

var (
	errBufferWait      = errors.New("the copy spent its whole allowance waiting for space in the stream buffer")
	errReceiverStalled = fmt.Errorf("the backup receiver made no progress for %s", receiverStall)
	errQueueClosed     = errors.New("the stream queue is closed")
)

// streamQueue passes one zone's archives to a sender that runs on its own,
// so the copy waits for the receiver only while the buffer is full.
//
// Data goes through a pool of fixed size, used as a ring. Space is free
// again once send returns. Control records keep their place between the
// bytes, but have their own storage: a full buffer still takes them.
//
// One goroutine calls Write and control. The other methods may be called
// from any. The first failure is final: nothing more is sent, and every
// later call that can fail returns it.
type streamQueue struct {
	ctx       context.Context
	pool      []byte
	waitLimit time.Duration
	send      func(kind byte, payload []byte) error
	detach    func() bool   // from ctx
	done      chan struct{} // closed when the sender has returned

	mu       sync.Mutex
	changed  sync.Cond // on every change below that someone may wait for
	err      error
	written  uint64 // bytes taken since the start
	sent     uint64 // of those, how many send is done with
	controls []streamControl
	passed   int // controls that send is done with
	most     int // the highest written-sent

	// The producer's waits for space. waitStart is zero between them.
	waitTotal time.Duration // of those that are over
	waitStart time.Time
	waitMax   time.Duration // for the current one
	waitErr   error         // what reaching waitMax means
}

type streamControl struct {
	at      uint64 // how many bytes go before it
	kind    byte
	payload []byte
}

// newStreamQueue starts a queue over pool, which must stay allocated until
// close returns. The queue takes at most maxControls control records in its
// life. Its waits for space may take waitLimit in total, however much is
// sent between them, or any time with a limit of zero. No single wait may
// reach receiverStall. Cancelling ctx fails the queue with its cause.
//
// send is called by one goroutine at a time, and may neither change nor
// keep the payload.
func newStreamQueue(ctx context.Context, pool []byte, maxControls int, waitLimit time.Duration, send func(kind byte, payload []byte) error) *streamQueue {
	q := &streamQueue{
		ctx:       ctx,
		pool:      pool,
		waitLimit: waitLimit,
		send:      send,
		done:      make(chan struct{}),
		controls:  make([]streamControl, 0, maxControls),
	}
	q.changed.L = &q.mu
	q.detach = context.AfterFunc(ctx, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.fail(context.Cause(ctx))
	})
	go q.run()
	return q
}

// Write queues all of p, and waits for space only when the pool is full. If
// it fails, it returns how many bytes it had queued.
func (q *streamQueue) Write(p []byte) (int, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	n := 0
	for {
		if err := q.failed(); err != nil {
			return n, err
		}
		if n == len(p) {
			return n, nil
		}
		used := int(q.written - q.sent)
		if used == len(q.pool) {
			q.awaitSpace()
			continue
		}
		// Copy a chunk at a time, up to the end of the ring.
		at := int(q.written % uint64(len(q.pool)))
		size := min(len(p)-n, len(q.pool)-used, len(q.pool)-at, streamChunk)
		copy(q.pool[at:], p[n:n+size])
		n += size
		q.written += uint64(size)
		q.most = max(q.most, used+size)
		q.changed.Broadcast()
	}
}

// control queues a copy of a record behind every byte written so far. It
// never waits for the receiver.
func (q *streamQueue) control(kind byte, payload []byte) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err := q.failed(); err != nil {
		return err
	}
	switch {
	case kind == streamData:
		q.fail(fmt.Errorf("stream control record of the data kind %q", kind))
	case len(payload) > streamChunk:
		q.fail(fmt.Errorf("stream control record of %d bytes: the limit is %d", len(payload), streamChunk))
	case len(q.controls) == cap(q.controls):
		q.fail(fmt.Errorf("more than the %d stream control records reserved", cap(q.controls)))
	default:
		q.controls = append(q.controls, streamControl{q.written, kind, slices.Clone(payload)})
		q.changed.Broadcast()
	}
	return q.err
}

// drain waits until everything queued is sent. The end of its own ctx ends
// the wait only: the queue goes on.
func (q *streamQueue) drain(ctx context.Context) error {
	stop := context.AfterFunc(ctx, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		q.changed.Broadcast()
	})
	defer stop()
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if err := q.failed(); err != nil {
			return err
		}
		if q.sent == q.written && q.passed == len(q.controls) {
			return nil
		}
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		q.changed.Wait()
	}
}

// waited is how long Write has waited for space in total, with the current
// wait and one that failed.
func (q *streamQueue) waited() time.Duration {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.waitStart.IsZero() {
		return q.waitTotal
	}
	return q.waitTotal + time.Since(q.waitStart)
}

// peak is the most data bytes the pool has held at once, with those being
// sent.
func (q *streamQueue) peak() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return q.most
}

// close drops what is not sent and waits for the sender to return. The
// caller first interrupts a send that may be blocked. Nothing touches the
// pool afterwards.
func (q *streamQueue) close() {
	q.mu.Lock()
	q.fail(errQueueClosed)
	q.mu.Unlock()
	q.detach()
	<-q.done
}

// failed returns the queue's failure. It looks at ctx itself, as the
// function that reports its end runs a moment later. Like fail, awaitSpace
// and endWait, it needs the lock.
func (q *streamQueue) failed() error {
	if q.err == nil && q.ctx.Err() != nil {
		q.fail(context.Cause(q.ctx))
	}
	return q.err
}

// fail records the first failure and ends a wait for space. A wait that had
// reached its limit by then is the failure, whatever came with it.
func (q *streamQueue) fail(err error) {
	if q.err != nil {
		return
	}
	if late := q.endWait(); late != nil {
		err = late
	}
	q.err = err
	q.changed.Broadcast()
}

// awaitSpace returns once the sender has freed space or the queue failed.
func (q *streamQueue) awaitSpace() {
	q.waitMax, q.waitErr = receiverStall, errReceiverStalled
	if left := q.waitLimit - q.waitTotal; q.waitLimit != 0 && left <= q.waitMax {
		q.waitMax, q.waitErr = left, errBufferWait
	}
	start, late := time.Now(), q.waitErr
	q.waitStart = start
	timer := time.AfterFunc(q.waitMax, func() {
		q.mu.Lock()
		defer q.mu.Unlock()
		// It may have fired just as this wait ended, and another may have
		// begun since.
		if q.waitStart == start {
			q.fail(late)
		}
	})
	defer timer.Stop()
	for !q.waitStart.IsZero() {
		q.changed.Wait()
	}
}

// endWait charges the current wait, if there is one, up to this moment, so
// the time the producer then takes to run again is free. It returns an
// error if the wait reached its limit, even when the timer has yet to say
// so.
func (q *streamQueue) endWait() error {
	if q.waitStart.IsZero() {
		return nil
	}
	took := time.Since(q.waitStart)
	q.waitStart = time.Time{}
	q.waitTotal += took
	if took >= q.waitMax {
		return q.waitErr
	}
	return nil
}

// run sends what is queued, in order, until the queue fails. It does not
// hold the lock during a send.
func (q *streamQueue) run() {
	defer close(q.done)
	for {
		kind, payload, ok := q.next()
		if !ok {
			return
		}
		q.finish(kind, len(payload), q.send(kind, payload))
	}
}

// next waits for something to send.
func (q *streamQueue) next() (kind byte, payload []byte, ok bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.failed() != nil {
			return 0, nil, false
		}
		end := q.written
		if q.passed < len(q.controls) {
			c := q.controls[q.passed]
			if c.at == q.sent {
				return c.kind, c.payload, true
			}
			end = c.at
		}
		if q.sent < end {
			at := int(q.sent % uint64(len(q.pool)))
			size := int(min(end-q.sent, uint64(len(q.pool)-at), streamChunk))
			return streamData, q.pool[at : at+size : at+size], true
		}
		q.changed.Wait()
	}
}

// finish releases what a send that returned err had taken.
func (q *streamQueue) finish(kind byte, size int, err error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if err != nil {
		q.fail(err)
		return
	}
	if kind == streamData {
		q.sent += uint64(size)
		// Only freed bytes end a wait. Sent control records free none.
		if late := q.endWait(); late != nil {
			q.fail(late)
		}
	} else {
		q.controls[q.passed].payload = nil
		q.passed++
	}
	q.changed.Broadcast()
}
