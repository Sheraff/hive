package backup

import (
	"context"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/recovery"
)

// Manifest binds the recovery plan and release choices to a single
// generation. schema2.go defines its JSON form, not the tags of these types.
type Manifest struct {
	Schema       int
	Generation   string
	Created      time.Time
	Hive         buildinfo.Info
	ConfigSHA256 string
	Plan         Plan
	Releases     []recovery.Record
	Artifacts    []Artifact
}

// Artifact is a single archive. ID is either the store ID or ImageKey(imageID).
type Artifact struct {
	ID     string            `json:"id"`
	Path   string            `json:"path"`
	Size   int64             `json:"size"`
	SHA256 string            `json:"sha256"`
	Tree   *portable.Summary `json:"tree,omitempty"`
}

// ImageKey distinguishes a full image ID from a store ID.
func ImageKey(id string) string { return "image/" + id }

// Receipt is supplied by the external recovery system after it authenticates
// the selected point and restores its external inputs. schema2.go defines
// its JSON form.
type Receipt struct {
	Schema         int
	Generation     string
	ManifestSHA256 string
	External       []string
}

// Sink writes each requested artifact through the owner. For an original
// shared folder produce is nil and the owner performs the copy locally.
type Sink func(id string, produce func(io.Writer) error) error

// Source supplies an artifact on demand. A nil consume asks the owner to
// restore an original shared folder locally.
type Source func(id string, consume func(io.Reader) error) error

type CaptureRequest struct {
	Plan      Plan  `json:"plan"`
	AllowStop bool  `json:"allowStop"`
	Available int64 `json:"available"`
	// SharedBytes is a time estimate input only. These owner-side copies
	// have already been deducted from Available.
	SharedBytes map[string]int64 `json:"sharedBytes,omitempty"`
}

type CaptureReport struct {
	Releases  []recovery.Record `json:"releases"`
	Restarted []App             `json:"restarted"`
	Timings   *Timings          `json:"timings,omitempty"`
}

// CaptureReply is the final document on the wire. On failure it carries
// the observations already made, never a set of usable release records.
// Only the service's explanation crosses the socket. An owner's local
// write error, and any path in it, stays with the owner's command.
type CaptureReply struct {
	CaptureReport
	Failure *Failure `json:"failure,omitempty"`
	Message string   `json:"message,omitempty"`
}

type RestoreRequest struct {
	Manifest Manifest `json:"manifest"`
	Receipt  Receipt  `json:"receipt"`
	DryRun   bool     `json:"dryRun"`
}

type RecoveryResult struct {
	Phase          string   `json:"phase"`
	Generation     string   `json:"generation"`
	ManifestSHA256 string   `json:"manifestSHA256"`
	Stores         []string `json:"stores"`
	Apps           []string `json:"apps"`
	Mounts         []string `json:"mounts,omitempty"`
}

type Remote interface {
	Capture(context.Context, CaptureRequest, Sink) (CaptureReport, error)
	Restore(context.Context, RestoreRequest, Source) (RecoveryResult, error)
	ReleaseRecovery(ctx context.Context, dryRun bool) (RecoveryResult, error)
}

// AfterCapture allows only the observed new instances of the interrupted apps.
func AfterCapture(p Plan, report CaptureReport) (Plan, error) {
	want := make(map[string]bool)
	for _, z := range p.Stops {
		for _, name := range z.Apps {
			want[z.Zone+"/"+name] = true
		}
	}
	p.Apps = slices.Clone(p.Apps)
	for _, a := range report.Restarted {
		k := a.Zone + "/" + a.Name
		if !want[k] || a.ContainerID == "" || a.StartedAt <= 0 || a.State != "running" {
			return Plan{}, fmt.Errorf("unexpected or incomplete restart of %s", k)
		}
		for i, old := range p.Apps {
			if old.Name == a.Name && old.Zone == a.Zone && old.ImageID == a.ImageID && old.ContainerID != a.ContainerID && old.StartedAt <= a.StartedAt {
				p.Apps[i].ContainerID = a.ContainerID
				p.Apps[i].StartedAt = a.StartedAt
				delete(want, k)
				break
			}
		}
	}
	if len(want) != 0 {
		return Plan{}, fmt.Errorf("missing verified replacement for %d interrupted app(s)", len(want))
	}
	return p, nil
}
