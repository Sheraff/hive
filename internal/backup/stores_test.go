package backup

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
)

// rich is host with every kind of store: an implicit cold volume, a live
// volume, a cold shared folder, an external folder shared across zones,
// a bind mount shared across zones, a retained volume, and the socket.
func rich() fstest.MapFS {
	f := host()
	f["zones/data/web/hive.conf"] = file("[folders]\nmusic = /srv/music\n[backup]\nweb-data = files\nbind:/cache = disposable\nfolder:music = cold\n")
	f["zones/tools/clock/clock.container"] = file("[Unit]\nAssertPathIsMountPoint=/var/lib/hive/folders/clock/books\n[Container]\nImage=example/clock:1\nUser=1000:1000\n" +
		"Volume=clock-data:/data\nVolume=/srv/cache:/var/cache\nVolume=/var/lib/hive/folders/clock/books:/books:ro\n" + config.SocketLine + "\n")
	f["zones/tools/clock/hive.conf"] = file("[folders]\nbooks = /srv/books\nnotes = /srv/notes\n[rights]\nmay = update\n[backup]\nbind:/var/cache = disposable\nfolder:books = files\nfolder:notes = files\n")
	f["zones/tools/backup.conf"] = file("[retained]\nold = cold\n")
	return f
}

func richInputs(t *testing.T) *inputs {
	t.Helper()
	in := observe(t, rich())
	z := in.zone("tools")
	in.reference(z, "old", look.VolumeUse{})
	z.Volumes[len(z.Volumes)-1].References = []look.VolumeUse{}
	return in
}

func TestConfigStoresMatchesFullPlan(t *testing.T) {
	for name, in := range map[string]*inputs{"host": observe(t, host()), "rich": richInputs(t)} {
		t.Run(name, func(t *testing.T) {
			p := in.build(Scope{})
			problems(t, p)
			valid(t, p)
			got, err := ConfigStores(in.cfg, in.declared)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, p.Stores) {
				t.Errorf("ConfigStores\n%+v\nplan\n%+v", got, p.Stores)
			}
			// An offline inventory of the same config gives the same.
			offline := in.declared
			offline.Offline = true
			if again, err := ConfigStores(in.cfg, offline); err != nil || !reflect.DeepEqual(again, got) {
				t.Errorf("offline: %v %+v", err, again)
			}
		})
	}
}

func TestConfigStoresRich(t *testing.T) {
	in := richInputs(t)
	got, err := ConfigStores(in.cfg, in.declared)
	if err != nil {
		t.Fatal(err)
	}
	want := []Store{
		{ID: "data/bind/web/cache", Zone: "data", Kind: StoreBind, Name: "web/cache", Path: "/srv/cache", Policy: PolicyDisposable},
		{ID: "data/shared/music", Zone: "data", Kind: StoreShared, Name: "music", Path: "/srv/music", Policy: PolicyCold},
		{ID: "data/volume/db-data", Zone: "data", Kind: StoreVolume, Name: "db-data", Policy: PolicyCold},
		{ID: "data/volume/web-data", Zone: "data", Kind: StoreVolume, Name: "web-data", Policy: PolicyFiles},
		{ID: "tools/shared/books", Zone: "tools", Kind: StoreShared, Name: "books", Path: "/srv/books", Policy: PolicyFiles, External: true},
		{ID: "tools/shared/notes", Zone: "tools", Kind: StoreShared, Name: "notes", Path: "/srv/notes", Policy: PolicyFiles, External: true},
		{ID: "tools/volume/clock-data", Zone: "tools", Kind: StoreVolume, Name: "clock-data", Policy: PolicyCold},
		{ID: "tools/volume/old", Zone: "tools", Kind: StoreVolume, Name: "old", Policy: PolicyCold},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got\n%+v\nwant\n%+v", got, want)
	}
	// The plan of clock alone names the shared bind by web's key.
	p := in.build(Scope{App: "clock"})
	problems(t, p)
	valid(t, p)
	if m := mount(p, "clock", "bind:/var/cache"); m == nil || m.Store != "data/bind/web/cache" || len(m.SharedWith) != 1 {
		t.Errorf("mount %+v", m)
	}
	if !slices.Equal(ids(p), []string{"data/bind/web/cache", "tools/shared/books", "tools/shared/notes", "tools/volume/clock-data"}) {
		t.Errorf("stores %v", ids(p))
	}
	if len(p.Stops) != 1 || p.Stops[0].Zone != "tools" || !slices.Equal(p.Stops[0].Apps, []string{"clock"}) {
		t.Errorf("stops %+v", p.Stops)
	}
	if m := mount(p, "clock", ""); m == nil || m.Policy != PolicyRuntime || m.Store != "" {
		t.Errorf("socket %+v", m)
	}
}

func TestConfigStoresRefuses(t *testing.T) {
	if _, err := ConfigStores(nil, observe(t, host()).declared); err == nil {
		t.Error("nil config accepted")
	}
	for _, tt := range []struct {
		name string
		edit func(fstest.MapFS)
		want string
	}{
		{"an unclassified folder", func(f fstest.MapFS) {
			f["zones/data/web/hive.conf"] = file("[folders]\nmusic = /srv/music\n[backup]\nweb-data = files\nbind:/cache = disposable\n")
		}, "no backup policy for the shared folder music"},
		{"an unclassified bind", func(f fstest.MapFS) {
			f["zones/data/web/hive.conf"] = file("[folders]\nmusic = /srv/music\n[backup]\nfolder:music = files\n")
		}, "no backup policy for the bind mount /srv/cache"},
		{"a stale key", func(f fstest.MapFS) { f["zones/data/db/hive.conf"] = file("[backup]\ngone = cold\n") }, "[backup] gone in zones/data/db/hive.conf matches no mount"},
		{"conflicting policies", func(f fstest.MapFS) {
			f["zones/data/web/web.container"] = file("[Container]\nImage=example/web:1\nVolume=db-data:/db:ro\n")
			f["zones/data/web/hive.conf"] = file("[backup]\ndb-data = disposable\n")
		}, "with different policies (cold, disposable)"},
		{"a retained volume an app declares", func(f fstest.MapFS) { f["zones/data/backup.conf"] = file("[retained]\ndb-data = cold\n") },
			"[retained] db-data in zones/data/backup.conf names a volume that an app declares"},
		{"nested sources", func(f fstest.MapFS) {
			f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\nVolume=/srv/cache/x:/x\n")
			f["zones/tools/clock/hive.conf"] = file("[backup]\nbind:/x = files\n")
		}, "/srv/cache/x (tools/clock, files) lies inside /srv/cache (data/web, disposable)"},
		{"an anonymous volume", func(f fstest.MapFS) {
			f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\nVolume=/data\n")
		},
			"Hive cannot identify the data behind an anonymous volume"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := host()
			tt.edit(f)
			in := observe(t, f)
			if _, err := ConfigStores(in.cfg, in.declared); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
	in := observe(t, host())
	filtered := in.declared
	filtered.Zone = "data"
	if _, err := ConfigStores(in.cfg, filtered); err == nil || !strings.Contains(err.Error(), "filtered") {
		t.Errorf("filtered inventory: %v", err)
	}
	stale := in.declared
	stale.Mounts = stale.Mounts[1:]
	if _, err := ConfigStores(in.cfg, stale); err == nil || !strings.Contains(err.Error(), "does not match the configuration") {
		t.Errorf("stale inventory: %v", err)
	}
}

// ConfigStores reads its inputs only.
func TestConfigStoresNoMutation(t *testing.T) {
	in, ref := richInputs(t), richInputs(t)
	if _, err := ConfigStores(in.cfg, in.declared); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(in.cfg, ref.cfg) || !reflect.DeepEqual(in.declared, ref.declared) {
		t.Error("ConfigStores changed its inputs")
	}
}

func TestValidateStoresAcceptsPlans(t *testing.T) {
	in := richInputs(t)
	for _, scope := range []Scope{{}, {Zone: "data"}, {Zone: "tools"}, {App: "clock"}} {
		p := in.build(scope)
		problems(t, p)
		valid(t, p)
	}
	// An empty plan is consistent too.
	valid(t, Plan{Apps: []App{}, Mounts: []Mount{}, Stores: []Store{}, Stops: []Stop{}})
}

func TestValidateStoresRefuses(t *testing.T) {
	in := richInputs(t)
	full := in.build(Scope{})
	problems(t, full)
	clockPlan := in.build(Scope{App: "clock"})
	hostPlan := observe(t, host()).build(Scope{})

	clone := func(p Plan) Plan {
		p.Apps, p.Mounts, p.Stores = slices.Clone(p.Apps), slices.Clone(p.Mounts), slices.Clone(p.Stores)
		p.Stops = slices.Clone(p.Stops)
		for i := range p.Stops {
			p.Stops[i].Apps = slices.Clone(p.Stops[i].Apps)
		}
		return p
	}
	storeAt := func(p *Plan, id string) *Store {
		i := slices.IndexFunc(p.Stores, func(s Store) bool { return s.ID == id })
		return &p.Stores[i]
	}
	mountOf := func(p *Plan, app, key string) *Mount {
		i := slices.IndexFunc(p.Mounts, func(m Mount) bool { return m.App == app && m.Key == key })
		return &p.Mounts[i]
	}
	for _, tt := range []struct {
		name string
		base Plan
		edit func(*Plan)
		want string
	}{
		{"both scopes", full, func(p *Plan) { p.Scope = Scope{App: "clock", Zone: "tools"} }, "both an app and a zone"},
		{"a store twice", full, func(p *Plan) { p.Stores = slices.Insert(p.Stores, 1, p.Stores[0]) }, "listed twice"},
		{"stores unsorted", full, func(p *Plan) { p.Stores[0], p.Stores[1] = p.Stores[1], p.Stores[0] }, "not sorted"},
		{"a store missing", full, func(p *Plan) { p.Stores = slices.Delete(p.Stores, 2, 3) }, `uses the store "data/volume/db-data", which the plan does not list`},
		{"a store unused", full, func(p *Plan) {
			p.Stores = append(p.Stores, Store{ID: "zz/volume/x", Zone: "zz", Kind: StoreVolume, Name: "x", Policy: PolicyCold})
		}, "no mount uses the store zz/volume/x"},
		{"an unknown kind", full, func(p *Plan) { storeAt(p, "data/volume/db-data").Kind = "tar" }, `unknown kind "tar"`},
		{"an ID unlike its fields", full, func(p *Plan) { storeAt(p, "data/volume/db-data").Name = "other" }, "is not named ZONE/volume/NAME"},
		{"a bad zone", full, func(p *Plan) {
			s := storeAt(p, "tools/volume/old")
			s.Zone, s.ID = "tools~", "tools~/volume/old"
		}, "is not named"},
		{"a bind target with ..", full, func(p *Plan) {
			s := storeAt(p, "data/bind/web/cache")
			s.Name, s.ID = "web/../cache", "data/bind/web/../cache"
		}, "is not named"},
		{"a store policy", full, func(p *Plan) { storeAt(p, "data/volume/db-data").Policy = "script" }, `has the policy "script"`},
		{"a cold bind", full, func(p *Plan) {
			storeAt(p, "data/bind/web/cache").Policy = PolicyCold
		}, "is a cold bind mount"},
		{"a volume with a path", full, func(p *Plan) { storeAt(p, "data/volume/db-data").Path = "/srv/db" }, "named volume with a host path"},
		{"a folder without a path", full, func(p *Plan) { storeAt(p, "tools/shared/books").Path = "" }, "no clean host path"},
		{"a relative path", full, func(p *Plan) { storeAt(p, "tools/shared/books").Path = "srv/books" }, "no clean host path"},
		{"an internal files folder", full, func(p *Plan) { storeAt(p, "tools/shared/books").External = false }, "external=false"},
		{"an external volume", full, func(p *Plan) { storeAt(p, "data/volume/web-data").External = true }, "external=true"},
		{"an external cold folder", full, func(p *Plan) { storeAt(p, "data/shared/music").External = true }, "external=true"},
		{"two stores of one data", full, func(p *Plan) {
			storeAt(p, "tools/shared/notes").Path = "/srv/books"
		}, "hold the same path /srv/books"},
		{"a moved path", full, func(p *Plan) { storeAt(p, "data/shared/music").Path = "/srv/other" }, "does not hold the data of its store data/shared/music"},
		{"a mount policy", full, func(p *Plan) { mountOf(p, "db", "db-data").Policy = "" }, `has the policy ""`},
		{"a mount and its store disagree", full, func(p *Plan) { mountOf(p, "web", "web-data").Policy = PolicyCold }, "is cold but its store data/volume/web-data is files"},
		{"a mount without a store", full, func(p *Plan) { mountOf(p, "web", "web-data").Store = "" }, `uses the store ""`},
		{"a mount on another store", full, func(p *Plan) { mountOf(p, "web", "web-data").Store = "data/volume/db-data" }, "is files but its store"},
		{"a runtime store", full, func(p *Plan) {
			i := slices.IndexFunc(p.Mounts, func(m Mount) bool { return m.Policy == PolicyRuntime })
			p.Mounts[i].Store = "tools/bind/clock/run/hive"
		}, "is runtime but not the Hive socket alone"},
		{"runtime data", full, func(p *Plan) { mountOf(p, "web", "bind:/cache").Policy = PolicyRuntime }, "is runtime"},
		{"a retained volume as files", full, func(p *Plan) {
			mountOf(p, "", "old").Policy = PolicyFiles
			storeAt(p, "tools/volume/old").Policy = PolicyFiles
		}, "may not have the policy files"},
		{"a larger name than a user's", full, func(p *Plan) {
			s := storeAt(p, "data/bind/web/cache")
			s.Name, s.ID = "zz/cache", "data/bind/zz/cache"
			for i := range p.Mounts {
				if p.Mounts[i].Store == "data/bind/web/cache" {
					p.Mounts[i].Store = s.ID
				}
			}
			slices.SortFunc(p.Stores, func(a, b Store) int { return strings.Compare(a.ID, b.ID) })
		}, "would name its store data/bind/web/cache, not data/bind/zz/cache"},
		{"a name no user has", full, func(p *Plan) {
			s := storeAt(p, "tools/volume/clock-data")
			s.Name, s.ID = "clock-a", "tools/volume/clock-a"
			mountOf(p, "clock", "clock-data").Store = s.ID
		}, "does not hold the data"},
		{"a smaller name than every user's", hostPlan, func(p *Plan) {
			s := storeAt(p, "data/bind/web/cache")
			s.Name, s.ID = "a/cache", "data/bind/a/cache"
			mountOf(p, "web", "bind:/cache").Store = s.ID
		}, "no mount of the plan is named data/bind/a/cache"},
		{"a smaller name with every user in the plan", full, func(p *Plan) {
			s := storeAt(p, "data/bind/web/cache")
			s.Name, s.ID = "a/cache", "data/bind/a/cache"
			for i := range p.Mounts {
				if p.Mounts[i].Store == "data/bind/web/cache" {
					p.Mounts[i].Store = s.ID
				}
			}
		}, "no mount of the plan is named data/bind/a/cache"},
		{"a mount out of scope", clockPlan, func(p *Plan) { p.Mounts = append(p.Mounts, full.Mounts[0]) }, "is out of the plan's scope"},
		{"a retained mount in an app scope", clockPlan, func(p *Plan) {
			p.Mounts = append(p.Mounts, *mountOf(&full, "", "old"))
		}, "is out of the plan's scope"},
		{"an app out of scope", clockPlan, func(p *Plan) { p.Apps = append(p.Apps, full.Apps[0]) }, "app data/db is out of the plan's scope"},
		{"a mount of no app", full, func(p *Plan) { p.Apps = slices.Delete(p.Apps, 0, 1) }, "belongs to no app of the plan"},
		{"an app twice", full, func(p *Plan) { p.Apps = append(p.Apps, p.Apps[0]) }, "listed twice"},
		{"no stops", full, func(p *Plan) { p.Stops = []Stop{} }, "the plan stops nothing, but its cold data needs data (db, web), tools (clock)"},
		{"a stop missing an app", full, func(p *Plan) { p.Stops[0].Apps = []string{"db"} }, "the plan stops data (db), tools (clock)"},
		{"apps unsorted", full, func(p *Plan) { p.Stops[0].Apps = []string{"web", "db"} }, "the plan stops data (web, db)"},
		{"an extra stop", full, func(p *Plan) { p.Stops = append(p.Stops, Stop{Zone: "zz", Apps: []string{"x"}}) }, "zz (x)"},
		{"a stopped app stopped", full, func(p *Plan) { p.Apps[1].State = "stopped" }, "needs data (db), tools (clock)"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := clone(tt.base)
			valid(t, p)
			tt.edit(&p)
			if err := ValidateStores(p); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}
