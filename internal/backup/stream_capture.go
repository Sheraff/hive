package backup

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

const (
	// A stopped zone gets this much extra time in total for backpressure.
	// Sending a few more bytes or opening another archive buys no time.
	zoneBufferWait = 5 * time.Second
	// Includes draining the previous zone. Leave time to refuse before the
	// service ends its own five-minute wait for the checkpoint.
	confirmationLimit = 4 * time.Minute
)

// PrepareStream sends a generation to an inherited Unix stream socket as
// the owner. It takes over fd. The backup program must independently read
// back the protected copy before publishing a recovery point.
func PrepareStream(ctx context.Context, p Plan, fd, bufferBytes int, allowStop bool, remote Remote, recheck func(Plan) error) (Result, error) {
	file, err := streamSocket(fd)
	if err != nil {
		return Result{Timings: &Timings{Zones: []ZoneTiming{}}}, &Failure{Code: "invalid_stream", Phase: PhasePlan, Cause: err}
	}
	dst := &streamCapture{peer: newStreamChannel(ctx, file), capacity: bufferBytes}
	return prepareStreamTo(ctx, p, dst, allowStop, remote, recheck)
}

// The stream's records are a transport only. No stream fields are added to
// a manifest or to a receipt. A receiver stores the bytes of D in order.
type streamHello struct {
	Version     int    `json:"version"`
	Generation  string `json:"generation"`
	PlanSHA256  string `json:"planSHA256"`
	BufferBytes int    `json:"bufferBytes"`
	Nonce       string `json:"nonce"`
}

type streamBegin struct {
	ID    string `json:"id"`
	Group string `json:"group"`
	Kind  string `json:"kind"`
	Zone  string `json:"zone,omitempty"`
}

type streamEnd struct {
	ID     string `json:"id"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

type streamSummary struct {
	Generation string      `json:"generation"`
	PlanSHA256 string      `json:"planSHA256"`
	Seq        int         `json:"seq"`
	Nonce      string      `json:"nonce"`
	Zone       string      `json:"zone,omitempty"`
	NextZone   string      `json:"nextZone,omitempty"`
	Archives   []streamEnd `json:"archives"`
}

// Only the owner sees every archive, including the folders it copies
// itself. Its checkpoint checks the full preceding set against the plan
// before it asks the receiver whether it can take the next zone.
type streamCapture struct {
	peer      *streamChannel
	capacity  int
	gen, plan string
	seq       int

	pending map[string]streamBegin
	left    map[string]int // by cold zone, or "" for the live group
	active  map[string]bool
	item    streamBegin
	zone    string // empty during the live upload
	ends    []streamEnd
	first   int // index of the first end of this zone

	pool  []byte
	queue *streamQueue
	stats map[string]bufferStats
}

type bufferStats struct {
	wait time.Duration
	peak int
}

func nonce() string {
	var b [16]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *streamCapture) start(generation string, p Plan) error {
	s.gen, s.plan = generation, p.SHA256()
	s.left = make(map[string]int)
	s.active = make(map[string]bool)
	s.stats = make(map[string]bufferStats)
	s.pending = make(map[string]streamBegin)
	for _, app := range p.Apps {
		for _, image := range []string{app.ImageID, app.PreviousImageID} {
			if image != "" {
				id := ImageKey(image)
				s.pending[id] = streamBegin{id, "live", "image", ""}
			}
		}
	}
	s.left[""] = len(s.pending)
	for _, st := range p.Stores {
		if !archived(st) {
			continue
		}
		group, zone := "live", ""
		if st.Policy == PolicyCold {
			group, zone = "cold", st.Zone
		}
		s.left[zone]++
		s.pending[st.ID] = streamBegin{st.ID, group, st.Kind, st.Zone}
	}
	for _, stop := range p.Stops {
		s.active[stop.Zone] = len(stop.Apps) > 0
	}
	if len(s.pending) > maxArtifacts {
		return fmt.Errorf("more than %d archives in the stream", maxArtifacts)
	}
	s.ends = make([]streamEnd, 0, len(s.pending))
	if s.capacity <= 0 || s.capacity > 512<<20 {
		return &Failure{Code: "buffer_unavailable", Phase: PhasePlan, Cause: errors.New("invalid stream buffer size")}
	}
	if len(s.left) > 1 {
		if err := lockAllowance(s.capacity); err != nil {
			return &Failure{Code: "buffer_unavailable", Phase: PhasePlan, Cause: err}
		}
	}
	h := streamHello{1, s.gen, s.plan, s.capacity, nonce()}
	return s.ask('H', h, time.Now().Add(confirmationLimit), PhasePlan, "")
}

func (s *streamCapture) ask(kind byte, v any, deadline time.Time, phase, zone string) error {
	data, err := json.Marshal(v)
	if err == nil {
		err = s.peer.ask(kind, data, deadline)
	}
	return s.failure(err, phase, zone, "")
}

// A failure closes the private receiver socket immediately. The separate
// service connection stays open for the refusal and the restart report.
func (s *streamCapture) failure(err error, phase, zone, id string) error {
	if err == nil {
		return nil
	}
	s.peer.cancel(err)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	code := "receiver_failed"
	switch {
	case errors.Is(err, errBufferWait):
		code = "buffer_wait_exceeded"
		err = fmt.Errorf("zone %s spent %s in total waiting for stream buffer space: %w", zone, zoneBufferWait, err)
	case errors.Is(err, errReceiverStalled), errors.Is(err, errConfirmLimit):
		code = "receiver_stalled"
	}
	return &Failure{Code: code, Phase: phase, Zone: zone, Artifact: id, Cause: err}
}

// checkpoint runs while all previously stopped zones have recovered. The
// previous zone's last archive was accepted locally, so the receiver can
// take its time here without delaying a restart.
func (s *streamCapture) checkpoint(next string) error {
	if next == "" || s.left[next] == 0 || next == s.zone {
		return fmt.Errorf("unexpected stream checkpoint for zone %q", next)
	}
	if err := s.confirm(next); err != nil {
		return err
	}
	if s.pool == nil {
		pool, err := lockPool(s.capacity)
		if err != nil {
			return &Failure{Code: "buffer_unavailable", Phase: phaseBeforeStop, Zone: next, Cause: err}
		}
		s.pool = pool
	}
	if err := context.Cause(s.peer.ctx); err != nil {
		return s.failure(err, phaseBeforeStop, next, "")
	}
	var limit time.Duration
	if s.active[next] {
		limit = zoneBufferWait
	}
	s.zone, s.first = next, len(s.ends)
	s.queue = newStreamQueue(s.peer.ctx, s.pool, 2*s.left[next], limit, s.peer.sendQueued)
	return nil
}

// confirm finishes the live group or one zone. For the final zone, C
// confirms all cold archives together. The receiver can then finish its
// upload before Hive sends the manifest.
func (s *streamCapture) confirm(next string) error {
	if s.item.ID != "" || s.left[s.zone] != 0 {
		return errors.New("the previous stream group is incomplete")
	}
	phase := phaseVerify
	if next != "" {
		phase = phaseBeforeStop
	}
	deadline := time.Now().Add(confirmationLimit)
	if s.queue != nil {
		ctx, cancel := context.WithDeadlineCause(s.peer.ctx, deadline, errConfirmLimit)
		err := s.queue.drain(ctx)
		cancel()
		if err != nil {
			return s.failure(fmt.Errorf("could not finish sending zone %s: %w", s.zone, err), phase, next, "")
		}
		s.closeQueue()
		if next == "" {
			if err := s.releasePool(); err != nil {
				return err
			}
		}
	}
	kind, zone, entries := byte('C'), "", s.ends
	if s.zone == "" {
		kind = 'L'
	} else if next != "" {
		kind, zone, entries = 'Z', s.zone, s.ends[s.first:]
	}
	s.seq++
	req := streamSummary{s.gen, s.plan, s.seq, nonce(), zone, next, entries}
	if err := s.ask(kind, req, deadline, phase, next); err != nil {
		return err
	}
	if kind == 'L' {
		s.ends = s.ends[:0]
	}
	return nil
}

func (s *streamCapture) begin(id string) error {
	b, ok := s.pending[id]
	if !ok || s.item.ID != "" || (b.Group == "live") != (s.zone == "") || (s.zone != "" && b.Zone != s.zone) {
		return fmt.Errorf("archive %q is out of order or outside the plan", id)
	}
	s.item = b
	return s.control('B', b)
}

func (s *streamCapture) Write(p []byte) (int, error) {
	if s.queue != nil {
		n, err := s.queue.Write(p)
		return n, s.failure(err, phaseCopy, s.zone, s.item.ID)
	}
	sent := 0
	for part := range slices.Chunk(p, streamChunk) {
		if err := s.peer.send(streamData, part); err != nil {
			return sent, s.archiveError(err)
		}
		sent += len(part)
	}
	return sent, nil
}

func (s *streamCapture) end(a Artifact) error {
	if s.item.ID == "" || s.item.ID != a.ID {
		return errors.New("wrong archive end in the backup stream")
	}
	e := streamEnd{a.ID, a.Size, a.SHA256}
	if err := s.control('E', e); err != nil {
		return err
	}
	s.ends = append(s.ends, e)
	s.left[s.zone]--
	delete(s.pending, a.ID)
	s.item = streamBegin{}
	return nil
}

func (s *streamCapture) control(kind byte, value any) error {
	b, err := json.Marshal(value)
	if err == nil {
		if s.queue == nil {
			err = s.peer.send(kind, b)
		} else {
			err = s.queue.control(kind, b)
		}
	}
	return s.archiveError(err)
}

func (s *streamCapture) archiveError(err error) error {
	phase := phaseCopy
	if s.item.Kind == "image" {
		phase = phaseImages
	} else if s.item.Group == "live" {
		phase = phaseFiles
	}
	return s.failure(err, phase, s.item.Zone, s.item.ID)
}

func (s *streamCapture) finish() error {
	if len(s.pending) != 0 {
		return errors.New("the backup stream is incomplete")
	}
	if err := s.confirm(""); err != nil {
		return err
	}
	if s.zone == "" {
		// No cold zones, so there was no checkpoint. L was sent above,
		// and C must explicitly confirm that the cold group is empty.
		s.seq++
		req := streamSummary{s.gen, s.plan, s.seq, nonce(), "", "", s.ends}
		return s.ask('C', req, time.Now().Add(confirmationLimit), phaseVerify, "")
	}
	return nil
}

func (s *streamCapture) manifest(data, checksum []byte) error {
	if err := s.peer.send('M', data); err != nil {
		return s.failure(err, phasePublish, "", "")
	}
	return s.failure(s.peer.ask('K', checksum, time.Now().Add(confirmationLimit)), phasePublish, "", "")
}

func (s *streamCapture) closeQueue() {
	q := s.queue
	q.close()
	s.stats[s.zone] = bufferStats{q.waited(), q.peak()}
	s.queue = nil
}

func (s *streamCapture) releasePool() error {
	if s.pool == nil {
		return nil
	}
	pool := s.pool
	s.pool = nil
	return freePool(pool)
}

func (s *streamCapture) stop(t *Timings) {
	s.peer.close()
	if s.queue != nil {
		s.closeQueue()
	}
	s.releasePool()
	for i := range t.Zones {
		z := &t.Zones[i]
		stats := s.stats[z.Zone]
		z.BufferWaitMS = stats.wait.Milliseconds()
		z.PeakBufferedBytes = int64(stats.peak)
	}
}
