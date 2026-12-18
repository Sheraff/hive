package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/wire"
)

// backupCapture answers POST /v2/backup/capture: a session (package wire)
// in which the service sends the owner's command each artifact of the
// capture.
func (s *Server) backupCapture(w http.ResponseWriter, r *http.Request) {
	serveCapture(s, w, r, s.capture)
}

// backupRestore answers POST /v2/backup/restore: a session in which the
// service asks the owner's command for each artifact of a generation.
func (s *Server) backupRestore(w http.ResponseWriter, r *http.Request) {
	serveRestore(s, w, r, s.restore)
}

func serveCapture(s *Server, w http.ResponseWriter, r *http.Request, capture func(context.Context, backup.CaptureRequest, backup.Sink) (backup.CaptureReport, error)) {
	s.backupSession(w, r, "capture", func(ctx context.Context, l *wire.Link, x *exchange) (any, error) {
		var req backup.CaptureRequest
		if err := l.ReadJSON(nil, &req); err != nil {
			return nil, err
		}
		if req.Stream {
			req.Checkpoint = x.checkpoint
		}
		l.Quiet(true)
		report, err := capture(ctx, req, x.sink)
		if report.Timings != nil && r.Header.Get(wire.ImageScratchHeader) != "1" {
			timings := *report.Timings
			timings.DiskImages = nil
			report.Timings = &timings
		}
		return report, err
	})
}

func serveRestore(s *Server, w http.ResponseWriter, r *http.Request, restore func(context.Context, backup.RestoreRequest, backup.Source) (backup.RecoveryResult, error)) {
	s.backupSession(w, r, "restore", func(ctx context.Context, l *wire.Link, x *exchange) (any, error) {
		var req backup.RestoreRequest
		if err := l.ReadJSON(nil, &req); err != nil {
			return nil, err
		}
		l.Quiet(true)
		return restore(ctx, req, x.source)
	})
}

func (s *Server) recoveryPreview(w http.ResponseWriter, r *http.Request) {
	serveRelease(w, r, s.previewRecovery)
}

func (s *Server) recoveryRelease(w http.ResponseWriter, r *http.Request) {
	serveRelease(w, r, s.releaseRecovery)
}

func serveRelease(w http.ResponseWriter, r *http.Request, release func(context.Context) (backup.RecoveryResult, error)) {
	if len(r.URL.RawQuery) != 0 {
		fail(w, http.StatusBadRequest, "A release of a recovery takes no option.")
		return
	}
	result, err := release(r.Context())
	if err != nil {
		status, message := http.StatusInternalServerError, err.Error()
		if p, ok := errors.AsType[*problem](err); ok {
			status, message = p.status, p.message
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(wire.Error{Error: message, RecoveryPhase: result.Phase})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

// backupSession takes the connection over and runs one session on it. Its
// context ends with the service, and when the owner's command goes away,
// stalls or breaks the protocol: whatever run started is stopped then.
func (s *Server) backupSession(w http.ResponseWriter, r *http.Request, what string, run func(context.Context, *wire.Link, *exchange) (any, error)) {
	if len(r.URL.RawQuery) != 0 {
		fail(w, http.StatusBadRequest, "A backup session takes no option: its request follows the upgrade.")
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		fail(w, http.StatusInternalServerError, "this connection cannot carry a backup")
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		fail(w, http.StatusInternalServerError, "this connection cannot carry a backup")
		return
	}
	defer conn.Close()
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", wire.BackupProtocol)
	if rw.Flush() != nil {
		return
	}

	base := s.base
	if base == nil {
		base = context.Background()
	}
	l := wire.NewLink(base, conn, rw.Reader)
	defer l.Close()
	x := &exchange{l: l}
	result, err := run(l.Context(), l, x)
	x.close()
	if cause := l.Err(); cause != nil {
		s.Log.Printf("a backup %s ended early: %v", what, cause)
		return
	}
	if err != nil {
		s.Log.Printf("a backup %s failed: %v", what, err)
		message := err.Error()
		if p, ok := errors.AsType[*problem](err); ok {
			message = p.message
		}
		if report, ok := result.(backup.CaptureReport); ok {
			// A refused capture can still have stopped and restarted
			// several zones. Return those observations with the reason.
			failure, ok := errors.AsType[*backup.Failure](err)
			if !ok {
				failure = &backup.Failure{Code: "capture_refused", Phase: "capture"}
			}
			if l.SendJSON(backup.CaptureReply{
				CaptureReport: backup.CaptureReport{Timings: report.Timings},
				Failure:       failure, Message: string(wire.Message(message)),
			}) != nil {
				return
			}
		} else {
			l.Send(wire.FrameRefusal, wire.Message(message))
		}
	} else if l.SendJSON(result) != nil {
		return
	}
	l.Linger()
}

// exchange gives the artifacts of one session to the capture or the
// restore, one at a time, and only while the session runs.
type exchange struct {
	l      *wire.Link
	mu     sync.Mutex
	closed bool
}

var errSessionOver = errors.New("the backup session is over")

func (x *exchange) begin(kind byte, id string) error {
	if x.closed {
		return errSessionOver
	}
	if !wire.ValidArtifactID(id) {
		return fmt.Errorf("%q cannot name an artifact", id)
	}
	if err := x.l.Err(); err != nil {
		return err
	}
	x.l.Quiet(false)
	return x.l.Send(kind, []byte(id))
}

func (x *exchange) close() {
	// A capture can abandon a stalled artifact to restart its zone. The
	// other end may still be sending pings while its file copy is hung.
	// Never wait for that callback or send a reply in the middle of it.
	if !x.mu.TryLock() {
		x.l.Fail(errSessionOver)
		return
	}
	defer x.mu.Unlock()
	x.closed = true
}

// sink sends one artifact to the owner's command; a nil produce asks the
// command to copy the owner's shared folder itself. It returns when the
// command has kept the artifact, or refused it.
func (x *exchange) sink(id string, produce func(io.Writer) error) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if produce == nil {
		return x.local(id)
	}
	if err := x.begin(wire.FrameOpen, id); err != nil {
		return err
	}
	out := x.l.Outgoing()
	err := out.Close(produce(out))
	x.l.Quiet(true)
	return err
}

// checkpoint asks the owner's command whether a zone may stop. A checkpoint
// that did not pass is the last thing asked in the session. Its answer may
// still come after the wait was given up: the session then stays open to it,
// for the capture's report, and nothing else can take it for its own.
func (x *exchange) checkpoint(zone string) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return errSessionOver
	}
	x.l.Quiet(false)
	err := x.l.Checkpoint(zone)
	x.closed = err != nil
	if !errors.Is(err, wire.ErrCheckpoint) {
		x.l.Quiet(true)
	}
	return err
}

// source reads one artifact from the owner's command; a nil consume asks
// the command to restore the owner's shared folder itself. consume must
// read the artifact to its end.
func (x *exchange) source(id string, consume func(io.Reader) error) error {
	x.mu.Lock()
	defer x.mu.Unlock()
	if consume == nil {
		return x.local(id)
	}
	if err := x.begin(wire.FrameOpen, id); err != nil {
		return err
	}
	in := x.l.Incoming()
	err := in.Close(consume(in))
	x.l.Quiet(true)
	return err
}

func (x *exchange) local(id string) error {
	if err := x.begin(wire.FrameLocal, id); err != nil {
		return err
	}
	err := x.l.Result()
	x.l.Quiet(true)
	return err
}
