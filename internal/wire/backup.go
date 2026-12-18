package wire

// The backup protocol. POST BackupCapture and POST BackupRestore are
// answered 101 with the protocol BackupProtocol, like a shell, and then
// carry frames both ways (WriteFrame's layout, with the kinds below). POST
// RecoveryRelease is a plain request answered with JSON. All three are the
// owner's alone (rights.Backup).
//
// After the 101 the command sends its request as one JSON document
// (FrameJSON parts, then FrameJSONEnd). The service then drives: for each
// artifact it sends FrameOpen or FrameLocal with the artifact's ID, never
// a path. FrameOpen starts the artifact's bytes: from the service to the
// command for a capture, from the command to the service for a restore.
// FrameLocal asks the owner's command to do the copy itself, of a shared
// folder of the owner's.
//
// An artifact's bytes go as FrameData frames, then one FrameEnd (all were
// sent) or FrameAbort (the sender failed). Whoever takes them answers once:
// FrameDone (kept) or FrameFail (refused, or failed). FrameFail may come
// before the sender is finished; the sender then stops, and the receiver
// reads to FrameEnd or FrameAbort. A FrameLocal is answered the same way.
// No error text crosses for an artifact: each end keeps its own.
//
// In a capture whose request asks to stream, the service also sends a
// FrameCheckpoint with the name of a zone before it stops anything there.
// The command answers FrameDone with that same name, or FrameFail. The name
// ties the permission to its zone: the empty FrameDone of an artifact, or
// one for an earlier zone, is never taken for it. The service waits for
// BackupCheckpoint at most, whatever pings arrive, and asks for nothing
// more after a checkpoint that did not pass.
//
// Last, the service sends its result as one JSON document. A failed
// capture includes its reason and any observed interruptions in this
// document. Other refusals use FrameRefusal with a sentence. The
// service closes when the command has closed.
//
// Both ends send FramePing while idle, and give up on a peer that sends
// nothing, or takes nothing, for BackupStall: a peer that died, or hangs.
// One that goes away ends the session at once, and its context with it.

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

// The paths of the backup operations.
const (
	BackupCapture   = "/v2/backup/capture"
	BackupRestore   = "/v2/backup/restore"
	RecoveryRelease = "/v2/recovery/release"
)

// BackupProtocol is what the connection speaks after the answer 101.
const BackupProtocol = "hive-backup"

// ImageScratchHeader advertises that the client understands diskImages
// in the capture report. Older clients reject unknown JSON fields.
const ImageScratchHeader = "Hive-Image-Scratch"

// The kinds of frame of a backup session.
const (
	FrameJSON    byte = 16 // a part of a JSON document
	FrameJSONEnd byte = 17 // the document is complete
	FrameOpen    byte = 18 // service: an artifact ID; its bytes follow
	FrameLocal   byte = 19 // service: an artifact ID that the owner copies itself
	FrameData    byte = 20 // bytes of the open artifact
	FrameEnd     byte = 21 // all the bytes were sent
	FrameAbort   byte = 22 // the sender failed: what was sent is not the artifact
	FrameDone    byte = 23 // the artifact was kept; with a zone's name, its checkpoint passed
	FrameFail    byte = 24 // the artifact, or the checkpoint, was refused or failed
	FrameRefusal byte = 25 // service: the operation failed, a sentence. The last frame.
	FramePing    byte = 26 // nothing: the sender is alive
	// service, streamed captures only: a zone that it is about to stop
	FrameCheckpoint byte = 27
)

// The timing of a backup session. A test may shorten them before a session
// starts.
var (
	BackupPing  = 15 * time.Second
	BackupStall = 2 * time.Minute
	// BackupCheckpoint is how long the service waits for the answer to a
	// checkpoint. Every app runs meanwhile. The owner finishes the upload
	// of the live archives, or drains the zone before, in this time.
	BackupCheckpoint = 5 * time.Minute
)

// The bounds of a backup session's frames.
const (
	dataMax    = 128 << 10 // a FrameData
	jsonPart   = 128 << 10 // a FrameJSON
	jsonMax    = 16 << 20  // a whole JSON document
	idMax      = 1024      // an artifact ID
	messageMax = 16 << 10  // a FrameRefusal
	queued     = 8         // frames read ahead of their taker
)

var (
	ErrProtocol = errors.New("the backup connection did not follow its protocol")
	ErrStalled  = errors.New("the backup connection missed its deadline")
	ErrClosed   = errors.New("the other end closed the backup connection")
	// ErrAborted: the sender of an artifact failed while sending it.
	ErrAborted = errors.New("the artifact was abandoned by its sender")
	// ErrRefused: the taker of an artifact refused it, or failed to keep it.
	ErrRefused = errors.New("the artifact was refused by its receiver")
	// ErrCheckpoint: the owner did not answer a checkpoint in time.
	ErrCheckpoint = errors.New("the checkpoint was not answered in time")
	// ErrDocument: a JSON document is not what was expected. It never
	// quotes what was sent.
	ErrDocument = errors.New("the backup document cannot be read")
	// ErrUnconsumed: the taker returned before the end of the artifact.
	ErrUnconsumed = errors.New("the artifact was not read to its end")
)

// ValidArtifactID reports whether id can name an artifact: a logical key of
// slash-separated words, never an absolute or relative path.
func ValidArtifactID(id string) bool {
	if id == "" || len(id) > idMax || !utf8.ValidString(id) || strings.ContainsRune(id, '\\') {
		return false
	}
	for _, r := range id {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	for part := range strings.SplitSeq(id, "/") {
		if part == "" || part == "." || part == ".." {
			return false
		}
	}
	return true
}

// validZone reports whether name can be the name of a zone in a checkpoint.
func validZone(name string) bool {
	return ValidArtifactID(name) && !strings.Contains(name, "/")
}

// Frame is one frame of a backup session.
type Frame struct {
	Kind    byte
	Payload []byte
}

// Link is one end of a backup session. Its frames are read ahead by one
// goroutine, a few at a time: a taker that does not take them holds the
// sender back (and gives up after BackupStall), and a peer that goes away
// is seen at once, whatever this end is doing. Its context ends with the
// session.
type Link struct {
	conn   net.Conn
	in     chan Frame
	ctx    context.Context
	cancel context.CancelCauseFunc
	write  sync.Mutex
	out    frameBuffer // protected by write, including for pings
	ping   time.Duration
	stall  time.Duration
	// checkpoint is how long Checkpoint waits for its answer.
	checkpoint time.Duration
	// quiet: no frame but a ping is expected, and any other breaks the
	// protocol. The service is quiet between its requests.
	quiet atomic.Bool
	ended sync.WaitGroup
}

// NewLink starts a session on conn, whose bytes are read from r (conn, or a
// buffer in front of it). The session ends with ctx, when either end
// closes, breaks the protocol or stalls, or at Close.
func NewLink(ctx context.Context, conn net.Conn, r io.Reader) *Link {
	l := &Link{conn: conn, in: make(chan Frame, queued), ping: BackupPing, stall: BackupStall, checkpoint: BackupCheckpoint}
	l.ctx, l.cancel = context.WithCancelCause(ctx)
	context.AfterFunc(l.ctx, func() { conn.Close() })
	l.ended.Add(2)
	go l.read(r)
	go l.beat()
	return l
}

// Context ends with the session; its cause says why.
func (l *Link) Context() context.Context { return l.ctx }

// Err is why the session ended, or nil.
func (l *Link) Err() error { return context.Cause(l.ctx) }

// Fail ends the session for a reason.
func (l *Link) Fail(err error) { l.cancel(err) }

// Close ends the session and waits for its goroutines.
func (l *Link) Close() {
	l.cancel(ErrClosed)
	l.ended.Wait()
}

// Quiet says whether a frame other than a ping is expected now.
func (l *Link) Quiet(on bool) { l.quiet.Store(on) }

// Linger waits for the other end to close, for BackupStall at most, and
// drops what it sends: the service's last frame is read before it closes.
func (l *Link) Linger() {
	timer := time.NewTimer(l.stall)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-l.in:
			if !ok {
				return
			}
		case <-timer.C:
			return
		}
	}
}

func (l *Link) read(r io.Reader) {
	defer l.ended.Done()
	defer close(l.in)
	timer := time.NewTimer(l.stall)
	defer timer.Stop()
	for {
		l.conn.SetReadDeadline(time.Now().Add(l.stall))
		f, err := readFrame(r)
		if err != nil {
			var timeout net.Error
			switch {
			case l.ctx.Err() != nil:
			case errors.As(err, &timeout) && timeout.Timeout():
				l.cancel(ErrStalled)
			case errors.Is(err, ErrProtocol):
				l.cancel(err)
			default:
				l.cancel(ErrClosed)
			}
			return
		}
		if f.Kind == FramePing {
			continue
		}
		if l.quiet.Load() {
			l.cancel(ErrProtocol)
			return
		}
		timer.Reset(l.stall)
		select {
		case l.in <- f:
		case <-l.ctx.Done():
			return
		case <-timer.C:
			// This end takes nothing: whatever it does has hung.
			l.cancel(ErrStalled)
			return
		}
	}
}

// beat sends a ping when nothing else is being sent.
func (l *Link) beat() {
	defer l.ended.Done()
	ticker := time.NewTicker(l.ping)
	defer ticker.Stop()
	for {
		select {
		case <-l.ctx.Done():
			return
		case <-ticker.C:
			if l.write.TryLock() {
				l.send(FramePing, nil)
				l.write.Unlock()
			}
		}
	}
}

// readFrame reads one frame, refusing a size its kind cannot have before
// anything is kept of it.
func readFrame(r io.Reader) (Frame, error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return Frame{}, err
	}
	kind, n := head[0], binary.BigEndian.Uint32(head[1:])
	least, most := uint32(0), uint32(0)
	switch kind {
	case FrameData:
		least, most = 1, dataMax
	case FrameJSON:
		least, most = 1, jsonPart
	case FrameOpen, FrameLocal, FrameCheckpoint:
		least, most = 1, idMax
	case FrameDone:
		least, most = 0, idMax
	case FrameRefusal:
		least, most = 1, messageMax
	case FrameJSONEnd, FrameEnd, FrameAbort, FrameFail, FramePing:
	default:
		return Frame{}, ErrProtocol
	}
	if n < least || n > most {
		return Frame{}, ErrProtocol
	}
	f := Frame{Kind: kind, Payload: make([]byte, n)}
	if _, err := io.ReadFull(r, f.Payload); err != nil {
		return Frame{}, err
	}
	switch kind {
	case FrameOpen, FrameLocal:
		if !ValidArtifactID(string(f.Payload)) {
			return Frame{}, ErrProtocol
		}
	case FrameCheckpoint, FrameDone:
		if n > 0 && !validZone(string(f.Payload)) {
			return Frame{}, ErrProtocol
		}
	case FrameRefusal:
		if !utf8.Valid(f.Payload) {
			return Frame{}, ErrProtocol
		}
	}
	return f, nil
}

// Send sends one frame. A peer that takes nothing for BackupStall ends the
// session.
func (l *Link) Send(kind byte, payload []byte) error {
	l.write.Lock()
	defer l.write.Unlock()
	return l.send(kind, payload)
}

func (l *Link) send(kind byte, payload []byte) error {
	if err := l.Err(); err != nil {
		return err
	}
	l.conn.SetWriteDeadline(time.Now().Add(l.stall))
	if err := l.out.write(l.conn, kind, payload); err != nil {
		var timeout net.Error
		if errors.As(err, &timeout) && timeout.Timeout() {
			l.cancel(ErrStalled)
		} else {
			l.cancel(ErrClosed)
		}
		return l.Err()
	}
	return nil
}

// Next is the next frame other than a ping. Frames read before the session
// ended are still given; then the reason it ended.
func (l *Link) Next() (Frame, error) {
	f, ok := <-l.in
	if !ok {
		return Frame{}, l.Err()
	}
	return f, nil
}

// broken ends the session on a frame that the protocol does not allow now.
func (l *Link) broken() error {
	l.cancel(ErrProtocol)
	return ErrProtocol
}

// SendJSON sends v as one JSON document.
func (l *Link) SendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if len(raw) > jsonMax {
		return errors.New("the backup document is too large")
	}
	for part := range slices.Chunk(raw, jsonPart) {
		if err := l.Send(FrameJSON, part); err != nil {
			return err
		}
	}
	return l.Send(FrameJSONEnd, nil)
}

// ReadJSON reads one JSON document into v, strictly: one document of
// known fields. first is its first part, when already read. The error
// never quotes what was sent.
func (l *Link) ReadJSON(first *Frame, v any) error {
	var raw []byte
	for {
		var f Frame
		if first != nil {
			f, first = *first, nil
		} else {
			var err error
			if f, err = l.Next(); err != nil {
				return err
			}
		}
		if f.Kind == FrameJSONEnd {
			break
		}
		if f.Kind != FrameJSON || len(raw)+len(f.Payload) > jsonMax {
			return l.broken()
		}
		raw = append(raw, f.Payload...)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(v) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return ErrDocument
	}
	return nil
}

// Result reads the answer to an artifact: nil for FrameDone, ErrRefused
// for FrameFail. The answer to a checkpoint is not one.
func (l *Link) Result() error {
	f, err := l.Next()
	switch {
	case err != nil:
		return err
	case f.Kind == FrameDone && len(f.Payload) == 0:
		return nil
	case f.Kind == FrameFail:
		return ErrRefused
	}
	return l.broken()
}

// Checkpoint asks the owner whether zone may stop, and waits for the answer:
// nil when it may, ErrRefused when it may not, and ErrCheckpoint when the
// time is over. An answer that comes after that is still on its way, so the
// caller must ask for nothing more in this session. A permission does not
// outlive the session: one that has ended meanwhile gives why it ended.
func (l *Link) Checkpoint(zone string) error {
	if !validZone(zone) {
		return errors.New("a checkpoint needs the name of a zone")
	}
	deadline := time.Now().Add(l.checkpoint)
	timer := time.NewTimer(l.checkpoint)
	defer timer.Stop()
	if err := l.Send(FrameCheckpoint, []byte(zone)); err != nil {
		return err
	}
	select {
	case f, ok := <-l.in:
		switch {
		case !ok:
			return l.Err()
		case f.Kind == FrameDone && string(f.Payload) == zone:
			if !time.Now().Before(deadline) {
				return ErrCheckpoint
			}
			return l.Err()
		case f.Kind == FrameFail:
			return ErrRefused
		}
		return l.broken()
	case <-timer.C:
		return ErrCheckpoint
	}
}

// Outgoing sends the bytes of one artifact, which the other end has been
// told of (FrameOpen). Close ends it.
type Outgoing struct {
	l       *Link
	refused bool
	err     error
}

func (l *Link) Outgoing() *Outgoing { return &Outgoing{l: l} }

// poll takes a FrameFail that came while bytes are being sent, if any.
func (o *Outgoing) poll() {
	select {
	case f, ok := <-o.l.in:
		switch {
		case !ok:
			o.err = o.l.Err()
		case f.Kind == FrameFail:
			o.refused = true
		default:
			o.err = o.l.broken()
		}
	default:
	}
}

func (o *Outgoing) Write(p []byte) (int, error) {
	sent := 0
	for part := range slices.Chunk(p, dataMax) {
		if o.poll(); o.err != nil {
			return sent, o.err
		}
		if o.refused {
			return sent, ErrRefused
		}
		if o.err = o.l.Send(FrameData, part); o.err != nil {
			return sent, o.err
		}
		sent += len(part)
	}
	return sent, nil
}

// Close ends the artifact: complete when err is nil, abandoned otherwise,
// and waits for the other end's answer. It returns err, or why the
// artifact was not kept.
func (o *Outgoing) Close(err error) error {
	if o.err != nil {
		return errors.Join(err, o.err)
	}
	if err == nil && o.refused {
		err = ErrRefused
	}
	kind := FrameEnd
	if err != nil {
		kind = FrameAbort
	}
	if serr := o.l.Send(kind, nil); serr != nil {
		return errors.Join(err, serr)
	}
	if !o.refused {
		rerr := o.l.Result()
		if errors.Is(rerr, ErrRefused) {
			o.refused = true
		} else if rerr != nil {
			return errors.Join(err, rerr)
		}
	}
	if err == nil && o.refused {
		err = ErrRefused
	}
	return err
}

// Incoming reads the bytes of one artifact: io.EOF at its end, ErrAborted
// when its sender gave up. Close answers.
type Incoming struct {
	l              *Link
	buf            []byte
	ended, aborted bool
	answered       bool
	err            error
}

func (l *Link) Incoming() *Incoming { return &Incoming{l: l} }

func (in *Incoming) Read(p []byte) (int, error) {
	for len(in.buf) == 0 {
		switch {
		case in.err != nil:
			return 0, in.err
		case in.ended:
			return 0, io.EOF
		case in.aborted:
			return 0, ErrAborted
		}
		f, err := in.l.Next()
		if err != nil {
			in.err = err
			return 0, err
		}
		switch f.Kind {
		case FrameData:
			in.buf = f.Payload
		case FrameEnd:
			in.ended = true
		case FrameAbort:
			in.aborted = true
		default:
			in.err = in.l.broken()
		}
	}
	n := copy(p, in.buf)
	in.buf = in.buf[n:]
	return n, nil
}

// Close answers for the artifact: kept when err is nil and every byte was
// read, failed otherwise. A failure is answered at once, and what the
// sender still sends is read and dropped. It returns err, or why the
// artifact is not whole.
func (in *Incoming) Close(err error) error {
	if in.answered {
		return errors.New("an artifact is answered once")
	}
	in.answered = true
	if err == nil && in.err == nil && !in.aborted {
		// What was not read: the end, or bytes that nobody took.
		var probe [1]byte
		if n, rerr := in.Read(probe[:]); n > 0 {
			err = ErrUnconsumed
		} else if rerr != io.EOF {
			err = rerr
		}
	}
	if in.err != nil {
		if errors.Is(err, in.err) {
			return err
		}
		return errors.Join(err, in.err)
	}
	if err == nil && in.aborted {
		err = ErrAborted
	}
	if err == nil {
		if serr := in.l.Send(FrameDone, nil); serr != nil {
			return serr
		}
		return nil
	}
	if serr := in.l.Send(FrameFail, nil); serr != nil {
		return errors.Join(err, serr)
	}
	for in.buf = nil; !in.ended && !in.aborted && in.err == nil; in.buf = nil {
		in.Read(nil)
	}
	if in.err != nil {
		return errors.Join(err, in.err)
	}
	return err
}

// Message makes a sentence for FrameRefusal: valid text, cut to fit.
func Message(text string) []byte {
	text = strings.ToValidUTF8(text, "?")
	text = strings.Map(func(r rune) rune {
		if r != '\n' && r != '\t' && unicode.IsControl(r) {
			return '?'
		}
		return r
	}, text)
	if text == "" {
		text = "The operation failed."
	}
	if len(text) > messageMax {
		text = strings.ToValidUTF8(text[:messageMax-3], "") + "..."
	}
	return []byte(text)
}
