// Package recovery selects a verified image for each managed application.
// Podman stores and runs the images. Systemd supervises the application.
package recovery

import (
	"errors"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

type Policy string

const (
	Automatic Policy = "automatic"
	Manual    Policy = "manual"
)

func (p Policy) Valid() bool { return p == Automatic || p == Manual }

const Directory = "/var/lib/hive/recovery"

// Key comes from the approved app declaration, never from Podman.
type Key struct {
	Zone   string `json:"zone"`
	App    string `json:"app"`
	UID    int    `json:"uid"`
	Source string `json:"source"`
}

const Local = "localhost/hive-recovery/"

// PinLabel marks a container created by the native ID pin. Podman can
// report a cached boot alias for its image name, even when run by ID.
const PinLabel = "io.hive.local-pin"

func (k Key) Tag(slot string) string { return Local + k.App + ":" + slot }

var (
	attempt = regexp.MustCompile(`^[0-9a-f]{32}$`)
	source  = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(:[0-9]{1,5})?(/[a-z0-9]+([._-]+[a-z0-9]+)*)+:[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$`)
	id      = regexp.MustCompile(`^[0-9a-f]{64}$`)
	digest  = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

func ValidDigest(value string) bool { return digest.MatchString(value) }

func ValidImageID(value string) bool { return id.MatchString(value) }

// ValidLocalSource accepts one explicit owner tag. A port, including
// localhost:5000, names a real registry. Hive's own tags are reserved.
func ValidLocalSource(image string) bool {
	return strings.HasPrefix(image, "localhost/") && len(image) <= 512 &&
		!strings.HasPrefix(image, Local) && !strings.HasPrefix(image, "localhost/hive-recovery:") &&
		source.MatchString(image)
}

func ValidSource(image string) bool {
	host, _, _ := strings.Cut(image, "/")
	return ValidLocalSource(image) || (strings.ContainsAny(host, ".:") && len(image) <= 512 && source.MatchString(image))
}

func (k Key) Named() bool {
	return zone.ValidName(k.Zone) && zone.ValidName(k.App) && zone.IsUID(k.UID)
}

func (k Key) Valid() bool { return k.Named() && ValidSource(k.Source) }

// Only an owner can promote builds from the owner's rootless store.
func (k Key) ValidPolicy(p Policy) bool {
	return p.Valid() && (p == Manual || !ValidLocalSource(k.Source))
}

// Image pairs the saved digest with the local Podman ID. An explicitly
// adopted index pin can use the enclosing index digest. The ID also
// catches a rejected build republished under a different index.
type Image struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

func (i Image) valid() bool { return id.MatchString(i.ID) && ValidDigest(i.Digest) }

// Current stays the last verified boot target throughout a promotion.
// Pending may start only under an active lease on this record.
type Record struct {
	Key
	Version        int     `json:"version"`
	Current        string  `json:"current"`
	CurrentDigest  string  `json:"currentDigest"`
	Previous       string  `json:"previous,omitempty"`
	PreviousDigest string  `json:"previousDigest,omitempty"`
	Held           bool    `json:"held"`
	Rejected       []Image `json:"rejected,omitempty"`
	Pending        string  `json:"pending,omitempty"`
	Attempt        string  `json:"attempt,omitempty"`
	RollingBack    bool    `json:"rollingBack,omitempty"`
}

func (r Record) Equal(other Record) bool { return reflect.DeepEqual(r, other) }

func (r Record) current() Image  { return Image{r.Current, r.CurrentDigest} }
func (r Record) previous() Image { return Image{r.Previous, r.PreviousDigest} }

// RestoreTarget survives another interruption during recovery itself.
// An interrupted rollback must never restore the image the owner rejected.
func (r Record) RestoreTarget() Image {
	if r.RollingBack {
		return r.previous()
	}
	return r.current()
}

func (r Record) LastRejectedDigest() string {
	if len(r.Rejected) == 0 {
		return ""
	}
	return r.Rejected[len(r.Rejected)-1].Digest
}

func (r Record) Rejects(img Image) bool {
	return slices.ContainsFunc(r.Rejected, func(i Image) bool { return i.ID == img.ID || i.Digest == img.Digest })
}

// The most recent rejection is the default retry target. Copy before
// changing a record so a failed write cannot change an earlier snapshot.
func (r *Record) exclude(img Image) {
	r.accept(img)
	r.Rejected = append(r.Rejected, img)
}

func (r *Record) accept(img Image) {
	r.Rejected = slices.DeleteFunc(slices.Clone(r.Rejected), func(i Image) bool { return i.ID == img.ID || i.Digest == img.Digest })
	if len(r.Rejected) == 0 {
		r.Rejected = nil
	}
}

// Pin is the reviewed, immutable way to leave managed mode.
func (r Record) Pin() string {
	if !r.current().valid() || !r.Key.Valid() {
		return ""
	}
	if ValidLocalSource(r.Source) {
		return r.Current
	}
	return r.Source[:strings.LastIndex(r.Source, ":")] + "@" + r.CurrentDigest
}

func (r Record) Check(k Key) error {
	invalid := errors.New("invalid or mismatched recovery record. Check the source, zone and local images before restarting")
	if !k.Valid() || k != r.Key || r.Version != 1 {
		return invalid
	}
	if r.Current == "" {
		if r.CurrentDigest != "" || r.Pending == "" || r.Previous != "" {
			return invalid
		}
	} else if !r.current().valid() {
		return invalid
	}
	if r.previous() != (Image{}) && (!r.previous().valid() || r.Previous == r.Current) {
		return invalid
	}
	ids, digests := map[string]bool{}, map[string]bool{}
	for _, i := range r.Rejected {
		if !i.valid() || ids[i.ID] || digests[i.Digest] {
			return invalid
		}
		ids[i.ID], digests[i.Digest] = true, true
	}
	if r.RollingBack {
		if r.Pending == "" || r.Previous == "" || !r.Rejects(r.current()) || r.Rejects(r.previous()) {
			return invalid
		}
	} else if r.Rejects(r.current()) {
		return invalid
	}
	if r.Pending == "" {
		if r.Attempt != "" {
			return invalid
		}
	} else if !r.Held || !id.MatchString(r.Pending) || !attempt.MatchString(r.Attempt) ||
		(r.Pending != r.RestoreTarget().ID && !ids[r.Pending]) {
		return invalid
	}
	return nil
}

// Store publishes each record atomically. Begin returns a lease ending
// when closed or when the service dies. Only a trial may use a lease.
// A missing record is reported as the zero value and no error.
type Store interface {
	Read(Key) (Record, error)
	Save(Record) error
	Begin(Record) (io.Closer, error)
	Retire(Record) error
}

// Result is an owner-only report. Outcomes, unlike image IDs, can also
// be returned separately to a restricted updater.
type Result struct {
	InProgress bool `json:"inProgress,omitempty"`
	Record
	Policy          Policy `json:"policy,omitempty"`
	AttemptedDigest string `json:"attemptedDigest,omitempty"`
	Pinned          bool   `json:"pinned,omitempty"`
	PinImage        string `json:"pin,omitempty"`
	OK              bool   `json:"ok"`
	Outcome         string `json:"outcome"`
	Error           string `json:"error,omitempty"`
}

const (
	Skipped   = "manual"
	Current   = "up_to_date"
	Promoted  = "updated"
	Restored  = "rolled_back"
	Held      = "held"
	Rejected  = "rejected"
	Recovered = "recovered"
	Failed    = "failed"
	Resumed   = "resumed"
	Reverted  = "reverted"
	Status    = "status"
	Retired   = "retired"
)
