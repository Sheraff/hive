package client

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/wire"
)

var _ backup.Remote = (*Client)(nil)

var (
	errTransferStalled = errors.New("a stalled transfer ended the backup. Check that the client and service can both make progress")
	errTransferLost    = errors.New("the connection closed before the backup ended. Check for a stalled transfer or a service restart")
)

// Capture asks the service to capture what req.Plan covers. Each artifact
// it sends is given to sink, which writes it under the owner's generation;
// a shared folder of the owner's is asked of sink with a nil producer, to
// be copied here. The service asks only for an artifact of the plan, each
// once: anything else ends the session.
//
// The session is the connection: when ctx ends, or this process does, the
// service stops what it was doing and starts again the apps it stopped.
//
// With req.Stream, the service asks for req.Checkpoint before it stops
// anything in a zone, and only then for that zone's cold stores. It is asked
// in this goroutine, as sink is, and once per zone. After a failure of this
// end every checkpoint is refused without asking. The session goes on after
// a refusal, so that the service's report still arrives.
func (c *Client) Capture(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
	var reply backup.CaptureReply
	if sink == nil {
		return backup.CaptureReport{}, errors.New("a capture needs a sink")
	}
	var zones *checkpoints
	switch {
	case req.Stream && req.Checkpoint == nil:
		return backup.CaptureReport{}, errors.New("a streamed capture needs a checkpoint")
	case !req.Stream && req.Checkpoint != nil:
		return backup.CaptureReport{}, errors.New("only a streamed capture has checkpoints")
	case req.Stream:
		zones = newCheckpoints(req)
	}
	err := c.session(ctx, wire.BackupCapture, req, artifacts(req.Plan), zones, &reply, func(l *wire.Link, id string, local bool) error {
		if local {
			return sink(id, nil)
		}
		in := l.Incoming()
		called := false
		err := sink(id, func(w io.Writer) error {
			if called {
				return errors.New("the artifact was already written")
			}
			called = true
			_, err := io.Copy(w, in)
			return err
		})
		if err == nil && !called {
			err = errors.New("the artifact was not written")
		}
		return in.Close(err)
	})
	if errors.Is(err, wire.ErrDocument) {
		// A decoder can fill some fields of an invalid document. None
		// of those fields can confirm that a restart succeeded.
		return backup.CaptureReport{}, err
	}
	if failure := reply.Failure; failure != nil {
		failure.Cause = &Refused{Status: http.StatusConflict, Message: reply.Message}
		err = errors.Join(err, failure)
	} else if reply.Message != "" {
		err = errors.Join(err, errors.New("Hive's service returned an incomplete capture refusal. Check hive version --service."))
	} else if _, known := errors.AsType[*backup.Failure](err); !known {
		switch {
		case errors.Is(err, errTransferStalled):
			err = &backup.Failure{Code: "transfer_stalled", Phase: "capture", Cause: err}
		case errors.Is(err, errTransferLost):
			err = &backup.Failure{Code: "connection_lost", Phase: "capture", Cause: err}
		case req.Stream && zones.zone == "" && unread(err):
			// A service which rejected the request before the first
			// checkpoint could not have stopped a zone for this run.
			reply.Timings = &backup.Timings{Zones: []backup.ZoneTiming{}}
			err = &backup.Failure{Code: "stream_unsupported", Phase: "preflight",
				Cause: fmt.Errorf("hive's service could not read the request and did nothing. It may be too old to stream a backup (check hive version --service): %w", err)}
		}
	}
	return reply.CaptureReport, err
}

// unread reports whether the service refused the request as one it cannot
// read, which is how it answers a field that it does not know.
func unread(err error) bool {
	refused, ok := errors.AsType[*Refused](err)
	return ok && refused.Message == wire.ErrDocument.Error()
}

// Restore asks the service to restore a verified generation. Each artifact
// it asks for is read from src; a shared folder of the owner's is asked of
// src with a nil consumer, to be restored here.
func (c *Client) Restore(ctx context.Context, req backup.RestoreRequest, src backup.Source) (backup.RecoveryResult, error) {
	var result backup.RecoveryResult
	if src == nil {
		return result, errors.New("a restore needs a source")
	}
	err := c.session(ctx, wire.BackupRestore, req, artifacts(req.Manifest.Plan), nil, &result, func(l *wire.Link, id string, local bool) error {
		if local {
			return src(id, nil)
		}
		out := l.Outgoing()
		called := false
		err := src(id, func(r io.Reader) error {
			if called {
				return errors.New("the artifact was already read")
			}
			called = true
			_, err := io.Copy(out, r)
			return err
		})
		if err == nil && !called {
			err = errors.New("the artifact was not read")
		}
		return out.Close(err)
	})
	return result, err
}

// ReleaseRecovery uses a separate HTTP method for the preview. Even a
// service that does not understand previews cannot mistake one for consent.
func (c *Client) ReleaseRecovery(ctx context.Context, dryRun bool) (backup.RecoveryResult, error) {
	var result backup.RecoveryResult
	method := http.MethodPost
	if dryRun {
		method = http.MethodGet
	}
	resp, err := c.do(ctx, method, wire.RecoveryRelease, nil, nil)
	if err != nil {
		if why, ok := errors.AsType[*Refused](err); ok {
			switch why.RecoveryPhase {
			case "held", "importing", "ready", "releasing":
				result.Phase = why.RecoveryPhase
			}
		}
		return result, err
	}
	defer resp.Body.Close()
	decoder := json.NewDecoder(io.LimitReader(resp.Body, 1<<20))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&result) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF ||
		(dryRun && result.Phase != "ready" && result.Phase != "releasing") ||
		(!dryRun && result.Phase != "released") {
		return backup.RecoveryResult{}, errors.New("Hive's service returned an invalid JSON response. Check hive version --service.")
	}
	return result, nil
}

// artifacts lists what a session may be asked for, from the plan that this
// command verified: each store that Hive copies, true for a shared folder
// that the owner copies itself, and each running or rollback image.
func artifacts(p backup.Plan) map[string]bool {
	ids := map[string]bool{}
	for _, s := range p.Stores {
		if s.External || s.Policy == backup.PolicyDisposable || s.Policy == backup.PolicyRuntime {
			continue
		}
		ids[s.ID] = s.Kind == backup.StoreShared
	}
	for _, a := range p.Apps {
		for _, id := range []string{a.ImageID, a.PreviousImageID} {
			if id != "" {
				ids[backup.ImageKey(id)] = false
			}
		}
	}
	return ids
}

// checkpoints follows the order of a streamed capture: everything that is
// copied while its apps run, then one zone after the other, each behind its
// own checkpoint.
type checkpoints struct {
	ask   func(zone string) error
	cold  map[string]string // the zone of each cold store that Hive copies
	ahead map[string]bool   // the zones with cold stores that were not named yet
	zone  string            // whose checkpoint passed last; empty before the first
}

func newCheckpoints(req backup.CaptureRequest) *checkpoints {
	c := &checkpoints{ask: req.Checkpoint, cold: map[string]string{}, ahead: map[string]bool{}}
	for _, s := range req.Plan.Stores {
		if !s.External && s.Policy == backup.PolicyCold {
			c.cold[s.ID], c.ahead[s.Zone] = s.Zone, true
		}
	}
	return c
}

// allows reports whether an artifact of the plan can be asked for now.
// Images and the stores of running apps belong before the first checkpoint,
// and have no zone here.
func (c *checkpoints) allows(id string) bool { return c.cold[id] == c.zone }

// pass answers one checkpoint. mine is an earlier failure of this end, and
// the result is mine or the first one. A Send that fails is not reported:
// the service may have given up waiting, and its report was then read ahead.
// The session's next frame, or its end, tells.
func (c *checkpoints) pass(l *wire.Link, zone string, mine error) error {
	delete(c.ahead, zone)
	if mine != nil || l.Err() != nil {
		l.Send(wire.FrameFail, nil)
		return mine
	}
	if err := c.ask(zone); err != nil {
		l.Send(wire.FrameFail, nil)
		return fmt.Errorf("the checkpoint of zone %s: %w", zone, err)
	}
	c.zone = zone
	l.Send(wire.FrameDone, []byte(zone))
	return nil
}

// session runs one backup session: the request, then each artifact that
// the service asks for, then its result into out. A failure of this end
// wins over the service's account of it. zones is nil unless the capture is
// streamed.
func (c *Client) session(ctx context.Context, path string, request any, allowed map[string]bool, zones *checkpoints, out any, each func(l *wire.Link, id string, local bool) error) error {
	conn, err := c.dial(ctx)
	if err != nil {
		return c.unreachable(err)
	}
	// Until the session starts, ctx and a silent service end it here.
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(wire.BackupStall))
	reader := bufio.NewReader(conn)
	err = handshake(conn, reader, path)
	stop()
	if err == nil && ctx.Err() != nil {
		err = ctx.Err()
	}
	if err != nil {
		conn.Close()
		if _, ok := errors.AsType[*Refused](err); ok {
			return err
		}
		return c.unreachable(err)
	}
	conn.SetDeadline(time.Time{})

	l := wire.NewLink(ctx, conn, reader)
	defer l.Close()
	if err := l.SendJSON(request); err != nil {
		return c.ended(ctx, l, nil)
	}
	seen := map[string]bool{}
	var mine error
	for {
		f, err := l.Next()
		if err != nil || ctx.Err() != nil {
			return c.ended(ctx, l, mine)
		}
		switch f.Kind {
		case wire.FrameOpen, wire.FrameLocal:
			id, local := string(f.Payload), f.Kind == wire.FrameLocal
			if want, ok := allowed[id]; !ok || want != local || seen[id] {
				l.Fail(wire.ErrProtocol)
				return errors.Join(mine, fmt.Errorf("hive's service asked for the artifact %q, which the plan does not have, or not that way: the backup was stopped", id))
			}
			if zones != nil && !zones.allows(id) {
				l.Fail(wire.ErrProtocol)
				return errors.Join(mine, fmt.Errorf("hive's service asked for %q without the checkpoint of its zone, or out of turn: the backup was stopped", id))
			}
			seen[id] = true
			err := each(l, id, local)
			if local {
				answer := wire.FrameDone
				if err != nil {
					answer = wire.FrameFail
				}
				if l.Send(answer, nil) != nil {
					return c.ended(ctx, l, errors.Join(mine, err))
				}
			}
			if err != nil && mine == nil {
				mine = fmt.Errorf("%s: %w", id, err)
			}
		case wire.FrameCheckpoint:
			zone := string(f.Payload)
			if zones == nil || !zones.ahead[zone] {
				l.Fail(wire.ErrProtocol)
				return errors.Join(mine, fmt.Errorf("hive's service asked for a checkpoint of zone %q, which this backup does not have: the backup was stopped", zone))
			}
			mine = zones.pass(l, zone, mine)
		case wire.FrameJSON:
			if err := l.ReadJSON(&f, out); err != nil {
				return errors.Join(mine, fmt.Errorf("the answer of hive's service cannot be read: %w", err))
			}
			// The service closes when this end has.
			return mine
		case wire.FrameRefusal:
			return errors.Join(mine, &Refused{Status: http.StatusConflict, Message: string(f.Payload)})
		default:
			l.Fail(wire.ErrProtocol)
			return errors.Join(mine, errors.New("hive's service sent a frame that a backup session does not have (check hive version --service)"))
		}
	}
}

// handshake asks for the session and reads the answer 101.
func handshake(conn io.Writer, reader *bufio.Reader, path string) error {
	request, err := http.NewRequest("POST", target(path, nil), nil)
	if err != nil {
		return err
	}
	request.Header.Set("Connection", "Upgrade")
	request.Header.Set("Upgrade", wire.BackupProtocol)
	if path == wire.BackupCapture {
		request.Header.Set(wire.ImageScratchHeader, "1")
	}
	if err := request.Write(conn); err != nil {
		return err
	}
	resp, err := http.ReadResponse(reader, request)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return refusal(resp)
	}
	if resp.Header.Get("Upgrade") != wire.BackupProtocol {
		return &Refused{Status: resp.StatusCode, Message: "Hive's service does not speak the backup protocol. Check hive version --service."}
	}
	return nil
}

// ended says why a session ended before its result.
func (c *Client) ended(ctx context.Context, l *wire.Link, mine error) error {
	why := l.Err()
	switch {
	case ctx.Err() != nil:
		why = context.Cause(ctx)
		if errors.Is(mine, why) {
			return mine
		}
	case errors.Is(why, wire.ErrStalled):
		// The command itself may have been suspended, so either side
		// could have missed the deadline.
		why = errTransferStalled
	case errors.Is(why, wire.ErrProtocol):
		why = errors.New("hive's service broke the backup protocol (check hive version --service)")
	default:
		why = errTransferLost
	}
	return errors.Join(mine, why)
}
