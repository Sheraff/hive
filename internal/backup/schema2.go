package backup

import (
	"encoding/json"
	"time"

	"github.com/Sheraff/hive/internal/buildinfo"
	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/recovery"
)

// The schema2 types are the stored form of a schema 2 manifest and
// receipt. Existing backups are checked against the exact bytes these
// types encode to, so their fields, order, names and omitempty never
// change. The rest of Hive uses Manifest, Receipt and the types they
// hold, which can change.
//
// A type with the fields of its stored form converts directly: a change
// to one of them then fails to compile here, until its conversion says
// what schema 2 keeps. The other types are converted field by field.

type schema2Manifest struct {
	Schema       int               `json:"schema"`
	Generation   string            `json:"generation"`
	Created      time.Time         `json:"created"`
	Hive         schema2Hive       `json:"hive"`
	ConfigSHA256 string            `json:"configSHA256"`
	Plan         schema2Plan       `json:"plan"`
	Releases     []schema2Release  `json:"releases"`
	Artifacts    []schema2Artifact `json:"artifacts"`
}

type schema2Hive struct {
	SHA256   string `json:"sha256"`
	Revision string `json:"revision,omitempty"`
	Modified bool   `json:"modified,omitempty"`
}

type schema2Plan struct {
	Scope          schema2Scope   `json:"scope"`
	ConfigSHA256   string         `json:"configSHA256"`
	ConfigRevision string         `json:"configRevision,omitempty"`
	Apps           []schema2App   `json:"apps"`
	Mounts         []schema2Mount `json:"mounts"`
	Stores         []schema2Store `json:"stores"`
	Stops          []schema2Stop  `json:"stops"`
	Problems       []string       `json:"problems"`
}

type schema2Scope struct {
	App  string `json:"app,omitempty"`
	Zone string `json:"zone,omitempty"`
}

type schema2App struct {
	Zone            string   `json:"zone"`
	Name            string   `json:"name"`
	ZoneUser        string   `json:"zoneUser,omitempty"`
	ZoneUID         int      `json:"zoneUid,omitempty"`
	Image           string   `json:"image,omitempty"`
	RunningImage    string   `json:"runningImage,omitempty"`
	ImageID         string   `json:"imageId,omitempty"`
	Version         string   `json:"version,omitempty"`
	ReleaseDigest   string   `json:"releaseDigest,omitempty"`
	LocalImage      bool     `json:"localImage,omitempty"`
	PreviousImageID string   `json:"previousImageId,omitempty"`
	PinnedDigest    string   `json:"pinnedDigest,omitempty"`
	ContainerID     string   `json:"containerId,omitempty"`
	StartedAt       int64    `json:"startedAt,omitempty"`
	State           string   `json:"state,omitempty"`
	User            string   `json:"user,omitempty"`
	Group           string   `json:"group,omitempty"`
	Secrets         []string `json:"secrets,omitempty"`
	Network         string   `json:"network,omitempty"`
}

type schema2Mount struct {
	Zone       string   `json:"zone"`
	App        string   `json:"app,omitempty"`
	Kind       string   `json:"kind"`
	Key        string   `json:"key,omitempty"`
	Name       string   `json:"name,omitempty"`
	Path       string   `json:"path,omitempty"`
	Target     string   `json:"target,omitempty"`
	View       string   `json:"view,omitempty"`
	Access     string   `json:"access"`
	Chown      bool     `json:"chown,omitempty"`
	Policy     string   `json:"policy,omitempty"`
	Store      string   `json:"store,omitempty"`
	Live       string   `json:"live,omitempty"`
	SharedWith []string `json:"sharedWith,omitempty"`
}

type schema2Store struct {
	ID       string `json:"id"`
	Zone     string `json:"zone"`
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	Path     string `json:"path,omitempty"`
	Policy   string `json:"policy"`
	External bool   `json:"external,omitempty"`
}

type schema2Stop struct {
	Zone string   `json:"zone"`
	Apps []string `json:"apps"`
}

// schema2Release is a recovery.Record, its key first.
type schema2Release struct {
	Zone           string         `json:"zone"`
	App            string         `json:"app"`
	UID            int            `json:"uid"`
	Source         string         `json:"source"`
	Version        int            `json:"version"`
	Current        string         `json:"current"`
	CurrentDigest  string         `json:"currentDigest"`
	Previous       string         `json:"previous,omitempty"`
	PreviousDigest string         `json:"previousDigest,omitempty"`
	Held           bool           `json:"held"`
	Rejected       []schema2Image `json:"rejected,omitempty"`
	Pending        string         `json:"pending,omitempty"`
	Attempt        string         `json:"attempt,omitempty"`
	RollingBack    bool           `json:"rollingBack,omitempty"`
}

type schema2Image struct {
	ID     string `json:"id"`
	Digest string `json:"digest"`
}

type schema2Artifact struct {
	ID     string       `json:"id"`
	Path   string       `json:"path"`
	Size   int64        `json:"size"`
	SHA256 string       `json:"sha256"`
	Tree   *schema2Tree `json:"tree,omitempty"`
}

type schema2Tree struct {
	UID     int    `json:"uid"`
	GID     int    `json:"gid"`
	Mode    uint32 `json:"mode"`
	Entries int    `json:"entries"`
	Bytes   int64  `json:"bytes"`
	SHA256  string `json:"sha256"`
}

type schema2Receipt struct {
	Schema         int      `json:"schema"`
	Generation     string   `json:"generation"`
	ManifestSHA256 string   `json:"manifestSHA256"`
	External       []string `json:"external"`
}

// MarshalJSON writes the stored form wherever a manifest is held: in a
// generation, a restore request or the recovery hold.
func (m Manifest) MarshalJSON() ([]byte, error) { return json.Marshal(toSchema2(m)) }

// UnmarshalJSON reads the stored form. A decoder does not pass on that it
// refuses unknown fields, so this always does.
func (m *Manifest) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil // as for any Go struct
	}
	var v schema2Manifest
	if err := decodeStrict(data, &v); err != nil {
		return err
	}
	*m = v.manifest()
	return nil
}

func (r Receipt) MarshalJSON() ([]byte, error) { return json.Marshal(schema2Receipt(r)) }

// UnmarshalJSON reads a receipt inside a restore request, which the
// service validates next. ReadReceipt reads the stored file, more strictly.
func (r *Receipt) UnmarshalJSON(data []byte) error {
	if string(data) == "null" {
		return nil
	}
	var v schema2Receipt
	if err := decodeStrict(data, &v); err != nil {
		return err
	}
	*r = Receipt(v)
	return nil
}

func toSchema2(m Manifest) schema2Manifest {
	return schema2Manifest{
		Schema:       m.Schema,
		Generation:   m.Generation,
		Created:      m.Created,
		Hive:         schema2Hive(m.Hive),
		ConfigSHA256: m.ConfigSHA256,
		// The plan's Failure is never stored: a plan with one is refused.
		Plan: schema2Plan{
			Scope:          schema2Scope(m.Plan.Scope),
			ConfigSHA256:   m.Plan.ConfigSHA256,
			ConfigRevision: m.Plan.ConfigRevision,
			Apps:           each(m.Plan.Apps, func(a App) schema2App { return schema2App(a) }),
			Mounts:         each(m.Plan.Mounts, func(v Mount) schema2Mount { return schema2Mount(v) }),
			Stores:         each(m.Plan.Stores, func(s Store) schema2Store { return schema2Store(s) }),
			Stops:          each(m.Plan.Stops, func(s Stop) schema2Stop { return schema2Stop(s) }),
			Problems:       m.Plan.Problems,
		},
		Releases: each(m.Releases, toSchema2Release),
		Artifacts: each(m.Artifacts, func(a Artifact) schema2Artifact {
			return schema2Artifact{ID: a.ID, Path: a.Path, Size: a.Size, SHA256: a.SHA256, Tree: (*schema2Tree)(a.Tree)}
		}),
	}
}

func (m schema2Manifest) manifest() Manifest {
	return Manifest{
		Schema:       m.Schema,
		Generation:   m.Generation,
		Created:      m.Created,
		Hive:         buildinfo.Info(m.Hive),
		ConfigSHA256: m.ConfigSHA256,
		Plan: Plan{
			Scope:          Scope(m.Plan.Scope),
			ConfigSHA256:   m.Plan.ConfigSHA256,
			ConfigRevision: m.Plan.ConfigRevision,
			Apps:           each(m.Plan.Apps, func(a schema2App) App { return App(a) }),
			Mounts:         each(m.Plan.Mounts, func(v schema2Mount) Mount { return Mount(v) }),
			Stores:         each(m.Plan.Stores, func(s schema2Store) Store { return Store(s) }),
			Stops:          each(m.Plan.Stops, func(s schema2Stop) Stop { return Stop(s) }),
			Problems:       m.Plan.Problems,
		},
		Releases: each(m.Releases, schema2Release.record),
		Artifacts: each(m.Artifacts, func(a schema2Artifact) Artifact {
			return Artifact{ID: a.ID, Path: a.Path, Size: a.Size, SHA256: a.SHA256, Tree: (*portable.Summary)(a.Tree)}
		}),
	}
}

func toSchema2Release(r recovery.Record) schema2Release {
	return schema2Release{
		Zone:           r.Zone,
		App:            r.App,
		UID:            r.UID,
		Source:         r.Source,
		Version:        r.Version,
		Current:        r.Current,
		CurrentDigest:  r.CurrentDigest,
		Previous:       r.Previous,
		PreviousDigest: r.PreviousDigest,
		Held:           r.Held,
		Rejected:       each(r.Rejected, func(i recovery.Image) schema2Image { return schema2Image(i) }),
		Pending:        r.Pending,
		Attempt:        r.Attempt,
		RollingBack:    r.RollingBack,
	}
}

func (r schema2Release) record() recovery.Record {
	return recovery.Record{
		Key:            recovery.Key{Zone: r.Zone, App: r.App, UID: r.UID, Source: r.Source},
		Version:        r.Version,
		Current:        r.Current,
		CurrentDigest:  r.CurrentDigest,
		Previous:       r.Previous,
		PreviousDigest: r.PreviousDigest,
		Held:           r.Held,
		Rejected:       each(r.Rejected, func(i schema2Image) recovery.Image { return recovery.Image(i) }),
		Pending:        r.Pending,
		Attempt:        r.Attempt,
		RollingBack:    r.RollingBack,
	}
}

// each converts a list. An absent one stays absent: null and [] are
// different bytes.
func each[A, B any](in []A, convert func(A) B) []B {
	if in == nil {
		return nil
	}
	out := make([]B, len(in))
	for i, v := range in {
		out[i] = convert(v)
	}
	return out
}
