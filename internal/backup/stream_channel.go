package backup

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"time"
)

// The owner's connection to the backup program is separate from Hive's
// service socket. Only the owner writes data. The receiver can answer a
// question or refuse the transfer at any point, even during a blocked send.
type streamChannel struct {
	ctx     context.Context
	cancel  context.CancelCauseFunc
	file    *os.File
	pending chan *streamAck
	done    chan struct{}
}

type streamAck struct {
	want [sha256.Size * 2]byte
	last bool
	done chan struct{}
}

var (
	errPeerGone     = errors.New("the backup receiver disconnected")
	errPeerRefused  = errors.New("the backup receiver refused the transfer")
	errPeerReply    = errors.New("the backup receiver sent an unexpected confirmation")
	errConfirmLimit = errors.New("the backup receiver took too long to confirm the transfer")
)

func newStreamChannel(ctx context.Context, file *os.File) *streamChannel {
	ctx, cancel := context.WithCancelCause(ctx)
	c := &streamChannel{ctx, cancel, file, make(chan *streamAck, 1), make(chan struct{})}
	context.AfterFunc(ctx, func() { file.Close() })
	go c.read()
	return c
}

func (c *streamChannel) close() {
	c.cancel(context.Canceled)
	c.file.Close()
	<-c.done
}

// read accepts only an empty refusal or the digest of the one outstanding
// request. No path, text or unbounded allocation comes from the receiver.
// A partial reply cannot keep a checkpoint alive past its deadline.
func (c *streamChannel) read() {
	defer close(c.done)
	for {
		var h [5]byte
		if _, err := io.ReadFull(c.file, h[:]); err != nil {
			c.cancel(errPeerGone)
			return
		}
		n := binary.BigEndian.Uint32(h[1:])
		if h[0] == 'X' && n == 0 {
			c.cancel(errPeerRefused)
			return
		}
		if h[0] != 'A' || n != 2*sha256.Size {
			c.cancel(errPeerReply)
			return
		}
		var a *streamAck
		select {
		case a = <-c.pending:
		default:
			c.cancel(errPeerReply)
			return
		}
		var got [sha256.Size * 2]byte
		if _, err := io.ReadFull(c.file, got[:]); err != nil || got != a.want {
			c.cancel(errPeerReply)
			return
		}
		close(a.done)
		if a.last {
			return
		}
	}
}

// send has one caller at a time. While a queue is active it is the only
// sender. Nobody tries to write an abort in the middle of a blocked frame.
func (c *streamChannel) send(kind byte, data []byte) error {
	return c.sendBefore(kind, data, time.Now().Add(receiverStall))
}

// While a zone is being copied, only the producer's wait for space
// matters. A receiver can pause while the copy fits. After restart the
// drain and its confirmation share one deadline. Either deadline cancels
// the channel on expiry, which also interrupts an outstanding write.
func (c *streamChannel) sendQueued(kind byte, data []byte) error {
	return c.sendBefore(kind, data, time.Time{})
}

func (c *streamChannel) sendBefore(kind byte, data []byte, deadline time.Time) error {
	if err := context.Cause(c.ctx); err != nil {
		return err
	}
	if len(data) > maxManifest {
		return errors.New("the backup stream record is too large")
	}
	var h [5]byte
	h[0] = kind
	binary.BigEndian.PutUint32(h[1:], uint32(len(data)))
	err := c.file.SetWriteDeadline(deadline)
	if err == nil {
		_, err = c.file.Write(h[:])
	}
	if err == nil {
		_, err = c.file.Write(data)
	}
	if err != nil {
		if errors.Is(err, os.ErrDeadlineExceeded) {
			c.cancel(errReceiverStalled)
		} else {
			c.cancel(errPeerGone)
		}
	}
	return context.Cause(c.ctx)
}

// ask binds the reply to this exact record, including the kind,
// generation, fresh nonce and ordered archive list. The last question is
// the checksum line, which already binds the generation and manifest.
func (c *streamChannel) ask(kind byte, data []byte, deadline time.Time) error {
	a := &streamAck{last: kind == 'K', done: make(chan struct{})}
	h := sha256.New()
	h.Write([]byte{kind})
	h.Write(data)
	hex.Encode(a.want[:], h.Sum(nil))
	select {
	case c.pending <- a:
	default:
		return errPeerReply
	}
	writeBy := time.Now().Add(receiverStall)
	if deadline.Before(writeBy) {
		writeBy = deadline
	}
	if err := c.sendBefore(kind, data, writeBy); err != nil {
		return err
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case <-a.done:
	case <-c.ctx.Done():
	case <-timer.C:
		return errConfirmLimit
	}
	if !time.Now().Before(deadline) {
		return errConfirmLimit
	}
	return context.Cause(c.ctx)
}
