package reconcile

import (
	"errors"
	"slices"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
)

func TestScope(t *testing.T) {
	d := &plan.Desired{Zones: []plan.Zone{{Name: "proxy", Apps: []plan.App{{Name: "site", Unit: "site.service"}, {Name: "db", Unit: "db.service"}}}}, Proxy: plan.Proxy{Sites: []plan.Site{{App: "site"}}}}
	z := &d.Zones[0]
	good := []diff.Change{
		{Kind: diff.InstallFile, File: &z.Apps[0].Container, Zone: z},
		{Kind: diff.ZoneReload, Zone: z},
		{Kind: diff.ZoneRestart, Zone: z, Unit: "site.service"},
		{Kind: diff.InstallFile, Scope: "proxy", File: &d.Proxy.Sites[0].File},
		{Kind: diff.ReloadUnit, Scope: "proxy", Unit: plan.ProxyUnit},
	}
	if g, err := checkScope(d, good, "site"); err != nil || !g.Allowed || g.Effects[1] != "shared-reload" {
		t.Fatal(g, err)
	}
	if _, err := checkScope(d, nil, "unknown"); err == nil {
		t.Fatal("missing app accepted")
	}
	for _, ch := range []diff.Change{
		{Kind: diff.ZoneStart, Zone: z, Unit: "db.service"},
		{Kind: diff.InstallFile, Zone: z, File: &z.Apps[1].Container},
		{Kind: diff.InstallFile, Scope: "proxy", File: &d.Proxy.Caddyfile},
		{Kind: diff.ReloadUnit, Scope: diff.Proxy, Unit: plan.ProxyUnit, PendingProxy: &d.Proxy},
		{Kind: diff.Remove, Zone: z},
		{Kind: diff.ZoneStop, Zone: z, Unit: "site.service"},
		{Kind: diff.RestartUnit, Zone: z},
		{Kind: diff.StoreSecret, Zone: z},
		{Kind: "future"},
	} {
		if g, err := checkScope(d, append(good, ch), "site"); err != nil || g.Allowed || g.Effects[len(good)] != "outside" {
			t.Fatal(ch, g, err)
		}
	}
	for _, i := range []int{1, 4} {
		if g, _ := checkScope(d, good[i:i+1], "site"); g.Allowed {
			t.Fatal("unrelated reload accepted")
		}
	}
}

func TestRequireAbsent(t *testing.T) {
	v := config.Volume{Kind: config.VolumeNamed, Source: "notes-data", Target: "/data"}
	d := &plan.Desired{Zones: []plan.Zone{
		{Name: "other", UID: 2000, Apps: []plan.App{{Name: "unrelated", Volumes: []config.Volume{v}}}},
		{Name: "apps", UID: 2001, Apps: []plan.App{{Name: "notes", Volumes: []config.Volume{v}}, {Name: "sibling"}}},
	}}
	calls := 0
	var problem error
	env := Env{VolumeAbsent: func(zone string, uid int, names []string) error {
		calls++
		if zone != "apps" || uid != 2001 || !slices.Equal(names, []string{"notes-data"}) {
			t.Fatalf("wrong query %v %d %v", zone, uid, names)
		}
		return problem
	}}
	fresh := func() *guard { return &guard{Target: "notes", Allowed: true} }
	for _, name := range []string{"wrong", "../notes-data", "--help", "data.volume", "data:rw", "bad name"} {
		if err := fresh().requireAbsent(env, d, name); err == nil {
			t.Errorf("accepted %q", name)
		}
	}
	for _, g := range []*guard{nil, {Target: "notes"}, {Target: "unknown", Allowed: true}} {
		if g.requireAbsent(env, d, "notes-data") == nil {
			t.Errorf("accepted %v", g)
		}
	}
	if g := fresh(); g.requireAbsent(Env{}, d, "notes-data") == nil || g.Allowed {
		t.Error("allowed without live check")
	}
	sibling := &d.Zones[1].Apps[1]
	sibling.Volumes = []config.Volume{{Kind: config.VolumeMount, Line: "Mount=type=volume,source=notes-data,dst=/old,other=option"}}
	if err := fresh().requireAbsent(env, d, "notes-data"); err == nil {
		t.Error("allowed sibling claim")
	}
	if calls != 0 {
		t.Fatal("queried podman before confirming declaration and scope")
	}
	sibling.Volumes = nil
	g := fresh()
	if err := g.requireAbsent(env, d, "notes-data"); err != nil || !g.Allowed || g.VolumeApp != "notes" || calls != 1 {
		t.Fatal(g, err, calls)
	}
	for _, target := range []string{"share:sibling/books", "share:notes/", "share:notes/../books"} {
		g = &guard{Target: target, Allowed: true}
		if g.requireAbsent(env, d, "notes-data") == nil || calls != 1 {
			t.Fatalf("wrong consumer %s: %v", target, g)
		}
	}
	g = &guard{Target: "share:notes/books", Allowed: true}
	if err := g.requireAbsent(env, d, "notes-data"); err != nil || !g.Allowed || g.VolumeApp != "notes" || calls != 2 {
		t.Fatal(g, err, calls)
	}
	problem = errors.New("zone unavailable")
	g = fresh()
	if err := g.requireAbsent(env, d, "notes-data"); err == nil || g.Allowed || calls != 3 {
		t.Fatal(g, err, calls)
	}
}

func TestRequireMultipleAbsent(t *testing.T) {
	first := config.Volume{Kind: config.VolumeNamed, Source: "db", Target: "/db"}
	second := config.Volume{Kind: config.VolumeNamed, Source: "index", Target: "/index"}
	d := &plan.Desired{Zones: []plan.Zone{{Name: "apps", UID: 2001, Apps: []plan.App{
		{Name: "notes", Volumes: []config.Volume{first, second}}, {Name: "other"},
	}}}}
	req := Request{Scope: "share:notes/books", NewVolumes: []string{"db", "index"}}
	for _, tc := range []struct {
		name              string
		claimed, retained bool
		want              []string
	}{
		{"second name claimed", true, false, nil},
		{"second name retained", false, true, []string{"db", "index"}},
		{"both fresh", false, false, []string{"db", "index"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := &d.Zones[0].Apps[1]
			other.Volumes = nil
			if tc.claimed {
				other.Volumes = []config.Volume{second}
			}
			var called []string
			env := Env{VolumeAbsent: func(zone string, uid int, names []string) error {
				if called != nil || zone != "apps" || uid != 2001 {
					t.Fatal("unexpected inventory query", zone, uid, names)
				}
				called = names
				if tc.retained {
					return errors.New("index already present")
				}
				return nil
			}}
			g := &guard{Target: req.Scope, Allowed: true}
			err := g.requireAbsent(env, d, req.NewVolumes...)
			if g.Allowed != (err == nil) || (err != nil) != (tc.claimed || tc.retained) || !slices.Equal(called, tc.want) {
				t.Fatal(g, called, err)
			}
		})
	}
	if got := req.review("Review.").Command; got != "hive apply --share notes/books --require-new-volume db --require-new-volume index --dry-run" {
		t.Fatal(got)
	}
}

func TestScopeHintsKeepVolumeGuard(t *testing.T) {
	o := Request{Scope: "notes", NewVolumes: []string{"notes-data"}}
	g := guard{Target: o.Scope, NewVolume: o.NewVolumes[0]}
	const want = " --app notes --require-new-volume notes-data"
	if o.ScopeFlags() != want || o.review("Preview.").Command != "hive apply"+want+" --dry-run" {
		t.Fatal(o.ScopeFlags(), g.reason())
	}
}

func TestReadOnlyShareScope(t *testing.T) {
	const target = "share:web/photos"
	d := &plan.Desired{Zones: []plan.Zone{{Name: "media", Apps: []plan.App{{Name: "web", Unit: "web.service", Folders: []plan.Folder{{Name: "photos", App: "web", View: config.ViewPath("web", "photos"), Used: true, ReadOnly: true}}}}}}}
	z := &d.Zones[0]
	a := &z.Apps[0]
	f := &a.Folders[0]
	good := []diff.Change{
		{Kind: diff.CreateDir, Dir: &d.FoldersDir},
		{Kind: diff.CreateDir, Zone: z, Dir: &f.Dir},
		{Kind: diff.InstallFile, Zone: z, File: &f.Unit, Creates: true},
		{Kind: diff.ReloadSystemd, Zone: z, Folder: f},
		{Kind: diff.MountFolder, Zone: z, Folder: f, Creates: true},
		{Kind: diff.InstallFile, Zone: z, File: &a.Container},
		{Kind: diff.ZoneReload, Zone: z},
		{Kind: diff.ZoneRestart, Zone: z, Unit: a.Unit},
	}
	check := func(scope string, changes []diff.Change, want bool) {
		t.Helper()
		g, err := checkScope(d, changes, scope)
		if (err == nil && g != nil && g.Allowed) != want {
			t.Fatalf("%v: %v %v", scope, g, err)
		}
	}
	check(target, good, true)
	check("web", good, false)
	check(target, nil, true)
	for _, scope := range []string{"group:catalog", "group:", "share:web", "share:web/", "share:web/a/b", "share:../a", "share:/a", "share:group:web/photos"} {
		if ValidScope(scope) {
			t.Errorf("accepted %s", scope)
		}
	}
	other := *f
	for _, ch := range []diff.Change{
		{Kind: diff.InstallFile, Zone: z, File: &other.Unit, Creates: true},
		{Kind: diff.InstallFile, Zone: z, File: &f.Unit},
		{Kind: diff.MountFolder, Zone: z, Folder: &other, Creates: true},
		{Kind: diff.MountFolder, Zone: z, Folder: f},
		{Kind: diff.ReloadSystemd, Zone: z},
		{Kind: diff.CreateDir, Zone: z, Dir: &other.Dir},
		{Kind: diff.SetOwnerMode, Zone: z, Dir: &f.Dir},
		{Kind: diff.ZoneStop, Zone: z, Unit: a.Unit},
		{Kind: diff.Remove, Zone: z},
		{Kind: diff.UnmountFolder, Zone: z},
		{Kind: diff.ReloadUnit, Scope: diff.Proxy, Unit: plan.ProxyUnit},
		{Kind: diff.Kind("future")},
	} {
		check(target, append(good, ch), false)
	}
	for _, ch := range []diff.Change{good[0], good[1], good[2], good[3], good[6]} {
		check(target, []diff.Change{ch}, false)
	}
	f.Used = false
	check(target, good, false)
	f.Used = true
	f.ReadOnly = false
	check(target, good, false)
}

func TestRefresh(t *testing.T) {
	d := &plan.Desired{Zones: []plan.Zone{{Name: "apps", Apps: []plan.App{{Name: "site", Unit: "site.service"}, {Name: "db", Unit: "db.service"}}}}}
	z := &d.Zones[0]
	o := Request{Scope: "site", Refresh: true}
	if got := o.ScopeFlags(); got != " --app site --refresh" {
		t.Fatal(got)
	}
	for _, changes := range [][]diff.Change{nil, {{Kind: diff.ZoneStart, Zone: z, Unit: "site.service"}}} {
		r := &diff.Result{Changes: changes}
		g, err := o.guardPlan(d, r)
		if err != nil || !g.Allowed || !g.Refresh || !slices.Equal(g.Effects, []string{"shared-reload", "target"}) || len(r.Changes) != 2 || r.Changes[0].Kind != diff.ZoneReload || r.Changes[0].Zone != z || r.Changes[1].Kind != diff.ZoneRestart || r.Changes[1].Zone != z || r.Changes[1].Unit != "site.service" {
			t.Fatal(g, err, r)
		}
	}
	for _, change := range []diff.Change{
		{Kind: diff.ZoneStart, Zone: z, Unit: "db.service"},
		{Kind: diff.InstallFile, Zone: z, File: &z.Apps[0].Container},
		{Kind: diff.InstallFile, Zone: z, File: &z.Apps[1].Container},
		{Kind: diff.ZoneReload, Zone: z},
		{Kind: diff.StoreSecret, Zone: z},
		{Kind: diff.MountFolder, Zone: z},
		{Kind: diff.RestartUnit, Zone: z},
		{Kind: "unknown"},
	} {
		r := &diff.Result{Changes: []diff.Change{change}}
		if g, err := o.guardPlan(d, r); err == nil && g.Allowed || len(r.Changes) != 1 || r.Changes[0].Kind != change.Kind {
			t.Fatal(g, err, r)
		}
	}
}
