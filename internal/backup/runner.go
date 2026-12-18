package backup

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/recovery"
)

const (
	// rootMarker marks a folder that Hive made into an output root.
	rootMarker = ".hive-backup-root"
	lockName   = ".lock"
)

// The phases of a preparation, in their order: those of WithProgress, and
// of the failures found here. A failure found before the service is asked
// for anything has PhasePlan.
const (
	phaseCapture = "capture" // sizes and checks, until an artifact begins
	phaseImages  = "images"
	phaseFiles   = "files" // copied while their apps run
	phaseCopy    = "copy"  // copied while their zone is stopped
	phaseVerify  = "verify"
	phaseRecheck = "recheck"
	phasePublish = "publish"
)

// The codes of the failures found here. The service has its own.
const (
	codeNoSpace = "insufficient_space"
	codeRead    = "read_failed"  // an original shared folder
	codeWrite   = "write_failed" // the output folder, or the receiver of a stream
	codeVerify  = "verify_failed"
	codePublish = "publish_failed"

	// The service's: apps that it stopped are not known to run again.
	codeRestartFailed  = "restart_failed"
	codeRestartPending = "restart_pending"
)

type progressKey struct{}

// WithProgress has Prepare call notify as each phase begins, with no id,
// and as each artifact does, with its logical ID. It is for the owner's
// terminal only: nothing of it reaches the service. Calls come one after
// another, but not always on the caller's goroutine, and the work waits
// for notify to return.
func WithProgress(ctx context.Context, notify func(phase, id string)) context.Context {
	if notify == nil {
		return ctx
	}
	var mu sync.Mutex
	return context.WithValue(ctx, progressKey{}, func(phase, id string) {
		mu.Lock()
		defer mu.Unlock()
		notify(phase, id)
	})
}

func progress(ctx context.Context, phase, id string) {
	if notify, ok := ctx.Value(progressKey{}).(func(phase, id string)); ok {
		notify(phase, id)
	}
}

func since(start time.Time) int64 { return time.Since(start).Milliseconds() }

// addCapture adds what the service measured, its estimate to this owner's.
// Without its account, nothing says which zones it stopped, not even the
// plan: Zones is then nil, where an empty list says that none was.
func (t *Timings) addCapture(s *Timings) {
	if s == nil {
		t.Zones = nil
		return
	}
	t.ImagesMS, t.ImageBytes = s.ImagesMS, s.ImageBytes
	t.DiskImages = slices.Clone(s.DiskImages)
	t.FilesMS, t.FileBytes = s.FilesMS, s.FileBytes
	t.EstimatedBytes = addSat(t.EstimatedBytes, max(s.EstimatedBytes, 0))
	t.Zones = slices.Clone(s.Zones)
}

// coded returns f, or only its cause when that has a code already or is
// the end of ctx, which is nobody's failure.
func coded(ctx context.Context, f *Failure) error {
	if _, ok := errors.AsType[*Failure](f.Cause); ok || ctx.Err() != nil ||
		errors.Is(f.Cause, context.Canceled) || errors.Is(f.Cause, context.DeadlineExceeded) {
		return f.Cause
	}
	return f
}

func noSpace(err error) bool {
	return errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)
}

// writeFailure is a failure to write into the output folder, for an
// artifact or, with no id, for the generation's own files.
func writeFailure(phase string, s Store, id string, err error) error {
	code := codeWrite
	if noSpace(err) {
		code = codeNoSpace
	}
	return &Failure{Code: code, Phase: phase, Zone: s.Zone, Artifact: id, Cause: err}
}

// restartFailure finds the service's report, anywhere in err, that apps
// may be down.
func restartFailure(err error) *Failure {
	if f, ok := err.(*Failure); ok && (f.Code == codeRestartFailed || f.Code == codeRestartPending) {
		return f
	}
	switch e := err.(type) {
	case interface{ Unwrap() error }:
		return restartFailure(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			if f := restartFailure(inner); f != nil {
				return f
			}
		}
	}
	return nil
}

// Prepare captures a new generation of the plan p under the output root.
//
// p must be the caller's own plan, freshly built from the installed
// configuration: Hive copies cold shared folders from the original paths
// it names, with portable.Export, as the calling owner. The service
// streams every other archived store and every image through
// remote.Capture, stopping the zones of p.Stops only when allowStop is
// set. Each artifact is written once, then read again offline: its tree
// summary (portable.Verify) or its image (imagearchive.Verify), size and
// checksum. Only artifacts that the plan and the reported release records
// require are accepted, and all of them must be there. recheck receives
// the plan expected after the observed restarts (AfterCapture) and must
// compare it with a fresh one.
//
// Only then is the generation published, by renames on one file system,
// and LATEST pointed at it. Nothing that exists is overwritten or deleted:
// on any failure only the unpublished generation of this run is removed.
//
// Result.Timings describes the attempt on every return, also with an error
// and before anything was published. A failure with a known reason holds a
// *Failure (errors.As). One that recheck returns is kept; any other error
// of recheck is a plan_changed. An interruption is never given a code.
func Prepare(ctx context.Context, p Plan, output string, allowStop bool, remote Remote, recheck func(Plan) error) (r Result, err error) {
	start := time.Now()
	// No stop was asked for until the service is.
	timings := &Timings{Zones: []ZoneTiming{}}
	defer func() {
		timings.TotalMS = since(start)
		r.Timings = timings
	}()
	info, err := preflight(p, allowStop, remote, recheck)
	if err != nil {
		return Result{}, err
	}
	root, unlock, err := openOutput(output)
	if err != nil {
		if noSpace(err) {
			err = writeFailure(PhasePlan, Store{}, "", err)
		}
		return Result{}, err
	}
	defer unlock()
	gen, err := generationName(root)
	if err != nil {
		return Result{}, err
	}
	stage, err := os.MkdirTemp(root, ".staging-")
	if err != nil {
		return Result{}, writeFailure(PhasePlan, Store{}, "", err)
	}
	m, sum, err := build(ctx, p, allowStop, gen, stage, info, remote, recheck, timings)
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return Result{}, discard(stage, err)
	}
	progress(ctx, phasePublish, "")
	dir, err := install(root, stage, gen)
	if err != nil {
		err = &Failure{Code: codePublish, Phase: phasePublish, Cause: err}
	}
	if dir == "" {
		return Result{}, discard(stage, err)
	}
	// From here on the generation exists: say so, with its folder.
	r = result(dir, m, sum)
	if err != nil {
		return r, fmt.Errorf("%s is complete, but %s could not be synced to disk, so %s was not moved to it: %w", dir, root, LatestName, err)
	}
	if err := pointLatest(root, gen); err != nil {
		return r, fmt.Errorf("%s is complete, but %s may still name an older generation: %w", dir, LatestName,
			&Failure{Code: codePublish, Phase: phasePublish, Cause: err})
	}
	return r, nil
}

// preflight checks everything that needs neither a destination nor the
// service, and identifies this Hive for the manifest.
func preflight(p Plan, allowStop bool, remote Remote, recheck func(Plan) error) (buildinfo.Info, error) {
	none := buildinfo.Info{}
	switch {
	case os.Getuid() == 0 || os.Geteuid() == 0:
		return none, errors.New("a backup is prepared by Hive's owner, never as root")
	case remote == nil:
		return none, errors.New("no Hive service to capture from")
	case recheck == nil:
		return none, errors.New("no way to check the plan again before publishing")
	case len(p.Problems) > 0:
		return none, fmt.Errorf("the plan has %d problem(s); resolve them first", len(p.Problems))
	case !hashForm.MatchString(p.ConfigSHA256):
		return none, errors.New("the plan has no configuration digest")
	case len(p.Stops) > 0 && !allowStop:
		return none, fmt.Errorf("this backup stops the apps of %d zone(s); allow it explicitly", len(p.Stops))
	}
	if err := checkPlan(p); err != nil {
		return none, fmt.Errorf("the plan is not valid: %w", err)
	}
	if _, err := required(p, nil); err != nil {
		return none, err
	}
	for _, s := range p.Stores {
		if ownerLocal(s) {
			if err := ownFolder(s.Path); err != nil {
				return none, fmt.Errorf("cannot copy shared folder %s: %w", s.ID, err)
			}
		}
	}
	info, err := buildinfo.Current()
	if err != nil {
		return none, fmt.Errorf("cannot identify this Hive: %w", err)
	}
	return info, nil
}

// newManifest describes a generation that starts now, with no artifacts.
func newManifest(p Plan, gen string, info buildinfo.Info) Manifest {
	return Manifest{Schema: Schema, Generation: gen, Created: time.Unix(time.Now().Unix(), 0).UTC(), Hive: info, ConfigSHA256: p.ConfigSHA256, Plan: p}
}

// build captures into stage, verifies what it received, writes the
// manifest and its checksum, and calls recheck. It fills t as it goes.
func build(ctx context.Context, p Plan, allowStop bool, gen, stage string, info buildinfo.Info, remote Remote, recheck func(Plan) error, t *Timings) (Manifest, string, error) {
	progress(ctx, phaseCapture, "")
	m := newManifest(p, gen, info)
	if err := os.Mkdir(filepath.Join(stage, dataDir), 0o700); err != nil {
		return m, "", writeFailure(PhasePlan, Store{}, "", err)
	}
	root, err := os.OpenRoot(stage)
	if err != nil {
		return m, "", err
	}
	defer root.Close()
	c := newCapture(ctx, p)
	c.root = root
	// The service counts the volumes and images it sends; the cold shared
	// folders that this owner copies are reserved here, before any stop.
	need, sizes, err := ownerNeed(ctx, p)
	if err != nil {
		return m, "", fmt.Errorf("cannot size the shared folders, nothing was copied or stopped: %w", err)
	}
	t.EstimatedBytes = need
	_, free, _, err := fileSystem(stage)
	if err != nil {
		return m, "", &Failure{Code: CodeObservationFailed, Phase: PhasePlan,
			Cause: fmt.Errorf("cannot measure free space for the backup output: %w", err)}
	}
	if need >= free {
		return m, "", &Failure{Code: codeNoSpace, Phase: PhasePlan,
			Cause: fmt.Errorf("the shared folders may need %d bytes, but %s has only %d free. Nothing was copied or stopped: free space there, or give an --output on a larger disk", need, filepath.Dir(stage), max(free, 0))}
	}
	req := CaptureRequest{Plan: p, AllowStop: allowStop, Available: free - need, SharedBytes: sizes}
	report, err := c.run(remote, req, t)
	if err != nil {
		return m, "", err
	}
	progress(ctx, phaseVerify, "")
	ids, err := c.complete(p, report.Releases)
	if err != nil {
		return m, "", err
	}
	m.Releases = report.Releases
	// Read back what was written, offline and outside any stop.
	verifying := time.Now()
	for _, id := range ids {
		progress(ctx, phaseVerify, id)
		a := c.got[id]
		back, err := inspect(ctx, root, id, a.Path)
		t.VerifyMS = since(verifying)
		if err == nil && (back.Size != a.Size || back.SHA256 != a.SHA256) {
			err = errors.New("it changed after it was written")
		}
		if err != nil {
			return m, "", c.invalid(id, fmt.Errorf("artifact %s is not valid: %w", id, err))
		}
		m.Artifacts = append(m.Artifacts, back)
	}
	if err := ValidateManifest(m); err != nil {
		return m, "", c.invalid("", fmt.Errorf("the prepared backup is not consistent: %w", err))
	}
	data, err := canonical(m)
	if err != nil {
		return m, "", err
	}
	sum := sumOf(data)
	if err := writeSynced(filepath.Join(stage, ManifestName), data, 0o400); err != nil {
		return m, "", writeFailure(phaseVerify, Store{}, "", err)
	}
	if err := writeSynced(filepath.Join(stage, ChecksumName), checksumLine(sum), 0o400); err != nil {
		return m, "", writeFailure(phaseVerify, Store{}, "", err)
	}
	// What is published is what Verify reads back. The artifacts were
	// just read in full; their sizes and the layout are checked again.
	back, backSum, err := readManifest(stage)
	if err == nil && backSum != sum {
		err = errors.New("the manifest changed while it was written")
	}
	if err == nil && back.Generation != gen {
		err = errors.New("the manifest names another generation")
	}
	if err == nil {
		err = checkLayout(stage, back)
	}
	for _, a := range back.Artifacts {
		if err != nil {
			break
		}
		var info fs.FileInfo
		if info, err = root.Lstat(a.Path); err == nil && (!info.Mode().IsRegular() || info.Size() != a.Size) {
			err = fmt.Errorf("%s changed after it was verified", a.ID)
		}
	}
	if err != nil {
		return m, "", c.invalid("", fmt.Errorf("the prepared backup cannot be read back: %w", err))
	}
	if err = syncIn(root, dataDir); err == nil {
		err = syncDir(stage)
	}
	if err != nil {
		return m, "", writeFailure(phaseVerify, Store{}, "", fmt.Errorf("the prepared backup cannot be synced to disk: %w", err))
	}
	if err := finalCheck(ctx, p, report, recheck, t); err != nil {
		return m, "", err
	}
	return m, sum, nil
}

// finalCheck comes last: the only change allowed is the observed restart
// of the apps that this capture stopped.
func finalCheck(ctx context.Context, p Plan, report CaptureReport, recheck func(Plan) error, t *Timings) error {
	progress(ctx, phaseRecheck, "")
	start := time.Now()
	after, err := AfterCapture(p, report)
	if err == nil {
		err = recheck(after)
	}
	t.RecheckMS = since(start)
	if err != nil {
		return fmt.Errorf("the final check failed, nothing was published: %w",
			coded(ctx, &Failure{Code: CodePlanChanged, Phase: phaseRecheck, Cause: err}))
	}
	return nil
}

// capture receives the artifacts of one run, each once: into the
// generation's data folder under root, or through dst (stream_runner.go).
type capture struct {
	ctx    context.Context
	root   *os.Root
	dst    streamTarget     // nil when root is the destination
	images map[string]bool  // with dst only: the artifact IDs of the planned images
	stores map[string]Store // archived stores by ID

	mu        sync.Mutex
	got       map[string]*Artifact // nil while it is being written
	coldBytes map[string]int64     // by zone, including incomplete archives
	checking  time.Duration        // with dst only: spent waiting for the checks
	failed    error
}

func newCapture(ctx context.Context, p Plan) *capture {
	c := &capture{ctx: ctx, stores: map[string]Store{}, got: map[string]*Artifact{}, coldBytes: map[string]int64{}}
	for _, s := range p.Stores {
		if archived(s) {
			c.stores[s.ID] = s
		}
	}
	return c
}

// run has the service capture req into c, and adds its account to t.
func (c *capture) run(remote Remote, req CaptureRequest, t *Timings) (CaptureReport, error) {
	report, err := remote.Capture(c.ctx, req, c.sink)
	t.addCapture(report.Timings)
	// Only the owner sees all the bytes, including shared folders. Count
	// partial writes on failure, without inferring stops from store names.
	c.mu.Lock()
	for i, z := range t.Zones {
		t.Zones[i].CopyBytes = c.coldBytes[z.Zone]
	}
	c.mu.Unlock()
	if err = c.outcome(err); err != nil {
		return report, fmt.Errorf("the capture failed, nothing was published: %w", err)
	}
	return report, nil
}

// invalid is a failed check of what the capture sent, for an artifact or,
// with no id, for the whole.
func (c *capture) invalid(id string, err error) error {
	return coded(c.ctx, &Failure{Code: codeVerify, Phase: phaseVerify, Zone: c.stores[id].Zone, Artifact: id, Cause: err})
}

// complete checks the release records, and that the capture sent exactly
// the artifacts which they and the plan require. It returns their IDs,
// sorted.
func (c *capture) complete(p Plan, releases []recovery.Record) ([]string, error) {
	if err := ValidateReleases(p, releases); err != nil {
		return nil, c.invalid("", fmt.Errorf("the capture reported unusable release records: %w", err))
	}
	want, err := required(p, releases)
	if err != nil {
		return nil, c.invalid("", err)
	}
	for _, id := range slices.Sorted(maps.Keys(c.got)) {
		if _, ok := want[id]; !ok {
			return nil, c.invalid(id, fmt.Errorf("the capture sent %s, which the plan and release records do not require", id))
		}
	}
	ids := slices.Sorted(maps.Keys(want))
	for _, id := range ids {
		if c.got[id] == nil {
			return nil, c.invalid(id, fmt.Errorf("the capture did not send %s", id))
		}
	}
	return ids, nil
}

func (c *capture) failure() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.failureLocked()
}

func (c *capture) failureLocked() error {
	if c.failed != nil {
		return c.failed
	}
	for id, a := range c.got {
		if a == nil {
			return fmt.Errorf("%s was still being written", id)
		}
	}
	return nil
}

// fail records the first failure of this end. It fails the run even when
// the service ignores it.
func (c *capture) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failed == nil {
		c.failed = err
	}
}

// outcome is why the capture failed, if it did, from what the service
// returned and what this owner saw. A restart that failed comes first:
// apps may be down. Then comes this owner's own reason, for which the
// service only knows that an artifact was refused.
func (c *capture) outcome(err error) error {
	mine := c.failure()
	if err == nil {
		return mine
	}
	if own, ok := errors.AsType[*Failure](mine); ok {
		// The client may have joined it already, but behind the service's.
		if first, _ := errors.AsType[*Failure](err); first != own {
			err = errors.Join(mine, err)
		}
	}
	if down := restartFailure(err); down != nil {
		if first, _ := errors.AsType[*Failure](err); first != down {
			top := *down
			top.Cause = err
			return &top
		}
	}
	return err
}

// sink is the Sink given to the service. A nil produce asks this owner to
// copy a cold shared folder itself, from the path of its own plan. Its
// error is for this process: it can name local paths, and the client only
// tells the service that the artifact was refused.
func (c *capture) sink(id string, produce func(io.Writer) error) error {
	err := c.receive(id, produce)
	if err != nil {
		c.fail(fmt.Errorf("%s: %w", id, err))
	}
	return err
}

func (c *capture) receive(id string, produce func(io.Writer) error) error {
	store, phase, err := c.admit(id, produce)
	if err != nil {
		return err
	}
	progress(c.ctx, phase, id)
	write := c.save
	if c.dst != nil {
		write = c.forward
	}
	a, n, err := write(id, store, phase, produce)
	c.mu.Lock()
	defer c.mu.Unlock()
	if phase == phaseCopy {
		c.coldBytes[store.Zone] = addSat(c.coldBytes[store.Zone], n)
	}
	if err != nil {
		return err
	}
	c.got[id] = &a
	return nil
}

// admit accepts an artifact of the plan, once, before anything of it is
// written. It returns its store, if it is one, and its phase.
func (c *capture) admit(id string, produce func(io.Writer) error) (store Store, phase string, err error) {
	if err := c.ctx.Err(); err != nil {
		return store, "", err
	}
	store, isStore := c.stores[id]
	_, isImage := imageOf(id)
	switch {
	case !isStore && !isImage, isImage && c.dst != nil && !c.images[id]:
		return store, "", fmt.Errorf("%q is not an artifact of this plan", id)
	case isStore && ownerLocal(store) && produce != nil:
		return store, "", fmt.Errorf("shared folder %s is copied by its owner, not by the service", id)
	case produce == nil && !(isStore && ownerLocal(store)):
		return store, "", fmt.Errorf("%s has no data", id)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if a, seen := c.got[id]; seen && (a != nil || c.dst == nil) {
		return store, "", fmt.Errorf("%s was already sent", id)
	}
	if c.dst != nil {
		// A stream is worthless after one failure, and takes one archive
		// at a time.
		if err := c.failureLocked(); err != nil {
			return store, "", fmt.Errorf("nothing more is sent: %w", err)
		}
	}
	c.got[id] = nil
	// The phase, as the service orders them: images, the files it copies
	// while apps run, then the copies of each stopped zone.
	switch {
	case isImage:
		phase = phaseImages
	case store.Policy == PolicyFiles:
		phase = phaseFiles
	default:
		phase = phaseCopy
	}
	return store, phase, nil
}

// fill writes an artifact to w: from its producer, or from the original
// shared folder when there is none.
func (c *capture) fill(w io.Writer, s Store, produce func(io.Writer) error) error {
	if produce == nil {
		return exportFolder(c.ctx, s.Path, w)
	}
	return produce(w)
}

// unfilled is a failure of fill that is not about w. The service accounts
// for its own producers.
func (c *capture) unfilled(phase string, s Store, id string, produce func(io.Writer) error, err error) error {
	if produce != nil {
		return err
	}
	return coded(c.ctx, &Failure{Code: codeRead, Phase: phase, Zone: s.Zone, Artifact: id, Cause: err})
}

func emptyArtifact(phase string, s Store, id string) error {
	return &Failure{Code: codeVerify, Phase: phase, Zone: s.Zone, Artifact: id, Cause: errors.New("it is empty")}
}

// save writes one artifact into the generation's data folder. It returns
// how many bytes it wrote, also when it fails.
func (c *capture) save(id string, store Store, phase string, produce func(io.Writer) error) (Artifact, int64, error) {
	name := artifactPath(id)
	f, err := createArtifact(c.root, name)
	if err != nil {
		return Artifact{}, 0, writeFailure(phase, store, id, err)
	}
	h := sha256.New()
	w := &countWriter{ctx: c.ctx, w: io.MultiWriter(f, h)}
	err = c.fill(w, store, produce)
	switch {
	case w.failed != nil:
		// This disk failed, whatever the producer made of it.
		if !errors.Is(err, w.failed) {
			err = errors.Join(w.failed, err)
		}
		err = writeFailure(phase, store, id, err)
	case err != nil:
		err = c.unfilled(phase, store, id, produce, err)
	default:
		err = c.ctx.Err()
	}
	if err != nil {
		f.Close()
		return Artifact{}, w.n, err
	}
	if err = f.Chmod(0o400); err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return Artifact{}, w.n, writeFailure(phase, store, id, err)
	}
	if w.n == 0 {
		return Artifact{}, 0, emptyArtifact(phase, store, id)
	}
	return Artifact{ID: id, Path: name, Size: w.n, SHA256: hex.EncodeToString(h.Sum(nil))}, w.n, nil
}

// createArtifact makes the new file of one artifact. Tests replace it to
// make writing fail.
var createArtifact = func(root *os.Root, name string) (*os.File, error) {
	return root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
}

// exportFolder archives an original shared folder as its owner. Tests
// replace it to make an export fail.
var exportFolder = func(ctx context.Context, dir string, w io.Writer) error {
	if err := ownFolder(dir); err != nil {
		return err
	}
	return portable.Export(ctx, dir, true, w)
}

// ownFolder accepts a real folder at a clean absolute path, not a link.
func ownFolder(dir string) error {
	if !filepath.IsAbs(dir) || filepath.Clean(dir) != dir || dir == "/" {
		return fmt.Errorf("%q is not a clean absolute path", dir)
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a folder", dir)
	}
	return nil
}

// ownerNeed is the space that the archives of the cold shared folders of
// p may take. Only external and disposable folders are never sized.
func ownerNeed(ctx context.Context, p Plan) (int64, map[string]int64, error) {
	var total int64
	sizes := map[string]int64{}
	for _, s := range p.Stores {
		if !ownerLocal(s) {
			continue
		}
		n, err := folderNeed(ctx, s.Path)
		if err != nil {
			return 0, nil, coded(ctx, &Failure{Code: codeRead, Phase: PhasePlan, Zone: s.Zone, Artifact: s.ID,
				Cause: fmt.Errorf("shared folder %s: %w", s.ID, err)})
		}
		sizes[s.ID] = n
		total = addSat(total, n)
	}
	return total, sizes, nil
}

// tarBlock is the unit in which an archive grows.
const tarBlock = 512

// folderNeed estimates, from the status of its entries alone, the archive
// that portable.Export writes of dir (portable.Estimate): it reads no file's
// data and follows no link, and stays on dir's file system as the export
// does. A margin covers the folder's growth while its apps still run.
func folderNeed(ctx context.Context, dir string) (int64, error) {
	if err := ownFolder(dir); err != nil {
		return 0, err
	}
	var dev uint64
	var e portable.Estimate
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok {
			return fmt.Errorf("cannot read the status of %s", path)
		}
		if path == dir {
			dev = uint64(st.Dev)
		} else if uint64(st.Dev) != dev {
			return fmt.Errorf("%s is on another file system (a mount point), which a shared folder backup cannot hold", path)
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		return e.Add(rel, info)
	})
	if err != nil {
		return 0, err
	}
	n := e.Bytes()
	return addSat(addSat(n, n/16), 1<<20), nil
}

// addSat adds two sizes that are not negative, up to the largest one.
func addSat(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

// roundBlock rounds a size up to whole archive blocks.
func roundBlock(n int64) int64 {
	if n > math.MaxInt64-(tarBlock-1) {
		return math.MaxInt64
	}
	return (n + tarBlock - 1) &^ (tarBlock - 1)
}

type countWriter struct {
	ctx    context.Context
	w      io.Writer
	n      int64
	failed error // the first error of w itself
}

func (c *countWriter) Write(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	if c.failed == nil {
		c.failed = err
	}
	return n, err
}

// openOutput makes or accepts the output root and locks it. A folder that
// exists must be the caller's own, private, and either empty or already a
// root: Hive never writes into a folder of other files.
func openOutput(output string) (string, func(), error) {
	if output == "" {
		return "", nil, errors.New("no output folder given")
	}
	root, err := filepath.Abs(output)
	if err != nil {
		return "", nil, err
	}
	info, err := os.Lstat(root)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		if err := os.Mkdir(root, 0o700); err != nil {
			return "", nil, fmt.Errorf("cannot make output folder %s: %w", root, err)
		}
		if err := writeSynced(filepath.Join(root, rootMarker), []byte("hive backup root\n"), 0o600); err != nil {
			return "", nil, err
		}
	case err != nil:
		return "", nil, err
	case !info.IsDir():
		return "", nil, fmt.Errorf("output %s is not a folder", root)
	default:
		st, _ := info.Sys().(*syscall.Stat_t)
		// Group-writable is refused too: a user's primary group may be shared.
		if st == nil || int(st.Uid) != os.Geteuid() || info.Mode().Perm()&0o022 != 0 {
			return "", nil, fmt.Errorf("output %s must belong to you and be writable only by you", root)
		}
		if marker, err := os.Lstat(filepath.Join(root, rootMarker)); err != nil || !marker.Mode().IsRegular() {
			entries, err := os.ReadDir(root)
			if err != nil {
				return "", nil, err
			}
			if len(entries) > 0 {
				return "", nil, fmt.Errorf("output %s already holds other files; give a new or empty folder, or a Hive backup root", root)
			}
			if err := writeSynced(filepath.Join(root, rootMarker), []byte("hive backup root\n"), 0o600); err != nil {
				return "", nil, err
			}
		}
	}
	lock, err := os.OpenFile(filepath.Join(root, lockName), os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return "", nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return "", nil, fmt.Errorf("another backup is being prepared in %s", root)
	}
	return root, func() { lock.Close() }, nil
}

// newGeneration makes up a generation name from the time and chance.
func newGeneration() string {
	var random [4]byte
	rand.Read(random[:])
	return time.Now().UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(random[:])
}

// generationName picks a new generation name, unused in root. The
// manifest holds it, so it is chosen before the capture.
func generationName(root string) (string, error) {
	for range 8 {
		name := newGeneration()
		if _, err := os.Lstat(filepath.Join(root, name)); errors.Is(err, fs.ErrNotExist) {
			return name, nil
		}
	}
	return "", errors.New("cannot find an unused generation name")
}

// install gives the staged generation its final name, which no other
// folder can have: the name is reserved before the rename replaces it. It
// returns the generation once it exists, even when syncing it fails.
func install(root, stage, name string) (string, error) {
	gen := filepath.Join(root, name)
	if err := os.Mkdir(gen, 0o700); err != nil {
		return "", err
	}
	// A plain rename(2) replaces the empty folder; os.Rename refuses to.
	if err := syscall.Rename(stage, gen); err != nil {
		os.Remove(gen)
		return "", err
	}
	return gen, syncRoot(root)
}

// syncRoot flushes the output root's entries. Tests make it fail.
var syncRoot = syncDir

func pointLatest(root, name string) error {
	tmp, err := os.CreateTemp(root, ".latest-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(name + "\n")
	if err == nil {
		err = tmp.Sync()
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err == nil {
		err = os.Rename(tmp.Name(), filepath.Join(root, LatestName))
	}
	if err == nil {
		err = syncRoot(root)
	}
	return err
}

func writeSynced(name string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func syncDir(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func syncIn(root *os.Root, name string) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// discard removes the unpublished generation of this run, and says so in
// the error when it could not.
func discard(stage string, cause error) error {
	if err := os.RemoveAll(stage); err != nil {
		return fmt.Errorf("%w (the unfinished %s could not be removed: %v)", cause, stage, err)
	}
	return cause
}
