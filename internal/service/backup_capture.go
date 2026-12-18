package service

// A capture copies a backup plan's data to the owner's client. Named
// volumes with the files policy and every image are archived while their
// apps run. A store with the cold policy is copied while every active app
// of its zone is stopped, one zone at a time: the zone's units are stopped
// together and started together, in one systemd transaction each, so that
// their own unit dependencies order them. Hive adds no order of its own.
//
// Nothing the client sends decides what runs. Its plan is only compared
// with one that the service builds again from the installed configuration
// and fresh observations; everything acted on comes from the service's.
// The client's permission to stop must be explicit, and its free space must
// cover the estimate before anything stops.
//
// A client that streams keeps no archive on disk, so its free space does not
// count. Instead it is asked for a checkpoint before each zone with cold
// data, while every app runs. A zone whose checkpoint does not pass in time
// is neither recorded nor stopped, nor is any after it.
//
// Bringing the stopped apps back comes first. Before a zone stops, the set
// of its active apps is recorded durably (execute.CaptureJournal), so that
// a later run of the service starts them even when this one dies. They are
// started again when the copy fails, when the client goes away or stops
// reading, and when the copy runs out of time; a client that does not read
// is never waited for. A failed restart is reported apart from the failure
// of the capture (captureRestartError).
//
// Failures are *backup.Failure. Their words are Hive's own: what a command
// or a zone printed goes to the service's log only.

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// captureBusy is what a capture is told while another change of the
// machine works.
const captureBusy = "Another change of this machine (an apply, a prune or a backup) is in progress. Try again when it is done."

// capture copies the data of a plan, as the owner reviewed it, through
// sink. It holds the gate of changes throughout: no apply, prune, update,
// restart or release operation runs meanwhile.
func (s *Server) capture(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
	before := backup.CaptureReport{Timings: &backup.Timings{Zones: []backup.ZoneTiming{}}}
	going, idle, ok := s.gate.change()
	if !ok {
		return before, &backup.Failure{Code: "busy", Phase: "preflight", Cause: &problem{http.StatusConflict, captureBusy}}
	}
	defer s.gate.changed()
	if len(going) > 0 {
		select {
		case <-idle:
		case <-ctx.Done():
			return before, fmt.Errorf("the client left while the capture waited for %s. Nothing was copied or stopped", strings.Join(going, ", "))
		}
	}
	c := s.capturer()
	defer func() {
		if _, found, err := c.journal.Read(); found || err != nil {
			s.retryCapture(s.base)
		}
	}()
	return c.run(ctx, req, sink)
}

// resumeCapture starts again the apps that an interrupted capture left
// stopped, from its durable record. It returns an error only when that
// record cannot be read or the start could not be requested.
// An app that was started and does not come up is logged as an alert,
// since restarting the service cannot help it.
func (s *Server) resumeCapture(ctx context.Context) error {
	_, idle, ok := s.gate.change()
	if !ok {
		return errors.New(captureBusy)
	}
	defer s.gate.changed()
	select {
	case <-idle:
	case <-ctx.Done():
		return ctx.Err()
	}
	if !s.Hold.Active() {
		if err := s.capturer().resume(ctx); err != nil {
			return err
		}
	}
	// Clear this under the gate, so a failed start in the next capture
	// can always arrange a new retry.
	s.restartPending.Store(false)
	return nil
}

// Keep status and diagnostics available even if a zone's user manager
// is down, or the interruption record cannot be read. Each attempt goes
// through the usual change gate and checks the disaster recovery hold.
func (s *Server) retryCapture(ctx context.Context) {
	if ctx == nil || ctx.Err() != nil || !s.restartPending.CompareAndSwap(false, true) {
		return
	}
	s.Log.Print("ALERT: backup restart pending. Check /var/lib/hive/capture.json and the zone's user manager. Hive will retry.")
	go retryRestart(ctx, 15*time.Second, s.Log, s.resumeCapture)
}

func retryRestart(ctx context.Context, delay time.Duration, log *log.Logger, resume func(context.Context) error) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		if err := resume(ctx); err != nil {
			log.Printf("ALERT: cannot finish the restart after an interrupted backup: %v", err)
			delay = min(2*delay, 5*time.Minute)
			continue
		}
		return
	}
}

func (s *Server) capturer() *capturer {
	logger := s.Log
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	return &capturer{m: liveCapture{s}, journal: execute.CaptureJournal{}, log: logger, limits: defaultCaptureLimits}
}

// captureMachine is what a capture asks of the machine. liveCapture is the
// service's; the tests give a capture a machine of their own.
type captureMachine interface {
	// plan builds the backup plan of scope again, as the owner's client
	// builds it, from the installed configuration and fresh observations.
	plan(ctx context.Context, scope backup.Scope) (backup.Plan, error)
	// zone is a created zone of the configuration, with all its apps.
	zone(name string) (captureZone, error)
	// checkStarts checks the local references the units will use on restart.
	checkStarts(ctx context.Context, z captureZone, apps []backup.App) error
	// account is the user ID of a zone's account, when it exists.
	account(name string) (uid int, found bool, err error)
	// look is what systemd and Podman say now about every app of a zone,
	// as "hive status" shows it.
	look(ctx context.Context, z captureZone) (look.Zone, error)
	// volumes lists the named volumes of a zone and every container that
	// references them.
	volumes(ctx context.Context, z captureZone) (look.StorageZone, error)
	// systemctl runs "systemctl --user VERB -- UNITS..." in a zone. A
	// status other than 0 is a *systemctlFailed.
	systemctl(ctx context.Context, uid int, verb string, units []string) error
	// release reads a saved release record; the zero record when none.
	release(k recovery.Key) (recovery.Record, error)
	volumeBytes(ctx context.Context, uid int, name string) (int64, error)
	// imageBytes is about what saveImage writes, with a margin.
	imageBytes(ctx context.Context, uid int, id string) (int64, error)
	saveVolume(ctx context.Context, uid int, name string, cold bool, dst io.Writer) error
	// A nonempty reason means this image needed normal disk scratch.
	saveImage(ctx context.Context, uid int, id string, dst io.Writer) (diskReason string, err error)
}

// captureJournal is execute.CaptureJournal.
type captureJournal interface {
	Read() (execute.CaptureStop, bool, error)
	Begin(execute.CaptureStop) error
	Clear(id string) error
}

// captureZone is a zone as a capture acts on it.
type captureZone struct {
	Name string
	UID  int
	Apps []captureApp // every app of the zone, in the configuration's order
	// desired is the zone of the configuration; nil when it is not there
	// any more (resume).
	desired *plan.Zone
}

type captureApp struct {
	Name, Unit string
}

// systemctlFailed is a systemctl that ran in its zone and returned status.
type systemctlFailed struct{ status int }

func (e *systemctlFailed) Error() string {
	return fmt.Sprintf("systemctl returned status %d", e.status)
}

// The words of backup.ZoneTiming.
const (
	stopConfirmed   = "confirmed"
	stopUnconfirmed = "unconfirmed"

	restartConfirmed = "confirmed"
	restartPending   = "pending" // not even requested: Hive's service retries
	restartFailed    = "failed"
	restartUnknown   = "unknown" // requested, but nobody could look
)

// captureRestartError says that apps a capture stopped are not confirmed
// running again. It is reported apart from the failure of the capture
// itself, which Cause holds when there was one.
type captureRestartError struct {
	Zone string
	Apps []string
	// Problem says what was seen.
	Problem string
	// State is restartPending, restartFailed or restartUnknown. The record
	// of a pending one is kept for another attempt.
	State string
	Cause error
}

func (e *captureRestartError) Error() string {
	word := "FAILED"
	if e.State == restartPending {
		word = "PENDING"
	}
	msg := fmt.Sprintf("RESTART %s: %s in zone %s stopped for the backup and not confirmed running again: %s", word, strings.Join(e.Apps, ", "), e.Zone, e.Problem)
	if e.State == restartPending {
		msg += " Hive's service will retry the start."
	}
	if e.Cause != nil {
		msg += " The capture failed too: " + e.Cause.Error()
	}
	return msg
}

func (e *captureRestartError) Unwrap() error { return e.Cause }

// Codes of backup.Failure that a capture acts on itself.
const (
	codeCanceled = "canceled"
	// codeUnobserved: a read was inconclusive. It alone is worth another.
	codeUnobserved = backup.CodeObservationFailed
)

// failed gives err a code and a place, unless it has them already.
func failed(f backup.Failure, err error) error {
	if err == nil || errors.As(err, new(*backup.Failure)) {
		return err
	}
	f.Cause = err
	return &f
}

// observeTries is how often an inconclusive read is made in all.
const observeTries = 3

// observe repeats a read of the machine that was inconclusive, a few times
// and a moment apart. Anything definite stands at once, bad news included.
func (c *capturer) observe(ctx context.Context, read func(context.Context) error) error {
	query := ctx
	for try := 1; ; try++ {
		err := read(query)
		if err == nil {
			return nil
		}
		f, ok := errors.AsType[*backup.Failure](err)
		if ok && f.Code == codeUnobserved && try < observeTries {
			if try == 1 {
				var cancel context.CancelFunc
				query, cancel = context.WithTimeout(ctx, backup.ObservationRetry)
				defer cancel()
			}
			select {
			case <-query.Done():
			case <-time.After(c.limits.step):
				continue
			}
		}
		if ctx.Err() != nil {
			left := backup.Failure{Code: codeCanceled}
			if ok {
				left.Phase, left.Zone = f.Phase, f.Zone
			}
			return failed(left, fmt.Errorf("the client left while the capture checked the machine: %w", ctx.Err()))
		}
		return err
	}
}

// observePlan builds the plan again for a phase of the capture.
func (c *capturer) observePlan(ctx context.Context, scope backup.Scope, phase, problem string) (p backup.Plan, err error) {
	err = c.observe(ctx, func(ctx context.Context) (err error) {
		if p, err = c.m.plan(ctx, scope); err != nil {
			c.log.Printf("backup capture: cannot plan (%s): %v", phase, err)
			return failed(backup.Failure{Code: codeUnobserved, Phase: phase}, errors.New(problem))
		}
		if p.Failure != nil {
			// A partial status can be a valid plan response with problems.
			// Retry only a failed observation, never a concrete refusal.
			why := *p.Failure
			why.Phase = phase
			return &why
		}
		return nil
	})
	return p, err
}

// captureLimits are the bounds of a capture. The tests shorten them.
type captureLimits struct {
	// reserve is what the client's disk keeps free of the space it
	// reported.
	reserve int64
	// stall is the longest time a streamed archive may go without output.
	stall time.Duration
	// grace is how long a producer gets to end after its copy was given
	// up, before the zone starts again. The client is never waited for.
	grace time.Duration
	// stop and start bound one systemctl each; retry is how long a start
	// that could not even be requested is tried again.
	stop, start, retry time.Duration
	// healthy is how long restarted apps get to come up, step the time
	// between two looks and stay the time between the two looks that
	// confirm a restarted app keeps running.
	healthy, step, stay time.Duration
	// A zone stays stopped for windowBase, plus the time its stores take
	// at windowRate bytes per second, and windowMost at most.
	windowBase, windowMost time.Duration
	windowRate             int64
}

var defaultCaptureLimits = captureLimits{
	reserve:    64 << 20,
	stall:      2 * time.Minute,
	grace:      10 * time.Second,
	stop:       5 * time.Minute,
	start:      10 * time.Minute,
	retry:      30 * time.Second,
	healthy:    startWait + 30*time.Second,
	step:       startStep,
	stay:       stayWait,
	windowBase: 10 * time.Minute,
	windowRate: 4 << 20,
	windowMost: 4 * time.Hour,
}

// window is how long a zone may stay stopped while bytes are copied.
func (l captureLimits) window(bytes int64) time.Duration {
	d := l.windowBase
	if l.windowRate > 0 {
		if bytes/l.windowRate >= int64(l.windowMost/time.Second) {
			return l.windowMost
		}
		d += time.Duration(bytes/l.windowRate) * time.Second
	}
	return min(d, l.windowMost)
}

type capturer struct {
	m       captureMachine
	journal captureJournal
	log     *log.Logger
	limits  captureLimits
}

// Copy errors that a capture produces itself.
var (
	errNoSpace = errors.New("the archives would exceed the space the client reported")
	errTooLong = errors.New("the archives are too large to count")
	errStalled = errors.New("the client stopped taking the archive")
	errWindow  = errors.New("the copy took longer than the zone may stay stopped")
)

var (
	gitRevision = regexp.MustCompile(`^([0-9a-f]{40}([0-9a-f]{24})?)?$`)
	volumeName  = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,254}$`)
)

// captureWork is what a validated plan asks a capture to do.
type captureWork struct {
	images   []captureImage
	running  []captureStore // archived while their apps run
	cold     []coldZone     // in the order of their names
	records  []recovery.Record
	estimate int64 // of every image and volume to archive
}

type captureImage struct {
	id  string
	uid int
}

type captureStore struct {
	backup.Store
	uid      int
	estimate int64
	// owner: an original shared folder that the owner's client copies
	// locally while the zone is stopped.
	owner bool
}

type coldZone struct {
	zone     captureZone
	apps     []backup.App    // to stop, with their identities before
	check    map[string]bool // also check cold writers that were already down
	stores   []captureStore
	estimate int64
}

// Account for owner folders in the copy deadline without reading owner
// paths as root or charging the same bytes to the disk budget twice.
// Only known stores contribute, and the same hard time limit applies.
func (cz coldZone) copyBytes(shared map[string]int64) int64 {
	n := cz.estimate
	for _, store := range cz.stores {
		if store.owner {
			n += min(max(shared[store.ID], 0), math.MaxInt64-n)
		}
	}
	return n
}

// run is one capture. The caller holds the gate of changes.
func (c *capturer) run(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (report backup.CaptureReport, err error) {
	report = backup.CaptureReport{Releases: []recovery.Record{}, Restarted: []backup.App{}, Timings: &backup.Timings{Zones: []backup.ZoneTiming{}}}
	// Until something is copied, what is refused is the request.
	refuse := func(code, format string, args ...any) error {
		return failed(backup.Failure{Code: code, Phase: "preflight"}, fmt.Errorf(format, args...))
	}
	if sink == nil {
		return report, refuse("invalid_request", "no client to take the archives")
	}
	if req.Stream && req.Checkpoint == nil {
		return report, refuse("invalid_request", "a streamed capture needs a client that answers checkpoints")
	}
	// What an earlier capture left stopped comes back before anything else.
	if err := c.pending(ctx); err != nil {
		return report, err
	}
	scope := req.Plan.Scope
	if scope.App != "" && scope.Zone != "" || scope.App != "" && !zone.ValidName(scope.App) || scope.Zone != "" && !zone.ValidName(scope.Zone) {
		return report, refuse("invalid_request", "invalid backup scope")
	}
	if !gitRevision.MatchString(req.Plan.ConfigRevision) {
		return report, refuse("invalid_request", "invalid configuration revision")
	}
	live, err := c.observePlan(ctx, scope, "preflight", "cannot build the backup plan again from the installed configuration and live state. Nothing was copied or stopped. Check hive backup plan")
	if err != nil {
		return report, err
	}
	// Informational, as only the owner's client reads it from Git.
	live.ConfigRevision = req.Plan.ConfigRevision
	if len(live.Problems) > 0 {
		return report, refuse("plan_blocked", "the backup plan has %d problem(s). Nothing was copied or stopped. See hive backup plan", len(live.Problems))
	}
	if !live.SameInputs(req.Plan) {
		return report, req.Plan.ChangeFailure(live, "preflight", fmt.Sprintf("the machine no longer matches the reviewed plan (%s). Nothing was copied or stopped", planDifference(req.Plan, live)))
	}
	if stops := describeStops(live.Stops); stops != "" && !req.AllowStop {
		return report, refuse("permission_required", "this capture stops %s while it copies their cold data, and needs explicit permission to. Nothing was copied or stopped", stops)
	}
	work, err := c.prepare(ctx, live)
	if err != nil {
		return report, failed(backup.Failure{Code: "capture_refused", Phase: "preflight"}, err)
	}
	report.Releases = work.records
	report.Timings.EstimatedBytes = work.estimate
	progress := &captureProgress{limit: math.MaxInt64, full: errTooLong}
	if !req.Stream {
		if req.Available <= c.limits.reserve || work.estimate > req.Available-c.limits.reserve {
			return report, refuse("insufficient_space", "the client reported %d bytes free, and the images and volumes may need %d plus a reserve of %d. Nothing was copied or stopped", max(req.Available, 0), work.estimate, c.limits.reserve)
		}
		progress.limit, progress.full = req.Available-c.limits.reserve, errNoSpace
	}
	// A zone that cannot stop now is found before the slow exports, and
	// looked at again right before it stops.
	for _, cz := range work.cold {
		if err := c.ready(ctx, cz, "preflight"); err != nil {
			return report, err
		}
	}

	// Slow preparation first, while everything runs.
	save := func(phase, id string, produce func(context.Context, io.Writer) error) error {
		if err := c.send(ctx, sink, id, progress, produce); err != nil {
			return archiveFailed(phase, "", id, fmt.Errorf("%w. Nothing was stopped", err))
		}
		return nil
	}
	measure := func(ms, bytes *int64, export func() error) error {
		began, before := time.Now(), progress.written.Load()
		defer func() {
			*ms, *bytes = time.Since(began).Milliseconds(), progress.written.Load()-before
		}()
		return export()
	}
	if err := measure(&report.Timings.ImagesMS, &report.Timings.ImageBytes, func() error {
		for _, img := range work.images {
			var diskReason string
			if err := save("images", backup.ImageKey(img.id), func(ctx context.Context, w io.Writer) error {
				var err error
				diskReason, err = c.m.saveImage(ctx, img.uid, img.id, w)
				return err
			}); err != nil {
				return err
			}
			if diskReason != "" {
				report.Timings.DiskImages = append(report.Timings.DiskImages, backup.DiskImage{ImageID: img.id, Reason: diskReason})
			}
		}
		return nil
	}); err != nil {
		return report, err
	}
	if err := measure(&report.Timings.FilesMS, &report.Timings.FileBytes, func() error {
		for _, st := range work.running {
			if err := save("files", st.ID, func(ctx context.Context, w io.Writer) error {
				return c.m.saveVolume(ctx, st.uid, st.Name, false, w)
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return report, err
	}
	for i, cz := range work.cold {
		var left int64
		for _, other := range work.cold[i:] {
			left += other.estimate
		}
		if written := progress.written.Load(); !req.Stream && left > progress.limit-written {
			return report, failed(backup.Failure{Code: "insufficient_space", Phase: "before_stop", Zone: cz.zone.Name},
				fmt.Errorf("%d bytes are written and the cold stores may need %d more, beyond the space the client reported. Zone %s was not stopped", written, left, cz.zone.Name))
		}
		cz.estimate = cz.copyBytes(req.SharedBytes)
		if req.Stream {
			if err := c.checkpoint(ctx, req.Checkpoint, cz.zone.Name); err != nil {
				return report, err
			}
		}
		// Whatever the checkpoint waited for, the zone is looked at again.
		if err := c.interrupt(ctx, cz, sink, progress, &report); err != nil {
			return report, err
		}
	}
	return report, c.recheck(ctx, live, report)
}

// checkpoint waits until the client lets a zone stop. ask bounds the wait.
// Nothing of the zone was recorded or stopped yet, and a failure leaves it
// that way.
func (c *capturer) checkpoint(ctx context.Context, ask func(zone string) error, name string) error {
	err := ask(name)
	if ctx.Err() != nil {
		return failed(backup.Failure{Code: codeCanceled, Phase: "before_stop", Zone: name}, fmt.Errorf("the client left before zone %s stopped: %w", name, ctx.Err()))
	}
	if err == nil {
		return nil
	}
	c.log.Printf("backup capture: checkpoint of zone %s: %v", name, err)
	if errors.Is(err, wire.ErrCheckpoint) {
		return zoneFailure("checkpoint_timeout", "before_stop", name, "", "the client did not confirm in time that the zone can stop")
	}
	return zoneFailure("checkpoint_refused", "before_stop", name, "", "the client did not let the zone stop")
}

// pending finishes the interruption that an earlier capture recorded, if
// any, and then refuses: that capture is not resumed, and this one plans
// from a machine that has settled.
func (c *capturer) pending(ctx context.Context) error {
	entry, found, err := c.journal.Read()
	if err != nil {
		c.log.Printf("backup capture: %v", err)
		return failed(backup.Failure{Code: "journal_failed", Phase: "preflight"}, errors.New("the record of an interrupted capture cannot be read. Check hive's service log"))
	}
	if !found {
		return nil
	}
	interrupted := backup.Failure{Code: "capture_interrupted", Phase: "preflight", Zone: entry.Zone}
	started, err := c.recover(ctx, entry)
	if err != nil {
		return failed(interrupted, err)
	}
	if !started {
		return failed(interrupted, fmt.Errorf("an earlier capture of zone %s was interrupted, and the zone has lost its account since. Nothing was started. Check hive status, then plan again", entry.Zone))
	}
	return failed(interrupted, fmt.Errorf("an earlier capture was interrupted while zone %s was stopped. Its apps were started again. Check hive status, then plan again", entry.Zone))
}

// prepare validates the stores, stops, images and releases of a plan the
// service built, and resolves everything to act on.
func (c *capturer) prepare(ctx context.Context, p backup.Plan) (captureWork, error) {
	var w captureWork
	zones := map[string]captureZone{}
	zoneOf := func(name string) (captureZone, error) {
		if z, ok := zones[name]; ok {
			return z, nil
		}
		z, err := c.m.zone(name)
		if err != nil {
			c.log.Printf("backup capture: zone %s: %v", name, err)
			return z, fmt.Errorf("zone %s is not a created zone of the configuration", name)
		}
		zones[name] = z
		return z, nil
	}
	apps := map[string]backup.App{}
	for _, a := range p.Apps {
		apps[a.Zone+"/"+a.Name] = a
	}

	// Stores. Cold ones are grouped by zone.
	cold := map[string]*coldZone{}
	coldOf := func(name string) (*coldZone, error) {
		if cz, ok := cold[name]; ok {
			return cz, nil
		}
		z, err := zoneOf(name)
		if err != nil {
			return nil, err
		}
		cold[name] = &coldZone{zone: z, check: map[string]bool{}}
		return cold[name], nil
	}
	for _, st := range p.Stores {
		kind, err := classify(st)
		if err != nil {
			return w, err
		}
		if kind == "" {
			continue // disposable, or the external backup's
		}
		for _, m := range p.Mounts {
			if m.Store == st.ID && m.Zone != st.Zone && kind != "running" {
				return w, fmt.Errorf("store %s is also used by zone %s. Hive stops one zone at a time, so it cannot copy it cold", st.ID, m.Zone)
			}
		}
		cs := captureStore{Store: st, owner: kind == "owner"}
		if st.Kind == backup.StoreVolume {
			z, err := zoneOf(st.Zone)
			if err != nil {
				return w, err
			}
			cs.uid = z.UID
			n, err := c.m.volumeBytes(ctx, z.UID, st.Name)
			if err != nil || n < 0 {
				c.log.Printf("backup capture: size of %s: %v", st.ID, err)
				return w, failed(backup.Failure{Code: codeUnobserved, Phase: "preflight", Zone: st.Zone, Artifact: st.ID},
					fmt.Errorf("cannot measure volume %s. Nothing was copied or stopped", st.ID))
			}
			padding := n/8 + 1<<20
			if n > math.MaxInt64-padding-w.estimate {
				return w, errors.New("the volume size estimates are too large. Nothing was copied or stopped")
			}
			cs.estimate = n + padding
			w.estimate += cs.estimate
		}
		if kind == "running" {
			w.running = append(w.running, cs)
			continue
		}
		cz, err := coldOf(st.Zone)
		if err != nil {
			return w, err
		}
		cz.stores = append(cz.stores, cs)
		cz.estimate += cs.estimate
	}
	for _, m := range p.Mounts {
		if cz := cold[m.Zone]; cz != nil && m.App != "" && m.Policy == backup.PolicyCold {
			cz.check[m.App] = true
		}
	}

	// Stops: exactly the zones with cold data, with apps of the plan.
	seen := map[string]bool{}
	for _, stop := range p.Stops {
		cz := cold[stop.Zone]
		if cz == nil || seen[stop.Zone] {
			return w, fmt.Errorf("the plan stops zone %s, which has no cold store to copy", stop.Zone)
		}
		seen[stop.Zone] = true
		for _, name := range stop.Apps {
			a, ok := apps[stop.Zone+"/"+name]
			if !ok {
				return w, fmt.Errorf("the capture would stop %s/%s, which is outside the plan. Plan the whole zone %s", stop.Zone, name, stop.Zone)
			}
			if !slices.ContainsFunc(cz.zone.Apps, func(z captureApp) bool { return z.Name == name }) || a.ZoneUID != cz.zone.UID ||
				!recovery.ValidImageID(a.ImageID) || !recovery.ValidImageID(a.ContainerID) || a.State != look.Running ||
				slices.ContainsFunc(cz.apps, func(b backup.App) bool { return b.Name == name }) {
				return w, fmt.Errorf("the plan cannot stop %s/%s: it is not a running app of the zone with a known container and image", stop.Zone, name)
			}
			cz.apps = append(cz.apps, a)
			cz.check[a.Name] = true
		}
	}
	for _, name := range slices.Sorted(maps.Keys(cold)) {
		cz := cold[name]
		slices.SortFunc(cz.stores, func(a, b captureStore) int { return strings.Compare(a.ID, b.ID) })
		w.cold = append(w.cold, *cz)
	}
	slices.SortFunc(w.running, func(a, b captureStore) int { return strings.Compare(a.ID, b.ID) })

	// Every running image, from one zone that has it, and every previous
	// release still promised for a rollback. Release records must have
	// settled.
	images := map[string]int{}
	ordered := slices.Clone(p.Apps)
	slices.SortFunc(ordered, func(a, b backup.App) int {
		return cmp.Or(strings.Compare(a.Zone, b.Zone), strings.Compare(a.Name, b.Name))
	})
	for _, a := range ordered {
		if !recovery.ValidImageID(a.ImageID) || !zone.IsUID(a.ZoneUID) {
			return w, fmt.Errorf("the image of %s/%s is unknown, so a restore could not use the same one", a.Zone, a.Name)
		}
		if _, ok := images[a.ImageID]; !ok {
			images[a.ImageID] = a.ZoneUID
		}
	}
	for _, a := range ordered {
		r, err := c.m.release(recovery.Key{Zone: a.Zone, UID: a.ZoneUID, App: a.Name})
		if err != nil {
			c.log.Printf("backup capture: release of %s/%s: %v", a.Zone, a.Name, err)
			return w, failed(backup.Failure{Code: codeUnobserved, Phase: "preflight", Zone: a.Zone, App: a.Name},
				fmt.Errorf("cannot read the release record of %s/%s. Check hive release status --app %s", a.Zone, a.Name, a.Name))
		}
		if r.Version == 0 {
			if a.ReleaseDigest != "" {
				return w, fmt.Errorf("%s/%s has no saved release record. Check hive release status --app %s", a.Zone, a.Name, a.Name)
			}
			continue
		}
		if r.Pending != "" || r.Zone != a.Zone || r.App != a.Name || r.UID != a.ZoneUID {
			return w, fmt.Errorf("the release of %s/%s has not settled. Back up after it does. Check hive release status --app %s", a.Zone, a.Name, a.Name)
		}
		w.records = append(w.records, r)
		if r.Previous != "" {
			if _, ok := images[r.Previous]; !ok {
				images[r.Previous] = r.UID
			}
		}
	}
	if w.records == nil {
		w.records = []recovery.Record{}
	}
	if err := backup.ValidateReleases(p, w.records); err != nil {
		return w, err
	}
	for _, id := range slices.Sorted(maps.Keys(images)) {
		n, err := c.m.imageBytes(ctx, images[id], id)
		if err != nil || n < 0 {
			c.log.Printf("backup capture: size of image %s: %v", id, err)
			return w, failed(backup.Failure{Code: codeUnobserved, Phase: "preflight", Artifact: backup.ImageKey(id)},
				fmt.Errorf("cannot measure image %s. Nothing was copied or stopped", id))
		}
		if n > math.MaxInt64-w.estimate {
			return w, errors.New("the image size estimates are too large. Nothing was copied or stopped")
		}
		w.estimate += n
		w.images = append(w.images, captureImage{id: id, uid: images[id]})
	}
	return w, nil
}

// classify says how a capture treats a store: "running" (archived while
// its apps run), "cold" (archived while its zone is stopped), "owner" (an
// original shared folder the client copies while its zone is stopped) or
// "" (not copied by Hive).
func classify(st backup.Store) (string, error) {
	unsupported := fmt.Errorf("Hive cannot capture store %s (%s, policy %s)", st.ID, st.Kind, st.Policy)
	if !zone.ValidName(st.Zone) || !strings.HasPrefix(st.ID, st.Zone+"/"+st.Kind+"/") {
		return "", unsupported
	}
	if st.Policy == backup.PolicyDisposable {
		return "", nil
	}
	switch st.Kind {
	case backup.StoreVolume:
		if st.ID != st.Zone+"/volume/"+st.Name || !volumeName.MatchString(st.Name) || st.External || st.Path != "" {
			return "", unsupported
		}
		switch st.Policy {
		case backup.PolicyCold:
			return "cold", nil
		case backup.PolicyFiles:
			return "running", nil
		}
	case backup.StoreShared:
		switch {
		case st.Policy == backup.PolicyFiles && st.External:
			return "", nil
		case st.Policy == backup.PolicyCold && !st.External && st.ID == st.Zone+"/shared/"+st.Name && zone.ValidName(st.Name):
			return "owner", nil
		}
	case backup.StoreBind:
		if st.Policy == backup.PolicyFiles && st.External {
			return "", nil
		}
	}
	return "", unsupported
}

// zoneFailure is a failure of one zone. It says what was left alone.
func zoneFailure(code, phase, zone, app, problem string) error {
	text := fmt.Sprintf("zone %s: %s", zone, problem)
	switch phase {
	case "preflight":
		text += ". Nothing was copied or stopped"
	case "before_stop":
		text += ". Nothing in it was stopped"
	case "stop":
		text += ". Nothing was copied from it"
	case "copy":
		text = fmt.Sprintf("zone %s after the copy: %s", zone, problem)
	}
	return &backup.Failure{Code: code, Phase: phase, Zone: zone, App: app, Cause: errors.New(text)}
}

// interrupt copies the cold stores of one zone while its active apps are
// stopped, and starts them again whatever happens. The report gets the
// interruption and the apps it replaced, also when it fails.
func (c *capturer) interrupt(ctx context.Context, cz coldZone, sink backup.Sink, progress *captureProgress, report *backup.CaptureReport) (err error) {
	name := cz.zone.Name
	if err := c.ready(ctx, cz, "before_stop"); err != nil {
		return err
	}
	entry := execute.CaptureStop{Schema: 1, ID: captureID(), Zone: name, UID: cz.zone.UID}
	for _, a := range cz.apps {
		entry.Apps = append(entry.Apps, execute.CaptureApp{Name: a.Name, ImageID: a.ImageID, ContainerID: a.ContainerID})
	}
	// Stopping, checking and starting go on when the client leaves.
	detached := context.WithoutCancel(ctx)
	t := backup.ZoneTiming{Zone: name, Apps: appNames(cz.apps), Stop: stopUnconfirmed, Restart: restartUnknown}
	spent, since := &t.StopMS, time.Now()
	next := func(ms *int64) {
		now := time.Now()
		*spent = now.Sub(since).Milliseconds()
		spent, since = ms, now
	}
	if len(entry.Apps) > 0 {
		if err := c.journal.Begin(entry); err != nil {
			c.log.Printf("backup capture: cannot record the interruption of zone %s: %v", name, err)
			return zoneFailure("journal_failed", "before_stop", name, "", "cannot record which of its apps run")
		}
		if err := ctx.Err(); err != nil {
			c.clear(entry)
			return failed(backup.Failure{Code: codeCanceled, Phase: "before_stop", Zone: name}, fmt.Errorf("the client left before zone %s stopped: %w", name, err))
		}
		// net/http recovers handler panics without restarting the service.
		// Run this even while unwinding such a panic, with the gate still held.
		defer func() {
			next(new(int64))
			running, restartErr := c.restart(detached, cz.zone, entry, err, &t)
			report.Timings.Zones = append(report.Timings.Zones, t)
			for _, a := range running {
				// After a refused stop, an app may have run all along.
				if !slices.ContainsFunc(cz.apps, func(old backup.App) bool {
					return old.Name == a.Name && old.ContainerID == a.ContainerID && old.StartedAt == a.StartedAt
				}) {
					report.Restarted = append(report.Restarted, a)
				}
			}
			if restartErr != nil {
				err = restartErr
			}
		}()
		c.log.Printf("backup capture: stopping %s in zone %s", strings.Join(t.Apps, ", "), name)
		since = time.Now()
		stopCtx, cancel := context.WithTimeout(detached, c.limits.stop)
		stopErr := c.m.systemctl(stopCtx, cz.zone.UID, "stop", entry.Units())
		cancel()
		if stopErr != nil {
			c.log.Printf("backup capture: stop in zone %s: %v", name, stopErr)
			problem := "it did not stop, or could not confirm that it did"
			if refused, ok := errors.AsType[*systemctlFailed](stopErr); ok {
				problem = fmt.Sprintf("it did not stop as a whole (systemctl returned status %d)", refused.status)
			} else if errors.Is(stopErr, context.DeadlineExceeded) {
				problem = fmt.Sprintf("it did not stop within %s", c.limits.stop)
			}
			return zoneFailure("stop_failed", "stop", name, "", problem)
		}
	}
	before, down, err := c.stopped(detached, cz, "stop")
	if down {
		t.Stop = stopConfirmed
	}
	if err == nil {
		err = c.unused(detached, cz)
	}
	if err != nil {
		return err
	}
	next(&t.CopyMS)
	if err := c.copyCold(ctx, cz, sink, progress); err != nil {
		return err
	}
	after, _, err := c.stopped(detached, cz, "copy")
	if err != nil {
		return err
	}
	if !maps.Equal(before, after) {
		return failed(backup.Failure{Code: "container_changed", Phase: "copy", Zone: name}, fmt.Errorf("the units of zone %s changed during the cold copy", name))
	}
	return nil
}

// ready checks that a zone can stop as planned: the apps to stop run the
// planned containers and are ready, no other app or container is active,
// and what the units will start from is there.
func (c *capturer) ready(ctx context.Context, cz coldZone, phase string) error {
	return c.observe(ctx, func(ctx context.Context) error {
		lz, err := c.m.look(ctx, cz.zone)
		if err != nil {
			c.log.Printf("backup capture: look at zone %s (%s): %v", cz.zone.Name, phase, err)
			return zoneFailure(codeUnobserved, phase, cz.zone.Name, "", "its state cannot be read")
		}
		if code, app, problem := notReady(lz, cz); code != "" {
			return zoneFailure(code, phase, cz.zone.Name, app, problem)
		}
		if err := c.m.checkStarts(ctx, cz.zone, cz.apps); err != nil {
			if f, ok := errors.AsType[*backup.Failure](err); ok {
				return zoneFailure(f.Code, phase, cz.zone.Name, f.App, f.Error())
			}
			return zoneFailure("image_unresolved", phase, cz.zone.Name, "", err.Error())
		}
		return nil
	})
}

// notReady says why a zone cannot stop as planned, if it cannot. Anything
// definite goes before what could not be observed.
func notReady(lz look.Zone, cz coldZone) (code, app, problem string) {
	if len(lz.Strays) > 0 {
		return "unexpected_container", "", fmt.Sprintf("it has containers that are not in the configuration (%s)", strings.Join(lz.Strays, ", "))
	}
	for _, p := range cz.apps {
		if !slices.ContainsFunc(lz.Apps, func(a look.App) bool { return a.Name == p.Name }) {
			return "plan_changed", p.Name, p.Name + " is missing from its status"
		}
	}
	for _, a := range lz.Apps {
		var c, what string
		if i := slices.IndexFunc(cz.apps, func(p backup.App) bool { return p.Name == a.Name }); i >= 0 {
			c, what = notAsPlanned(a, cz.apps[i])
		} else {
			switch {
			case unitActive(a.Systemd) || containerActive(a.Container):
				c, what = "plan_changed", a.Name+" is active but not planned to stop"
			case a.State == look.Unknown:
				c, what = codeUnobserved, "the state of "+a.Name+" cannot be read"
			case cz.check[a.Name] && !backup.CleanStop(a):
				c, what = "unclean_stop", unclean(a)
			}
		}
		if c != "" && c != codeUnobserved {
			return c, a.Name, what
		}
		if code == "" && c != "" {
			code, app, problem = c, a.Name, what
		}
	}
	return code, app, problem
}

// notAsPlanned says how an app differs from the one that was planned, or
// why it is not ready.
func notAsPlanned(a look.App, p backup.App) (code, problem string) {
	c := a.Container
	if c == nil {
		c = &look.Container{}
	}
	switch a.State {
	case look.Stopped, look.Stopping, look.Failed, look.Restarting, look.Missing:
		return "app_not_running", fmt.Sprintf("%s is %s", a.Name, a.State)
	}
	switch {
	case c.ImageID != "" && c.ImageID != p.ImageID:
		return "image_changed", a.Name + " no longer runs the planned image"
	case c.ID != "" && c.ID != p.ContainerID:
		return "container_changed", a.Name + " no longer runs the planned container"
	case c.StartedAt > 0 && p.StartedAt > 0 && c.StartedAt != p.StartedAt:
		return "container_changed", a.Name + " restarted since it was planned"
	case a.State == look.Starting || a.Health == "starting":
		return "app_starting", a.Name + " is still starting"
	case a.Health == "unhealthy":
		return "app_unhealthy", a.Name + " fails its health check"
	case !a.Ready() || c.ImageID == "":
		return codeUnobserved, a.Name + " cannot be confirmed running and ready"
	}
	return "", ""
}

func containerActive(c *look.Container) bool {
	return c != nil && c.State != "exited" && c.State != "stopped" && c.State != "created"
}

func unclean(a look.App) string {
	u := a.Systemd
	return fmt.Sprintf("%s did not shut down cleanly (%s, %s, status %d), so its data may be inconsistent", a.Name, cmp.Or(u.Active, "unknown"), cmp.Or(u.Result, "unknown"), u.ExitStatus)
}

func unitActive(u look.Unit) bool {
	switch u.Active {
	case "inactive", "failed", "":
		return false
	}
	return true
}

// Compare the last known invocations on both sides of the copy. A unit
// started from outside Hive may have stopped again before the second look.
type stopMark struct {
	invocation string
	started    int64
}

// stopped checks that nothing runs in the zone and that every cold writer
// ended cleanly. down alone says that the apps were seen stopped, cleanly
// or not.
func (c *capturer) stopped(ctx context.Context, cz coldZone, phase string) (units map[string]stopMark, down bool, err error) {
	fail := func(code, app, problem string) error {
		return zoneFailure(code, phase, cz.zone.Name, app, problem)
	}
	active := "stop_failed"
	if phase == "copy" {
		active = "container_changed"
	}
	err = c.observe(ctx, func(ctx context.Context) error {
		units, down = map[string]stopMark{}, false
		lz, err := c.m.look(ctx, cz.zone)
		if err != nil {
			c.log.Printf("backup capture: look at zone %s after the stop: %v", cz.zone.Name, err)
			return fail(codeUnobserved, "", "the stop cannot be confirmed")
		}
		unread := ""
		for _, a := range lz.Apps {
			u := a.Systemd
			units[a.Name] = stopMark{u.Invocation, u.StartedAt}
			if containerActive(a.Container) {
				return fail(active, a.Name, fmt.Sprintf("%s still has a container that is %s", a.Name, a.Container.State))
			}
			if unitActive(u) {
				return fail(active, a.Name, fmt.Sprintf("%s is still %s", a.Name, u.Active))
			}
			if a.State == look.Unknown {
				unread = a.Name
			}
		}
		for name := range cz.check {
			if _, ok := units[name]; !ok {
				return fail("plan_changed", name, name+" is missing from the status after the stop")
			}
		}
		if unread != "" {
			return fail(codeUnobserved, unread, "the stop of "+unread+" cannot be confirmed")
		}
		down = true
		if len(lz.Strays) != 0 {
			return fail("unexpected_container", "", "unexpected containers in the stopped zone")
		}
		for _, a := range lz.Apps {
			if cz.check[a.Name] && !backup.CleanStop(a) {
				return fail("unclean_stop", a.Name, unclean(a))
			}
		}
		return nil
	})
	return units, down, err
}

// unused rules out other containers using the cold volumes.
func (c *capturer) unused(ctx context.Context, cz coldZone) error {
	return c.observe(ctx, func(ctx context.Context) error {
		vz, err := c.m.volumes(ctx, cz.zone)
		if err != nil {
			c.log.Printf("backup capture: volumes of zone %s after the stop: %v", cz.zone.Name, err)
			return zoneFailure(codeUnobserved, "stop", cz.zone.Name, "", "its volumes cannot be checked for remaining users")
		}
		for _, st := range cz.stores {
			if st.Kind != backup.StoreVolume {
				continue
			}
			i := slices.IndexFunc(vz.Volumes, func(v look.LiveVolume) bool { return v.Name == st.Name })
			if i < 0 || !vz.Volumes[i].Present {
				return zoneFailure("volume_missing", "stop", cz.zone.Name, "", fmt.Sprintf("volume %s is missing", st.Name))
			}
			for _, r := range vz.Volumes[i].References {
				switch r.State {
				case "exited", "stopped", "created", "configured":
				default:
					return zoneFailure("volume_in_use", "stop", cz.zone.Name, "", fmt.Sprintf("volume %s is still used by container %s (%s)", st.Name, r.Container, r.State))
				}
			}
		}
		return nil
	})
}

// copyCold copies the cold stores of a stopped zone within its window.
func (c *capturer) copyCold(ctx context.Context, cz coldZone, sink backup.Sink, progress *captureProgress) error {
	ctx, cancel := context.WithTimeoutCause(ctx, c.limits.window(cz.estimate), errWindow)
	defer cancel()
	for _, st := range cz.stores {
		var produce func(context.Context, io.Writer) error
		if !st.owner {
			produce = func(ctx context.Context, w io.Writer) error {
				return c.m.saveVolume(ctx, st.uid, st.Name, true, w)
			}
		}
		if err := c.send(ctx, sink, st.ID, progress, produce); err != nil {
			return archiveFailed("copy", cz.zone.Name, st.ID, fmt.Errorf("zone %s: %w", cz.zone.Name, err))
		}
	}
	return nil
}

// restart starts the stopped apps of a zone again, in one transaction, and
// confirms them. The record of the interruption is removed once their
// start has been requested. cause is the failure of the capture, if any: a
// failed restart goes before it.
func (c *capturer) restart(ctx context.Context, z captureZone, entry execute.CaptureStop, cause error, t *backup.ZoneTiming) ([]backup.App, error) {
	fail := func(phase string, p unconfirmed) error {
		t.Restart = p.state
		code := "restart_failed"
		if p.state == restartPending {
			code = "restart_pending"
		}
		e := &captureRestartError{Zone: entry.Zone, Apps: entryNames(entry), Problem: p.text, State: p.state, Cause: cause}
		c.log.Printf("ALERT: %s", e.Error())
		return &backup.Failure{Code: code, Phase: phase, Zone: entry.Zone, App: p.app, Cause: e}
	}
	began := time.Now()
	pending := func() error {
		t.StartMS = time.Since(began).Milliseconds()
		return fail("restart", unconfirmed{restartPending, "", "their start could not be requested."})
	}
	deadline := began.Add(c.limits.retry)
	var phase string
	for {
		startCtx, cancel := context.WithTimeout(ctx, c.limits.start)
		err := c.m.systemctl(startCtx, z.UID, "start", entry.Units())
		cancel()
		phase = "health"
		if err != nil {
			phase = "restart"
			c.log.Printf("backup capture: start in zone %s: %v", z.Name, err)
		}
		// A start that ran, or ran out of time, was requested: systemd
		// carries out its job whatever came of the command.
		if err == nil || errors.As(err, new(*systemctlFailed)) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
		if !time.Now().Before(deadline) {
			return nil, pending()
		}
		select {
		case <-ctx.Done():
			return nil, pending()
		case <-time.After(c.limits.step):
		}
	}
	requested := time.Now()
	c.clear(entry)
	t.StartMS = requested.Sub(began).Milliseconds()
	running, problem := c.await(ctx, z, entry.Apps)
	t.HealthMS = time.Since(requested).Milliseconds()
	if problem != nil {
		return nil, fail(phase, *problem)
	}
	t.Restart = restartConfirmed
	c.log.Printf("backup capture: %s in zone %s run again", strings.Join(appNames(running), ", "), z.Name)
	return running, nil
}

func (c *capturer) clear(entry execute.CaptureStop) {
	if err := c.journal.Clear(entry.ID); err != nil {
		// Harmless: the next start of the service requests their start
		// again, which changes nothing for what runs.
		c.log.Printf("ALERT: backup capture: cannot remove the record of the interruption of zone %s: %v", entry.Zone, err)
	}
}

// unconfirmed is why stopped apps are not confirmed running again. app is the
// one it was seen on, if any.
type unconfirmed struct{ state, app, text string }

// await waits for every app to run healthy on the same image and keep
// running a moment later. A refused stop or a crash before the stop may
// leave an original container running. The batch start is idempotent.
// AfterCapture separately requires a new container to publish a backup.
func (c *capturer) await(ctx context.Context, z captureZone, apps []execute.CaptureApp) ([]backup.App, *unconfirmed) {
	deadline := time.Now().Add(c.limits.healthy)
	unread := &unconfirmed{restartUnknown, "", "their state cannot be read."}
	problem := unread
	for {
		lz, err := c.m.look(ctx, z)
		if err == nil {
			var restarted []backup.App
			if restarted, problem = restartedApps(lz, apps); problem == nil {
				select {
				case <-ctx.Done():
					return nil, &unconfirmed{restartUnknown, "", "the wait was given up."}
				case <-time.After(c.limits.stay):
				}
				again, err := c.m.look(ctx, z)
				if err != nil {
					problem = unread
				} else if problem = stillRunning(again, lz, restarted); problem == nil {
					return restarted, nil
				}
			}
		}
		if err != nil {
			c.log.Printf("backup capture: look at zone %s after its start: %v", z.Name, err)
		}
		if !time.Now().Before(deadline) {
			return nil, problem
		}
		select {
		case <-ctx.Done():
			return nil, &unconfirmed{restartUnknown, problem.app, "the wait was given up. " + problem.text}
		case <-time.After(c.limits.step):
		}
	}
}

// restartedApps confirms the original running set, or says what is missing.
func restartedApps(lz look.Zone, apps []execute.CaptureApp) ([]backup.App, *unconfirmed) {
	var out []backup.App
	for _, want := range apps {
		i := slices.IndexFunc(lz.Apps, func(a look.App) bool { return a.Name == want.Name })
		if i < 0 {
			return nil, &unconfirmed{restartUnknown, want.Name, want.Name + " is missing from the status."}
		}
		a := lz.Apps[i]
		switch {
		case a.State == look.Unknown:
			return nil, &unconfirmed{restartUnknown, a.Name, "the state of " + a.Name + " cannot be read."}
		case !a.Up() || a.Health == "starting":
			return nil, &unconfirmed{restartFailed, a.Name, fmt.Sprintf("%s is %s (health %s).", a.Name, a.State, cmp.Or(a.Health, "none"))}
		case a.Container.ImageID != want.ImageID:
			return nil, &unconfirmed{restartFailed, a.Name, a.Name + " runs a different image."}
		case !a.Ready() || !recovery.ValidImageID(a.Container.ID) || a.Container.StartedAt <= 0:
			return nil, &unconfirmed{restartUnknown, a.Name, a.Name + " has no confirmed container."}
		}
		out = append(out, backup.App{Zone: lz.Name, Name: a.Name, ImageID: a.Container.ImageID, State: look.Running,
			ContainerID: a.Container.ID, StartedAt: a.Container.StartedAt})
	}
	return out, nil
}

// stillRunning compares a second look with the first.
func stillRunning(again, first look.Zone, restarted []backup.App) *unconfirmed {
	for _, r := range restarted {
		i := slices.IndexFunc(again.Apps, func(a look.App) bool { return a.Name == r.Name })
		j := slices.IndexFunc(first.Apps, func(a look.App) bool { return a.Name == r.Name })
		if i < 0 || j < 0 || !again.Apps[i].Ready() || again.Apps[i].Container.ID != r.ContainerID || again.Apps[i].Container.StartedAt != r.StartedAt ||
			again.Apps[i].Systemd.Restarts > first.Apps[j].Systemd.Restarts {
			return &unconfirmed{restartFailed, r.Name, r.Name + " did not keep running."}
		}
	}
	return nil
}

// recheck builds the plan once more after the capture. Only the observed
// new instances of the apps it restarted may differ, and the release
// records must not have changed.
func (c *capturer) recheck(ctx context.Context, live backup.Plan, report backup.CaptureReport) error {
	changed := func(code, zone, app, format string, args ...any) error {
		return failed(backup.Failure{Code: code, Phase: "recheck", Zone: zone, App: app}, fmt.Errorf(format, args...))
	}
	expected, err := backup.AfterCapture(live, report)
	if err != nil {
		return changed("container_changed", "", "", "the restarted apps do not match the plan: %w", err)
	}
	again, err := c.observePlan(ctx, live.Scope, "recheck", "cannot build the backup plan again after the capture, so it cannot be confirmed consistent")
	if err != nil {
		return err
	}
	again.ConfigRevision = live.ConfigRevision
	if !again.SameInputs(expected) {
		return expected.ChangeFailure(again, "recheck", fmt.Sprintf("the machine changed during the capture (%s). The copy cannot be trusted", planDifference(expected, again)))
	}
	for _, r := range report.Releases {
		if err := c.observe(ctx, func(context.Context) error {
			now, err := c.m.release(r.Key)
			if err != nil {
				c.log.Printf("backup capture: release of %s/%s after the capture: %v", r.Zone, r.App, err)
				return changed(codeUnobserved, r.Zone, r.App, "cannot read the release record of %s/%s after the capture, so it cannot be confirmed consistent", r.Zone, r.App)
			}
			if !now.Equal(r) {
				return changed("release_changed", r.Zone, r.App, "the release of %s/%s changed during the capture. Plan again", r.Zone, r.App)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// resume finishes the interruption that an earlier run recorded.
func (c *capturer) resume(ctx context.Context) error {
	entry, found, err := c.journal.Read()
	if err != nil {
		return fmt.Errorf("cannot read the record of an interrupted backup capture: %w", err)
	}
	if !found {
		return nil
	}
	_, err = c.recover(ctx, entry)
	var restartErr *captureRestartError
	if errors.As(err, &restartErr) && restartErr.State != restartPending {
		// Logged as an alert. A new start of the service would not help.
		return nil
	}
	return err
}

// recover starts the apps of a recorded interruption again in the zone
// account it names, and confirms them. It starts nothing in an account that
// is gone.
func (c *capturer) recover(ctx context.Context, entry execute.CaptureStop) (started bool, err error) {
	uid, found, err := c.m.account(entry.Zone)
	if err != nil {
		return false, fmt.Errorf("cannot read the accounts of the machine: %w", err)
	}
	if !found || uid != entry.UID {
		c.log.Printf("ALERT: backup capture: zone %s, interrupted while %s were stopped, no longer has its account. Nothing was started", entry.Zone, strings.Join(entryNames(entry), ", "))
		c.clear(entry)
		return false, nil
	}
	z, err := c.m.zone(entry.Zone)
	if err != nil || z.UID != entry.UID {
		// Started all the same: they ran when the capture stopped them.
		z = captureZone{Name: entry.Zone, UID: entry.UID}
		for _, name := range entryNames(entry) {
			z.Apps = append(z.Apps, captureApp{Name: name, Unit: name + ".service"})
		}
	}
	c.log.Printf("backup capture: starting %s in zone %s again after an interrupted capture", strings.Join(entryNames(entry), ", "), entry.Zone)
	if _, err := c.restart(ctx, z, entry, nil, &backup.ZoneTiming{}); err != nil {
		return false, err
	}
	return true, nil
}

// captureProgress counts what all archives of a capture wrote.
type captureProgress struct {
	limit   int64 // the space the client reported, unless it streams
	full    error // what a write beyond limit is refused with
	written atomic.Int64
	last    atomic.Int64 // when an archive last made progress, in Unix nanoseconds
}

// guarded is the writer a producer gets: it refuses to write past the
// limit and after its copy was given up, and records progress. It never
// buffers.
type guarded struct {
	w        io.Writer
	ctx      context.Context
	progress *captureProgress
}

func (g *guarded) Write(b []byte) (int, error) {
	if g.ctx.Err() != nil {
		return 0, context.Cause(g.ctx)
	}
	if int64(len(b)) > g.progress.limit-g.progress.written.Load() {
		return 0, g.progress.full
	}
	n, err := g.w.Write(b)
	g.progress.written.Add(int64(n))
	g.progress.last.Store(time.Now().UnixNano())
	return n, err
}

// send hands one archive to the client. A nil produce asks the client to
// copy an original shared folder itself. The copy is given up when ctx
// ends, or when the archive stops making progress; the client is then not
// waited for, only the producer, for a moment, so that its helper in the
// zone has ended before the zone starts again.
func (c *capturer) send(ctx context.Context, sink backup.Sink, id string, progress *captureProgress, produce func(context.Context, io.Writer) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var mu sync.Mutex
	called, produced := false, error(nil)
	var fn func(io.Writer) error
	if produce != nil {
		fn = func(w io.Writer) error {
			mu.Lock()
			called = true
			mu.Unlock()
			err := produce(ctx, &guarded{w: w, ctx: ctx, progress: progress})
			mu.Lock()
			produced = err
			mu.Unlock()
			return err
		}
	}
	progress.last.Store(time.Now().UnixNano())
	done := make(chan error, 1)
	go func() { done <- sink(id, fn) }()
	tick := time.NewTicker(max(c.limits.stall/8, time.Millisecond))
	defer tick.Stop()
	for {
		select {
		case err := <-done:
			mu.Lock()
			wasCalled, producerErr := called, produced
			mu.Unlock()
			switch {
			case context.Cause(ctx) != nil:
				return c.copyFailed(id, context.Cause(ctx))
			case producerErr != nil:
				return c.copyFailed(id, producerErr)
			case err != nil:
				c.log.Printf("backup capture: the client did not take %s: %v", id, err)
				return fmt.Errorf("the client did not take %s: %w", id, err)
			case produce != nil && !wasCalled:
				return fmt.Errorf("the client did not take %s", id)
			}
			return nil
		case <-ctx.Done():
			select {
			case <-done:
			case <-time.After(c.limits.grace):
				c.log.Printf("backup capture: the copy of %s does not end. Going on without it", id)
			}
			return c.copyFailed(id, context.Cause(ctx))
		case <-tick.C:
			if produce != nil && time.Since(time.Unix(0, progress.last.Load())) > c.limits.stall {
				cancel(errStalled)
			}
		}
	}
}

// copyFailed says why an archive was not made, without what a producer or
// the zone printed, which goes to the service's log.
func (c *capturer) copyFailed(id string, err error) error {
	for _, own := range []error{errNoSpace, errTooLong, errStalled, errWindow, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, own) {
			return fmt.Errorf("cannot archive %s: %w", id, own)
		}
	}
	c.log.Printf("backup capture: archive %s: %v", id, err)
	return fmt.Errorf("cannot archive %s. See hive's service log", id)
}

// archiveFailed says where an archive failed.
func archiveFailed(phase, zone, id string, err error) error {
	code := "archive_failed"
	switch {
	case errors.Is(err, errNoSpace):
		code = "insufficient_space"
	case errors.Is(err, context.Canceled):
		code = codeCanceled
	}
	return failed(backup.Failure{Code: code, Phase: phase, Zone: zone, Artifact: id}, err)
}

// planDifference names the parts of two plans that differ.
func planDifference(a, b backup.Plan) string {
	var parts []string
	for _, f := range []struct {
		name string
		x, y any
	}{
		{"scope", a.Scope, b.Scope}, {"configuration", a.ConfigSHA256, b.ConfigSHA256}, {"apps", a.Apps, b.Apps},
		{"mounts", a.Mounts, b.Mounts}, {"stores", a.Stores, b.Stores}, {"stops", a.Stops, b.Stops},
		{"problems", a.Problems, b.Problems}, {"revision", a.ConfigRevision, b.ConfigRevision},
	} {
		x, errX := json.Marshal(f.x)
		y, errY := json.Marshal(f.y)
		if errX != nil || errY != nil || !bytes.Equal(x, y) {
			parts = append(parts, f.name)
		}
	}
	if len(parts) == 0 {
		return "unknown difference"
	}
	return "differs in " + strings.Join(parts, ", ")
}

func describeStops(stops []backup.Stop) string {
	var parts []string
	for _, s := range stops {
		if len(s.Apps) > 0 {
			parts = append(parts, fmt.Sprintf("%s in zone %s", strings.Join(s.Apps, ", "), s.Zone))
		}
	}
	return strings.Join(parts, "; ")
}

func appNames(apps []backup.App) []string {
	names := make([]string, len(apps))
	for i, a := range apps {
		names[i] = a.Name
	}
	return names
}

func entryNames(entry execute.CaptureStop) []string {
	names := make([]string, len(entry.Apps))
	for i, a := range entry.Apps {
		names[i] = a.Name
	}
	return names
}

func captureID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
