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
// Bringing the stopped apps back comes first. Before a zone stops, the set
// of its active apps is recorded durably (execute.CaptureJournal), so that
// a later run of the service starts them even when this one dies. They are
// started again when the copy fails, when the client goes away or stops
// reading, and when the copy runs out of time; a client that does not read
// is never waited for. A failed restart is reported apart from the failure
// of the capture (captureRestartError).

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
	"github.com/Sheraff/hive/internal/zone"
)

// captureBusy is what a capture is told while another change of the
// machine works.
const captureBusy = "Another change of this machine (an apply, a prune or a backup) is in progress. Try again when it is done."

// capture copies the data of a plan, as the owner reviewed it, through
// sink. It holds the gate of changes throughout: no apply, prune, update,
// restart or release operation runs meanwhile.
func (s *Server) capture(ctx context.Context, req backup.CaptureRequest, sink backup.Sink) (backup.CaptureReport, error) {
	going, idle, ok := s.gate.change()
	if !ok {
		return backup.CaptureReport{}, &problem{http.StatusConflict, captureBusy}
	}
	defer s.gate.changed()
	if len(going) > 0 {
		select {
		case <-idle:
		case <-ctx.Done():
			return backup.CaptureReport{}, fmt.Errorf("the client left while the capture waited for %s. Nothing was copied or stopped", strings.Join(going, ", "))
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
	saveVolume(ctx context.Context, uid int, name string, cold bool, dst io.Writer) error
	saveImage(ctx context.Context, uid int, id string, dst io.Writer) error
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

// captureRestartError says that apps a capture stopped are not confirmed
// running again. It is reported apart from the failure of the capture
// itself, which Cause holds when there was one.
type captureRestartError struct {
	Zone string
	Apps []string
	// Problem says what was seen.
	Problem string
	// Pending: their start could not even be requested. The record of the
	// interruption is kept for another attempt.
	Pending bool
	Cause   error
}

func (e *captureRestartError) Error() string {
	msg := fmt.Sprintf("RESTART FAILED: %s in zone %s stopped for the backup and not confirmed running again: %s", strings.Join(e.Apps, ", "), e.Zone, e.Problem)
	if e.Pending {
		msg += " Hive's service will retry the start."
	}
	if e.Cause != nil {
		msg += " The capture failed too: " + e.Cause.Error()
	}
	return msg
}

func (e *captureRestartError) Unwrap() error { return e.Cause }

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
	estimate int64 // of every volume to archive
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
	report = backup.CaptureReport{Releases: []recovery.Record{}, Restarted: []backup.App{}}
	if sink == nil {
		return report, errors.New("no client to take the archives")
	}
	// What an earlier capture left stopped comes back before anything else.
	if err := c.pending(ctx); err != nil {
		return report, err
	}
	scope := req.Plan.Scope
	if scope.App != "" && scope.Zone != "" || scope.App != "" && !zone.ValidName(scope.App) || scope.Zone != "" && !zone.ValidName(scope.Zone) {
		return report, errors.New("invalid backup scope")
	}
	if !gitRevision.MatchString(req.Plan.ConfigRevision) {
		return report, errors.New("invalid configuration revision")
	}
	live, err := c.m.plan(ctx, scope)
	if err != nil {
		c.log.Printf("backup capture: cannot plan: %v", err)
		return report, errors.New("cannot build the backup plan again from the installed configuration and live state. Check hive backup plan")
	}
	// Informational, as only the owner's client reads it from Git.
	live.ConfigRevision = req.Plan.ConfigRevision
	if len(live.Problems) > 0 {
		return report, fmt.Errorf("the backup plan has %d problem(s). Nothing was copied or stopped. See hive backup plan", len(live.Problems))
	}
	if !live.SameInputs(req.Plan) {
		return report, fmt.Errorf("the machine no longer matches the reviewed plan (%s). Nothing was copied or stopped. Plan again", planDifference(req.Plan, live))
	}
	if stops := describeStops(live.Stops); stops != "" && !req.AllowStop {
		return report, fmt.Errorf("this capture stops %s while it copies their cold data, and needs explicit permission to. Nothing was copied or stopped", stops)
	}
	work, err := c.prepare(ctx, live)
	if err != nil {
		return report, err
	}
	report.Releases = work.records
	if req.Available <= c.limits.reserve || work.estimate > req.Available-c.limits.reserve {
		return report, fmt.Errorf("the client reported %d bytes free, and the volumes alone may need %d plus a reserve of %d. Nothing was copied or stopped", max(req.Available, 0), work.estimate, c.limits.reserve)
	}
	progress := &captureProgress{limit: req.Available - c.limits.reserve}

	// Slow preparation first, while everything runs.
	for _, img := range work.images {
		err := c.send(ctx, sink, backup.ImageKey(img.id), progress, func(ctx context.Context, w io.Writer) error {
			return c.m.saveImage(ctx, img.uid, img.id, w)
		})
		if err != nil {
			return report, fmt.Errorf("%w. Nothing was stopped", err)
		}
	}
	for _, st := range work.running {
		err := c.send(ctx, sink, st.ID, progress, func(ctx context.Context, w io.Writer) error {
			return c.m.saveVolume(ctx, st.uid, st.Name, false, w)
		})
		if err != nil {
			return report, fmt.Errorf("%w. Nothing was stopped", err)
		}
	}
	for i, cz := range work.cold {
		var left int64
		for _, other := range work.cold[i:] {
			left += other.estimate
		}
		if written := progress.written.Load(); left > progress.limit-written {
			return report, fmt.Errorf("%d bytes are written and the cold stores may need %d more, beyond the space the client reported. Zone %s was not stopped", written, left, cz.zone.Name)
		}
		cz.estimate = cz.copyBytes(req.SharedBytes)
		restarted, err := c.interrupt(ctx, cz, sink, progress)
		report.Restarted = append(report.Restarted, restarted...)
		if err != nil {
			return report, err
		}
	}
	return report, c.recheck(ctx, live, report)
}

// pending finishes the interruption that an earlier capture recorded, if
// any, and then refuses: that capture is not resumed, and this one plans
// from a machine that has settled.
func (c *capturer) pending(ctx context.Context) error {
	entry, found, err := c.journal.Read()
	if err != nil {
		c.log.Printf("backup capture: %v", err)
		return errors.New("the record of an interrupted capture cannot be read. Check hive's service log")
	}
	if !found {
		return nil
	}
	if err := c.recover(ctx, entry); err != nil {
		return err
	}
	return fmt.Errorf("an earlier capture was interrupted while zone %s was stopped. Its apps were started again. Check hive status, then plan again", entry.Zone)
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
				return w, fmt.Errorf("cannot measure volume %s. Nothing was copied or stopped", st.ID)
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
	for _, name := range sortedKeys(cold) {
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
			return w, fmt.Errorf("cannot read the release record of %s/%s. Check hive release status --app %s", a.Zone, a.Name, a.Name)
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
	for _, id := range sortedKeys(images) {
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

// interrupt copies the cold stores of one zone while its active apps are
// stopped, and starts them again whatever happens.
func (c *capturer) interrupt(ctx context.Context, cz coldZone, sink backup.Sink, progress *captureProgress) (restarted []backup.App, err error) {
	if err := c.unchanged(ctx, cz); err != nil {
		return nil, fmt.Errorf("zone %s changed since it was planned: %w. Nothing in it was stopped", cz.zone.Name, err)
	}
	entry := execute.CaptureStop{Schema: 1, ID: captureID(), Zone: cz.zone.Name, UID: cz.zone.UID}
	for _, a := range cz.apps {
		entry.Apps = append(entry.Apps, execute.CaptureApp{Name: a.Name, ImageID: a.ImageID, ContainerID: a.ContainerID})
	}
	// Stopping, checking and starting go on when the client leaves.
	detached := context.WithoutCancel(ctx)
	if len(entry.Apps) > 0 {
		if err := c.journal.Begin(entry); err != nil {
			c.log.Printf("backup capture: cannot record the interruption of zone %s: %v", cz.zone.Name, err)
			return nil, fmt.Errorf("cannot record which apps of zone %s run. Nothing in it was stopped", cz.zone.Name)
		}
		if err := ctx.Err(); err != nil {
			c.clear(entry)
			return nil, fmt.Errorf("the client left before zone %s stopped: %w", cz.zone.Name, err)
		}
		// net/http recovers handler panics without restarting the service.
		// Run this even while unwinding such a panic, with the gate still held.
		defer func() {
			var failed *captureRestartError
			restarted, failed = c.restart(detached, cz.zone, entry)
			if failed != nil {
				failed.Cause = err
				err = failed
			}
		}()
		c.log.Printf("backup capture: stopping %s in zone %s", strings.Join(appNames(cz.apps), ", "), cz.zone.Name)
		stopCtx, cancel := context.WithTimeout(detached, c.limits.stop)
		stopErr := c.m.systemctl(stopCtx, cz.zone.UID, "stop", entry.Units())
		cancel()
		if stopErr != nil {
			c.log.Printf("backup capture: stop in zone %s: %v", cz.zone.Name, stopErr)
			return nil, fmt.Errorf("zone %s did not stop. Nothing was copied", cz.zone.Name)
		}
	}
	before, err := c.stopped(detached, cz)
	if err == nil {
		err = c.unused(detached, cz)
	}
	if err != nil {
		return nil, fmt.Errorf("zone %s: %w. Nothing was copied", cz.zone.Name, err)
	}
	if err := c.copyCold(ctx, cz, sink, progress); err != nil {
		return nil, err
	}
	after, err := c.stopped(detached, cz)
	if err != nil {
		return nil, fmt.Errorf("zone %s after the copy: %w", cz.zone.Name, err)
	}
	if !maps.Equal(before, after) {
		return nil, fmt.Errorf("the units of zone %s changed during the cold copy", cz.zone.Name)
	}
	return nil, nil
}

// unchanged checks that a zone is as planned right before it stops: the
// apps to stop run the planned containers, and no other app or container
// is active.
func (c *capturer) unchanged(ctx context.Context, cz coldZone) error {
	lz, err := c.m.look(ctx, cz.zone)
	if err != nil {
		c.log.Printf("backup capture: look at zone %s: %v", cz.zone.Name, err)
		return errors.New("its state cannot be read")
	}
	if len(lz.Strays) > 0 {
		return fmt.Errorf("containers %s run without configuration", strings.Join(lz.Strays, ", "))
	}
	planned := map[string]backup.App{}
	for _, a := range cz.apps {
		planned[a.Name] = a
	}
	found := 0
	for _, a := range lz.Apps {
		p, stopping := planned[a.Name]
		switch {
		case stopping && (!a.Up() || a.Container.ID != p.ContainerID || a.Container.ImageID != p.ImageID):
			return fmt.Errorf("%s no longer runs the planned container and image", a.Name)
		case !stopping && (unitActive(a.Systemd) || a.Container != nil && a.Container.State != "exited" && a.Container.State != "created" && a.Container.State != "stopped"):
			return fmt.Errorf("%s is active but not planned to stop", a.Name)
		}
		if stopping {
			found++
		}
	}
	if found != len(planned) {
		return errors.New("an app to stop is missing from its status")
	}
	return c.m.checkStarts(ctx, cz.zone, cz.apps)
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

func (c *capturer) stopped(ctx context.Context, cz coldZone) (map[string]stopMark, error) {
	lz, err := c.m.look(ctx, cz.zone)
	if err != nil {
		c.log.Printf("backup capture: look at zone %s after the stop: %v", cz.zone.Name, err)
		return nil, errors.New("the stop cannot be confirmed")
	}
	if len(lz.Strays) != 0 {
		return nil, errors.New("unexpected containers in the stopped zone")
	}
	units := map[string]stopMark{}
	for _, a := range lz.Apps {
		u := a.Systemd
		units[a.Name] = stopMark{u.Invocation, u.StartedAt}
		if a.Container != nil && a.Container.State != "exited" && a.Container.State != "stopped" && a.Container.State != "created" {
			return nil, fmt.Errorf("%s still has a container that is %s", a.Name, a.Container.State)
		}
		if unitActive(u) {
			return nil, fmt.Errorf("%s is still %s", a.Name, u.Active)
		}
		if cz.check[a.Name] && !backup.CleanStop(a) {
			return nil, fmt.Errorf("%s did not shut down cleanly (%s, %s, status %d), so its data may be inconsistent", a.Name, cmp.Or(u.Active, "unknown"), cmp.Or(u.Result, "unknown"), u.ExitStatus)
		}
	}
	for name := range cz.check {
		if _, ok := units[name]; !ok {
			return nil, fmt.Errorf("%s is missing from the status after the stop", name)
		}
	}
	return units, nil
}

// unused rules out other containers using the cold volumes.
func (c *capturer) unused(ctx context.Context, cz coldZone) error {
	vz, err := c.m.volumes(ctx, cz.zone)
	if err != nil {
		c.log.Printf("backup capture: volumes of zone %s after the stop: %v", cz.zone.Name, err)
		return errors.New("its volumes cannot be checked for remaining users")
	}
	for _, st := range cz.stores {
		if st.Kind != backup.StoreVolume {
			continue
		}
		i := slices.IndexFunc(vz.Volumes, func(v look.LiveVolume) bool { return v.Name == st.Name })
		if i < 0 || !vz.Volumes[i].Present {
			return fmt.Errorf("volume %s is missing", st.Name)
		}
		for _, r := range vz.Volumes[i].References {
			switch r.State {
			case "exited", "stopped", "created", "configured":
			default:
				return fmt.Errorf("volume %s is still used by container %s (%s)", st.Name, r.Container, r.State)
			}
		}
	}
	return nil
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
			return fmt.Errorf("zone %s: %w", cz.zone.Name, err)
		}
	}
	return nil
}

// restart starts the stopped apps of a zone again, in one transaction, and
// confirms them. The record of the interruption is removed once their
// start has been requested.
func (c *capturer) restart(ctx context.Context, z captureZone, entry execute.CaptureStop) ([]backup.App, *captureRestartError) {
	fail := func(pending bool, problem string) *captureRestartError {
		names := make([]string, len(entry.Apps))
		for i, a := range entry.Apps {
			names[i] = a.Name
		}
		e := &captureRestartError{Zone: entry.Zone, Apps: names, Problem: problem, Pending: pending}
		c.log.Printf("ALERT: %s", e.Error())
		return e
	}
	deadline := time.Now().Add(c.limits.retry)
	for {
		startCtx, cancel := context.WithTimeout(ctx, c.limits.start)
		err := c.m.systemctl(startCtx, z.UID, "start", entry.Units())
		cancel()
		if err != nil {
			c.log.Printf("backup capture: start in zone %s: %v", z.Name, err)
		}
		// A start that ran, or ran out of time, was requested: systemd
		// carries out its job whatever came of the command.
		if err == nil || errors.As(err, new(*systemctlFailed)) || errors.Is(err, context.DeadlineExceeded) {
			break
		}
		if !time.Now().Before(deadline) {
			return nil, fail(true, "their start could not be requested.")
		}
		select {
		case <-ctx.Done():
			return nil, fail(true, "their start could not be requested.")
		case <-time.After(c.limits.step):
		}
	}
	c.clear(entry)
	restarted, problem := c.await(ctx, z, entry.Apps)
	if problem != "" {
		return restarted, fail(false, problem)
	}
	c.log.Printf("backup capture: %s in zone %s run again", strings.Join(appNames(restarted), ", "), z.Name)
	return restarted, nil
}

func (c *capturer) clear(entry execute.CaptureStop) {
	if err := c.journal.Clear(entry.ID); err != nil {
		// Harmless: the next start of the service requests their start
		// again, which changes nothing for what runs.
		c.log.Printf("ALERT: backup capture: cannot remove the record of the interruption of zone %s: %v", entry.Zone, err)
	}
}

// await waits for every app to run healthy on the same image and keep
// running a moment later. A refused stop or a crash before the stop may
// leave an original container running. The batch start is idempotent.
// AfterCapture separately requires a new container to publish a backup.
func (c *capturer) await(ctx context.Context, z captureZone, apps []execute.CaptureApp) ([]backup.App, string) {
	deadline := time.Now().Add(c.limits.healthy)
	problem := "their state cannot be read."
	for {
		lz, err := c.m.look(ctx, z)
		if err == nil {
			var restarted []backup.App
			if restarted, problem = restartedApps(lz, apps); problem == "" {
				select {
				case <-ctx.Done():
					return nil, "the wait was given up."
				case <-time.After(c.limits.stay):
				}
				again, err := c.m.look(ctx, z)
				if err != nil {
					problem = "their state cannot be read."
				} else if problem = stillRunning(again, lz, restarted); problem == "" {
					return restarted, ""
				}
			}
		}
		if !time.Now().Before(deadline) {
			return nil, problem
		}
		select {
		case <-ctx.Done():
			return nil, "the wait was given up. " + problem
		case <-time.After(c.limits.step):
		}
	}
}

// restartedApps confirms the original running set, or says what is missing.
func restartedApps(lz look.Zone, apps []execute.CaptureApp) ([]backup.App, string) {
	var out []backup.App
	for _, want := range apps {
		i := slices.IndexFunc(lz.Apps, func(a look.App) bool { return a.Name == want.Name })
		if i < 0 {
			return nil, want.Name + " is missing from the status."
		}
		a := lz.Apps[i]
		switch {
		case !a.Up() || a.Health == "starting":
			return nil, fmt.Sprintf("%s is %s (health %s).", a.Name, a.State, cmp.Or(a.Health, "none"))
		case a.Container.ImageID != want.ImageID:
			return nil, a.Name + " runs a different image."
		case !recovery.ValidImageID(a.Container.ID) || a.Container.StartedAt <= 0:
			return nil, a.Name + " has no confirmed container."
		}
		out = append(out, backup.App{Zone: lz.Name, Name: a.Name, ImageID: a.Container.ImageID, State: look.Running,
			ContainerID: a.Container.ID, StartedAt: a.Container.StartedAt})
	}
	return out, ""
}

// stillRunning compares a second look with the first.
func stillRunning(again, first look.Zone, restarted []backup.App) string {
	for _, r := range restarted {
		i := slices.IndexFunc(again.Apps, func(a look.App) bool { return a.Name == r.Name })
		j := slices.IndexFunc(first.Apps, func(a look.App) bool { return a.Name == r.Name })
		if i < 0 || j < 0 || !again.Apps[i].Up() || again.Apps[i].Container.ID != r.ContainerID || again.Apps[i].Systemd.Restarts > first.Apps[j].Systemd.Restarts {
			return r.Name + " did not keep running."
		}
	}
	return ""
}

// recheck builds the plan once more after the capture. Only the observed
// new instances of the apps it restarted may differ, and the release
// records must not have changed.
func (c *capturer) recheck(ctx context.Context, live backup.Plan, report backup.CaptureReport) error {
	expected, err := backup.AfterCapture(live, report)
	if err != nil {
		return fmt.Errorf("the restarted apps do not match the plan: %w", err)
	}
	again, err := c.m.plan(ctx, live.Scope)
	if err != nil {
		c.log.Printf("backup capture: cannot plan after the capture: %v", err)
		return errors.New("cannot build the backup plan again after the capture, so it cannot be confirmed consistent")
	}
	again.ConfigRevision = live.ConfigRevision
	if !again.SameInputs(expected) {
		return fmt.Errorf("the machine changed during the capture (%s). The copy cannot be trusted. Plan again", planDifference(expected, again))
	}
	for _, r := range report.Releases {
		now, err := c.m.release(r.Key)
		if err != nil || !now.Equal(r) {
			return fmt.Errorf("the release of %s/%s changed during the capture. Plan again", r.Zone, r.App)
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
	err = c.recover(ctx, entry)
	var restartErr *captureRestartError
	if errors.As(err, &restartErr) && !restartErr.Pending {
		// Logged as an alert. A new start of the service would not help.
		return nil
	}
	return err
}

// recover starts the apps of a recorded interruption again in the zone
// account it names, and confirms them.
func (c *capturer) recover(ctx context.Context, entry execute.CaptureStop) error {
	uid, found, err := c.m.account(entry.Zone)
	if err != nil {
		return fmt.Errorf("cannot read the accounts of the machine: %w", err)
	}
	if !found || uid != entry.UID {
		c.log.Printf("ALERT: backup capture: zone %s, interrupted while %s were stopped, no longer has its account. Nothing was started", entry.Zone, strings.Join(entryNames(entry), ", "))
		c.clear(entry)
		return nil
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
	if _, restartErr := c.restart(ctx, z, entry); restartErr != nil {
		return restartErr
	}
	return nil
}

// captureProgress counts what all archives of a capture wrote.
type captureProgress struct {
	limit   int64
	written atomic.Int64
	last    atomic.Int64 // when an archive last made progress, in Unix nanoseconds
}

// guarded is the writer a producer gets: it refuses to write past the
// space the client reported and after its copy was given up, and records
// progress. It never buffers.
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
		return 0, errNoSpace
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
	for _, own := range []error{errNoSpace, errStalled, errWindow, context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, own) {
			return fmt.Errorf("cannot archive %s: %w", id, own)
		}
	}
	c.log.Printf("backup capture: archive %s: %v", id, err)
	return fmt.Errorf("cannot archive %s. See hive's service log", id)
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

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

func captureID() string {
	b := make([]byte, 16)
	rand.Read(b)
	return hex.EncodeToString(b)
}
