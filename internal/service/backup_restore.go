package service

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// A restore brings one full generation into a held, fresh recovery target,
// and a release then starts it as an ordinary apply does.
//
// The hold (execute.RecoveryHold) is set by "hive setup --recovery" on a
// machine without zones, and only this file moves it on: held, then
// importing before the first account or store is made, then ready once
// every store and image is in place and checked, then releasing just before
// the first app can start. A restore that fails or
// is cut off, by its caller or a reboot, leaves it importing: the target
// is partial, and no restore begins on it again. Nothing ever retries an
// import over what an earlier one left.
//
// The apps are held back by what is not on the machine: the zones are
// made with their accounts, settings, user managers and views, and no
// Quadlet file of any app (diff.CompareHeld, execute.Held). A user manager
// that starts, at boot too, finds no unit of an app. Only the release
// installs them, with "hive apply" itself, after it has checked the
// configuration and the data again.
//
// Everything a restore relies on comes from the installed configuration
// and the machine. The manifest names stores and images; it is taken only
// once it says exactly what the configuration says, and no path, command
// or name of a machine object is ever taken from it.

// The phases of the hold, as execute.RecoveryHold keeps them, and the
// phase a release reports: the hold is gone.
const (
	phaseHeld      = "held"
	phaseImporting = "importing"
	phaseReady     = "ready"
	phaseReleasing = "releasing"
	phaseReleased  = "released"
)

// restoreOps is what a restore and a release ask of the zones' Podman.
// The service's own are given by Server.restoreOps; tests give others.
type restoreOps struct {
	space         func(*recoveryTarget) error
	starts        func(context.Context, *plan.Zone, []backup.App) error
	checkVolume   func(ctx context.Context, uid int, name string, imported, nonempty bool) error
	loadImage     func(ctx context.Context, uid int, id string, src io.Reader) error
	loadVolume    func(ctx context.Context, uid int, name string, src io.Reader) error
	restoreImages func(ctx context.Context, desired *plan.Desired, m backup.Manifest) error
	// volumes lists the named volumes of the zone uid.
	volumes func(ctx context.Context, uid int) (map[string]bool, error)
	// apps is every app of a zone as "hive status" shows it now.
	apps func(ctx context.Context, z *plan.Zone) map[string]look.App
}

func (s *Server) restoreOps() restoreOps {
	return restoreOps{
		space: func(t *recoveryTarget) error {
			return backup.CheckZoneSpace(plan.HomesDir, t.stores, t.artifacts, t.images)
		},
		starts:        s.checkStarts,
		checkVolume:   s.checkVolume,
		loadImage:     s.loadImage,
		loadVolume:    s.loadVolume,
		restoreImages: s.restoreImages,
		volumes:       s.zoneVolumeNames,
		apps: func(ctx context.Context, z *plan.Zone) map[string]look.App {
			return s.appsOf(ctx, &looker{s: s, unmeasured: true}, z)
		},
	}
}

// restore answers a restore request of the owner (backup_transport.go).
// With req.DryRun it only reads: the hold, the configuration and the
// machine, and says what it would restore or why it would not.
func (s *Server) restore(ctx context.Context, req backup.RestoreRequest, src backup.Source) (backup.RecoveryResult, error) {
	return s.restoreWith(ctx, req, src, s.restoreOps())
}

// releaseRecovery ends a ready hold: it mounts the views that a boot left
// out, starts every app with an ordinary apply, checks that each runs,
// healthy, from the image it ran at the backup, and only then lifts the
// hold.
func (s *Server) releaseRecovery(ctx context.Context) (backup.RecoveryResult, error) {
	return s.releaseWith(ctx, false, s.restoreOps())
}

// previewRecovery checks what a release would start from and lists the
// views it would mount. It only reads, and the phase it answers is the one
// the hold is in.
func (s *Server) previewRecovery(ctx context.Context) (backup.RecoveryResult, error) {
	return s.releaseWith(ctx, true, s.restoreOps())
}

// recovering runs f as a change of the setup: alone, as "hive apply" is
// (change), and with the users of the machine read again each time.
func (s *Server) recovering(ctx context.Context, f func() error) error {
	going, idle, ok := s.gate.change()
	if !ok {
		return &problem{http.StatusConflict, busy}
	}
	s.known.changing()
	defer func() {
		s.known.changed()
		s.gate.changed()
	}()
	if len(going) > 0 {
		select {
		case <-idle:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return f()
}

// refused is a refusal that changed nothing, with every reason.
func refused(intro string, reasons []string) error {
	return &problem{http.StatusConflict, intro + "\n  - " + strings.Join(reasons, "\n  - ")}
}

// holdWords says why a hold in phase is not one that a restore or release
// works from.
func holdWords(phase, want string) string {
	switch phase {
	case "":
		return "This machine is not held for a recovery. A restore needs a fresh machine set up with hive setup --recovery."
	case phaseHeld:
		return "Nothing is restored yet. Restore a generation first: hive backup restore."
	case phaseImporting:
		return "An earlier restore did not finish, and the machine holds part of a generation. A restore never continues or repeats an import: set up a fresh machine and restore again."
	case phaseReady:
		if want == phaseHeld {
			return "A generation is restored already. Start it with hive recovery release."
		}
	case phaseReleasing:
		return "A generation is restored already, and its release began. Finish it with hive recovery release."
	}
	return fmt.Sprintf("The recovery hold is %q.", phase)
}

func (s *Server) restoreWith(ctx context.Context, req backup.RestoreRequest, src backup.Source, ops restoreOps) (backup.RecoveryResult, error) {
	var result backup.RecoveryResult
	err := s.recovering(ctx, func() error {
		st, err := s.Hold.State()
		if err != nil {
			s.Log.Printf("restore: the recovery hold cannot be read: %v", err)
			return &problem{http.StatusConflict, "The recovery hold cannot be read. Nothing was changed."}
		}
		if st.Phase != phaseHeld {
			return &problem{http.StatusConflict, holdWords(st.Phase, phaseHeld) + " Nothing was changed."}
		}
		t, err := s.recoveryTarget(req.Manifest)
		if err != nil {
			return err
		}
		result = t.result(phaseHeld)
		if err := t.checkReceipt(req.Receipt); err != nil {
			return err
		}
		if err := s.restorePreflight(t, ops); err != nil {
			return err
		}
		if req.DryRun {
			return nil
		}
		if src == nil {
			return &problem{http.StatusBadRequest, "A restore needs its source of artifacts."}
		}
		// From here on whatever happens leaves the hold importing.
		if err := s.Hold.Importing(); err != nil {
			s.Log.Printf("restore: the hold cannot record the import: %v", err)
			return &problem{http.StatusInternalServerError, "The recovery hold cannot record the import. Nothing was changed."}
		}
		s.Log.Printf("restore: importing generation %s (manifest %s)", t.manifest.Generation, t.sum)
		if err := s.importGeneration(ctx, t, src, ops); err != nil {
			s.Log.Printf("restore: generation %s failed, and the machine stays held with a partial import: %v", t.manifest.Generation, err)
			return fmt.Errorf("the restore of %s failed, and this machine now holds part of it. It stays held: no app starts. Set up a fresh machine to restore again. %w", t.manifest.Generation, err)
		}
		if err := s.Hold.Ready(t.manifest, t.sum); err != nil {
			s.Log.Printf("restore: the hold cannot record the finished import: %v", err)
			return errors.New("every store and image is restored, but the recovery hold cannot record it. It stays held")
		}
		s.Log.Printf("restore: generation %s is ready for its release", t.manifest.Generation)
		result.Phase = phaseReady
		return nil
	})
	return result, err
}

// recoveryTarget is a generation as the installed configuration has it.
type recoveryTarget struct {
	manifest backup.Manifest
	sum      string
	mach     *machine
	stores   []backup.Store // from the installed configuration
	// zones are the zones of the configuration, by name.
	zones map[string]*plan.Zone
	// artifacts by ID, and the zones that need each image, by image ID.
	artifacts map[string]backup.Artifact
	images    map[string][]string
	owner     plan.Owner
}

func (t *recoveryTarget) result(phase string) backup.RecoveryResult {
	r := backup.RecoveryResult{Phase: phase, Generation: t.manifest.Generation, ManifestSHA256: t.sum, Stores: []string{}, Apps: []string{}}
	for _, st := range t.stores {
		r.Stores = append(r.Stores, st.ID)
	}
	for _, a := range t.manifest.Plan.Apps {
		r.Apps = append(r.Apps, a.Zone+"/"+a.Name)
	}
	slices.Sort(r.Apps)
	return r
}

// recoveryTarget checks a manifest on its own and against the installed
// configuration: the same configuration digest, exactly the stores that
// this configuration has and the same apps. It reads the configuration
// and the users of the machine, and changes nothing.
func (s *Server) recoveryTarget(m backup.Manifest) (*recoveryTarget, error) {
	if err := backup.ValidateManifest(m); err != nil {
		return nil, &problem{http.StatusBadRequest, "The manifest is not a valid generation: " + err.Error()}
	}
	sum, err := backup.ManifestSum(m)
	if err != nil {
		return nil, &problem{http.StatusBadRequest, "The manifest cannot be checked."}
	}
	if m.Plan.Scope != (backup.Scope{}) {
		return nil, &problem{http.StatusBadRequest, "Only a generation of the whole host is restored. This one has a scope."}
	}
	mach, err := s.load()
	if err != nil {
		return nil, err
	}
	t := &recoveryTarget{manifest: m, sum: sum, mach: mach, zones: map[string]*plan.Zone{},
		artifacts: map[string]backup.Artifact{}, images: map[string][]string{}, owner: mach.desired.Sharing.Owner}
	for i := range mach.desired.Zones {
		z := &mach.desired.Zones[i]
		t.zones[z.Name] = z
	}
	var reasons []string
	if digest := mach.cfg.BackupDigest(); digest != m.ConfigSHA256 {
		reasons = append(reasons, fmt.Sprintf("The installed configuration in %s is not the one of this generation (digest %s, not %s). Restore the configuration of the generation first.", mach.folder, brief(digest), brief(m.ConfigSHA256)))
	}
	declared, _ := look.InspectStorage(mach.folder, mach.desired, "", "")
	stores, err := backup.ConfigStores(mach.cfg, declared)
	if err != nil {
		reasons = append(reasons, "The installed configuration does not classify its storage as a restore needs it: "+err.Error())
	} else {
		reasons = append(reasons, sameStores(stores, m.Plan.Stores)...)
		t.stores = stores
	}
	reasons = append(reasons, t.sameApps()...)
	if _, err := imageLaunches(mach.desired, m); err != nil {
		reasons = append(reasons, err.Error())
	}
	for _, r := range m.Releases {
		if z := t.zones[r.Zone]; z == nil || !slices.ContainsFunc(z.Apps, func(a plan.App) bool { return a.Name == r.App }) {
			reasons = append(reasons, fmt.Sprintf("The release record of %s/%s names no app of the installed configuration.", r.Zone, r.App))
		}
	}
	if len(reasons) > 0 {
		return nil, refused("This generation does not match the installed configuration. Nothing was changed:", reasons)
	}
	for _, a := range m.Artifacts {
		t.artifacts[a.ID] = a
	}
	need := func(image, zone string) {
		if !slices.Contains(t.images[image], zone) {
			t.images[image] = append(t.images[image], zone)
			slices.Sort(t.images[image])
		}
	}
	for _, a := range m.Plan.Apps {
		need(a.ImageID, a.Zone)
	}
	for _, r := range m.Releases {
		for _, image := range []string{r.Current, r.Previous} {
			if image != "" {
				need(image, r.Zone)
			}
		}
	}
	return t, nil
}

// sameStores compares the stores of the configuration with those of a
// generation, field by field.
func sameStores(config, generation []backup.Store) []string {
	var reasons []string
	have := map[string]backup.Store{}
	for _, st := range config {
		have[st.ID] = st
	}
	seen := map[string]bool{}
	for _, st := range generation {
		seen[st.ID] = true
		mine, ok := have[st.ID]
		switch {
		case !ok:
			reasons = append(reasons, fmt.Sprintf("Store %s of the generation is not in the installed configuration.", st.ID))
		case mine != st:
			reasons = append(reasons, fmt.Sprintf("Store %s is declared differently in the installed configuration.", st.ID))
		}
	}
	for _, st := range config {
		if !seen[st.ID] {
			reasons = append(reasons, fmt.Sprintf("Store %s of the installed configuration is not in the generation.", st.ID))
		}
	}
	return reasons
}

// sameApps compares the apps of the configuration with those of the
// generation.
func (t *recoveryTarget) sameApps() []string {
	var reasons []string
	want := map[string]bool{}
	for _, z := range t.mach.desired.Zones {
		for _, a := range z.Apps {
			want[z.Name+"/"+a.Name] = true
		}
	}
	for _, a := range t.manifest.Plan.Apps {
		key := a.Zone + "/" + a.Name
		if !want[key] {
			reasons = append(reasons, fmt.Sprintf("App %s of the generation is not in the installed configuration.", key))
		}
		delete(want, key)
	}
	for _, key := range slices.Sorted(maps.Keys(want)) {
		reasons = append(reasons, fmt.Sprintf("App %s of the installed configuration is not in the generation.", key))
	}
	return reasons
}

func (t *recoveryTarget) checkReceipt(r backup.Receipt) error {
	if err := backup.ValidateReceipt(t.manifest, t.sum, r); err != nil {
		return &problem{http.StatusBadRequest, "The receipt does not confirm this generation: " + err.Error() + ". Nothing was changed."}
	}
	return nil
}

// restorePreflight checks, reading only, that the machine is a fresh
// target and has every input the generation does not carry: the folders
// the external system restored, the folders of disposable data, room for
// each cold shared folder, and what an apply of the held zones refuses
// (secrets, logins, shared folders that are not the owner's).
func (s *Server) restorePreflight(t *recoveryTarget, ops restoreOps) error {
	reasons, err := s.freshTarget(t)
	if err != nil {
		return err
	}
	pending := map[string]state.Info{}
	for _, st := range t.stores {
		reason, absent, err := s.hostInput(st)
		if err != nil {
			return err
		}
		if reason != "" {
			reasons = append(reasons, reason)
		}
		if absent {
			// The owner makes it just before the views are mounted.
			pending[st.Path] = state.Info{Kind: state.Dir, Mode: 0o700, UID: t.owner.UID, GID: t.owner.GID}
		}
	}
	result, err := diff.CompareHeld(t.mach.desired, projected{Reader: s.State, dirs: pending})
	if err != nil {
		s.Log.Printf("restore: the machine cannot be read: %v", err)
		return &problem{http.StatusInternalServerError, "The machine cannot be read. Nothing was changed."}
	}
	reasons = append(reasons, result.Refusals...)
	if len(reasons) == 0 {
		if err := ops.space(t); err != nil {
			reasons = append(reasons, err.Error())
		}
	}
	if len(reasons) > 0 {
		return refused("This machine cannot receive the generation. Nothing was changed:", reasons)
	}
	return nil
}

// freshTarget reports what makes the machine other than a fresh target: a
// zone account that the configuration does not have as it is, a zone's
// home, an installed Quadlet folder of a zone or a view of a shared folder.
//
// The system backup of a machine may bring back the accounts of its zones,
// without their homes, units and views: such an account is taken when it
// is exactly the zone's user of the configuration. What its user manager
// would run is refused by the held comparison.
func (s *Server) freshTarget(t *recoveryTarget) ([]string, error) {
	var reasons []string
	users, err := s.State.Users()
	if err != nil {
		return nil, err
	}
	for _, u := range users {
		name, ok := u.ZoneName()
		if !ok && !strings.HasPrefix(u.Name, zone.UserPrefix) {
			continue
		}
		if z := t.zones[name]; ok && z != nil && z.User == u.Name && z.UID == u.UID {
			continue
		}
		reasons = append(reasons, fmt.Sprintf("The account %s (ID %d) is not a zone of the installed configuration as it has it. A restore makes its zones on a machine without others.", u.Name, u.UID))
	}
	homes, err := s.State.ReadDir(plan.HomesDir)
	if err != nil {
		return nil, err
	}
	if len(homes) > 0 {
		reasons = append(reasons, fmt.Sprintf("%s holds %d zone homes already. A restore only creates zones.", plan.HomesDir, len(homes)))
	}
	quadlets, err := s.State.ReadDir(plan.QuadletsDir)
	if err != nil {
		return nil, err
	}
	for _, name := range quadlets {
		if uid, ok := zoneUID(name); ok {
			reasons = append(reasons, fmt.Sprintf("Quadlet files of the zone user %d are installed already. A restore starts without any app unit.", uid))
		}
	}
	views, err := s.State.ReadDir(plan.FoldersDir)
	if err != nil {
		return nil, err
	}
	if len(views) > 0 {
		reasons = append(reasons, fmt.Sprintf("%s holds views of shared folders already. A restore makes them.", plan.FoldersDir))
	}
	return reasons, nil
}

// zoneUID reads the name of a zone's Quadlet folder: its user's ID.
func zoneUID(name string) (int, bool) {
	uid, err := strconv.Atoi(name)
	return uid, err == nil && zone.IsUID(uid)
}

// brief is the start of an image ID or digest, for a message.
func brief(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// hostInput checks the host path of one store, from the configuration:
// an external input must have been restored, a disposable folder must be
// there to start empty, and a cold shared folder, which the owner imports,
// must be absent or an empty folder. absent says that the owner will make
// it. A missing input is never taken for an empty one.
func (s *Server) hostInput(st backup.Store) (reason string, absent bool, err error) {
	if st.Kind != backup.StoreShared && st.Kind != backup.StoreBind {
		return "", false, nil
	}
	info, err := s.State.Stat(st.Path)
	if err != nil {
		return "", false, err
	}
	fits := info.Kind == state.Dir || st.Kind == backup.StoreBind && info.Kind == state.File
	switch {
	case st.External && info.Kind == state.Absent:
		return fmt.Sprintf("The external input %s is missing at %s. The receipt says it was restored: a missing input is not an empty one.", st.ID, st.Path), false, nil
	case st.External && !fits:
		return fmt.Sprintf("The external input %s at %s is not a folder.", st.ID, st.Path), false, nil
	case st.External:
		return "", false, nil
	case st.Policy == backup.PolicyDisposable && info.Kind == state.Absent:
		return fmt.Sprintf("%s is disposable and starts empty, but %s is missing. Create it empty first.", st.ID, st.Path), false, nil
	case st.Policy == backup.PolicyDisposable && !fits:
		return fmt.Sprintf("%s is disposable, and %s is not a folder.", st.ID, st.Path), false, nil
	case st.Policy == backup.PolicyDisposable && info.Kind == state.File:
		if info.Size != 0 {
			return fmt.Sprintf("%s is disposable. Provide an empty file at %s.", st.ID, st.Path), false, nil
		}
		return "", false, nil
	case st.Policy != backup.PolicyDisposable && st.Kind != backup.StoreShared:
		return fmt.Sprintf("%s has no way to be restored.", st.ID), false, nil
	case info.Kind == state.Absent:
		return "", true, nil
	case info.Kind != state.Dir:
		return fmt.Sprintf("%s is restored into %s, which is not a folder.", st.ID, st.Path), false, nil
	}
	names, err := s.State.ReadDir(st.Path)
	if err != nil {
		return "", false, err
	}
	if len(names) > 0 {
		return fmt.Sprintf("%s is restored into %s, which is not empty. A restore never writes into existing data.", st.ID, st.Path), false, nil
	}
	return "", false, nil
}

// projected is the machine as it will be once the owner has made the cold
// shared folders that are absent now: a dry run of the held zones then
// refuses what it would refuse after that.
type projected struct {
	state.Reader
	dirs map[string]state.Info
}

func (p projected) Stat(path string) (state.Info, error) {
	info, err := p.Reader.Stat(path)
	if err == nil && info.Kind == state.Absent {
		if dir, ok := p.dirs[path]; ok {
			return dir, nil
		}
	}
	return info, err
}

// importGeneration makes the held zones and fills them. The order is the
// one in which each step can be checked: the owner's cold folders, which
// the views show; the zones and views, which no app uses yet; the zones'
// volumes, new and empty; the images; and the release records.
func (s *Server) importGeneration(ctx context.Context, t *recoveryTarget, src backup.Source, ops restoreOps) error {
	stores := slices.Clone(t.stores)
	slices.SortFunc(stores, func(a, b backup.Store) int { return cmp.Compare(a.ID, b.ID) })
	for _, st := range stores {
		if st.Kind != backup.StoreShared || st.Policy != backup.PolicyCold {
			continue
		}
		if err := src(st.ID, nil); err != nil {
			return fmt.Errorf("the owner did not restore %s: %w", st.ID, err)
		}
		if err := s.ownerFolderRestored(t, st); err != nil {
			return err
		}
	}
	desired, err := s.holdZones(ctx, t)
	if err != nil {
		return err
	}
	for _, z := range desired.Zones {
		names, err := ops.volumes(ctx, z.UID)
		if err != nil {
			return fmt.Errorf("the volumes of zone %s cannot be listed: %w", z.Name, err)
		}
		if len(names) > 0 {
			return fmt.Errorf("zone %s has volumes already; a restore fills new volumes only", z.Name)
		}
	}
	uid := func(name string) int { return zoneOf(desired, name).UID }
	for _, st := range stores {
		if st.Kind != backup.StoreVolume {
			continue
		}
		if st.Policy == backup.PolicyDisposable {
			if err := ops.loadVolume(ctx, uid(st.Zone), st.Name, nil); err != nil {
				return fmt.Errorf("the empty volume %s cannot be created: %w", st.ID, err)
			}
			continue
		}
		a, ok := t.artifacts[st.ID]
		if !ok {
			return fmt.Errorf("the generation has no artifact for %s", st.ID)
		}
		load := func(r io.Reader) error { return ops.loadVolume(ctx, uid(st.Zone), st.Name, r) }
		if err := fetch(src, a, load); err != nil {
			return fmt.Errorf("%s was not restored: %w", st.ID, err)
		}
	}
	for _, image := range slices.Sorted(maps.Keys(t.images)) {
		a, ok := t.artifacts[backup.ImageKey(image)]
		if !ok {
			return fmt.Errorf("the generation has no archive of image %s", brief(image))
		}
		var loads []func(io.Reader) error
		for _, name := range t.images[image] {
			loads = append(loads, func(r io.Reader) error { return ops.loadImage(ctx, uid(name), image, r) })
		}
		if err := fetch(src, a, loads...); err != nil {
			return fmt.Errorf("image %s was not restored: %w", brief(image), err)
		}
	}
	if err := ops.restoreImages(ctx, desired, t.manifest); err != nil {
		return fmt.Errorf("the release records cannot be restored: %w", err)
	}
	return s.checkRestored(ctx, t, desired, ops)
}

func zoneOf(d *plan.Desired, name string) *plan.Zone {
	for i := range d.Zones {
		if d.Zones[i].Name == name {
			return &d.Zones[i]
		}
	}
	return nil
}

// ownerFolderRestored checks, on the machine, what the owner says it did:
// the folder is there, the owner's, and not empty when the generation's
// folder was not.
func (s *Server) ownerFolderRestored(t *recoveryTarget, st backup.Store) error {
	info, err := s.State.Stat(st.Path)
	if err != nil {
		return err
	}
	if info.Kind != state.Dir || info.UID != t.owner.UID {
		return fmt.Errorf("after its restore, %s is not a folder of %s", st.Path, t.owner.Name)
	}
	if a, ok := t.artifacts[st.ID]; ok && a.Tree != nil && a.Tree.Entries > 1 {
		names, err := s.State.ReadDir(st.Path)
		if err != nil {
			return err
		}
		if len(names) == 0 {
			return fmt.Errorf("after its restore, %s is empty, and the generation's folder was not", st.Path)
		}
	}
	return nil
}

// holdZones makes the zones of the configuration without their apps, and
// returns the configuration as it now is on the machine: the same zones,
// with their users.
func (s *Server) holdZones(ctx context.Context, t *recoveryTarget) (*plan.Desired, error) {
	result, err := diff.CompareHeld(t.mach.desired, s.State)
	if err != nil {
		return nil, fmt.Errorf("the machine cannot be read: %w", err)
	}
	if len(result.Refusals) > 0 {
		return nil, fmt.Errorf("the zones cannot be made: %s", strings.Join(result.Refusals, " "))
	}
	env := s.host(ctx, &stream{stdout: io.Discard, stderr: io.Discard})
	var failed []string
	outcome := execute.RunHeld(result.Changes, env.Machine, s.State, func(c diff.Change, err error) {
		failed = append(failed, c.String())
		s.Log.Printf("restore: %s: %v", c, err)
	})
	if len(failed) > 0 || len(outcome.NotMade) > 0 {
		return nil, fmt.Errorf("the zones were not made: %s", strings.Join(failed, "; "))
	}
	mach, err := s.load()
	if err != nil {
		return nil, err
	}
	if mach.cfg.BackupDigest() != t.manifest.ConfigSHA256 {
		return nil, errors.New("the installed configuration changed during the restore")
	}
	for _, z := range mach.desired.Zones {
		before := t.zones[z.Name]
		if before == nil || before.UID != z.UID || !mach.created[z.Name] {
			return nil, fmt.Errorf("zone %s was not made with user ID %d", z.Name, z.UID)
		}
	}
	if err := s.heldAsPlanned(mach.desired); err != nil {
		return nil, err
	}
	return mach.desired, nil
}

// heldAsPlanned checks, on the machine, that the zones are held as they
// must be: nothing left to change for them, no app unit installed or
// running, and each view showing the folder that the configuration names.
func (s *Server) heldAsPlanned(d *plan.Desired) error {
	after, err := diff.CompareHeld(d, s.State)
	if err != nil {
		return fmt.Errorf("the machine cannot be read: %w", err)
	}
	if len(after.Refusals) > 0 {
		return fmt.Errorf("the held zones are refused: %s", strings.Join(after.Refusals, " "))
	}
	if len(after.Changes) > 0 {
		return fmt.Errorf("the held zones still differ from the configuration: %s", after.Changes[0])
	}
	for _, f := range d.Folders() {
		problem, err := diff.ViewProblem(s.State, f)
		if err != nil {
			return fmt.Errorf("the view %s cannot be read: %w", f.View, err)
		}
		if problem != "" {
			return fmt.Errorf("the view %s of %s: %s", f.View, f.Path, problem)
		}
	}
	return nil
}

// checkRestored is the last look before the hold is ready: the zones are
// still held as planned, every volume of the generation is there, and the
// machine's own tools take the files that the release will install.
func (s *Server) checkRestored(ctx context.Context, t *recoveryTarget, d *plan.Desired, ops restoreOps) error {
	if err := s.heldAsPlanned(d); err != nil {
		return err
	}
	if err := checkVolumes(ctx, t, d, ops); err != nil {
		return err
	}
	verdict, err := s.host(ctx, &stream{stdout: io.Discard, stderr: io.Discard}).Machine.Check(d, execute.Options{NoDNSCheck: true, Preview: true})
	if err != nil {
		s.Log.Printf("restore: the files of the release cannot be checked: %v", err)
		return errors.New("the files that the release installs cannot be checked")
	}
	if len(verdict.Refusals) > 0 {
		return fmt.Errorf("the release would be refused: %s", strings.Join(verdict.Refusals, " "))
	}
	return nil
}

// checkVolumes checks that every volume of the generation is in its zone.
func checkVolumes(ctx context.Context, t *recoveryTarget, d *plan.Desired, ops restoreOps) error {
	listed := map[string]map[string]bool{}
	for _, st := range t.stores {
		if st.Kind != backup.StoreVolume {
			continue
		}
		z := zoneOf(d, st.Zone)
		if z == nil {
			return fmt.Errorf("no zone %s for %s", st.Zone, st.ID)
		}
		if listed[z.Name] == nil {
			names, err := ops.volumes(ctx, z.UID)
			if err != nil {
				return fmt.Errorf("the volumes of zone %s cannot be listed: %w", z.Name, err)
			}
			listed[z.Name] = names
		}
		if !listed[z.Name][st.Name] {
			return fmt.Errorf("volume %s is missing", st.ID)
		}
		// Podman's list alone may still name a missing data directory.
		// Never attach a fresh empty directory in place of restored data.
		tree := t.artifacts[st.ID].Tree
		if err := ops.checkVolume(ctx, z.UID, st.Name, st.Policy != backup.PolicyDisposable, tree != nil && tree.Entries > 1); err != nil {
			return fmt.Errorf("cannot confirm the data of %s: %w", st.ID, err)
		}
	}
	return nil
}

// fetch asks src for one artifact and gives it to every load at once, as
// the service reads it, checked against the size and checksum that the
// manifest records. A load sees an error, never the end of the archive,
// when its bytes are not those: it fails before it keeps them. Each
// artifact is asked for once: the owner never supplies one twice.
func fetch(src backup.Source, a backup.Artifact, loads ...func(io.Reader) error) error {
	if len(loads) == 0 {
		return errors.New("nothing to load it into")
	}
	return src(a.ID, func(r io.Reader) error {
		v := &verifying{r: r, h: sha256.New(), size: a.Size, sum: a.SHA256}
		if err := fanOut(v, loads); err != nil {
			return err
		}
		// What every load left unread is still read and checked.
		if _, err := io.Copy(io.Discard, v); err != nil {
			return err
		}
		if !v.whole() {
			return errors.New("the archive was not read to its end")
		}
		return nil
	})
}

var (
	errLonger   = errors.New("the archive is longer than the manifest records")
	errShorter  = errors.New("the archive is shorter than the manifest records")
	errMismatch = errors.New("the archive's checksum is not the one the manifest records")
)

// verifying reads exactly size bytes whose SHA-256 is sum, then the end.
type verifying struct {
	r    io.Reader
	h    hash.Hash
	n    int64
	size int64
	sum  string
	err  error
}

func (v *verifying) Read(p []byte) (int, error) {
	if v.err != nil {
		return 0, v.err
	}
	if v.n == v.size {
		var one [1]byte
		n, err := io.ReadFull(v.r, one[:])
		switch {
		case n > 0:
			v.err = errLonger
		case !errors.Is(err, io.EOF):
			v.err = err
		case hex.EncodeToString(v.h.Sum(nil)) != v.sum:
			v.err = errMismatch
		default:
			v.err = io.EOF
		}
		return 0, v.err
	}
	if left := v.size - v.n; int64(len(p)) > left {
		p = p[:left]
	}
	n, err := v.r.Read(p)
	v.h.Write(p[:n])
	v.n += int64(n)
	switch {
	case errors.Is(err, io.EOF) && v.n < v.size:
		v.err = errShorter
		return n, v.err
	case errors.Is(err, io.EOF):
		// The next read checks the end and the checksum.
		return n, nil
	case err != nil:
		v.err = err
	}
	return n, err
}

// whole says that the archive was read to its end and is the one recorded.
func (v *verifying) whole() bool { return v.err == io.EOF }

// errLoaded closes the pipe of a load that ended without an error.
var errLoaded = errors.New("the load ended")

// fanOut gives r to every load at once, each through a pipe of its own.
// What a load leaves unread is read for it, so that the others go on. The
// first error ends them all.
func fanOut(r io.Reader, loads []func(io.Reader) error) error {
	if len(loads) == 1 {
		return loads[0](r)
	}
	pipes := make([]*io.PipeWriter, len(loads))
	writers := make([]io.Writer, len(loads))
	errs := make([]error, len(loads))
	var wg sync.WaitGroup
	for i, load := range loads {
		pr, pw := io.Pipe()
		pipes[i], writers[i] = pw, pw
		wg.Go(func() {
			err := load(pr)
			if err == nil {
				_, err = io.Copy(io.Discard, pr)
			}
			errs[i] = err
			pr.CloseWithError(cmp.Or(err, errLoaded))
		})
	}
	_, err := io.Copy(io.MultiWriter(writers...), r)
	for _, pw := range pipes {
		pw.CloseWithError(err)
	}
	wg.Wait()
	if err != nil {
		return err
	}
	return errors.Join(errs...)
}

// zoneVolumeNames lists the named volumes of a zone, with a fixed command
// that is given nothing of a caller.
func (s *Server) zoneVolumeNames(ctx context.Context, uid int) (map[string]bool, error) {
	out, _, code, err := s.askFor(ctx, 30*time.Second, uid, true, "/usr/bin/podman", "volume", "ls", "--format", "{{.Name}}")
	if err != nil || code != 0 {
		return nil, errors.New("Podman did not list the zone's volumes")
	}
	names := map[string]bool{}
	for row := range strings.Lines(out) {
		if name := strings.TrimSpace(row); name != "" {
			names[name] = true
		}
	}
	return names, nil
}

// releaseWith is a release, or with dryRun the checks of one. A release that
// fails before any app could start leaves the hold ready, with the views it
// mounted; one that fails later leaves it releasing. Both can be run again.
func (s *Server) releaseWith(ctx context.Context, dryRun bool, ops restoreOps) (backup.RecoveryResult, error) {
	var result backup.RecoveryResult
	err := s.recovering(ctx, func() error {
		st, err := s.Hold.State()
		if err != nil {
			s.Log.Printf("release: the recovery hold cannot be read: %v", err)
			return &problem{http.StatusConflict, "The recovery hold cannot be read. Nothing was started."}
		}
		result.Phase = st.Phase
		if st.Phase != phaseReady && st.Phase != phaseReleasing {
			return &problem{http.StatusConflict, holdWords(st.Phase, phaseReady) + " Nothing was started."}
		}
		// The hold has checked its manifest and sum; they are checked
		// again against the configuration as it is installed now.
		t, err := s.recoveryTarget(st.Manifest)
		if err != nil {
			return err
		}
		if t.sum != st.ManifestSHA256 {
			return &problem{http.StatusConflict, "The recovery hold names another manifest than the one it holds. Nothing was started."}
		}
		result = t.result(st.Phase)
		views, err := s.releasePreflight(ctx, t, st.Phase, ops)
		if err != nil {
			return err
		}
		if dryRun {
			result.Mounts = viewNames(views)
			return nil
		}
		if err := s.mountViews(ctx, t, st.Phase, views, ops); err != nil {
			return err
		}
		result.Mounts = viewNames(views)
		if st.Phase == phaseReady {
			// Until here no app could start. A configuration that changed
			// since it was checked is found while the hold still says so.
			if mach, err := s.load(); err != nil || mach.cfg.BackupDigest() != t.manifest.ConfigSHA256 {
				return errors.New("the installed configuration changed before the apps could start. Nothing was started. Restore the configuration of this generation and retry hive recovery release")
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := s.Hold.Releasing(t.manifest, t.sum); err != nil {
				s.Log.Printf("release: the hold cannot record the release: %v", err)
				return errors.New("the recovery hold cannot record the release. Nothing was started")
			}
			result.Phase = phaseReleasing
		}
		s.Log.Printf("release: starting generation %s", t.manifest.Generation)
		if err := s.startReleased(ctx, t.manifest.ConfigSHA256); err != nil {
			return err
		}
		// Apply checked its own input. Also catch edits made while the
		// applications were starting, before lifting the hold.
		if mach, err := s.load(); err != nil || mach.cfg.BackupDigest() != t.manifest.ConfigSHA256 {
			return errors.New("the installed configuration changed during the release. The machine stays held: restore the configuration of the generation, then run hive recovery release again")
		}
		if err := s.verifyReleased(ctx, t, ops); err != nil {
			s.Log.Printf("release: generation %s does not run as it was backed up: %v", t.manifest.Generation, err)
			return fmt.Errorf("the apps were started, but %w. The machine stays held: no automatic update runs. Check hive status, then run hive recovery release again", err)
		}
		if err := s.Hold.Clear(); err != nil {
			s.Log.Printf("release: the hold cannot be lifted: %v", err)
			return errors.New("every app runs as it was backed up, but the recovery hold cannot be lifted")
		}
		s.Log.Printf("release: generation %s runs, and the hold is lifted", t.manifest.Generation)
		result.Phase = phaseReleased
		return nil
	})
	return result, err
}

// viewNames names the views of changes that mount them, as app/folder.
func viewNames(views []diff.Change) []string {
	var names []string
	for _, c := range views {
		names = append(names, c.Folder.App+"/"+c.Folder.Name)
	}
	return names
}

// mountViews mounts the views that the preflight found missing, by starting
// the units that are installed (execute.RunHeld). systemd reads its units
// again first, so that it holds the files that were checked. Then the whole
// preflight runs again: what it checked may have changed meanwhile, and no
// app starts until every view is there.
func (s *Server) mountViews(ctx context.Context, t *recoveryTarget, phase string, views []diff.Change, ops restoreOps) error {
	if len(views) == 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	s.Log.Printf("release: mounting %s", strings.Join(viewNames(views), ", "))
	env := s.host(ctx, &stream{stdout: io.Discard, stderr: io.Discard})
	reload := diff.Change{Kind: diff.ReloadSystemd, Scope: diff.Zones, Text: "make systemd read its units again"}
	var failed []string
	outcome := execute.RunHeld(slices.Concat([]diff.Change{reload}, views), env.Machine, s.State, func(c diff.Change, err error) {
		failed = append(failed, c.String())
		s.Log.Printf("release: %s: %v", c, err)
	})
	if len(failed) > 0 || len(outcome.NotMade) > 0 {
		return fmt.Errorf("the views were not all mounted, and this attempt started no app: %s. The machine stays held. Run hive recovery release --dry-run, then retry hive recovery release", strings.Join(failed, "; "))
	}
	left, err := s.releasePreflight(ctx, t, phase, ops)
	if err != nil {
		return err
	}
	if len(left) > 0 {
		return fmt.Errorf("these views were mounted and are gone again: %s. This attempt started no app, and the machine stays held", strings.Join(viewNames(left), ", "))
	}
	return nil
}

// releasePreflight checks, reading only, what the release starts from:
// every zone with its user, every volume of the generation and every input
// on the host. It returns the views that are missing and may be mounted.
// A release that failed earlier (phaseReleasing) may have installed apps
// already; an ordinary apply then goes on from there.
func (s *Server) releasePreflight(ctx context.Context, t *recoveryTarget, phase string, ops restoreOps) ([]diff.Change, error) {
	var reasons []string
	for _, z := range t.mach.desired.Zones {
		if !t.mach.created[z.Name] {
			reasons = append(reasons, fmt.Sprintf("Zone %s has no user.", z.Name))
		}
	}
	if len(reasons) == 0 {
		if err := checkVolumes(ctx, t, t.mach.desired, ops); err != nil {
			reasons = append(reasons, err.Error())
		}
		for i := range t.mach.desired.Zones {
			if err := ops.starts(ctx, &t.mach.desired.Zones[i], t.manifest.Plan.Apps); err != nil {
				reasons = append(reasons, err.Error())
			}
		}
	}
	for _, st := range t.stores {
		if st.Kind != backup.StoreShared && st.Kind != backup.StoreBind {
			continue
		}
		info, err := s.State.Stat(st.Path)
		if err != nil {
			return nil, err
		}
		if info.Kind != state.Dir && !(st.Kind == backup.StoreBind && info.Kind == state.File) {
			reasons = append(reasons, fmt.Sprintf("%s is missing at %s.", st.ID, st.Path))
		} else if st.Kind == backup.StoreShared && st.Policy == backup.PolicyCold {
			if err := s.ownerFolderRestored(t, st); err != nil {
				reasons = append(reasons, err.Error())
			}
		}
	}
	views, problems, err := diff.ReleaseViews(t.mach.desired, s.State, phase == phaseReleasing)
	if err != nil {
		return nil, err
	}
	reasons = append(reasons, problems...)
	if len(reasons) == 0 {
		reasons = idleViews(ctx, t.mach.desired, views, ops)
	}
	if len(reasons) > 0 {
		intro := "The restored generation is not all there. Nothing was started:"
		if phase == phaseReleasing {
			intro = "The restored generation is not all there. This attempt started nothing, and apps of an earlier one may run:"
		}
		return nil, refused(intro, reasons)
	}
	return views, nil
}

// idleViews says why a missing view may not be mounted: its app has a
// container that runs, which keeps the folder it was started with, whatever
// is mounted now.
func idleViews(ctx context.Context, d *plan.Desired, views []diff.Change, ops restoreOps) []string {
	var reasons []string
	seen := map[string]map[string]look.App{}
	for _, c := range views {
		f := c.Folder
		if seen[f.Zone] == nil {
			seen[f.Zone] = ops.apps(ctx, zoneOf(d, f.Zone))
		}
		if app, ok := seen[f.Zone][f.App]; !ok || !idle(app) {
			reasons = append(reasons, fmt.Sprintf("The view %s of %s is not mounted, and %s/%s is not known to be stopped (%s). Stop the app first.",
				f.View, f.Path, f.Zone, f.App, cmp.Or(app.State, look.Unknown)))
		}
	}
	return reasons
}

// idle reports whether an app is known to have nothing running.
func idle(a look.App) bool {
	switch a.State {
	case look.Stopped, look.Failed, look.Missing:
		return a.Container == nil || slices.Contains([]string{"configured", "created", "exited", "stopped"}, a.Container.State)
	}
	return false
}

// startReleased starts the apps with an ordinary apply of the whole
// configuration. Its host checks wait for "hive check": the machine stays
// isolated until its owner lets traffic in.
func (s *Server) startReleased(ctx context.Context, configSHA256 string) error {
	var out, log bytes.Buffer
	env := s.host(ctx, &stream{stdout: &out, stderr: &log})
	env.Checks = nil
	code := reconcile.Apply(env, reconcile.Request{JSON: true, NoDNSCheck: true, RecoveryConfigSHA256: configSHA256})
	if code == 0 {
		return nil
	}
	var summary struct {
		Code     string `json:"code"`
		Outcome  string `json:"outcome"`
		Error    string `json:"error"`
		Failures []struct {
			Zone string `json:"zone"`
			App  string `json:"app"`
		} `json:"failures"`
	}
	words := "the apply that starts the apps did not finish"
	if json.Unmarshal(out.Bytes(), &summary) == nil {
		if summary.Code == "config_changed" {
			return errors.New("the installed configuration changed before the apps could start. Restore the configuration of this generation and retry hive recovery release")
		}
		words += " (" + summary.Outcome + ")"
		var apps []string
		for _, f := range summary.Failures {
			if f.App != "" {
				apps = append(apps, f.Zone+"/"+f.App)
			}
		}
		if len(apps) > 0 {
			words += ": " + strings.Join(apps, ", ")
		}
	}
	s.Log.Printf("release: %s", words)
	return fmt.Errorf("%s. The machine stays held: no automatic update runs. Check hive status and hive apply --all --dry-run, then run hive recovery release again", words)
}

// verifyReleased waits for every app to run, healthy, from the image it
// ran when the generation was made. An app that is starting gets the time
// systemd gives a unit to start.
func (s *Server) verifyReleased(ctx context.Context, t *recoveryTarget, ops restoreOps) error {
	wait, step := s.startWait, s.startStep
	if wait == 0 {
		wait, step = startWait, startStep
	}
	deadline := s.Now().Add(wait)
	images := map[string]string{}
	for _, a := range t.manifest.Plan.Apps {
		images[a.Zone+"/"+a.Name] = a.ImageID
	}
	for {
		var waiting, wrong []string
		for _, z := range t.mach.desired.Zones {
			apps := ops.apps(ctx, &z)
			for _, a := range z.Apps {
				key := z.Name + "/" + a.Name
				now, ok := apps[a.Name]
				switch {
				case !ok:
					waiting = append(waiting, key+" is not seen")
				case now.State == look.Starting || now.State == look.Restarting || now.Health == "starting":
					waiting = append(waiting, key+" is starting")
				case now.Health != "" && now.Health != "healthy":
					wrong = append(wrong, fmt.Sprintf("%s is %s", key, now.Health))
				case !now.Up():
					wrong = append(wrong, fmt.Sprintf("%s is %s", key, cmp.Or(now.State, "not running")))
				case now.ImageID != images[key]:
					wrong = append(wrong, fmt.Sprintf("%s runs image %s, not %s", key, brief(now.ImageID), brief(images[key])))
				case !now.Ready():
					waiting = append(waiting, key+" is not confirmed ready")
				}
			}
		}
		switch {
		case len(wrong) > 0:
			return errors.New(strings.Join(append(wrong, waiting...), ", "))
		case len(waiting) == 0:
			return nil
		case !s.Now().Before(deadline):
			return errors.New(strings.Join(waiting, ", "))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(step):
		}
	}
}
