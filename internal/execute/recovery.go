package execute

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/program"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Refuse a new attempt before it can displace an existing decision.
// This permits thousands of distinct refusals without unbounded reads.
const maxRecordBytes = 1 << 20

// ReleaseStore has no caller-supplied root, path or mode. A zone can
// read its records but cannot write them or take the write lock that
// admits a trial. Only a fixed, validated record is written as root.
type ReleaseStore struct{}

func (ReleaseStore) Read(k recovery.Key) (recovery.Record, error) {
	r, _, err := readRelease(recovery.Directory, 0, k.UID, k)
	return r, err
}

func (ReleaseStore) Save(r recovery.Record) error {
	if r.Pending != "" {
		return errors.New("a pending release requires a lease")
	}
	f, err := publishRelease(recovery.Directory, 0, r.UID, r)
	if err != nil {
		return err
	}
	return f.Close()
}

func (ReleaseStore) Begin(r recovery.Record) (io.Closer, error) {
	if r.Pending == "" {
		return nil, errors.New("missing trial image")
	}
	return publishRelease(recovery.Directory, 0, r.UID, r)
}

func releaseDirectory(dir string, owner int) (int, error) {
	// Zone readers may traverse to their known file, never list peers.
	mode := unix.O_RDONLY
	if os.Geteuid() != owner {
		mode = unix.O_PATH
	}
	d, err := unix.Open(dir, mode|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, err
	}
	var st unix.Stat_t
	if unix.Fstat(d, &st) != nil || int(st.Uid) != owner || st.Mode&0022 != 0 {
		unix.Close(d)
		return -1, errors.New("unsafe recovery directory owner or permissions")
	}
	return d, nil
}

func releaseName(k recovery.Key) string { return k.Zone + "." + k.App + ".json" }

func readRelease(dir string, owner, group int, k recovery.Key) (recovery.Record, bool, error) {
	var zero recovery.Record
	if !k.Named() || k.Source != "" && !k.Valid() {
		return zero, false, errors.New("invalid app identity")
	}
	d, err := releaseDirectory(dir, owner)
	if errors.Is(err, unix.ENOENT) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	defer unix.Close(d)
	return readReleaseAt(d, owner, group, k, releaseName(k))
}

// name comes from releaseName or a validated directory entry.
func readReleaseAt(d, owner, group int, k recovery.Key, name string) (recovery.Record, bool, error) {
	var zero recovery.Record
	fd, err := unix.Openat(d, name, unix.O_RDONLY|unix.O_CLOEXEC|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if errors.Is(err, unix.ENOENT) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, err
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil || int(st.Uid) != owner || int(st.Gid) != group || st.Mode != unix.S_IFREG|0640 || st.Size > maxRecordBytes || st.Nlink != 1 {
		return zero, false, errors.New("unsafe recovery record. Check ownership, type, permissions and size")
	}
	data, err := io.ReadAll(io.LimitReader(f, maxRecordBytes+1))
	var r recovery.Record
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err != nil || len(data) > maxRecordBytes || dec.Decode(&r) != nil || dec.Decode(new(any)) != io.EOF {
		return zero, false, errors.New("cannot read the recovery record")
	}
	if k.Source == "" {
		k.Source = r.Source
	}
	if err := r.Check(k); err != nil {
		return zero, false, err
	}
	if r.Pending == "" {
		return r, false, nil
	}
	// Probe for a conflicting write lock without ever taking a lock.
	// An OFD lock is tied to this inode and writer's open description.
	lock := unix.Flock_t{Type: unix.F_RDLCK}
	if err := unix.FcntlFlock(f.Fd(), unix.F_OFD_GETLK, &lock); err != nil {
		return zero, false, err
	}
	return r, lock.Type == unix.F_WRLCK, nil
}

func publishRelease(dir string, owner, group int, r recovery.Record) (*os.File, error) {
	if err := r.Check(r.Key); err != nil {
		return nil, err
	}
	data, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	if len(data)+1 > maxRecordBytes {
		return nil, errors.New("release record is full. No new attempt was permitted")
	}
	if err := os.Mkdir(dir, 0711); err == nil {
		if err := os.Chmod(dir, 0711); err != nil {
			return nil, err
		}
		parent, err := os.Open(filepath.Dir(dir))
		if err != nil {
			return nil, err
		}
		defer parent.Close()
		if err := parent.Sync(); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return nil, err
	}
	d, err := releaseDirectory(dir, owner)
	if err != nil {
		return nil, err
	}
	defer unix.Close(d)
	name := releaseName(r.Key)
	tmp := "." + name + ".next"
	if err := unix.Unlinkat(d, tmp, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return nil, err
	}
	fd, err := unix.Openat(d, tmp, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), tmp)
	done := false
	defer func() {
		if !done {
			f.Close()
			unix.Unlinkat(d, tmp, 0)
		}
	}()
	if r.Pending != "" {
		if err := unix.FcntlFlock(f.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_WRLCK}); err != nil {
			return nil, err
		}
	}
	if _, err = f.Write(append(data, '\n')); err != nil {
		return nil, err
	}
	if err = f.Chown(owner, group); err != nil {
		return nil, err
	}
	if err = f.Chmod(0640); err != nil {
		return nil, err
	}
	if err = f.Sync(); err != nil {
		return nil, err
	}
	if err = unix.Renameat(d, tmp, d, name); err != nil {
		return nil, err
	}
	if err = unix.Fsync(d); err != nil {
		return nil, err
	}
	done = true
	return f, nil
}

// consumeAttempt runs as the zone, never as the service. Kernel cleanup
// drops the writer's lease on crash. The marker additionally prevents a
// second systemd start from using the same lease while the writer is alive.
// Only the last nonce matters. The marker can disappear on reboot because
// a leased file description never survives one.
func consumeAttempt(dir string, r recovery.Record) error {
	name := filepath.Join(dir, "hive-"+r.App+".attempt")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() > 32 {
		return errors.New("invalid release start marker")
	}
	prior, err := io.ReadAll(io.LimitReader(f, 33))
	if err != nil {
		return err
	}
	if string(prior) == r.Attempt {
		return errors.New("this deployment has already used its one start")
	}
	_, err = f.WriteAt([]byte(r.Attempt), 0)
	return err
}

// SelectRelease is an ExecCondition in the rootless unit. Exit nonzero
// to skip startup without a Restart=on-failure loop. Verified boots need
// neither the registry nor a running Hive service. Only an explicit first
// installation can publish a record for an app that has never been run.
func SelectRelease(args []string) error {
	if len(args) != 4 || os.Getuid() != os.Geteuid() {
		return errors.New("invalid recovery selector invocation")
	}
	k := recovery.Key{Zone: args[0], App: args[1], Source: args[2], UID: os.Geteuid()}
	if !k.Valid() || !k.ValidPolicy(recovery.Policy(args[3])) {
		return errors.New("the recovery selector needs a valid policy and must run in its zone")
	}
	r, lease, err := readRelease(recovery.Directory, 0, k.UID, k)
	if err != nil {
		return err
	}
	how := program.How{Limit: 2 * time.Minute, Env: os.Environ()}
	podman := func(args ...string) error {
		res, err := program.Run(how, "/usr/bin/podman", args...)
		if err != nil {
			return err
		}
		if res.Status != 0 {
			return fmt.Errorf("podman %s failed with status %d. Check %s's retained images", args[0], res.Status, k.App)
		}
		return nil
	}
	target := r.Current
	if r.Version == 0 {
		return fmt.Errorf("no release selected for %s. Finish hive apply", k.App)
	}
	if r.Pending != "" {
		if !lease {
			return errors.New(r.Guidance())
		}
		if err := consumeAttempt(fmt.Sprintf("/run/user/%d", k.UID), r); err != nil {
			return err
		}
		target = r.Pending
	}
	if err := podman("tag", target, k.Tag("boot")); err != nil {
		return err
	}
	// A concurrent crash, fallback or publish must not admit a stale
	// startup that was waiting on Podman's storage lock.
	now, live, err := readRelease(recovery.Directory, 0, k.UID, k)
	if err != nil {
		return err
	}
	if !now.Equal(r) || (r.Pending != "" && !live) {
		return errors.New("release changed during start or its authorization expired")
	}
	return nil
}

// Retire is explicit. Preserve the last retired record for review. The
// active identity can only be reused after the pinned app was verified.
func (ReleaseStore) Retire(r recovery.Record) error {
	return retireRelease(recovery.Directory, 0, r.UID, r)
}

func retireRelease(dir string, owner, group int, r recovery.Record) error {
	current, _, err := readRelease(dir, owner, group, r.Key)
	if err != nil {
		return err
	}
	if !current.Equal(r) || r.Version == 0 || r.Pending != "" {
		return errors.New("release changed during retirement")
	}
	d, err := releaseDirectory(dir, owner)
	if err != nil {
		return err
	}
	defer unix.Close(d)
	name := releaseName(r.Key)
	if err := unix.Renameat(d, name, d, name+".retired"); err != nil {
		return err
	}
	return unix.Fsync(d)
}

// Refuse a source switch or accidental opt-out before stopping any
// service. Removing an app alone retains its images and release record.
func (m Real) checkReleases(d *plan.Desired, store recovery.Store, images func(context.Context, *plan.Zone) recovery.LocalStore) (refusals, notes []string) {
	for i := range d.Zones {
		z := &d.Zones[i]
		for j := range z.Apps {
			a := &z.Apps[j]
			k := recovery.Key{Zone: z.Name, UID: z.UID, App: a.Name}
			r, err := store.Read(k)
			if err != nil {
				refusals = append(refusals, fmt.Sprintf("%s: check the recovery record before applying: %v", a.Name, err))
				continue
			}
			if recovery.ValidLocalSource(a.ReleaseSource) {
				if a.Policy != recovery.Manual {
					refusals = append(refusals, a.Name+": local builds require policy = manual")
					continue
				}
				// Resolve once per plan, before any changes. After first
				// install, applying config must never consult the owner tag.
				if r.Version == 0 {
					id, checked := m.initial[a.ReleaseSource]
					if !checked {
						id, err = recovery.ResolveLocal(images(context.Background(), z), a.ReleaseSource)
						if m.initial != nil {
							m.initial[a.ReleaseSource] = id
						}
						if err != nil {
							refusals = append(refusals, fmt.Sprintf("%s: %v.", a.Name, err))
						}
					}
					if id == "" {
						continue // already refused this source
					}
					notes = append(notes, fmt.Sprintf("%s: first installation uses local build %s (%s) from the owner's Podman store.", a.Name, a.ReleaseSource, id))
				}
			}
			if r.Version == 0 || a.ReleaseSource == r.Source {
				if r.Pending != "" {
					notes = append(notes, a.Name+": "+r.Guidance())
				}
				continue
			}
			if r.Pending != "" {
				refusals = append(refusals, a.Name+": keep the same image source. "+r.Guidance())
			} else if a.RecoveryPin != r.Pin() {
				pin := "Image=" + r.Pin()
				if recovery.ValidLocalSource(r.Source) {
					pin += " and Pull=never"
				}
				refusals = append(refusals, fmt.Sprintf("%s: retained managed release for %s. To change source or leave the policy, set %s. Remove AutoUpdate and [updates], apply, then run hive release retire --app %s.", a.Name, r.Source, pin, a.Name))
			} else if recovery.ValidLocalSource(r.Source) {
				notes = append(notes, fmt.Sprintf("%s: the pinned image ID must remain in this zone. Pull=never keeps startup local.", a.Name))
			} else {
				notes = append(notes, fmt.Sprintf("%s: replacing the managed unit requires the exact pin in the local store. Apply pulls it by digest if missing. Preview does not contact the registry.", a.Name))
			}
		}
	}
	return refusals, notes
}

// A zone's UID can be reused. Prune its records after the zone is
// stopped and before deleting that account. Never recurse or follow a link.
func pruneReleases(dir string, owner, group int, name string) error {
	return eachRelease(dir, owner, name, true, func(d int, file, _ string) error {
		var st unix.Stat_t
		if err := unix.Fstatat(d, file, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			return err
		}
		if int(st.Uid) != owner || st.Mode&unix.S_IFMT != unix.S_IFREG || (int(st.Gid) != group && !strings.HasPrefix(file, ".")) {
			return fmt.Errorf("unexpected recovery file owner or type for zone %s", name)
		}
		return unix.Unlinkat(d, file, 0)
	})
}

func eachRelease(dir string, owner int, name string, prune bool, visit func(int, string, string) error) error {
	if !zone.ValidName(name) {
		return errors.New("invalid zone for recovery")
	}
	d, err := releaseDirectory(dir, owner)
	if errors.Is(err, unix.ENOENT) {
		return nil
	}
	if err != nil {
		return err
	}
	f := os.NewFile(uintptr(d), dir)
	defer f.Close()
	files, err := f.Readdirnames(-1)
	if err != nil {
		return err
	}
	for _, file := range files {
		base := strings.TrimSuffix(file, ".retired")
		if strings.HasPrefix(file, ".") && strings.HasSuffix(file, ".next") {
			base = strings.TrimSuffix(file[1:], ".next")
		}
		rest, ok := strings.CutPrefix(base, name+".")
		app, jsonFile := strings.CutSuffix(rest, ".json")
		if !ok || !jsonFile || !zone.ValidName(app) {
			continue
		}
		if err := visit(d, file, app); err != nil {
			return err
		}
	}
	if prune {
		return unix.Fsync(d)
	}
	return nil
}

// Tags belong to the zone, not to an app name. Include removed apps
// and the latest retirement so renaming cannot bypass a stale cache.
func releaseSources(dir string, owner, group int, z *plan.Zone) (map[string]bool, error) {
	sources := map[string]bool{}
	err := eachRelease(dir, owner, z.Name, false, func(d int, file, app string) error {
		if strings.HasPrefix(file, ".") { // unpublished
			return nil
		}
		k := recovery.Key{Zone: z.Name, UID: z.UID, App: app}
		r, _, err := readReleaseAt(d, owner, group, k, file)
		if err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		sources[r.Source] = true
		return nil
	})
	return sources, err
}

func installedContainer(file *plan.File) ([]byte, error) {
	info, err := (state.Real{}).Stat(file.Path)
	if err != nil || info.Kind == state.Absent {
		return nil, err
	}
	if info.Kind != state.File || info.UID != 0 || info.Mode&0022 != 0 {
		return nil, fmt.Errorf("unsafe installed unit %s", file.Path)
	}
	return os.ReadFile(file.Path)
}

// A cached upstream tag can still select a rejected image after retirement.
// Require the explicit pull step only on a transition back to that tag.
func checkNativeReturn(z *plan.Zone) error {
	sources, readErr := releaseSources(recovery.Directory, 0, z.UID, z)
	if len(sources) == 0 && readErr == nil {
		return nil
	}
	for _, a := range z.Apps {
		ref, refresh := config.NativeImage(a.Container.Content)
		// A damaged archive of unknown origin should not prevent a pin,
		// refresh or unrelated edit to an existing native application.
		if refresh || !recovery.ValidSource(ref) || recovery.ValidLocalSource(ref) || readErr == nil && !sources[ref] {
			continue
		}
		old, err := installedContainer(&a.Container)
		if err != nil {
			return err
		}
		installed, staged := config.NativeImage(old)
		if installed != ref {
			if readErr != nil {
				return fmt.Errorf("%s: cannot check the history of %s. Apply it first with Pull=always and no AutoUpdate or repair the recovery records: %w", a.Name, ref, readErr)
			}
			return fmt.Errorf("%s: the cached image for %s may have been rolled back. First apply this tag with Pull=always and no AutoUpdate, then verify the fixed digest. See hive help rollout", a.Name, ref)
		}
		if staged {
			// A crash can install the file without starting the new unit.
			c := recovery.Controller{
				Key: recovery.Key{Zone: z.Name, UID: z.UID, App: a.Name, Source: ref},
				Run: func(args ...string) (string, error) { return inZone(z, short, args...) },
			}
			if !c.RefreshRunning() {
				return fmt.Errorf("%s: the refresh is installed but the running image does not confirm it. Keep Pull=always without AutoUpdate. Preview hive apply --app %[1]s --refresh --dry-run before retrying and verify the fixed digest", a.Name)
			}
		}
	}
	return nil
}

// Only real installation takes a baseline. Preflight cannot run a health
// command, create an image tag or publish metadata.
func (m Real) prepareRelease(z *plan.Zone, file *plan.File) error {
	if z == nil {
		return nil
	}
	for i := range z.Apps {
		a := &z.Apps[i]
		if &a.Container != file {
			continue
		}
		if a.RecoveryPin != "" {
			c := recovery.Controller{
				Key:      recovery.Key{Zone: z.Name, UID: z.UID, App: a.Name},
				Store:    ReleaseStore{},
				PinImage: a.RecoveryPin,
				Run:      func(args ...string) (string, error) { return inZone(z, short, args...) },
			}
			if err := c.PreparePin(); err != nil {
				return fmt.Errorf("%s: %w", a.Name, err)
			}
			return nil
		}
		if a.ReleaseSource == "" {
			continue
		}
		old, err := installedContainer(file)
		if err != nil || old == nil {
			return err
		}
		// Rewriting an already managed file must preserve its record.
		if bytes.Contains(old, []byte("\nExecCondition=/usr/local/bin/hive select-release "+z.Name+" "+a.Name+" ")) {
			return nil
		}
		if err := m.releaseController(z, a).Adopt(true); err != nil {
			return fmt.Errorf("%s cannot adopt its running image: %w", a.Name, err)
		}
		return nil
	}
	return nil
}

func (m Real) releaseController(z *plan.Zone, a *plan.App) recovery.Controller {
	return recovery.Controller{
		Key:        recovery.Key{Zone: z.Name, UID: z.UID, App: a.Name, Source: a.ReleaseSource},
		Policy:     a.Policy,
		Store:      ReleaseStore{},
		LocalStore: localImages{ctx: context.Background(), owner: z.LocalOwnerUID, uid: z.UID, initial: m.initial[a.ReleaseSource]},
		Run:        func(args ...string) (string, error) { return inZone(z, long, args...) },
	}
}

// Start through the release controller only for the first installation.
// All ordinary restarts select the verified image in ExecCondition.
func (m Real) startUnit(z *plan.Zone, unit, verb string) error {
	for i := range z.Apps {
		a := &z.Apps[i]
		if a.Unit != unit || a.ReleaseSource == "" {
			continue
		}
		c := m.releaseController(z, a)
		r, err := c.Store.Read(c.Key)
		if err != nil {
			return err
		}
		if r.Pending != "" {
			return errors.New(r.Guidance())
		}
		if r.Version == 0 {
			if recovery.ValidLocalSource(a.ReleaseSource) && m.initial[a.ReleaseSource] == "" {
				return fmt.Errorf("%s: no local image was selected before applying. Preview the installation again", a.Name)
			}
			// A previous apply can have written the first Quadlet and
			// stopped before daemon-reload. Avoid recording a trial or
			// pulling an image until systemd can actually start the unit.
			state, err := inZone(z, short, "systemctl", "--user", "show", "--property=LoadState", "--value", unit)
			if err != nil || strings.TrimSpace(state) != "loaded" {
				return fmt.Errorf("%s: systemd has not confirmed the installed unit. Review hive apply --app %[1]s --refresh --dry-run before retrying with --refresh", a.Name)
			}
			if m.Installing != nil {
				defer m.Installing(z.UID, a.Name)()
			}
			answer := c.Operate("install")
			if !answer.OK {
				return fmt.Errorf("%s first installation: %s", a.Name, answer.Error)
			}
			return nil
		}
		if _, err := inZone(z, long, "systemctl", "--user", verb, unit); err != nil {
			return err
		}
		return c.Adopt(false)
	}
	_, err := inZone(z, long, "systemctl", "--user", verb, unit)
	return err
}
