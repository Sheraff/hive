// Package backup plans, prepares and verifies application exports. A plan
// classifies every piece of storage that Hive knows about, so that an
// external backup tool (Restic, ReaR, ...) can capture the original files
// while Hive only runs the owner's export scripts. Nothing here restores.
package backup

import (
	"bytes"
	"encoding/json"

	"github.com/Sheraff/hive/internal/config"
)

// The policy classes of a [backup] or [retained] line.
const (
	// PolicyFiles: the external backup system captures the original path.
	PolicyFiles = config.BackupFiles
	// PolicyScript: an export (backup.sh) covers this data.
	PolicyScript = config.BackupScript
	// PolicyDisposable: intentionally left out of backups.
	PolicyDisposable = config.BackupDisposable
	// PolicyRuntime is derived, never written: the Hive service socket
	// directory holds nothing to back up.
	PolicyRuntime = "runtime"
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
	ConfigRevision string   `json:"configRevision,omitempty"`
	Apps           []App    `json:"apps"`
	Mounts         []Mount  `json:"mounts"`
	Jobs           []Job    `json:"jobs"`
	Problems       []string `json:"problems"`
}

// App records the identity a restore needs to rebuild the same app, and
// that a recheck compares to detect a replaced container.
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
	// PinnedDigest is the digest of a declared registry pin
	// (Image=registry.example/repo[:tag]@sha256:...), validated from the
	// declaration alone. It is never an image ID.
	PinnedDigest string `json:"pinnedDigest,omitempty"`
	// ImageArchiveRequired is false only when the running image is proven
	// to be an immutable registry reference: a settled managed registry
	// release (Image's repository at ReleaseDigest), or a declared pin
	// running from its repository at PinnedDigest (Podman drops the tag).
	// Otherwise a restore needs a separate archive of the image ImageID
	// names. Neither case says the registry still serves the image.
	ImageArchiveRequired bool   `json:"imageArchiveRequired"`
	ContainerID          string `json:"containerId,omitempty"`
	StartedAt            int64  `json:"startedAt,omitempty"`
	State                string `json:"state,omitempty"`
	// User and Group are the container's user as its .container file
	// declares it: UID:GID for an app with shared folders, else User= and
	// Group= as written. Empty when the file leaves it to the image, or
	// when Hive cannot tell (PodmanArgs=).
	User  string `json:"user,omitempty"`
	Group string `json:"group,omitempty"`
	// Secrets are names only, never values.
	Secrets []string `json:"secrets,omitempty"`
	Network string   `json:"network,omitempty"`
	// Job is "zone" for a coordinated zone export, "app" for its own
	// export, empty when no script data belongs to the app.
	Job string `json:"job,omitempty"`
}

// UnmarshalJSON reads an App strictly, as manifests are read, and treats
// a missing imageArchiveRequired as true: absence never proves an image
// can be fetched again.
func (a *App) UnmarshalJSON(data []byte) error {
	type plain App
	v := plain{ImageArchiveRequired: true}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return err
	}
	*a = App(v)
	return nil
}

// Mount is one declared mount, or a retained volume (App empty). Path is
// the host source; View the generated Hive view, never a source of data.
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
	// Live is the observed comparison: matching, missing, retained, ...
	Live string `json:"live,omitempty"`
	// SharedWith lists other zone/app users of the same data.
	SharedWith []string `json:"sharedWith,omitempty"`
}

// Job is one export script run. App empty means the coordinated zone job.
type Job struct {
	Zone          string   `json:"zone"`
	App           string   `json:"app,omitempty"`
	Apps          []string `json:"apps"`
	Keys          []string `json:"keys"` // app:key of each script mount covered
	Prepare       []byte   `json:"-"`
	Verify        []byte   `json:"-"`
	PrepareSHA256 string   `json:"prepareSHA256"`
	VerifySHA256  string   `json:"verifySHA256,omitempty"`
}

// SameInputs reports whether two plans were built from the same inputs:
// config and script digests, selected containers, release identities,
// mounts, jobs and problems. Plans hold no volatile fields.
func (p Plan) SameInputs(other Plan) bool {
	a, errA := json.Marshal(p)
	b, errB := json.Marshal(other)
	if errA != nil || errB != nil || !bytes.Equal(a, b) || len(p.Jobs) != len(other.Jobs) {
		return false
	}
	for i := range p.Jobs {
		if !bytes.Equal(p.Jobs[i].Prepare, other.Jobs[i].Prepare) || !bytes.Equal(p.Jobs[i].Verify, other.Jobs[i].Verify) {
			return false
		}
	}
	return true
}
