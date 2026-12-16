package recovery

import (
	"errors"
	"fmt"
	"slices"
)

// Restore installs a release record that a verified backup carried, on a
// recovered machine whose zone store already holds the record's current
// and previous images, loaded by their full IDs. Run it as for any other
// release operation, under the configuration gate, with c.Key naming the
// app as the installed configuration does and c.UID its zone on this
// machine. For an app that left managed mode but keeps its record, set
// c.PinImage to the installed pin and leave c.Source and c.Policy empty.
//
// Every owner choice is kept: the current and previous releases, the hold
// and the rejections. Only the identities of this machine change: the
// zone's UID, and for a local build its manifest digests, which belong to
// a zone store and change with a save and a load (see localImage). A
// registry digest is never changed. An interrupted deployment is refused:
// its outcome was never confirmed, and a backup cannot settle it.
//
// The images are verified by ID in the zone and given their retained
// slots before the record is published, as a trial does. A record that is
// already in place must be the same one.
func (c Controller) Restore(saved Record) (Record, error) {
	if !c.Named() || c.Store == nil || c.Run == nil {
		return Record{}, errors.New("invalid restore of a release record")
	}
	if c.PinImage != "" {
		if c.Source != "" || c.Policy != "" {
			return Record{}, errors.New("invalid restore of a pinned release record")
		}
	} else if !c.Valid() || !c.ValidPolicy(c.Policy) || saved.Source != c.Source {
		return Record{}, fmt.Errorf("the saved release of %s follows %s, not the configured %s", c.App, saved.Source, c.Source)
	}
	if saved.Zone != c.Zone || saved.App != c.App {
		return Record{}, fmt.Errorf("the saved release record is not the one of %s/%s", c.Zone, c.App)
	}
	if saved.Pending != "" || saved.Attempt != "" || saved.RollingBack || saved.Version != 1 || saved.Current == "" {
		return Record{}, fmt.Errorf("the saved release of %s was not settled. A backup cannot restore an unconfirmed deployment", c.App)
	}
	r := saved
	r.Rejected = slices.Clone(saved.Rejected)
	r.UID = c.UID
	if err := r.Check(r.Key); err != nil {
		return Record{}, err
	}
	local := ValidLocalSource(r.Source)
	for _, slot := range []struct {
		id     *string
		digest *string
		name   string
	}{{&r.Current, &r.CurrentDigest, "current"}, {&r.Previous, &r.PreviousDigest, "previous"}} {
		if *slot.id == "" {
			continue
		}
		image, manifest, err := c.identify(*slot.id)
		if err != nil || image != *slot.id {
			return Record{}, fmt.Errorf("the %s release image of %s is missing from zone %s. Load it before its record", slot.name, c.App, c.Zone)
		}
		if local {
			*slot.digest = manifest
		}
	}
	if err := r.Check(r.Key); err != nil {
		return Record{}, fmt.Errorf("the restored release record of %s is inconsistent: %w", c.App, err)
	}
	if c.PinImage != "" && r.Pin() != c.PinImage {
		return Record{}, fmt.Errorf("the saved release of %s does not match its installed pin", c.App)
	}
	existing, err := c.Store.Read(r.Key)
	if err != nil {
		return Record{}, err
	}
	if existing.Version != 0 && !existing.Equal(r) {
		return Record{}, fmt.Errorf("a different release record of %s is already in place", c.App)
	}
	if err := c.pin(r); err != nil {
		return Record{}, err
	}
	if err := c.syncStore(); err != nil {
		return Record{}, err
	}
	if existing.Version == 0 {
		if err := c.Store.Save(r); err != nil {
			return Record{}, err
		}
	}
	return r, nil
}

// Sync flushes the zone's image store, as each release decision does
// before it is published.
func (c Controller) Sync() error {
	if c.Run == nil {
		return errors.New("no zone to sync")
	}
	return c.syncStore()
}
