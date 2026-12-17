// Package backup plans, prepares and verifies application backups. A plan
// classifies every piece of storage that Hive knows about into stores: cold
// stores that Hive copies while their zone is stopped, named volumes that
// Hive archives while their app runs, host paths that an external backup
// tool (Restic, ReaR, ...) captures at their original place, and stores
// that start empty on restore. Hive runs no owner scripts.
package backup

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/Sheraff/hive/internal/config"
)

// The policy classes of a store.
const (
	// PolicyCold: Hive copies the store while every active app of its zone
	// is stopped. The default for a named volume without a [backup] line;
	// a shared folder must say it.
	PolicyCold = config.BackupCold
	// PolicyFiles: a named volume is archived while its app runs; a shared
	// folder or bind mount is captured at its original host path by the
	// external backup system. Never for a live database.
	PolicyFiles = config.BackupFiles
	// PolicyDisposable: intentionally left out, recreated empty.
	PolicyDisposable = config.BackupDisposable
	// PolicyRuntime is derived, never written: the Hive service socket
	// directory holds nothing to back up and is no store.
	PolicyRuntime = "runtime"
)

// The kinds of a store, as its ID spells them.
const (
	StoreVolume = "volume" // a named volume of a zone
	StoreShared = "shared" // a shared folder of the machine's owner
	StoreBind   = "bind"   // a plain bind mount of a host path
)

// Scope selects what a plan covers. Both empty means the whole host.
type Scope struct {
	App  string `json:"app,omitempty"`
	Zone string `json:"zone,omitempty"`
}

// Plan is a deterministic description of what a backup would cover. It
// holds no timestamps or volatile statistics, so two plans of the same
// inputs are equal (SameInputs). Problems block preparation; the rest stays
// filled in so that a refused plan still shows what restore needs.
type Plan struct {
	Scope        Scope  `json:"scope"`
	ConfigSHA256 string `json:"configSHA256"`
	// ConfigRevision is the configuration's Git revision, when the CLI
	// knows it. Informational: ConfigSHA256 is authoritative.
	ConfigRevision string  `json:"configRevision,omitempty"`
	Apps           []App   `json:"apps"`
	Mounts         []Mount `json:"mounts"`
	// Stores lists each distinct data store once, sorted by ID: what a
	// capture copies or a restore recreates. Runtime mounts have none.
	Stores []Store `json:"stores"`
	// Stops lists, by zone, the active apps that a capture of cold stores
	// stops together and starts again.
	Stops    []Stop   `json:"stops"`
	Problems []string `json:"problems"`
	// Failure names the app or zone whose observed state blocks the plan,
	// when Problems has such a reason. It adds no refusal of its own, is
	// never serialized, and takes no part in SameInputs or SHA256.
	Failure *Failure `json:"-"`
}

// PhasePlan is the phase of every failure found before any export.
const PhasePlan = "plan"

// The codes of a Failure found while planning. The first three say what
// was observed; CodeObservationFailed says that the state could not be
// read, so another look may settle it.
const (
	CodeAppUnhealthy      = "app_unhealthy"
	CodeAppStarting       = "app_starting"
	CodeAppNotRunning     = "app_not_running"
	CodeObservationFailed = "observation_failed"
	// CodePlanChanged: the plan is not the one the caller reviewed.
	CodePlanChanged = "plan_changed"
)

// Inconclusive reports whether the plan is blocked by a state that could
// not be read, with no app observed to be down. Reading every input again
// once may then give a plan. Any other refusal is a fact: retrying it only
// hides it.
func (p Plan) Inconclusive() bool {
	return p.Failure != nil && p.Failure.Code == CodeObservationFailed
}

// App records the identity a restore needs to rebuild the same app, and
// that a recheck compares to detect a replaced container. Every running
// image is archived, whatever its source.
type App struct {
	Zone     string `json:"zone"`
	Name     string `json:"name"`
	ZoneUser string `json:"zoneUser,omitempty"`
	ZoneUID  int    `json:"zoneUid,omitempty"`
	// Image is the Image= line as declared; RunningImage and ImageID what
	// the container was started from.
	Image        string `json:"image,omitempty"`
	RunningImage string `json:"runningImage,omitempty"`
	ImageID      string `json:"imageId,omitempty"`
	Version      string `json:"version,omitempty"`
	// ReleaseDigest is the verified digest of the release record. For a
	// managed registry release it is the registry digest of Image's
	// repository; for a local build (LocalImage) it is not fetchable.
	ReleaseDigest string `json:"releaseDigest,omitempty"`
	LocalImage    bool   `json:"localImage,omitempty"`
	// PreviousImageID names the second image that a release promises
	// for rollback. The owner can check the stream against the plan
	// before the service sends back the full release records.
	PreviousImageID string `json:"previousImageId,omitempty"`
	// PinnedDigest is the digest of a declared registry pin
	// (Image=registry.example/repo[:tag]@sha256:...), validated from the
	// declaration alone. It is never an image ID.
	PinnedDigest string `json:"pinnedDigest,omitempty"`
	ContainerID  string `json:"containerId,omitempty"`
	StartedAt    int64  `json:"startedAt,omitempty"`
	State        string `json:"state,omitempty"`
	// User and Group are the container's user as its .container file
	// declares it: UID:GID for an app with shared folders, else User= and
	// Group= as written. Empty when the file leaves it to the image, or
	// when Hive cannot tell (PodmanArgs=).
	User  string `json:"user,omitempty"`
	Group string `json:"group,omitempty"`
	// Secrets are names only, never values.
	Secrets []string `json:"secrets,omitempty"`
	Network string   `json:"network,omitempty"`
}

// UnmarshalJSON reads an App strictly, as manifests are read.
func (a *App) UnmarshalJSON(data []byte) error {
	type plain App
	var v plain
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	*a = App(v)
	return nil
}

// Mount is one declared mount, or a retained volume (App empty). Path
// identifies a host source only. Named volumes have no path. View names
// a generated Hive view, never a source of data.
type Mount struct {
	Zone   string `json:"zone"`
	App    string `json:"app,omitempty"`
	Kind   string `json:"kind"`
	Key    string `json:"key,omitempty"` // the [backup] key, when one applies
	Name   string `json:"name,omitempty"`
	Path   string `json:"path,omitempty"`
	Target string `json:"target,omitempty"`
	View   string `json:"view,omitempty"`
	Access string `json:"access"`
	// Chown marks a named volume mounted with :U, verified against live
	// references.
	Chown  bool   `json:"chown,omitempty"`
	Policy string `json:"policy,omitempty"`
	// Store is the ID of the store this mount uses; empty for a runtime
	// mount, or one that could not be classified.
	Store string `json:"store,omitempty"`
	// Live is the observed comparison: matching, missing, retained, ...
	Live string `json:"live,omitempty"`
	// SharedWith lists other zone/app users of the same data.
	SharedWith []string `json:"sharedWith,omitempty"`
}

// Store is one distinct piece of data, however many mounts use it.
//
// ID is a stable logical key: "ZONE/volume/NAME" for a named volume,
// "ZONE/shared/NAME" for a shared folder (its name under [folders]) and
// "ZONE/bind/APP/TARGET" for a bind mount (TARGET without its leading
// slash). When several apps use one host path, the smallest of their keys
// names it. Path is set only for an original host path (shared, bind);
// External only for a files policy there: the external backup captures
// that path, and Hive does not copy it.
type Store struct {
	ID       string `json:"id"`
	Zone     string `json:"zone"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Path     string `json:"path,omitempty"`
	Policy   string `json:"policy"`
	External bool   `json:"external,omitempty"`
}

// Stop is a zone whose active apps a capture stops together, by name.
type Stop struct {
	Zone string   `json:"zone"`
	Apps []string `json:"apps"`
}

// SameInputs reports whether two plans were built from the same inputs:
// config digest, selected containers, release identities, mounts, stores,
// stops and problems. Plans hold no volatile fields.
func (p Plan) SameInputs(other Plan) bool {
	a, errA := json.Marshal(p)
	b, errB := json.Marshal(other)
	return errA == nil && errB == nil && bytes.Equal(a, b)
}

// SHA256 identifies what an approval of the plan covers, in lowercase hex:
// everything that SameInputs compares, except ConfigRevision, which only
// names a commit (ConfigSHA256 covers the content). An absent list counts
// as an empty one. A plan with problems cannot be approved and has no
// digest: "".
func (p Plan) SHA256() string {
	if len(p.Problems) > 0 || p.Failure != nil {
		return ""
	}
	stops := make([]Stop, len(p.Stops))
	for i, s := range p.Stops {
		stops[i] = Stop{Zone: s.Zone, Apps: list(s.Apps)}
	}
	data, err := json.Marshal(struct {
		Kind         string  `json:"kind"`
		Scope        Scope   `json:"scope"`
		ConfigSHA256 string  `json:"configSHA256"`
		Apps         []App   `json:"apps"`
		Mounts       []Mount `json:"mounts"`
		Stores       []Store `json:"stores"`
		Stops        []Stop  `json:"stops"`
	}{"hive-backup-plan-1", p.Scope, p.ConfigSHA256, list(p.Apps), list(p.Mounts), list(p.Stores), stops})
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func list[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
