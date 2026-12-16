package recovery

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// LocalStore crosses the owner/zone boundary. Only an immutable image ID
// can be transferred. A mutable tag is resolved in the owner's store only.
type LocalStore interface {
	Resolve(tag string) (string, error)
	Transfer(imageID string) error
}

// Controller is used under the zone update and configuration gates.
// Run is a bounded command in this zone. Its output is untrusted.
type Controller struct {
	Key
	Policy       Policy
	TargetDigest string // optional comparison with the saved slots, never an image argument
	Store        Store
	LocalStore   LocalStore
	PinImage     string // installed ordinary immutable Image= when leaving managed mode
	Run          func(args ...string) (string, error)
}

// Operate runs under the zone gate. Only "automatic" may restore a
// failed startup unattended. A named owner request is always explicit.
func (c Controller) Operate(action string) Result {
	r := Record{Key: c.Key}
	res := Result{Record: r, Policy: c.Policy, Outcome: Failed, Error: "invalid release operation or app identity"}
	if c.TargetDigest != "" && ((action != "rollback" && action != "retry") || !ValidDigest(c.TargetDigest)) {
		return res
	}
	switch action {
	case "status", "hold", "resume", "retry", "rollback", "retire", "restore", "replace", "update", "automatic", "install":
	default:
		return res
	}
	if c.PinImage != "" {
		if !c.Named() || c.Source != "" || c.Policy != "" {
			return res
		}
	} else if !c.Valid() || !c.ValidPolicy(c.Policy) {
		return res
	}
	saved, err := c.Store.Read(c.Key)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if saved.Version != 0 {
		r = saved
	}
	if c.PinImage != "" && (r.Version == 0 || r.Pin() != c.PinImage) {
		res.Error = "no matching release record for this pinned app"
		return res
	}
	outcome, err := c.operate(&r, action, &res.AttemptedDigest)
	if err != nil {
		// A failed commit can leave a pending decision on disk, even
		// after a service successfully started. Report the actual state.
		res.Error = err.Error()
		if actual, e := c.Store.Read(c.Key); e == nil && actual.Version != 0 {
			res.Record = actual
			if actual.Pending != "" {
				res.Error += ". " + actual.Guidance()
			}
		}
		return res
	}
	return Result{Record: r, Policy: c.Policy, PinImage: r.Pin(), Pinned: c.PinImage != "", Outcome: outcome, AttemptedDigest: res.AttemptedDigest,
		OK: outcome != Restored && outcome != Rejected && outcome != Skipped && !(action == "automatic" && outcome == Held)}
}

func (r Record) Guidance() string {
	msg := "Recovery required. Check the startup logs and data compatibility."
	if r.RestoreTarget().Digest == "" {
		msg += " No verified release to restore."
	} else {
		msg += " To start the saved recovery image, use hive release restore --app " + r.App + "."
	}
	msg += " To try a corrected build, use hive release replace --app " + r.App
	if !r.RollingBack && r.Pending != "" && r.Pending != r.Current {
		msg += ". To retry the interrupted candidate, use hive release retry --app " + r.App
	}
	return msg
}

func (c Controller) operate(r *Record, action string, attempted *string) (string, error) {
	if action == "status" {
		return Status, nil
	}
	if action == "retire" {
		if r.Pending != "" || c.PinImage == "" || c.PinImage != r.Pin() {
			return "", errors.New("apply the exact verified pin without AutoUpdate or an update policy before retirement")
		}
		if err := c.verifyAs(r.Current, c.PinImage); err != nil {
			return "", err
		}
		return Retired, c.Store.Retire(*r)
	}
	if c.Source == "" {
		return "", errors.New("a pinned app permits only status and retirement")
	}
	if c.Policy == Manual {
		switch action {
		case "automatic":
			return Skipped, nil
		case "hold", "resume":
			return "", errors.New("manual updates are already owner-only. Hold and resume apply to automatic updates")
		}
	}
	if r.Pending != "" {
		switch action {
		case "restore":
			target := r.RestoreTarget()
			if !target.valid() {
				return "", errors.New("no verified release to restore")
			}
			*attempted = target.Digest
			return c.trial(r, target, action)
		case "replace", "retry":
			// A migration can make starting the old code unsafe. The
			// owner may go forward or retry the pending build directly.
		default:
			return "", errors.New("an earlier deployment has no confirmed outcome")
		}
	} else if action == "restore" || action == "replace" {
		return "", fmt.Errorf("no interrupted deployment. Review saved images with hive release status --app %s", c.App)
	} else if r.Version == 0 {
		if action != "install" {
			return "", fmt.Errorf("no verified release. Preview the first installation with hive apply --app %s --refresh --dry-run", c.App)
		}
	} else {
		switch action {
		case "install":
			return "", errors.New("a release is already installed")
		case "hold":
			r.Held = true
			return Held, c.Store.Save(*r)
		case "automatic":
			if r.Held {
				return Held, nil
			}
		case "rollback":
			if want := c.TargetDigest; want != "" {
				if want == r.CurrentDigest && r.Held {
					return Current, c.verify(r.Current)
				}
				if want != r.PreviousDigest || want == r.CurrentDigest {
					return "", fmt.Errorf("rollback target differs from the saved previous digest. Review saved images with hive release status --app %s", c.App)
				}
			}
			if r.Previous == "" {
				return "", errors.New("no previous verified release. A successful update creates one")
			}
			if r.Rejects(r.previous()) {
				return "", fmt.Errorf("previous release was rejected. To explicitly retry it, use hive release retry --app %s --release-digest %s", c.App, r.PreviousDigest)
			}
			*attempted = r.PreviousDigest
			return c.trial(r, r.previous(), action)
		}
		if err := c.verify(r.Current); err != nil {
			return "", err
		}
		if action == "resume" {
			r.Held = false
			return Resumed, c.Store.Save(*r)
		}
	}
	var candidate Image
	if action == "retry" {
		for _, i := range r.Rejected {
			if c.TargetDigest == "" || c.TargetDigest == i.Digest {
				candidate = i
			}
		}
		if !candidate.valid() {
			return "", fmt.Errorf("no matching rejected release. Find the saved digests with hive release status --app %s", c.App)
		}
		if r.Pending != "" && (r.RollingBack || candidate.ID != r.Pending) {
			return "", errors.New("only the unconfirmed candidate can be retried during recovery")
		}
		*attempted = candidate.Digest
		if err := c.obtain(candidate); err != nil {
			return "", err
		}
	}
	// A rejected image can itself occupy the previous slot after rollback.
	// Obtain it by identity first, then retain both slots before moving any tag.
	if err := c.pin(*r); err != nil {
		return "", err
	}
	if action != "retry" {
		var err error
		candidate, err = c.candidate()
		if err != nil {
			return "", err
		}
		*attempted = candidate.Digest
		if r.Rejects(candidate) {
			return Rejected, nil
		}
		if r.Pending != "" && candidate.ID == r.RestoreTarget().ID {
			return "", fmt.Errorf("the selected build matches the recovery target. After checking data compatibility, start that image with hive release restore --app %s", c.App)
		}
		if candidate.ID == r.Current {
			return Current, nil
		}
	}
	return c.trial(r, candidate, action)
}

// ResolveLocal reports only the configured tag, never owner process output.
func ResolveLocal(store LocalStore, tag string) (string, error) {
	if store == nil || !ValidLocalSource(tag) {
		return "", errors.New("invalid or unavailable owner image store")
	}
	target, err := store.Resolve(tag)
	if err != nil || !ValidImageID(target) {
		return "", fmt.Errorf("cannot find %s in the owner's Podman store. Sign in on this host as the configured owner and check the local build and tag", tag)
	}
	return target, nil
}

func (c Controller) candidate() (Image, error) {
	if ValidLocalSource(c.Source) {
		if c.Policy != Manual || c.LocalStore == nil {
			return Image{}, errors.New("local builds require an explicit owner update")
		}
		target, err := ResolveLocal(c.LocalStore, c.Source)
		if err != nil {
			return Image{}, err
		}
		return c.localImage(target)
	}
	if _, err := c.Run("podman", "pull", "--quiet", c.Source); err != nil {
		return Image{}, errors.New("could not pull the upstream image. Check registry access and connectivity")
	}
	image, manifest, err := c.identify(c.Source)
	if err != nil {
		return Image{}, fmt.Errorf("Podman reported a successful pull, but Hive could not verify the local image ID and digest in zone %s. No trial started. Check the installed app with hive diagnose --app %s. For recovery options see hive help releases", c.Zone, c.App)
	}
	return Image{image, manifest}, nil
}

// Saving and loading can change a manifest's encoding and digest. Require
// the full ID across stores and use the zone's digest for the release.
// An existing zone copy is sufficient even if the owner removed that build.
func (c Controller) localImage(target string) (Image, error) {
	if c.Policy != Manual || !ValidImageID(target) {
		return Image{}, errors.New("invalid local build selection")
	}
	image, manifest, err := c.identify(target)
	if err != nil {
		if c.LocalStore == nil || c.LocalStore.Transfer(target) != nil {
			return Image{}, fmt.Errorf("could not copy local image %s from the owner to zone %s. Check that the build still exists and the zone has enough space", target, c.Zone)
		}
		image, manifest, err = c.identify(target)
	}
	if err != nil || image != target {
		return Image{}, fmt.Errorf("cannot verify local image %s in zone %s. No trial started", target, c.Zone)
	}
	return Image{image, manifest}, nil
}

// Obtain the rejected image by local ID or immutable digest.
// A newer publication must never change the meaning of a retry.
func (c Controller) obtain(want Image) error {
	if ValidLocalSource(c.Source) {
		if image, err := c.localImage(want.ID); err != nil || image != want {
			return fmt.Errorf("cannot verify the rejected local build %s by its saved ID and digest. Check the retained copies in the zone and the owner's Podman store", want.ID)
		}
		return nil
	}
	ref := c.Source[:strings.LastIndex(c.Source, ":")] + "@" + want.Digest
	if image, manifest, err := c.identify(want.ID); err == nil && image == want.ID {
		if manifest == want.Digest {
			return nil
		}
		if ok, _ := c.matchesPin(ref, want); ok {
			return nil
		}
	}
	if _, err := c.Run("podman", "pull", "--quiet", ref); err == nil {
		if ok, _ := c.matchesPin(ref, want); ok {
			return nil
		}
	}
	return errors.New("the exact rejected release is unavailable locally and could not be verified by registry digest")
}

// A successful pull can leave overlay metadata in the guest page cache.
// Losing it during a trial can damage the local image even when a second
// pull succeeds. Run as the zone user and keep the path inside the zone.
const syncStoreCommand = `store=$(/usr/bin/podman info --format '{{.Store.GraphRoot}}')
exec /usr/bin/sync --file-system -- "$store"`

func (c Controller) syncStore() error {
	if _, err := c.Run("sh", "-ec", syncStoreCommand); err != nil {
		return errors.New("could not sync the image store. Check the zone's storage before retrying")
	}
	return nil
}

// Accept exactly one full image ID and one manifest digest. Never
// persist raw labels, registry messages or arbitrary command output.
func (c Controller) identify(ref string) (string, string, error) {
	raw, err := c.Run("podman", "image", "inspect", "--format", "{{.Id}} {{.Digest}}", ref)
	image, manifest, _ := strings.Cut(strings.TrimSpace(raw), " ")
	if err != nil || !id.MatchString(image) || !digest.MatchString(manifest) {
		return "", "", errors.New("missing or malformed local image ID or manifest digest")
	}
	return image, manifest, nil
}

// An adopted index pin can report its platform manifest. Require the exact
// repository digest to resolve to the saved ID and cross-check that manifest
// by ID. A local image alone cannot identify its enclosing index.
func (c Controller) matchesPin(ref string, want Image) (bool, error) {
	image, manifest, err := c.identify(ref)
	if err != nil || image != want.ID {
		return false, err
	}
	if manifest == want.Digest {
		return true, nil
	}
	local, platform, err := c.identify(want.ID)
	return err == nil && local == want.ID && platform == manifest, nil
}

// PreparePin verifies an exit from managed mode before replacing the
// installed unit. A retained image ID alone does not let Podman start a
// container by repository digest. Ordinary pins have no release record.
func (c Controller) PreparePin() error {
	r, err := c.Store.Read(c.Key)
	if err != nil || r.Version == 0 {
		return err
	}
	k := c.Key
	k.Source = r.Source
	if r.Check(k) != nil || r.Pending != "" || r.Pin() != c.PinImage {
		return errors.New("the requested pin does not match the verified release")
	}
	if ValidLocalSource(r.Source) {
		image, manifest, err := c.identify(r.Current)
		if err != nil || image != r.Current || manifest != r.CurrentDigest {
			return errors.New("the exact verified local image is missing from this zone. The installed unit is unchanged")
		}
		return c.syncStore()
	}
	match, err := c.matchesPin(r.Pin(), r.current())
	if err != nil {
		if _, err := c.Run("podman", "pull", "--quiet", r.Pin()); err != nil {
			return errors.New("cannot fetch the verified digest before installing the pin. The installed unit is unchanged. Check registry access and retry, or restore the managed declaration")
		}
		match, err = c.matchesPin(r.Pin(), r.current())
	}
	if err != nil || !match {
		return errors.New("the local pin does not match the verified release. The installed unit is unchanged")
	}
	return c.syncStore()
}

// Recreate the previous pin first. A crash just after a successful
// commit may have left yesterday's current pin as its only other name.
func (c Controller) pin(r Record) error {
	for _, p := range []struct{ id, slot string }{{r.Previous, "previous"}, {r.Current, "verified"}} {
		if p.id == "" {
			continue
		}
		if _, err := c.Run("podman", "tag", p.id, c.Tag(p.slot)); err != nil {
			return fmt.Errorf("cannot retain the %s image. Check the local store", p.slot)
		}
	}
	return nil
}

func (c Controller) verify(want string) error { return c.verifyAs(want, c.Tag("boot")) }

func (c Controller) verifyAs(want, ref string) error {
	if _, err := c.Run("systemctl", "--user", "is-active", "--quiet", c.App+".service"); err != nil {
		return errors.New("the service is not active")
	}
	if _, err := c.Run("podman", "healthcheck", "run", c.App); err != nil {
		return errors.New("the application health check failed")
	}
	if !c.runningAs(want, ref) {
		return fmt.Errorf("the running image does not match the managed release. Check the installed configuration with hive status --app %s", c.App)
	}
	return nil
}

// trial records a refusal before touching the running image. Even if
// recovery is itself interrupted, the original restore target survives.
func (c Controller) trial(r *Record, next Image, action string) (string, error) {
	if action == "rollback" || action == "restore" {
		if err := c.pin(*r); err != nil {
			return "", err
		}
	}
	if err := c.syncStore(); err != nil {
		return "", err
	}
	pending := *r
	pending.Version, pending.Held = 1, true
	switch action {
	case "rollback":
		pending.RollingBack = true
		pending.exclude(r.current())
	case "restore":
	default:
		pending.exclude(next)
	}
	start := "restart"
	if r.Pending != "" {
		// Settle an earlier start or pending systemd retry before issuing
		// another one-use permission.
		if err := c.stop(); err != nil {
			return "", err
		}
		start = "start"
	} else if action == "install" {
		// Join a start already queued by a peer's Requires=. Restarting
		// can also restart that peer and consume its one-use permission
		// twice. An active unit still needs to adopt the managed image.
		if _, err := c.Run("systemctl", "--user", "is-active", "--quiet", c.App+".service"); err != nil {
			start = "start"
		}
	}
	confirmedFailure, err := c.start(pending, next, start)
	outcome := Promoted
	if err != nil {
		if action != "automatic" || !confirmedFailure {
			return "", err
		}
		// A scheduled Restart=on-failure could use up the permission.
		// Cancel it before publishing the fallback attempt.
		if err := c.stop(); err != nil {
			return "", err
		}
		// The candidate and its blocked systemd retry both count towards
		// the unit's start limit. Clear it for the one verified fallback.
		// An unloaded unit has lost its counters and can refuse this reset.
		// The start still has to pass activation, health and image checks.
		c.Run("systemctl", "--user", "reset-failed", c.App+".service")
		next = r.current()
		if _, err := c.start(pending, next, "start"); err != nil {
			return "", fmt.Errorf("startup failed and the verified release did not recover: %w", err)
		}
		outcome = Restored
	}
	result := pending
	if next.ID != r.Current {
		if !r.RollingBack || next.ID == r.Previous {
			result.Previous, result.PreviousDigest = r.Current, r.CurrentDigest
		}
		result.Current, result.CurrentDigest = next.ID, next.Digest
	}
	result.accept(next)
	result.Pending, result.Attempt, result.RollingBack = "", "", false
	result.Held = r.Held || action == "rollback"
	if action == "rollback" {
		outcome = Reverted
	}
	if action == "restore" {
		outcome = Recovered
	}
	// Sync before commit. The old verified tags remain intact until the
	// decision is durable. "boot" already retains a successful candidate.
	if err := c.syncStore(); err != nil {
		return "", err
	}
	if err := c.Store.Save(result); err != nil {
		return "", err
	}
	*r = result
	if err := c.pin(*r); err != nil {
		return "", fmt.Errorf("release committed but local retention needs attention: %w", err)
	}
	return outcome, nil
}

func (c Controller) stop() error {
	if _, err := c.Run("systemctl", "--user", "stop", c.App+".service"); err != nil {
		return errors.New("could not settle the earlier service start")
	}
	return nil
}

// The returned flag is true only for a confirmed systemd startup failure.
// A lost reply, failed verification or failed write always needs an owner.
func (c Controller) start(pending Record, next Image, verb string) (bool, error) {
	var nonce [16]byte
	rand.Read(nonce[:])
	pending.Pending, pending.Attempt = next.ID, hex.EncodeToString(nonce[:])
	lease, err := c.Store.Begin(pending)
	if err != nil {
		return false, err
	}
	_, startErr := c.Run("systemctl", "--user", verb, c.App+".service")
	if err := lease.Close(); err != nil {
		return false, err
	}
	if startErr == nil {
		return false, c.verify(next.ID)
	}
	return c.startFailure()
}

// Read one systemd snapshot per observation. Restart=on-failure can replace
// the failed job's result before we see it. Only wait while its first retry
// is inside the one-use ExecCondition. Rechecking never starts a unit.
func (c Controller) startFailure() (bool, error) {
	for attempt := range 4 {
		if attempt != 0 {
			time.Sleep(100 * time.Millisecond)
		}
		out, err := c.Run("systemctl", "--user", "show", c.App+".service", "-p", "Result,NRestarts,ActiveState,SubState")
		if err != nil {
			break
		}
		lines := strings.Split(strings.TrimSpace(out), "\n")
		if len(lines) != 4 {
			break
		}
		state := make(map[string]string, 4)
		for _, line := range lines {
			name, value, _ := strings.Cut(line, "=")
			state[name] = value
		}
		active, sub, retries := state["ActiveState"], state["SubState"], state["NRestarts"]
		// The one-use condition permits only the initial attempt. A
		// running service or an unexpected counter contradicts this failure.
		if sub == "" || sub == "running" || (retries != "0" && retries != "1") {
			break
		}
		switch state["Result"] {
		case "timeout", "exit-code", "signal", "core-dump", "oom-kill", "protocol", "watchdog":
			switch active {
			case "failed", "inactive", "activating", "deactivating":
				return true, errors.New("the unit failed startup")
			}
		case "exec-condition":
			if retries == "1" && (active == "inactive" || active == "deactivating" || active == "failed") {
				return true, errors.New("startup failed and systemd's scheduled restart was blocked")
			}
		case "success":
			if retries == "1" && active == "activating" && sub == "condition" {
				continue
			}
		}
		break
	}
	return false, errors.New("the service start could not be confirmed")
}

// Adopt verifies a running release under the exclusive apply gate. Before
// changing a native unit, take the live ID, never the ID behind a local
// mutable tag. After a successful first install, close the bootstrap window.
func (c Controller) Adopt(native bool) error {
	if !c.Valid() || (ValidLocalSource(c.Source) && c.Policy != Manual) {
		return errors.New("invalid app identity or policy")
	}
	saved, err := c.Store.Read(c.Key)
	if err != nil {
		return err
	}
	if !native {
		if saved.Pending != "" {
			return errors.New(saved.Guidance())
		}
		if saved.Version == 0 {
			return errors.New("no first installation recorded")
		}
		return c.verify(saved.Current)
	}
	raw, err := c.Run("podman", "container", "inspect", "--format", "{{.Image}} {{.ImageName}}", c.App)
	image, ref, _ := strings.Cut(strings.TrimSpace(raw), " ")
	if err != nil || !id.MatchString(image) {
		return errors.New("cannot identify the running image. Start and verify the existing app first")
	}
	local, manifest, err := c.identify(image)
	if err != nil || local != image {
		return errors.New("cannot verify the running image in the local store")
	}
	r := Record{Key: c.Key, Version: 1, Current: image, CurrentDigest: manifest}
	if ValidLocalSource(c.Source) {
		if saved.Version == 0 {
			// A new enrollment must establish exactly the baseline this
			// apply selected, even if an old native pin is still running.
			selected, err := ResolveLocal(c.LocalStore, c.Source)
			if err != nil {
				return err
			}
			if selected != image {
				return fmt.Errorf("%s selected %s but the running image is %s. Retag the running build in the owner's store and preview again, or remove the app in a separate reviewed apply before a fresh deployment", c.Source, selected, image)
			}
		}
		ref = image // verifyAs checks that the container was created by this ID.
	} else if ref != c.Source {
		// An explicit pin can name the registry index. Image inspect by
		// local ID can instead report the selected platform manifest.
		// Keep the operator's exact pin if it resolves to this same ID.
		prefix := c.Source[:strings.LastIndex(c.Source, ":")] + "@"
		if !strings.HasPrefix(ref, prefix) || !ValidDigest(strings.TrimPrefix(ref, prefix)) {
			return errors.New("managed adoption needs the running tag or an exact digest from the same repository. Change the image separately")
		}
		if ref != r.Pin() {
			pinned, d, err := c.identify(ref)
			if err != nil || pinned != image || (d != manifest && d != strings.TrimPrefix(ref, prefix)) {
				return errors.New("cannot establish the running pin's platform image")
			}
			r.CurrentDigest = strings.TrimPrefix(ref, prefix)
		}
		r.Held = true
	}
	if saved.Version != 0 && (saved.Current != r.Current || saved.CurrentDigest != r.CurrentDigest || saved.Pending != "") {
		return fmt.Errorf("a previous apply saved a different release. Verify Image=%s before resuming the migration", saved.Pin())
	}
	if err := c.verifyAs(image, ref); err != nil {
		return err
	}
	if saved.Version != 0 {
		// A repeated apply must preserve any existing hold, rejection
		// and previous release. Returning from a pin also requires resume.
		if r.Held && !saved.Held {
			saved.Held = true
			return c.Store.Save(saved)
		}
		return nil
	}
	if err := c.pin(r); err != nil {
		return err
	}
	if err := c.syncStore(); err != nil {
		return err
	}
	return c.Store.Save(r)
}

func (c Controller) runningAs(image, ref string) bool {
	if ref == image && ValidImageID(image) {
		// The installed pin marks only new native starts. If apply
		// stopped after installing the file, the managed container
		// can still be healthy on this very ID but lacks the marker.
		format := fmt.Sprintf(`{{.State.Running}} {{.Image}} {{index .Config.Labels %q}}`, PinLabel)
		raw, err := c.Run("podman", "container", "inspect", "--format", format, c.App)
		return err == nil && strings.TrimSpace(raw) == "true "+image+" "+image
	}
	raw, err := c.Run("podman", "container", "inspect", "--format", "{{.State.Running}} {{.Image}} {{.ImageName}}", c.App)
	return err == nil && strings.TrimSpace(raw) == "true "+image+" "+ref
}

// RefreshRunning is a read-only preflight. The active unit must already
// be running the exact image that the next native restart would use.
func (c Controller) RefreshRunning() bool {
	if !c.Valid() || ValidLocalSource(c.Source) {
		return false
	}
	if _, err := c.Run("systemctl", "--user", "is-active", "--quiet", c.App+".service"); err != nil {
		return false
	}
	want, _, err := c.identify(c.Source)
	return err == nil && c.runningAs(want, c.Source)
}
