package recovery

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// backedUp is the record of key as another machine saved it: its zone
// had another UID, it was updated once, held, and refused one build.
func backedUp() Record {
	r := Record{Key: key, Version: 1, Current: second, CurrentDigest: "sha256:" + second,
		Previous: first, PreviousDigest: "sha256:" + first, Held: true,
		Rejected: []Image{{ID: third, Digest: "sha256:" + third}}}
	r.UID = 3005
	return r
}

func TestRestoreKeepsTheOwnerChoicesInTheNewZone(t *testing.T) {
	f := makeFixture(t)
	c := Controller{Key: key, Store: f, Policy: Automatic, Run: f.run}
	saved := backedUp()
	got, err := c.Restore(saved)
	if err != nil {
		t.Fatal(err)
	}
	want := saved
	want.UID = key.UID
	if !got.Equal(want) || !f.saved.Equal(want) {
		t.Fatalf("restored %+v, saved %+v, want %+v", got, f.saved, want)
	}
	if saved.UID != 3005 {
		t.Error("the backed up record was changed")
	}
	// Both retained images are checked by ID, tagged into their slots and
	// synced before the record is published.
	for _, command := range []string{
		"podman image inspect --format {{.Id}} {{.Digest}} " + second,
		"podman image inspect --format {{.Id}} {{.Digest}} " + first,
		"podman tag " + first + " " + key.Tag("previous"),
		"podman tag " + second + " " + key.Tag("verified"),
		"sh -ec " + syncStoreCommand,
	} {
		if !slices.Contains(f.commands, command) {
			t.Errorf("missing %q in %q", command, f.commands)
		}
	}
	if slices.ContainsFunc(f.commands, func(c string) bool { return strings.Contains(c, "pull") || strings.Contains(c, "systemctl") }) {
		t.Errorf("a restore pulled or started something: %q", f.commands)
	}

	// The same record again changes nothing; a different one is refused.
	if _, err := c.Restore(saved); err != nil || !f.saved.Equal(want) {
		t.Fatalf("again: %v", err)
	}
	other := saved
	other.Held = false
	if _, err := c.Restore(other); err == nil || !f.saved.Equal(want) {
		t.Fatalf("a different record replaced the restored one: %v", err)
	}
}

// Ordinary release operations work on the restored record, offline: a
// rollback starts the previous image by ID, and resume clears the hold.
func TestRestoredRecordRollsBack(t *testing.T) {
	f := makeFixture(t)
	c := Controller{Key: key, Store: f, Policy: Automatic, Run: f.run}
	if _, err := c.Restore(backedUp()); err != nil {
		t.Fatal(err)
	}
	f.live = second
	got := f.act("rollback", Reverted)
	if f.live != first || got.Current != first || got.Previous != second || !got.Held || f.pulls != 0 {
		t.Fatalf("rollback: %+v, live %s, pulls %d", got, f.live, f.pulls)
	}
	if !got.Rejects(Image{ID: third}) || !got.Rejects(Image{ID: second}) {
		t.Errorf("rejections were lost: %+v", got.Rejected)
	}
}

// A local build's digests belong to a zone store: a save and a load can
// re-encode its manifest. The restore takes the new zone's digests for
// the same IDs and keeps the rest.
func TestRestoreRebindsLocalDigests(t *testing.T) {
	local := Key{Zone: "apps", App: "notes", UID: 2001, Source: "localhost/notes:dev"}
	f := makeFixture(t)
	f.identity = local
	saved := Record{Key: local, Version: 1, Current: second, CurrentDigest: "sha256:" + strings.Repeat("a", 64),
		Previous: first, PreviousDigest: "sha256:" + strings.Repeat("b", 64),
		Rejected: []Image{{ID: third, Digest: "sha256:" + strings.Repeat("c", 64)}}}
	saved.UID = 3005
	c := Controller{Key: local, Store: f, Policy: Manual, Run: f.run}
	got, err := c.Restore(saved)
	if err != nil {
		t.Fatal(err)
	}
	if got.UID != local.UID || got.CurrentDigest != "sha256:"+second || got.PreviousDigest != "sha256:"+first ||
		got.Rejected[0] != saved.Rejected[0] || got.Pin() != second {
		t.Fatalf("restored %+v", got)
	}
	// Leaving managed mode later checks the zone's own digest.
	pinned := Controller{Key: Key{Zone: local.Zone, App: local.App, UID: local.UID}, Store: f, PinImage: second, Run: f.run}
	if err := pinned.PreparePin(); err != nil {
		t.Fatalf("the restored local pin cannot be installed: %v", err)
	}
}

// An app that left managed mode keeps its record until it is retired.
// Its installed pin must be the record's.
func TestRestorePinnedRecord(t *testing.T) {
	f := makeFixture(t)
	saved := backedUp()
	saved.Previous, saved.PreviousDigest, saved.Held = "", "", false
	pin := "registry.example/notes@sha256:" + second
	c := Controller{Key: Key{Zone: key.Zone, App: key.App, UID: key.UID}, Store: f, PinImage: pin, Run: f.run}
	got, err := c.Restore(saved)
	if err != nil || got.Pin() != pin || got.Source != key.Source || got.UID != key.UID {
		t.Fatalf("restored %+v, %v", got, err)
	}
	f.saved = Record{}
	c.PinImage = "registry.example/notes@sha256:" + first
	if _, err := c.Restore(saved); err == nil || f.saved.Version != 0 {
		t.Fatal("a record restored under another pin")
	}
}

func TestRestoreRefuses(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*Record, *Controller)
		want string
	}{
		{"a pending deployment", func(r *Record, _ *Controller) { r.Pending, r.Attempt = second, strings.Repeat("a", 32) }, "not settled"},
		{"an interrupted rollback", func(r *Record, _ *Controller) {
			r.RollingBack, r.Pending, r.Attempt = true, first, strings.Repeat("a", 32)
		}, "not settled"},
		{"no current release", func(r *Record, _ *Controller) { r.Current, r.CurrentDigest = "", "" }, "not settled"},
		{"another source", func(r *Record, _ *Controller) { r.Source = "registry.example/other:latest" }, "follows"},
		{"another app", func(r *Record, _ *Controller) { r.App = "other" }, "not the one of"},
		{"another zone", func(r *Record, _ *Controller) { r.Zone = "other" }, "not the one of"},
		{"an invalid record", func(r *Record, _ *Controller) { r.Previous = r.Current }, "invalid"},
		{"a missing current image", func(_ *Record, c *Controller) { c.Run = missing(c.Run, second) }, "current release image"},
		{"a missing previous image", func(_ *Record, c *Controller) { c.Run = missing(c.Run, first) }, "previous release image"},
		{"a policy that does not fit", func(_ *Record, c *Controller) { c.Policy = "" }, "follows"},
		{"a pin with a policy", func(_ *Record, c *Controller) { c.PinImage = "registry.example/notes@sha256:" + second }, "pinned"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := makeFixture(t)
			r := backedUp()
			c := Controller{Key: key, Store: f, Policy: Automatic, Run: f.run}
			tt.edit(&r, &c)
			if _, err := c.Restore(r); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
			if f.saved.Version != 0 || slices.ContainsFunc(f.commands, func(c string) bool { return strings.HasPrefix(c, "podman tag") }) {
				t.Errorf("a refused restore changed something: %+v %q", f.saved, f.commands)
			}
		})
	}
}

func missing(run func(...string) (string, error), image string) func(...string) (string, error) {
	return func(args ...string) (string, error) {
		if args[len(args)-1] == image && args[1] == "image" {
			return "", errors.New("image not known")
		}
		return run(args...)
	}
}
