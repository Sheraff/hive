package recovery

import (
	"errors"
	"strings"
	"testing"
	"text/template"
)

const localTag = "localhost/notes:dev"

func TestLocalSource(t *testing.T) {
	for _, ref := range []string{localTag, "localhost/team/app:1.9", "localhost/service-name:Nightly_1"} {
		if !ValidLocalSource(ref) || !ValidSource(ref) {
			t.Errorf("refused local tag %q", ref)
		}
	}
	for _, ref := range []string{"localhost:5000/notes:dev", "localhost.example/notes:dev", key.Source} {
		if ValidLocalSource(ref) || !ValidSource(ref) {
			t.Errorf("lost registry distinction for %q", ref)
		}
	}
	for _, ref := range []string{"localhost/notes", "notes:dev", "localhost/notes:dev@sha256:" + first,
		"localhost/-option:dev", localTag + "\n", Local + "notes:boot", "localhost/hive-recovery:tag", "localhost//app:tag"} {
		if ValidLocalSource(ref) || ValidSource(ref) {
			t.Errorf("accepted %q", ref)
		}
	}
}

type localBuilds struct {
	current          string
	zone             map[string]Image
	lookups          int
	copies           []string
	badCopy, missing bool
}

func (l *localBuilds) Resolve(tag string) (string, error) {
	l.lookups++
	if l.missing || tag != localTag {
		return "", errors.New("owner diagnostic")
	}
	return l.current, nil
}

func (l *localBuilds) Transfer(id string) error {
	l.copies = append(l.copies, id)
	if l.missing {
		return errors.New("owner diagnostic")
	}
	img := imageOf(id)
	if l.badCopy {
		img.ID = third
	}
	l.zone[id] = img
	return nil
}

func localFixture(t *testing.T) (Controller, *fixture, *localBuilds) {
	f := makeFixture(t)
	f.identity.Source = localTag
	f.live = ""
	store := &localBuilds{current: first, zone: map[string]Image{}}
	run := func(args ...string) (string, error) {
		if args[0] == "podman" && args[1] == "pull" {
			t.Fatalf("local operation contacted the registry: %v", args)
		}
		if args[0] == "podman" && args[1] == "image" {
			id := args[len(args)-1]
			if !ValidImageID(id) {
				t.Fatalf("zone lookup by name: %s", id)
			}
			i, ok := store.zone[id]
			if !ok {
				return "", errors.New("not present")
			}
			return i.ID + " " + i.Digest, nil
		}
		return f.run(args...)
	}
	return Controller{Key: f.identity, Store: f, Policy: Manual, LocalStore: store, Run: run}, f, store
}

func TestLocalRelease(t *testing.T) {
	c, f, l := localFixture(t)
	act := func(action, want, live string) Result {
		t.Helper()
		got := c.Operate(action)
		if got.Outcome != want || f.live != live || f.lease {
			t.Fatalf("%s: %+v, want %s, live %s, lease %v", action, got, want, f.live, f.lease)
		}
		return got
	}
	if got := act("install", Promoted, first); got.PinImage != first || got.CurrentDigest != imageOf(first).Digest {
		t.Fatal(got)
	}
	act("automatic", Skipped, first)
	act("update", Current, first)
	if l.lookups != 2 || len(l.copies) != 1 || f.starts != 1 {
		t.Fatal("automatic lookup or repeated import/start")
	}
	l.current = second
	act("update", Promoted, second)
	l.missing = true
	if err := c.Adopt(false); err != nil {
		t.Fatal(err)
	}
	act("rollback", Reverted, first)
	act("retry", Promoted, second)
	if l.lookups != 3 || len(l.copies) != 2 {
		t.Fatal("recovery consulted the owner store")
	}
	l.missing = false
	l.current, f.broken = third, third
	if got := c.Operate("update"); got.Pending != third || got.OK {
		t.Fatal(got)
	}
	act("restore", Recovered, second)
	act("update", Rejected, second)
	// A pruned rejection may be obtained by its saved ID only, even
	// when the owner tag has subsequently moved.
	delete(l.zone, third)
	l.current, f.broken = first, ""
	before := l.lookups
	act("retry", Promoted, third)
	if l.lookups != before || l.copies[len(l.copies)-1] != third {
		t.Fatal("retry followed a mutable tag")
	}
}

func TestLocalFirstReplaceAndPin(t *testing.T) {
	c, f, l := localFixture(t)
	f.broken = first
	if got := c.Operate("install"); got.Pending != first || got.OK {
		t.Fatal(got)
	}
	l.current = second
	if got := c.Operate("replace"); !got.OK || got.Current != second {
		t.Fatal(got)
	}
	c.Source, c.Policy, c.PinImage = "", "", second
	l.missing = true
	if err := c.PreparePin(); err != nil {
		t.Fatal(err)
	}
	l.zone[second] = Image{second, imageOf(first).Digest}
	if err := c.PreparePin(); err == nil {
		t.Fatal("accepted altered digest")
	}
	delete(l.zone, second)
	if err := c.PreparePin(); err == nil {
		t.Fatal("accepted missing local pin")
	}
}

func TestLocalAdmissionFailures(t *testing.T) {
	for _, reason := range []string{"missing", "invalid id", "wrong copy", "transfer failed", "automatic policy"} {
		t.Run(reason, func(t *testing.T) {
			c, f, l := localFixture(t)
			if got := c.Operate("install"); !got.OK {
				t.Fatal(got)
			}
			saved := f.saved
			l.current = second
			switch reason {
			case "missing":
				l.missing = true
			case "invalid id":
				l.current = "--flag"
			case "wrong copy":
				l.badCopy = true
			case "transfer failed":
				l.missing = true
				c.LocalStore = fixedLocalID{l}
			case "automatic policy":
				c.Policy = Automatic
				if got := c.Operate("automatic"); got.Outcome != Failed {
					t.Fatal(got)
				}
				if c.Adopt(true) == nil {
					t.Fatal("adopted automatic local build")
				}
			}
			got := c.Operate("update")
			if got.OK || got.Outcome != Failed || strings.Contains(got.Error, "owner diagnostic") || f.starts != 1 || !saved.Equal(f.saved) || f.live != first {
				t.Fatal(got)
			}
		})
	}
}

type fixedLocalID struct{ *localBuilds }

func (fixedLocalID) Resolve(string) (string, error) { return second, nil }

func TestLocalRetireVerifiesNativePin(t *testing.T) {
	for _, tc := range []struct {
		name, actual, marker string
		ok                   bool
	}{
		{"native pin", first, first, true},
		{"managed unit still running", first, "", false},
		{"other pin", first, second, false},
		{"other image", second, first, false},
		{"stale mutable tag with ID argument", first, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f, _ := localFixture(t)
			if got := c.Operate("install"); !got.OK {
				t.Fatal(got)
			}
			c.Source, c.Policy, c.PinImage = "", "", first
			c.Run = func(args ...string) (string, error) {
				if args[0] != "podman" || args[1] != "container" {
					return f.run(args...)
				}
				// Neither the cached name nor an argument equal to
				// the ID can establish a pinned start.
				labels := map[string]string{}
				if tc.marker != "" {
					labels[PinLabel] = tc.marker
				}
				inspect := map[string]any{
					"State": map[string]bool{"Running": true},
					"Image": tc.actual, "ImageName": key.Tag("boot"),
					"Config": map[string]any{"Labels": labels, "CreateCommand": []string{"podman", "run", "another:tag", "serve", first}},
				}
				format := template.Must(template.New("inspect").Parse(args[4]))
				var out strings.Builder
				if err := format.Execute(&out, inspect); err != nil {
					t.Fatal(err)
				}
				return out.String(), nil
			}
			got := c.Operate("retire")
			if got.OK != tc.ok || (f.saved.Version == 0) != tc.ok {
				t.Fatal(got)
			}
		})
	}
}

func TestLocalAdoptionRequiresSelectedBuild(t *testing.T) {
	c, f, l := localFixture(t)
	f.live = first
	l.current = second
	l.zone[first] = imageOf(first)
	run := c.Run
	c.Run = func(args ...string) (string, error) {
		if args[0] == "podman" && args[1] == "container" {
			if strings.Contains(args[4], PinLabel) {
				return "true " + first + " " + first, nil
			}
			return first + " " + key.Tag("boot"), nil
		}
		return run(args...)
	}
	if err := c.Adopt(true); err == nil || !strings.Contains(err.Error(), "Retag") || f.saved.Version != 0 || f.starts != 0 || len(l.copies) > 0 {
		t.Fatalf("mismatched enrollment: %v, record %+v", err, f.saved)
	}
	l.current = first
	if err := c.Adopt(true); err != nil || f.saved.Current != first || f.starts != 0 || len(l.copies) > 0 {
		t.Fatal(err, f.saved)
	}
	// A repeated apply must preserve the baseline even after the
	// original owner tag is deleted.
	l.missing = true
	if err := c.Adopt(true); err != nil || l.lookups != 2 {
		t.Fatal(err, l.lookups)
	}
}
