package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/capped"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/imagearchive"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
)

// Images in a backup.
//
// Every image is archived by its full ID, from the store of a zone that
// has it, in its own format (package imagearchive), and loaded back by ID
// into each zone that needs it. An image ID survives a save and a load; a
// registry manifest digest does not, since Podman keeps no compressed
// layers. So a restore binds each app's reference, as its installed unit
// names it, to the exact archived ID, never to whatever a tag would
// resolve to, and checks that Podman finds it without a registry:
//
//   - a managed release (and a local build) starts from its record: the
//     record is restored with its choices, rebound to the zone (package
//     recovery, Controller.Restore), and the unit's selector tags the
//     current ID at each start;
//   - an image ID pin needs only the image;
//   - a registry digest pin, repository[:tag]@sha256:..., needs Podman to
//     find that digest locally. A loaded image has only a new local
//     manifest, and Podman refuses a digest as a tag, so the restore makes
//     a manifest list of that exact name whose only entry is the archived
//     image. Podman resolves the digest name through it, offline;
//   - a tag gets the tag, on the archived ID: what the app ran.
//
// Pinned images that no tag retains are also given a name of Hive's own,
// so that pruning dangling images cannot remove them while the app is
// stopped. Nothing here contacts a registry.

// imageStep bounds one inspection, tag or list in a zone. A save or a load
// takes as long as its archive needs, within the caller's context.
const imageStep = 2 * time.Minute

// keepSlot is the name that retains a restored pinned image.
const keepSlot = "restored"

func imageBrief(id string) string {
	id = strings.TrimPrefix(id, "sha256:")
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// inZoneLog is what a zone printed on its error output, for the journal
// only: the caller gets Hive's own words.
func (s *Server) inZoneLog(uid int, what string, said string) {
	if s.Log != nil {
		s.Log.Printf("%s in the zone of user %d: %s", what, uid, short(strings.TrimSpace(said), 500))
	}
}

// The reasons a save leaves the RAM scratch for Podman's default
// temporary path on disk. They are fixed words, safe for the journal and
// for telemetry.
const (
	diskScratchUnavailable = "unavailable"
	diskScratchMemory      = "memory"
	diskScratchFull        = "full"
	diskScratchFailed      = "failed"
)

// saveImage writes the archive of an image of zone uid to dst, checking
// as it passes that it holds exactly that image (imagearchive.Check). An
// error means that dst received an incomplete or wrong archive.
//
// If the RAM path is unavailable or the command fails before it offers
// any bytes, try once with Podman's usual temporary storage. diskReason
// is empty unless the save went through that path.
func (s *Server) saveImage(ctx context.Context, uid int, id string, dst io.Writer) (diskReason string, err error) {
	if !zone.IsUID(uid) || !recovery.ValidImageID(id) || dst == nil {
		return "", errors.New("invalid image save")
	}
	out, said, status, err := s.askFor(ctx, imageStep, uid, true, "podman", "image", "inspect", "--format", "{{.Id}} {{.ManifestType}}", id)
	if err != nil {
		return "", err
	}
	got, manifestType, _ := strings.Cut(strings.TrimSpace(out), " ")
	if status != 0 || got != id {
		s.inZoneLog(uid, "podman image inspect "+imageBrief(id), said)
		return "", fmt.Errorf("image %s is not in the zone's store", imageBrief(id))
	}
	format, err := imagearchive.Format(manifestType)
	if err != nil {
		return "", fmt.Errorf("image %s: %w", imageBrief(id), err)
	}
	command := []string{"podman", "image", "save", "--quiet", "--format", format}
	if format == imagearchive.OCIArchive {
		// The layers as the store keeps them, as a docker-archive does:
		// no recompression, and nothing to decompress to check them.
		command = append(command, "--uncompressed")
	}
	command = append(command, id)

	pr, pw := io.Pipe()
	checked := make(chan error, 1)
	go func() {
		err := imagearchive.Verify(ctx, pr, id)
		pr.CloseWithError(errors.New("the archive check ended")) // a writer never waits for it
		checked <- err
	}()
	// One check serves both attempts: the second runs only when the first
	// offered nothing, so the check has seen nothing yet either.
	output := &offeredWriter{w: io.MultiWriter(dst, pw)}
	diskReason, err = s.exportImage(ctx, uid, id, command, output, true)
	if diskReason != "" {
		if s.Log != nil {
			s.Log.Printf("image %s: using disk for temporary files (%s)", imageBrief(id), diskReason)
		}
		_, err = s.exportImage(ctx, uid, id, command, output, false)
	}
	pw.CloseWithError(err) // nil: the end of the archive
	verified := <-checked
	// Either the save or its verifier may notice cancellation first.
	if cause := context.Cause(ctx); cause != nil {
		return diskReason, cause
	}
	// A check that failed on its own is the cause of a broken output too.
	if verified != nil && (err == nil || !errors.Is(verified, err)) {
		return diskReason, fmt.Errorf("the saved archive is not image %s: %w", imageBrief(id), verified)
	}
	return diskReason, err
}

// exportImage runs the save command once. With scratch, it reports a
// reason to try again on disk only before any output was offered. The
// error wording helps describe a full tmpfs. Safety never depends on it.
func (s *Server) exportImage(ctx context.Context, uid int, id string, command []string, output *offeredWriter, scratch bool) (retry string, err error) {
	if cause := context.Cause(ctx); cause != nil {
		return "", cause
	}
	errOut := &capped.Writer{Left: askErrLimit}
	status, err := s.Machine.InZone(ctx, uid, Run{Command: command, Stdout: output, Stderr: errOut, ImageScratch: scratch})
	if scratch && !output.offered.Load() && ctx.Err() == nil {
		switch {
		case errors.Is(err, errImageScratchUnavailable):
			return diskScratchUnavailable, nil
		case errors.Is(err, errImageScratchMemory):
			return diskScratchMemory, nil
		case err == nil && status != 0:
			if strings.Contains(strings.ToLower(errOut.String()), "no space left on device") {
				return diskScratchFull, nil
			}
			// A failed unit setup or memory kill can have no stderr at all.
			return diskScratchFailed, nil
		}
	}
	if err == nil && status != 0 {
		s.inZoneLog(uid, "podman image save "+imageBrief(id), errOut.String())
		err = fmt.Errorf("Podman could not save image %s (status %d)", imageBrief(id), status)
	}
	return "", err
}

// offeredWriter records that output was offered at all, whether or not
// it was taken.
type offeredWriter struct {
	w       io.Writer
	offered atomic.Bool
}

func (o *offeredWriter) Write(p []byte) (int, error) {
	o.offered.Store(true)
	return o.w.Write(p)
}

// loadImage loads the archive of the image with this full ID from src
// into the store of zone uid. src must be the archive and nothing else.
// The archive is checked as Podman receives it; Podman imports nothing
// before it has all of it, and Hive withholds the end of its input until
// the archive and src (with its own end-of-file checks) have both passed.
// A failure stops Podman first. After the load, the store must report the
// same ID and the same layers.
func (s *Server) loadImage(ctx context.Context, uid int, id string, src io.Reader) error {
	if !zone.IsUID(uid) || !recovery.ValidImageID(id) || src == nil {
		return errors.New("invalid image load")
	}
	run, stop := context.WithCancel(ctx)
	defer stop()
	pr, pw := io.Pipe()
	checked := make(chan checkResult, 1)
	go func() {
		img, err := imagearchive.Check(run, pr, id)
		pr.CloseWithError(errors.New("the archive check ended"))
		checked <- checkResult{img, err}
	}()
	in := &heldInput{src: src, check: pw, checked: checked, stop: stop, gone: make(chan struct{})}
	errOut := &capped.Writer{Left: askErrLimit}
	// "podman load" copies its input to a file of its own, then imports it.
	status, err := s.Machine.InZone(run, uid, Run{Command: []string{"podman", "image", "load", "--quiet"}, Stdin: in, Stderr: errOut})
	close(in.gone)
	img, failed := in.outcome()
	switch {
	case failed != nil:
		return fmt.Errorf("image %s was not loaded: %w", imageBrief(id), failed)
	case err != nil:
		return err
	case status != 0:
		s.inZoneLog(uid, "podman image load "+imageBrief(id), errOut.String())
		return fmt.Errorf("Podman could not load image %s (status %d)", imageBrief(id), status)
	case img == nil:
		return fmt.Errorf("image %s: Podman ended before it read the whole archive", imageBrief(id))
	}
	out, said, status, err := s.askFor(ctx, imageStep, uid, true, "podman", "image", "inspect", "--format", "{{.Id}} {{json .RootFS.Layers}}", id)
	if err != nil {
		return err
	}
	got, layers, _ := strings.Cut(strings.TrimSpace(out), " ")
	var diffIDs []string
	if status != 0 || got != id || json.Unmarshal([]byte(layers), &diffIDs) != nil || !slices.Equal(diffIDs, img.DiffIDs) {
		s.inZoneLog(uid, "podman image inspect "+imageBrief(id), said)
		return fmt.Errorf("after loading, the zone's store does not hold image %s with its layers", imageBrief(id))
	}
	return nil
}

type checkResult struct {
	img imagearchive.Image
	err error
}

// heldInput feeds an archive to "podman load" and to the archive check
// at once. It gives the end of the input only once both the source and
// the check have passed. Otherwise it stops the command and returns only
// when the command is gone, so that Podman never sees the end of a bad
// archive and never imports it.
type heldInput struct {
	src     io.Reader
	check   *io.PipeWriter
	checked chan checkResult
	stop    context.CancelFunc
	gone    chan struct{} // closed when the command has ended

	mu     sync.Mutex
	done   bool
	img    *imagearchive.Image
	failed error
}

func (h *heldInput) Read(p []byte) (int, error) {
	h.mu.Lock()
	if h.done {
		err := h.failed
		h.mu.Unlock()
		return 0, cmpErr(err, io.EOF)
	}
	h.mu.Unlock()
	n, err := h.src.Read(p)
	if n > 0 {
		if _, werr := h.check.Write(p[:n]); werr != nil {
			// The check ended early: its own error says why.
			res := <-h.checked
			return 0, h.fail(cmpErr(res.err, werr))
		}
	}
	switch {
	case errors.Is(err, io.EOF):
		h.check.Close()
		res := <-h.checked
		if res.err != nil {
			return 0, h.fail(res.err)
		}
		h.mu.Lock()
		h.done, h.img = true, &res.img
		h.mu.Unlock()
		return n, io.EOF
	case err != nil:
		h.check.CloseWithError(err)
		return 0, h.fail(err)
	}
	return n, nil
}

// fail records the first failure, stops the command and waits for it.
func (h *heldInput) fail(err error) error {
	h.mu.Lock()
	if h.failed == nil {
		h.failed = err
	}
	h.done = true
	err = h.failed
	h.mu.Unlock()
	h.check.CloseWithError(err)
	h.stop()
	<-h.gone
	return err
}

// outcome is what the input saw, once the command has ended. An input
// that was never read to its end has neither an image nor a failure.
func (h *heldInput) outcome() (*imagearchive.Image, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.done {
		h.check.CloseWithError(errors.New("the load ended before its input"))
	}
	return h.img, h.failed
}

func cmpErr(err, otherwise error) error {
	if err != nil {
		return err
	}
	return otherwise
}

// imageLaunch is how one app of a recovered zone finds its image offline.
type imageLaunch struct {
	zone *plan.Zone
	app  *plan.App
	// image is the full ID the app ran when the backup was taken.
	image string
	// record is its release record, for a managed app or a kept pin.
	record *recovery.Record
	// tags are bound to the image; alias names a digest bound to it
	// through a manifest list; keep retains a pinned image.
	tags  []string
	alias string
	keep  bool
}

// imageLaunches decides, without the machine, how every app of desired
// starts the image it ran at the backup. Every app must be in the
// manifest, every record must belong to a configured managed app or kept
// pin, and nothing may ask a registry at start.
func imageLaunches(desired *plan.Desired, m backup.Manifest) ([]imageLaunch, error) {
	if desired == nil {
		return nil, errors.New("no configuration to restore images into")
	}
	ran := map[string]backup.App{}
	for _, a := range m.Plan.Apps {
		ran[a.Zone+"/"+a.Name] = a
	}
	records := map[string]recovery.Record{}
	for _, r := range m.Releases {
		k := r.Zone + "/" + r.App
		if _, twice := records[k]; twice {
			return nil, fmt.Errorf("the generation has two release records of %s", k)
		}
		records[k] = r
	}
	var problems []string
	var launches []imageLaunch
	for zi := range desired.Zones {
		z := &desired.Zones[zi]
		bound := map[string]string{} // reference -> image, in this zone
		for ai := range z.Apps {
			a := &z.Apps[ai]
			k := z.Name + "/" + a.Name
			l := imageLaunch{zone: z, app: a}
			saved, ok := ran[k]
			if !ok || !recovery.ValidImageID(saved.ImageID) {
				problems = append(problems, k+": the generation has no image this app ran")
				continue
			}
			l.image = saved.ImageID
			if r, ok := records[k]; ok {
				delete(records, k)
				switch {
				case a.ReleaseSource == "" && a.RecoveryPin == "":
					problems = append(problems, k+": the generation has a release record, but the app has no update policy or kept pin")
					continue
				case r.Current != saved.ImageID:
					problems = append(problems, fmt.Sprintf("%s: ran image %s, not its verified release %s", k, imageBrief(saved.ImageID), imageBrief(r.Current)))
					continue
				}
				l.record = &r
			} else if a.ReleaseSource != "" {
				problems = append(problems, k+": a managed app without its release record")
				continue
			}
			if a.ReleaseSource == "" {
				image, err := config.OfflineImage(a.Container.Content)
				if err != nil {
					problems = append(problems, k+": "+err.Error())
					continue
				}
				names, err := backup.ImageNames(image, saved.RunningImage, l.image)
				if err != nil {
					problems = append(problems, k+": "+err.Error())
					continue
				}
				l.tags, l.alias = names.Tags, names.Digest
				l.keep = len(names.Tags) == 0 && l.record == nil
			}
			for _, name := range append(slices.Clone(l.tags), l.alias) {
				if name == "" {
					continue
				}
				if other, ok := bound[name]; ok && other != l.image {
					problems = append(problems, fmt.Sprintf("%s: %s would name both %s and %s", k, name, imageBrief(other), imageBrief(l.image)))
				}
				bound[name] = l.image
			}
			launches = append(launches, l)
		}
	}
	for k := range records {
		problems = append(problems, k+": the generation has a release record of an app that the configuration does not have")
	}
	if len(problems) > 0 {
		slices.Sort(problems)
		return nil, errors.New(strings.Join(problems, "; "))
	}
	return launches, nil
}

// restoreImages makes every app of the recovered configuration able to
// start the image it ran at the backup, with no registry: it restores the
// release records, binds names and checks that each installed reference
// resolves to the archived ID. The images are already loaded (loadImage).
// Run it under the configuration gate, during a recovery hold.
func (s *Server) restoreImages(ctx context.Context, desired *plan.Desired, m backup.Manifest) error {
	launches, err := imageLaunches(desired, m)
	if err != nil {
		return err
	}
	for i := range launches {
		if err := s.bindImage(ctx, &launches[i]); err != nil {
			return fmt.Errorf("%s/%s: %w", launches[i].zone.Name, launches[i].app.Name, err)
		}
	}
	// Only once every name of a zone is bound: a later app must not have
	// moved a name that an earlier one starts from.
	for i := range desired.Zones {
		z := &desired.Zones[i]
		if err := s.checkStarts(ctx, z, m.Plan.Apps); err != nil {
			return err
		}
		if len(z.Apps) > 0 {
			if err := (recovery.Controller{Run: s.imageRunner(ctx, z.UID)}).Sync(); err != nil {
				return fmt.Errorf("zone %s: %w", z.Name, err)
			}
		}
	}
	return nil
}

// checkStarts consults the zone's local store before stopping a running
// app or releasing restored data. A moved or missing tag must be caught
// before the new image can open the data, even when the old ID exists.
func (s *Server) checkStarts(ctx context.Context, z *plan.Zone, apps []backup.App) error {
	run := s.imageRunner(ctx, z.UID)
	for _, saved := range apps {
		if saved.Zone != z.Name {
			continue
		}
		i := slices.IndexFunc(z.Apps, func(a plan.App) bool { return a.Name == saved.Name })
		if i < 0 {
			return fmt.Errorf("no app %s/%s in the installed configuration", z.Name, saved.Name)
		}
		a := &z.Apps[i]
		ref, err := config.OfflineImage(a.Container.Content)
		if err != nil {
			return fmt.Errorf("%s/%s: %w", z.Name, a.Name, err)
		}
		if a.ReleaseSource != "" {
			ref = recovery.Key{App: a.Name}.Tag("verified")
		}
		if ref == "" {
			return &backup.Failure{Code: "image_unresolved", Zone: z.Name, App: a.Name, Cause: fmt.Errorf("%s has no local image reference", a.Name)}
		}
		if got := resolves(run, ref); got != saved.ImageID {
			code := backup.CodeObservationFailed
			if recovery.ValidImageID(got) {
				code = "image_changed"
			}
			return &backup.Failure{Code: code, Zone: z.Name, App: a.Name,
				Cause: fmt.Errorf("%s/%s: %s does not resolve to image %s without a registry", z.Name, a.Name, ref, imageBrief(saved.ImageID))}
		}
	}
	return nil
}

func (s *Server) imageRunner(ctx context.Context, uid int) func(args ...string) (string, error) {
	return func(args ...string) (string, error) {
		out, said, status, err := s.askFor(ctx, imageStep, uid, true, args...)
		if err != nil || status != 0 {
			s.inZoneLog(uid, strings.Join(args[:min(len(args), 3)], " "), said)
			return "", errors.New("zone command failed")
		}
		return out, nil
	}
}

// resolves reports the image ID that Podman starts for a reference, as
// "podman run" looks it up, without pulling; "" when it finds none.
func resolves(run func(args ...string) (string, error), reference string) string {
	out, err := run("podman", "image", "inspect", "--format", "{{.Id}}", reference)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

// bindImage gives the loaded image of one app every name its unit and
// release need, and restores its release record.
func (s *Server) bindImage(ctx context.Context, l *imageLaunch) error {
	z, a := l.zone, l.app
	run := s.imageRunner(ctx, z.UID)
	if got := resolves(run, l.image); got != l.image {
		return fmt.Errorf("image %s is not in zone %s", imageBrief(l.image), z.Name)
	}
	for _, tag := range l.tags {
		if _, err := run("podman", "image", "tag", l.image, tag); err != nil {
			return fmt.Errorf("cannot name image %s %s", imageBrief(l.image), tag)
		}
	}
	if l.alias != "" {
		switch got := resolves(run, l.alias); got {
		case l.image:
		case "":
			if _, err := run("podman", "manifest", "create", l.alias, "containers-storage:@"+l.image); err != nil {
				return fmt.Errorf("cannot bind %s to image %s", l.alias, imageBrief(l.image))
			}
		default:
			return fmt.Errorf("%s already names image %s, not %s", l.alias, imageBrief(got), imageBrief(l.image))
		}
	}
	if l.keep {
		if _, err := run("podman", "image", "tag", l.image, recovery.Key{App: a.Name}.Tag(keepSlot)); err != nil {
			return fmt.Errorf("cannot retain image %s", imageBrief(l.image))
		}
	}
	if l.record != nil {
		if s.Releases == nil {
			return errors.New("the release store is unavailable")
		}
		c := recovery.Controller{Key: recovery.Key{Zone: z.Name, App: a.Name, UID: z.UID, Source: a.ReleaseSource},
			Policy: a.Policy, PinImage: a.RecoveryPin, Store: s.Releases, Run: run}
		if _, err := c.Restore(*l.record); err != nil {
			return err
		}
	}
	return nil
}
