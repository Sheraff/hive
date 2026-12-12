package execute

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
)

type installedLocal struct {
	recovery.Store
	r recovery.Record
}

func (i installedLocal) Read(recovery.Key) (recovery.Record, error) { return i.r, nil }

type previewLocal struct {
	recovery.LocalStore
	id string
}

func (p previewLocal) Resolve(tag string) (string, error) {
	if tag != "localhost/notes:dev" || p.id == "" {
		return "", errors.New("owner process diagnostic")
	}
	return p.id, nil
}

func TestFirstLocalPreview(t *testing.T) {
	r := testRecord()
	r.Source, r.Attempt, r.Pending = "localhost/notes:dev", "", ""
	d := &plan.Desired{Zones: []plan.Zone{{Name: r.Zone, UID: r.UID, LocalOwnerUID: 1000, Apps: []plan.App{{Name: r.App, Policy: recovery.Manual, ReleaseSource: r.Source}}}}}
	z := &d.Zones[0]
	a := &z.Apps[0]
	original := *a
	m := Real{}.ForApply()
	owner := previewLocal{}
	images := func(context.Context, *plan.Zone) recovery.LocalStore { return owner }
	refused, notes := m.checkReleases(d, installedLocal{}, images)
	if len(refused) != 1 || !strings.Contains(refused[0], r.Source) || !strings.Contains(refused[0], "Sign in") || strings.Contains(refused[0], "diagnostic") || len(notes) != 0 {
		t.Fatal(refused, notes)
	}
	m = m.ForApply()
	owner.id = r.Current
	refused, notes = m.checkReleases(d, installedLocal{}, images)
	if len(refused) != 0 || len(notes) != 1 || !strings.Contains(notes[0], r.Current) || m.initial[a.ReleaseSource] != r.Current || !reflect.DeepEqual(original, *a) {
		t.Fatal(refused, notes)
	}
	owner.id = ""
	c := m.releaseController(z, a)
	if got, err := c.LocalStore.Resolve(r.Source); err != nil || got != r.Current {
		t.Fatal("preflight selection lost", got, err)
	}
	// Already installed apps need no owner lookup, including while
	// installing a matching native pin or rejecting a source switch.
	m = m.ForApply()
	saved := installedLocal{r: r}
	if refused, notes = m.checkReleases(d, saved, nil); len(refused) != 0 || len(notes) != 0 || m.initial[a.ReleaseSource] != "" {
		t.Fatal(refused, notes)
	}
	a.ReleaseSource = "registry.example/notes:main"
	if refused, _ = m.checkReleases(d, saved, nil); len(refused) != 1 || !strings.Contains(refused[0], "Pull=never") || !strings.Contains(refused[0], r.Current) {
		t.Fatal(refused)
	}
	a.ReleaseSource, a.Policy, a.RecoveryPin = "", "", r.Current
	if refused, notes = m.checkReleases(d, saved, nil); len(refused) != 0 || len(notes) != 1 || strings.Contains(notes[0], "registry") {
		t.Fatal(refused, notes)
	}
}

func TestLocalOwner(t *testing.T) {
	if !validLocalOwner(1000) {
		t.Fatal("ordinary rootless store refused")
	}
	first, _ := zone.SubIDs(zone.UIDFirst)
	_, last := zone.SubIDs(zone.UIDLast)
	for _, id := range []int{-1, 0, zone.UIDFirst, zone.UIDLast, first, first + 1000, last} {
		if validLocalOwner(id) {
			t.Errorf("accepted reserved owner UID %d", id)
		}
	}
}

func TestLocalStoreBoundaries(t *testing.T) {
	cases := []localImages{{owner: 0, uid: 2001}, {owner: 2002, uid: 2001}, {owner: 1000, uid: 1000}}
	for _, l := range cases {
		if l.valid() {
			t.Fatalf("accepted owner and zone %+v", l)
		}
		if _, err := l.Resolve("localhost/notes:dev"); err == nil {
			t.Fatalf("accepted owner and zone %+v", l)
		}
		if err := l.Transfer(strings.Repeat("a", 64)); err == nil {
			t.Fatalf("accepted owner and zone %+v", l)
		}
	}
	l := localImages{owner: 1000, uid: 2001}
	for _, s := range []string{"localhost/notes:dev", "sha256:" + strings.Repeat("a", 64), "--help", "file.tar", ""} {
		if err := l.Transfer(s); err == nil {
			t.Fatalf("accepted transfer %q", s)
		}
	}
	for _, s := range []string{"registry.example/notes:main", "localhost:5000/notes:dev", "--help", "file.tar", ""} {
		if _, err := l.Resolve(s); err == nil {
			t.Fatalf("accepted lookup %q", s)
		}
	}
}

func TestLocalTagSelectedOncePerPlan(t *testing.T) {
	const source = "localhost/notes:dev"
	d := &plan.Desired{}
	for i, name := range []string{"notes", "catalog"} {
		a := plan.App{Name: name, Policy: recovery.Manual, ReleaseSource: source}
		d.Zones = append(d.Zones, plan.Zone{Name: name, UID: 2000 + i, LocalOwnerUID: 1000, Apps: []plan.App{a}})
	}
	old, next := strings.Repeat("a", 64), strings.Repeat("b", 64)
	calls := 0
	images := func(context.Context, *plan.Zone) recovery.LocalStore {
		calls++
		if calls == 1 {
			return previewLocal{id: old}
		}
		return previewLocal{id: next}
	}
	apply := Real{}.ForApply()
	preview := apply.ForApply()
	for _, m := range []Real{apply, preview} {
		if refused, notes := m.checkReleases(d, installedLocal{}, images); len(refused) != 0 || len(notes) != 2 {
			t.Fatal(refused, notes)
		}
	}
	if calls != 2 || preview.initial[source] != next {
		t.Fatal(calls, preview.initial)
	}
	for _, z := range d.Zones {
		app := z.Apps[0]
		got, err := apply.releaseController(&z, &app).LocalStore.Resolve(source)
		if err != nil || got != old {
			t.Fatalf("plan lost its selection: %q, %v", got, err)
		}
	}
}
