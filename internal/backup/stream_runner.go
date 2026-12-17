package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"
)

// A zone may not stop: codeCheckpoint, in the service's phase for what it
// finds right before a stop.
const (
	codeCheckpoint  = "checkpoint_failed"
	phaseBeforeStop = "before_stop"
)

// streamTarget takes a generation that is never on this host's disk. Its
// methods are called one after another, though not always on the same
// goroutine, in this order:
//
//	start
//	begin, Write..., end   for each archive
//	checkpoint             before each zone with cold stores
//	finish
//	manifest
//	stop
//
// After one of them has failed, or the run has, only stop follows. That an
// archive has no end is how the target learns that it failed. A *Failure it
// returns is kept as the reason. It must watch the context of the run
// itself, as nothing else interrupts a method that blocks.
type streamTarget interface {
	// start comes once the plan is accepted, before the service is asked.
	start(generation string, p Plan) error
	// checkpoint decides whether zone may stop now.
	checkpoint(zone string) error
	begin(id string) error
	// Write gets the bytes of the archive that began, and may not keep
	// them. They passed the checks so far, but only end says they are whole.
	io.Writer
	end(Artifact) error
	// finish follows the last end, once the set of archives is complete.
	finish() error
	// manifest gets the exact content of manifest.json and manifest.sha256
	// after the final check passed.
	manifest(data, checksum []byte) error
	// stop releases everything and adds to t what it measured. It is
	// called once on every return, also when start was not.
	stop(t *Timings)
}

// prepareStreamTo is Prepare for a generation that goes to dst instead of
// an output root. It makes the same artifacts and the same manifest, but
// writes nothing: no generation folder, no LATEST. Result.Directory is
// empty.
//
// Each archive is checked while its bytes pass, so there is no second read:
// Timings.VerifyMS is the time that archives waited for their checks. The
// receiver can hold the start of an archive that turns out to be wrong, and
// must discard everything unless it got the manifest.
func prepareStreamTo(ctx context.Context, p Plan, dst streamTarget, allowStop bool, remote Remote, recheck func(Plan) error) (r Result, err error) {
	start := time.Now()
	// No stop was asked for until the service is.
	timings := &Timings{Zones: []ZoneTiming{}}
	defer func() {
		if dst != nil {
			dst.stop(timings)
		}
		timings.TotalMS = since(start)
		r.Timings = timings
	}()
	if dst == nil {
		return Result{}, errors.New("no receiver to stream the backup to")
	}
	info, err := preflight(p, allowStop, remote, recheck)
	if err != nil {
		return Result{}, err
	}
	progress(ctx, phaseCapture, "")
	m := newManifest(p, newGeneration(), info)
	// For the estimate, and to find a folder that cannot be read before
	// anything stops. No space is reserved for it.
	need, sizes, err := ownerNeed(ctx, p)
	if err != nil {
		return Result{}, fmt.Errorf("cannot size the shared folders, nothing was copied or stopped: %w", err)
	}
	timings.EstimatedBytes = need
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := dst.start(m.Generation, p); err != nil {
		return Result{}, fmt.Errorf("cannot start the stream, nothing was copied or stopped: %w",
			unsent(ctx, Failure{Code: codeWrite, Phase: PhasePlan}, err, nil))
	}

	c := newCapture(ctx, p)
	c.dst, c.images = dst, map[string]bool{}
	for _, a := range p.Apps {
		for _, image := range []string{a.ImageID, a.PreviousImageID} {
			if image != "" {
				c.images[ImageKey(image)] = true
			}
		}
	}
	report, err := c.run(remote, CaptureRequest{Plan: p, AllowStop: allowStop, SharedBytes: sizes, Stream: true, Checkpoint: c.checkpoint}, timings)
	c.mu.Lock()
	timings.VerifyMS = c.checking.Milliseconds()
	c.mu.Unlock()
	if err != nil {
		return Result{}, err
	}
	progress(ctx, phaseVerify, "")
	ids, err := c.complete(p, report.Releases)
	if err != nil {
		return Result{}, err
	}
	m.Releases = report.Releases
	for _, id := range ids {
		m.Artifacts = append(m.Artifacts, *c.got[id])
	}
	// The manifest is read as every later reader will, before the receiver
	// is told that it has everything.
	data, err := canonical(m)
	if err != nil {
		return Result{}, err
	}
	if len(data) > maxManifest {
		err = fmt.Errorf("its manifest is larger than %d bytes", maxManifest)
	} else {
		_, err = decodeManifest(data, streamed)
	}
	if err != nil {
		return Result{}, c.invalid("", fmt.Errorf("the prepared backup is not consistent: %w", err))
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	if err := dst.finish(); err != nil {
		return Result{}, fmt.Errorf("the receiver did not confirm the archives, nothing was published: %w",
			unsent(ctx, Failure{Code: codeWrite, Phase: phaseVerify}, err, nil))
	}
	if err := finalCheck(ctx, p, report, recheck, timings); err != nil {
		return Result{}, err
	}
	if err := ctx.Err(); err != nil {
		return Result{}, err
	}
	progress(ctx, phasePublish, "")
	sum := sumOf(data)
	if err := dst.manifest(data, checksumLine(sum)); err != nil {
		return Result{}, fmt.Errorf("the receiver did not take the manifest: %w",
			unsent(ctx, Failure{Code: codePublish, Phase: phasePublish}, err, nil))
	}
	return result("", m, sum), nil
}

// checkpoint is the Checkpoint given to the service. It refuses the zone
// after any failure of this end, even one that the service ignored.
func (c *capture) checkpoint(zone string) error {
	err := c.ctx.Err()
	if err == nil {
		err = c.failure()
	}
	if err == nil {
		if err = c.dst.checkpoint(zone); err != nil {
			err = unsent(c.ctx, Failure{Code: codeCheckpoint, Phase: phaseBeforeStop, Zone: zone}, err, nil)
		} else {
			err = c.ctx.Err()
		}
	}
	if err != nil {
		err = fmt.Errorf("zone %s was not allowed to stop: %w", zone, err)
		c.fail(err)
	}
	return err
}

// errCutShort ends the check of an archive that failed for another reason.
var errCutShort = errors.New("the archive was cut short")

// forward sends one artifact to the target while it is checked, and ends it
// there only once it is whole and valid. It returns how many bytes it sent,
// also when it fails.
func (c *capture) forward(id string, store Store, phase string, produce func(io.Writer) error) (Artifact, int64, error) {
	lost := Failure{Code: codeWrite, Phase: phase, Zone: store.Zone, Artifact: id}
	if err := c.dst.begin(id); err != nil {
		return Artifact{}, 0, unsent(c.ctx, lost, err, nil)
	}
	type verdict struct {
		artifact Artifact
		err      error
	}
	checked := make(chan verdict, 1)
	r, pipe := io.Pipe()
	go func() {
		a, err := inspectReader(c.ctx, r, unknownSize, id, artifactPath(id))
		// Never leave the producer blocked: its next write gets err.
		r.CloseWithError(err)
		checked <- verdict{a, err}
	}()
	// Only the first close counts. This one is for a producer that panics.
	defer pipe.CloseWithError(errCutShort)

	w := &forwarder{ctx: c.ctx, check: pipe, dst: c.dst}
	err := c.fill(w, store, produce)
	if err != nil || w.lost != nil || w.refused != nil {
		pipe.CloseWithError(errCutShort)
	} else {
		pipe.Close()
	}
	start := time.Now()
	got := <-checked
	c.mu.Lock()
	c.checking += w.waited + time.Since(start)
	c.mu.Unlock()

	invalid := Failure{Code: codeVerify, Phase: phaseVerify, Zone: store.Zone, Artifact: id}
	notValid := func(why error) error { return fmt.Errorf("artifact %s is not valid: %w", id, why) }
	switch {
	case w.lost != nil:
		// The receiver failed, whatever the producer made of it.
		err = unsent(c.ctx, lost, w.lost, err)
	case w.refused != nil && c.ctx.Err() == nil:
		if errors.Is(err, w.refused) {
			err = nil // the producer only repeats it
		}
		err = unsent(c.ctx, invalid, notValid(w.refused), err)
	case err != nil:
		// The check saw the archive end early. That says nothing new.
		err = c.unfilled(phase, store, id, produce, err)
	case c.ctx.Err() != nil:
		err = c.ctx.Err()
	case w.n == 0:
		err = emptyArtifact(phase, store, id)
	case got.err != nil:
		err = unsent(c.ctx, invalid, notValid(got.err), nil)
	case got.artifact.Size != w.n:
		err = unsent(c.ctx, invalid, notValid(fmt.Errorf("%d bytes were checked, but %d were sent", got.artifact.Size, w.n)), nil)
	default:
		if err = c.dst.end(got.artifact); err != nil {
			err = unsent(c.ctx, lost, err, nil)
		}
	}
	if err != nil {
		return Artifact{}, w.n, err
	}
	return got.artifact, w.n, nil
}

// forwarder passes an archive to its check, then to the receiver. Nothing
// goes to the receiver once the check has failed. The first failure is
// final, even for a producer that ignores it: an archive has no holes.
type forwarder struct {
	ctx    context.Context
	check  io.Writer
	dst    io.Writer
	n      int64         // bytes that dst took
	waited time.Duration // for check

	refused error // the check's failure
	lost    error // dst's
}

func (w *forwarder) Write(p []byte) (int, error) {
	switch {
	case w.lost != nil:
		return 0, w.lost
	case w.refused != nil:
		return 0, w.refused
	case w.ctx.Err() != nil:
		return 0, w.ctx.Err()
	case len(p) == 0:
		return 0, nil
	}
	start := time.Now()
	_, err := w.check.Write(p)
	w.waited += time.Since(start)
	if err != nil {
		w.refused = err
		return 0, err
	}
	n, err := w.dst.Write(p)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	w.n += int64(n)
	w.lost = err
	return n, err
}

// unsent is f, with what a producer said about it, if anything, after its
// own cause. Where coded keeps only the cause, so does this: the target
// knows its own failures best, and an interruption has no code.
func unsent(ctx context.Context, f Failure, own, producer error) error {
	cause := own
	if producer != nil {
		// A producer that only wraps the cause adds where it happened. But
		// its own code, or one it puts first, must not hide the reason.
		mine, _ := errors.AsType[*Failure](own)
		first, _ := errors.AsType[*Failure](producer)
		if errors.Is(producer, own) && mine == first {
			cause = producer
		} else {
			cause = errors.Join(own, producer)
		}
	}
	f.Cause = own
	if coded(ctx, &f) != error(&f) {
		return cause
	}
	f.Cause = cause
	return &f
}
