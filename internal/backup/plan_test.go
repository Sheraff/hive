package backup

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
)

// A synthetic host: zone data with a database exported by its own script,
// a web app with a cache and a shared folder, and zone tools.
func host() fstest.MapFS {
	f := fstest.MapFS{"Caddyfile": file("import sites/*.caddy\n")}
	app := func(zone, name, container, conf string) {
		dir := "zones/" + zone + "/" + name + "/"
		f[dir+name+".container"] = file("[Container]\nImage=example/" + name + ":1\n" + container)
		if conf != "" {
			f[dir+"hive.conf"] = file(conf)
		}
	}
	app("data", "db", "Volume=db-data:/var/lib/db\nSecret=db:password\n", "[backup]\ndb-data = script\n")
	f["zones/data/db/backup.sh"] = file("#!/bin/sh\ndump > \"$HIVE_BACKUP_DIR/db.sql\"\n")
	f["zones/data/db/verify.sh"] = file("#!/bin/sh\ntest -s \"$HIVE_BACKUP_DIR/db.sql\"\n")
	app("data", "web", "[Unit]\nAssertPathIsMountPoint=/var/lib/hive/folders/web/music\n[Container]\nUser=1000:1000\n"+
		"Volume=web-data:/data\nVolume=/srv/cache:/cache\nVolume=/var/lib/hive/folders/web/music:/music:ro\n",
		"[folders]\nmusic = /srv/music\n[backup]\nweb-data = files\nbind:/cache = disposable\nfolder:music = files\n")
	app("tools", "clock", "", "")
	return f
}

func file(s string) *fstest.MapFile { return &fstest.MapFile{Data: []byte(s)} }

// inputs is a consistent, healthy observation of the configuration.
type inputs struct {
	cfg      *config.Config
	desired  *plan.Desired
	declared look.Storage
	zones    []look.StorageZone // live volumes before Compare
	views    []look.LiveView
	status   look.Status
}

func observe(t *testing.T, f fstest.MapFS) *inputs {
	t.Helper()
	cfg, problems := config.Load(f)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	ids := map[string]int{}
	for i, z := range cfg.Zones {
		ids[z.Name] = 2001 + i
	}
	owner := plan.Owner{Name: "ada", Found: true, UID: 1000, GID: 1000, Home: "/home/ada"}
	d, problems := plan.Build(cfg, ids, nil, "", plan.Sharing{Owner: owner, Config: "/srv/hive"})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	in := &inputs{cfg: cfg, desired: d, views: []look.LiveView{}}
	in.declared, _ = look.InspectStorage("/srv/hive", d, "", "")
	in.status = look.Status{Config: "/srv/hive"}
	for _, z := range cfg.Zones {
		lz := look.StorageZone{Zone: z.Name, Volumes: []look.LiveVolume{}}
		sz := look.Zone{Name: z.Name, User: "hive-" + z.Name, UID: ids[z.Name], State: look.ZoneRunning}
		for _, a := range z.Apps {
			for _, v := range a.Volumes {
				if v.Kind != config.VolumeNamed {
					continue
				}
				access, _ := access(v.Options, v.Kind)
				in.reference(&lz, v.Source, look.VolumeUse{Container: a.Name, State: "running", Target: v.Target, Access: access})
			}
			for _, folder := range a.Folders {
				mode := "rw"
				if folder.ReadOnly {
					mode = "ro"
				}
				in.views = append(in.views, look.LiveView{View: a.Name + "/" + folder.Name, Access: mode})
			}
			sz.Apps = append(sz.Apps, look.App{Name: a.Name, Zone: z.Name, State: look.Running, Quadlet: look.QuadletMatching,
				Image: "example.org/" + a.Name + ":1", ImageID: "image-" + a.Name,
				Container: &look.Container{Name: a.Name, ID: "ctr-" + a.Name, State: "running", StartedAt: 1700000000},
				Release:   &look.Release{VerifiedDigest: "sha256:" + a.Name}})
		}
		in.zones = append(in.zones, lz)
		in.status.Zones = append(in.status.Zones, sz)
	}
	return in
}

func (in *inputs) reference(z *look.StorageZone, name string, use look.VolumeUse) {
	i := slices.IndexFunc(z.Volumes, func(v look.LiveVolume) bool { return v.Name == name })
	if i < 0 {
		i = len(z.Volumes)
		z.Volumes = append(z.Volumes, look.LiveVolume{Name: name, Present: true, Comparison: "unknown", Claims: []look.VolumeUse{}, References: []look.VolumeUse{}})
	}
	z.Volumes[i].References = append(z.Volumes[i].References, use)
}

func (in *inputs) zone(name string) *look.StorageZone {
	return &in.zones[slices.IndexFunc(in.zones, func(z look.StorageZone) bool { return z.Zone == name })]
}

func (in *inputs) statusApp(name string) *look.App {
	for i := range in.status.Zones {
		for j := range in.status.Zones[i].Apps {
			if a := &in.status.Zones[i].Apps[j]; a.Name == name {
				return a
			}
		}
	}
	return nil
}

// build compares a fresh copy of the live inventory, as the CLI does.
func (in *inputs) build(scope Scope) Plan {
	data, _ := json.Marshal(look.LiveStorage{Source: "service", Complete: true, Zones: in.zones, ViewSource: "mountinfo", Views: in.views})
	var live look.LiveStorage
	if err := json.Unmarshal(data, &live); err != nil {
		panic(err)
	}
	live.Compare(in.declared)
	live.CompareViews(in.desired)
	return Build(in.cfg, in.declared, live, in.status, scope)
}

func problems(t *testing.T, p Plan, want ...string) {
	t.Helper()
	all := strings.Join(p.Problems, "\n")
	if len(want) == 0 && len(p.Problems) > 0 {
		t.Fatalf("unexpected problems:\n%s", all)
	}
	for _, w := range want {
		if !strings.Contains(all, w) {
			t.Errorf("no problem mentions %q in:\n%s", w, all)
		}
	}
}

func mount(p Plan, app, key string) *Mount {
	for i := range p.Mounts {
		if p.Mounts[i].App == app && p.Mounts[i].Key == key {
			return &p.Mounts[i]
		}
	}
	return nil
}

func TestBuildHealthyHost(t *testing.T) {
	in := observe(t, host())
	p := in.build(Scope{})
	problems(t, p)
	if p.ConfigSHA256 != in.cfg.BackupDigest() || len(p.ConfigSHA256) != 64 {
		t.Errorf("config digest %q", p.ConfigSHA256)
	}
	if len(p.Apps) != 3 || len(p.Jobs) != 1 {
		t.Fatalf("apps %+v jobs %+v", p.Apps, p.Jobs)
	}
	j := p.Jobs[0]
	if j.Zone != "data" || j.App != "db" || !slices.Equal(j.Keys, []string{"db:db-data"}) || len(j.PrepareSHA256) != 64 || len(j.VerifySHA256) != 64 || !strings.Contains(string(j.Prepare), "dump") {
		t.Errorf("job %+v", j)
	}
	db := p.Apps[0]
	if db.Name != "db" || db.ContainerID != "ctr-db" || db.ImageID != "image-db" || db.ReleaseDigest != "sha256:db" || db.Image != "example/db:1" ||
		db.ZoneUID != 2001 || db.Job != "app" || !slices.Equal(db.Secrets, []string{"password"}) {
		t.Errorf("db %+v", db)
	}
	if web := p.Apps[1]; web.User != "1000:1000" || web.Job != "" {
		t.Errorf("web %+v", web)
	}
	if m := mount(p, "web", "folder:music"); m == nil || m.Path != "/srv/music" || m.View != "/var/lib/hive/folders/web/music" || m.Policy != "files" || m.Access != "ro" || m.Live != "ro" {
		t.Errorf("shared folder %+v", m)
	}
	if m := mount(p, "web", "bind:/cache"); m == nil || m.Path != "/srv/cache" || m.Policy != "disposable" {
		t.Errorf("bind %+v", m)
	}
	if m := mount(p, "db", "db-data"); m == nil || m.Live != "matching" || !strings.HasSuffix(m.Path, "/db-data/_data") || m.Policy != "script" {
		t.Errorf("volume %+v", m)
	}

	data, _ := json.Marshal(p)
	for _, leak := range []string{"dump", "HIVE_BACKUP_DIR", "Prepare\""} {
		if strings.Contains(string(data), leak) {
			t.Errorf("plan JSON contains %q: %s", leak, data)
		}
	}
	for _, field := range []string{`"configSHA256"`, `"prepareSHA256"`, `"problems":[]`, `"scope":{}`} {
		if !strings.Contains(string(data), field) {
			t.Errorf("plan JSON lacks %s: %s", field, data)
		}
	}
}

func TestSameInputs(t *testing.T) {
	in := observe(t, host())
	p := in.build(Scope{})
	if !p.SameInputs(in.build(Scope{})) {
		t.Fatal("identical inputs differ")
	}
	in.status.Time = in.status.Time.Add(1e9)
	in.statusApp("db").CPUPercent = new(float64)
	if !p.SameInputs(in.build(Scope{})) {
		t.Fatal("volatile status changed the plan")
	}
	in.statusApp("db").Container.ID = "ctr-replaced"
	if p.SameInputs(in.build(Scope{})) {
		t.Fatal("a replaced container kept the plan")
	}
	other := in.build(Scope{})
	changed := observe(t, host())
	changed.cfg.Zones[0].Apps[0].Hooks.Prepare = []byte("#!/bin/sh\nother\n")
	if p.SameInputs(changed.build(Scope{})) {
		t.Fatal("a changed script kept the plan")
	}
	tampered := other
	tampered.Jobs = slices.Clone(other.Jobs)
	tampered.Jobs[0].Prepare = []byte("x")
	if other.SameInputs(tampered) {
		t.Fatal("script bytes ignored")
	}
}

func TestBuildPolicyProblems(t *testing.T) {
	f := host()
	f["zones/data/web/hive.conf"] = file("[folders]\nmusic = /srv/music\n[backup]\nweb-data = files\nold-data = files\nbind:/run/hive = files\n")
	in := observe(t, f)
	p := in.build(Scope{})
	problems(t, p,
		`data/web: no backup policy for the bind mount /srv/cache at /cache. Add one line under [backup] in zones/data/web/hive.conf: "bind:/cache = script" when backup.sh exports it (the safe choice for a live database), "bind:/cache = files" when the external backup can copy /srv/cache as files, or "bind:/cache = disposable" to leave it out.`,
		`no backup policy for the shared folder music (/srv/music)`,
		"[backup] old-data in zones/data/web/hive.conf matches no mount",
		"[backup] bind:/run/hive", "holds nothing to back up")
	// Unrelated problems do not block independent scopes.
	problems(t, in.build(Scope{App: "db"}))
	problems(t, in.build(Scope{Zone: "tools"}))
	problems(t, in.build(Scope{Zone: "data"}), "old-data")
	// A refused plan still records what restore needs.
	if m := mount(p, "web", "web-data"); m == nil || m.Policy != "files" {
		t.Errorf("mount %+v", m)
	}
}

func TestBuildScope(t *testing.T) {
	in := observe(t, host())
	p := in.build(Scope{App: "web"})
	problems(t, p)
	if len(p.Apps) != 1 || p.Apps[0].Name != "web" || len(p.Jobs) != 0 || len(p.Mounts) != 3 {
		t.Errorf("scoped plan %+v", p)
	}
	if p := in.build(Scope{Zone: "data"}); len(p.Apps) != 2 || len(p.Jobs) != 1 {
		t.Errorf("zone plan %+v", p)
	}
	problems(t, in.build(Scope{App: "nope"}), `No app "nope"`, "hive list")
	problems(t, in.build(Scope{Zone: "nope"}), `No zone "nope"`)
	problems(t, in.build(Scope{App: "db", Zone: "data"}), "either --app or --zone")
	if p := Build(nil, look.Storage{}, look.LiveStorage{}, look.Status{}, Scope{}); len(p.Problems) != 1 || !strings.Contains(p.Problems[0], "hive validate") {
		t.Errorf("nil config %+v", p)
	}
	filtered := in.declared
	filtered.App = "db"
	live := look.LiveStorage{Zone: "data"}
	p = Build(in.cfg, filtered, live, look.Status{App: "db"}, Scope{})
	problems(t, p, "declared storage inventory is filtered", "live storage inventory is filtered", "status is filtered")
}

func TestBuildCoordinatedZone(t *testing.T) {
	f := host()
	delete(f, "zones/data/db/backup.sh")
	delete(f, "zones/data/db/verify.sh")
	f["zones/data/backup.sh"] = file("#!/bin/sh\nexport-all\n")
	f["zones/data/web/hive.conf"] = file("[folders]\nmusic = /srv/music\n[backup]\nweb-data = script\nbind:/cache = disposable\nfolder:music = files\n")
	in := observe(t, f)
	p := in.build(Scope{Zone: "data"})
	problems(t, p)
	if len(p.Jobs) != 1 || p.Jobs[0].App != "" || !slices.Equal(p.Jobs[0].Apps, []string{"db", "web"}) ||
		!slices.Equal(p.Jobs[0].Keys, []string{"db:db-data", "web:web-data"}) || p.Jobs[0].VerifySHA256 != "" {
		t.Fatalf("jobs %+v", p.Jobs)
	}
	if p.Apps[1].Job != "zone" {
		t.Errorf("web %+v", p.Apps[1])
	}
	p = in.build(Scope{App: "db"})
	problems(t, p, "data/db: zone data exports all its apps together with zones/data/backup.sh. Use --zone data.")
	if len(p.Jobs) != 0 {
		t.Errorf("app scope ran the zone job: %+v", p.Jobs)
	}

	f["zones/data/db/backup.sh"] = file("#!/bin/sh\n")
	problems(t, observe(t, f).build(Scope{}), "Both zones/data/backup.sh and scripts in zones/data/db/ exist")
}

func TestBuildScriptProblems(t *testing.T) {
	f := host()
	delete(f, "zones/data/db/backup.sh")
	f["zones/tools/clock/backup.sh"] = file("#!/bin/sh\n")
	f["zones/tools/verify.sh"] = file("#!/bin/sh\n")
	f["zones/data/web/backup.sh"] = file("")
	p := observe(t, f).build(Scope{})
	problems(t, p,
		"data/db: db:db-data use script but zones/data/db/backup.sh does not exist",
		"zones/data/db/verify.sh has no zones/data/db/backup.sh",
		"tools/clock: zones/tools/clock/backup.sh exists but no [backup] entry uses script",
		"zones/tools/verify.sh has no zones/tools/backup.sh",
		"zones/data/web/backup.sh is empty")
	if len(p.Jobs) != 0 {
		t.Errorf("jobs %+v", p.Jobs)
	}
}

func TestBuildSharedVolume(t *testing.T) {
	f := host()
	f["zones/data/web/web.container"] = file("[Container]\nImage=example/web:1\nVolume=db-data:/db:ro\n")
	f["zones/data/web/hive.conf"] = file("[backup]\ndb-data = files\n")
	in := observe(t, f)
	problems(t, in.build(Scope{}), "volume data/db-data is shared by data/db, data/web with different policies (script, files)")

	f["zones/data/web/hive.conf"] = file("[backup]\ndb-data = script\n")
	f["zones/data/web/backup.sh"] = file("#!/bin/sh\n")
	p := observe(t, f).build(Scope{App: "web"})
	problems(t, p, "would be exported once per app. Export it once with zones/data/backup.sh")
	if m := mount(p, "web", "db-data"); m == nil || !slices.Equal(m.SharedWith, []string{"data/db"}) || m.Access != "ro" {
		t.Errorf("mount %+v", m)
	}
}

func TestBuildLiveVolumes(t *testing.T) {
	t.Run("retained", func(t *testing.T) {
		in := observe(t, host())
		in.reference(in.zone("data"), "old-data", look.VolumeUse{})
		in.zone("data").Volumes[len(in.zone("data").Volumes)-1].References = []look.VolumeUse{}
		problems(t, in.build(Scope{Zone: "data"}), `Zone data keeps volume old-data that no app declares. Declare it in the app that owns it, or classify it under [retained] in zones/data/backup.conf: "old-data = files" when its files can be copied as they are (no running database uses it)`)
		problems(t, in.build(Scope{App: "db"}))

		f := host()
		f["zones/data/backup.conf"] = file("[retained]\nold-data = disposable\ngone = files\ndb-data = files\n")
		in2 := observe(t, f)
		in2.zones = in.zones
		p := in2.build(Scope{Zone: "data"})
		problems(t, p, "[retained] gone in zones/data/backup.conf matches no volume of zone data", "[retained] db-data in zones/data/backup.conf names a volume that an app declares")
		if m := mount(p, "", "old-data"); m == nil || m.Policy != "disposable" || m.Live != "retained" || !strings.HasSuffix(m.Path, "/volumes/old-data/_data") {
			t.Errorf("retained mount %+v", m)
		}
		if p := in2.build(Scope{App: "db"}); mount(p, "", "old-data") != nil {
			t.Error("app scope lists retained volumes")
		}
	})
	t.Run("unexpected reference", func(t *testing.T) {
		in := observe(t, host())
		in.reference(in.zone("data"), "db-data", look.VolumeUse{Container: "web", State: "exited", Target: "/old", Access: "rw"})
		p := in.build(Scope{App: "web"})
		problems(t, p, "Volume data/db-data is used by containers or targets that differ from the configuration")
	})
	t.Run("missing", func(t *testing.T) {
		in := observe(t, host())
		in.zone("data").Volumes = slices.DeleteFunc(in.zone("data").Volumes, func(v look.LiveVolume) bool { return v.Name == "db-data" })
		problems(t, in.build(Scope{App: "db"}), "Volume data/db-data does not exist yet. Deploy and start db with hive apply --zone data")
		problems(t, in.build(Scope{App: "web"}))
	})
	t.Run("incomplete", func(t *testing.T) {
		in := observe(t, host())
		in.zones = slices.DeleteFunc(in.zones, func(z look.StorageZone) bool { return z.Zone == "data" })
		problems(t, in.build(Scope{App: "db"}), "No complete storage inventory for zone data")
		problems(t, in.build(Scope{Zone: "tools"}))
		in.zones = append(in.zones, look.StorageZone{Zone: "ghost", Volumes: []look.LiveVolume{}})
		problems(t, in.build(Scope{}), "Zone ghost has Podman storage but no configuration")
		problems(t, in.build(Scope{Zone: "tools"}))
	})
}

func TestBuildMountOptions(t *testing.T) {
	f := host()
	f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\nVolume=clock-data:/data:U\nVolume=clock-ro:/ro:ro,U\n")
	f["zones/tools/clock/hive.conf"] = file("[backup]\nclock-data = files\nclock-ro = disposable\n")
	in := observe(t, f)
	p := in.build(Scope{App: "clock"})
	problems(t, p)
	if m := mount(p, "clock", "clock-data"); m == nil || !m.Chown || m.Access != "rw" || m.Live != "matching" {
		t.Errorf("chown mount %+v", m)
	}
	// :U is accepted only when the live references agree.
	in.zone("tools").Volumes[1].References[0].Access = "rw"
	problems(t, in.build(Scope{App: "clock"}), "Volume tools/clock-ro is used by containers or targets that differ")

	for _, tt := range []struct{ line, key, want string }{
		{"Volume=clock-data:/data:Z", "clock-data", `the options "Z" on /data are not supported`},
		{"Volume=/srv/clock:/data:U", "bind:/data", `the options "U" on /data are not supported`},
		{"Volume=/data", "", "Hive cannot identify the data behind an anonymous volume at /data"},
		{"Mount=type=tmpfs,destination=/tmp", "", "Hive cannot identify the data behind a Mount= line Hive cannot parse"},
		{"Volume=clock.volume:/data", "", "the .volume unit"},
	} {
		f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\n" + tt.line + "\n")
		conf := ""
		if tt.key != "" {
			conf = "[backup]\n" + tt.key + " = files\n"
		}
		f["zones/tools/clock/hive.conf"] = file(conf)
		problems(t, observe(t, f).build(Scope{App: "clock"}), tt.want)
	}
}

func TestBuildSocketIsRuntime(t *testing.T) {
	f := host()
	f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\n" + config.SocketLine + "\n")
	f["zones/tools/clock/hive.conf"] = file("[rights]\nmay = update\n")
	p := observe(t, f).build(Scope{App: "clock"})
	problems(t, p)
	if len(p.Mounts) != 1 || p.Mounts[0].Policy != PolicyRuntime || p.Mounts[0].Key != "" {
		t.Errorf("mounts %+v", p.Mounts)
	}
}

func TestBuildViews(t *testing.T) {
	in := observe(t, host())
	in.views[0].Access = "rw"
	problems(t, in.build(Scope{App: "web"}), "data/web: the view of music is rw on the host but declared ro")
	in = observe(t, host())
	in.views = nil
	problems(t, in.build(Scope{App: "web"}), "Shared folder views are unknown, so views left mounted cannot be ruled out")
	problems(t, in.build(Scope{App: "db"}))
	in = observe(t, host())
	in.views = append(in.views, look.LiveView{View: "db/old", Access: "ro"})
	problems(t, in.build(Scope{App: "db"}), "The undeclared view db/old is still mounted")
	problems(t, in.build(Scope{App: "web"}))
}

func TestBuildStatus(t *testing.T) {
	for _, tt := range []struct {
		name  string
		edit  func(*inputs)
		scope Scope
		want  string
	}{
		{"pending release", func(in *inputs) { in.statusApp("db").Release.Pending = true }, Scope{App: "db"}, "Deployment pending. Back up after the release settles. Check hive release status --app db."},
		{"recovery", func(in *inputs) { in.statusApp("web").Release.RecoveryRequired = true }, Scope{App: "web"}, "Recovery required."},
		{"no container", func(in *inputs) { in.statusApp("web").Container = nil }, Scope{App: "web"}, "data/web: has no container. Start it with hive apply --app web"},
		{"stopped export", func(in *inputs) {
			a := in.statusApp("db")
			a.State, a.Container.State = look.Stopped, "exited"
		}, Scope{App: "db"}, "data/db: is stopped, but its export needs it running"},
		{"changed quadlet", func(in *inputs) { in.statusApp("db").Quadlet = look.QuadletChanged }, Scope{App: "db"}, "installed .container file is changed. Preview with hive apply --app db --dry-run"},
		{"zone stopped", func(in *inputs) { in.status.Zones[0].State = look.ZoneStopped }, Scope{App: "web"}, "Zone data is stopped. Check hive status --zone data."},
		{"zone missing", func(in *inputs) { in.status.Zones[0].State = look.ZoneMissing }, Scope{App: "web"}, "Preview zone creation with hive apply --zone data --dry-run."},
		{"strays", func(in *inputs) { in.status.Zones[0].Strays = []string{"old"} }, Scope{Zone: "data"}, "Containers old run in zone data without configuration"},
		{"config error", func(in *inputs) { in.status.ConfigError = "bad file." }, Scope{App: "clock"}, "could not read the configuration: bad file."},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := observe(t, host())
			tt.edit(in)
			problems(t, in.build(tt.scope), tt.want)
		})
	}
	// A stopped app without script data keeps its recorded identity, and
	// strays do not block one app.
	in := observe(t, host())
	a := in.statusApp("web")
	a.State, a.Container.State = look.Stopped, "exited"
	in.status.Zones[0].Strays = []string{"old"}
	p := in.build(Scope{App: "web"})
	problems(t, p)
	if p.Apps[0].State != look.Stopped || p.Apps[0].ContainerID != "ctr-web" {
		t.Errorf("app %+v", p.Apps[0])
	}
}

// live is the inventory as the service sends it, before any comparison.
func (in *inputs) live() look.LiveStorage {
	data, _ := json.Marshal(look.LiveStorage{Source: "service", Complete: true, Zones: in.zones, ViewSource: "mountinfo", Views: in.views})
	var live look.LiveStorage
	if err := json.Unmarshal(data, &live); err != nil {
		panic(err)
	}
	return live
}

func TestBuildIncompleteInventory(t *testing.T) {
	in := observe(t, host())
	compared := func(edit func(*look.LiveStorage)) Plan {
		live := in.live()
		edit(&live)
		live.Compare(in.declared)
		live.CompareViews(in.desired)
		return Build(in.cfg, in.declared, live, in.status, Scope{})
	}
	// Complete=false with no reason given is still incomplete.
	p := Build(in.cfg, in.declared, func() look.LiveStorage { l := in.live(); l.Complete = false; return l }(), in.status, Scope{App: "clock"})
	problems(t, p, "The live storage inventory is incomplete")
	problems(t, compared(func(l *look.LiveStorage) { l.Complete = false }), "The service reported an incomplete storage inventory")

	// An uncompared inventory cannot pass: claims, comparisons and declared
	// views are missing.
	p = Build(in.cfg, in.declared, in.live(), in.status, Scope{})
	problems(t, p, "Volume data/db-data cannot be compared")

	// A configured zone absent from the inventory, even one without volumes.
	in.zones = slices.DeleteFunc(in.zones, func(z look.StorageZone) bool { return z.Zone == "tools" })
	p = in.build(Scope{Zone: "tools"})
	problems(t, p, "No live storage inventory for zone tools")
	problems(t, in.build(Scope{App: "db"}))

	// A declared volume absent from a complete zone, without Compare.
	in = observe(t, host())
	live := in.live()
	live.Zones[0].Volumes = slices.DeleteFunc(live.Zones[0].Volumes, func(v look.LiveVolume) bool { return v.Name == "web-data" })
	live.CompareViews(in.desired)
	problems(t, Build(in.cfg, in.declared, live, in.status, Scope{App: "web"}), "data/web: the live storage inventory does not list volume web-data")

	// Malformed: a zone or volume listed twice.
	in = observe(t, host())
	in.zones = append(in.zones, look.StorageZone{Zone: "tools", Volumes: []look.LiveVolume{}})
	problems(t, in.build(Scope{App: "clock"}), "lists zone tools twice")
	in = observe(t, host())
	in.zone("data").Volumes = append(in.zone("data").Volumes, in.zone("data").Volumes[0])
	problems(t, in.build(Scope{App: "db"}), "lists volume data/db-data twice")
}

func TestBuildViewsUnknownWithoutFolders(t *testing.T) {
	in := observe(t, host())
	live := in.live()
	live.ViewSource, live.Views = "", nil
	live.Compare(in.declared)
	// Not compared with CompareViews: the planner still refuses.
	for _, scope := range []Scope{{}, {Zone: "tools"}, {App: "web"}} {
		problems(t, Build(in.cfg, in.declared, live, in.status, scope), "Shared folder views are unknown")
	}
	problems(t, Build(in.cfg, in.declared, live, in.status, Scope{App: "clock"}))
	// An undeclared view is found without CompareViews too.
	live = in.live()
	live.Views = append(live.Views, look.LiveView{View: "clock/old", Access: "rw"})
	live.Compare(in.declared)
	problems(t, Build(in.cfg, in.declared, live, in.status, Scope{App: "clock"}), "The undeclared view clock/old is still mounted")
}

func TestBuildStrayApps(t *testing.T) {
	in := observe(t, host())
	in.status.Zones[1].Apps = append(in.status.Zones[1].Apps, look.App{Name: "old", Zone: "tools", Quadlet: look.QuadletInstalled})
	problems(t, in.build(Scope{Zone: "tools"}), "App old is installed in zone tools without configuration")
	problems(t, in.build(Scope{App: "clock"}))
	in.status.Zones = append(in.status.Zones, look.Zone{Name: "ghost", State: look.ZoneRunning})
	problems(t, in.build(Scope{}), "Zone ghost is installed without configuration")
	problems(t, in.build(Scope{Zone: "data"}))
}

func TestBuildMissingImageID(t *testing.T) {
	in := observe(t, host())
	in.statusApp("web").ImageID = ""
	problems(t, in.build(Scope{App: "web"}), "data/web: the image of its container is unknown")
	problems(t, in.build(Scope{App: "db"}))
}

func TestBuildRetainedPathWithoutDeclaredVolume(t *testing.T) {
	f := host()
	f["zones/tools/backup.conf"] = file("[retained]\nold = files\n")
	in := observe(t, f)
	in.reference(in.zone("tools"), "old", look.VolumeUse{})
	in.zone("tools").Volumes[0].References = []look.VolumeUse{}
	p := in.build(Scope{Zone: "tools"})
	problems(t, p)
	if m := mount(p, "", "old"); m == nil || m.Path != "/var/lib/hive/zones/tools/.local/share/containers/storage/volumes/old/_data" || m.Policy != "files" {
		t.Errorf("retained mount %+v", m)
	}
	// A declared path outside the convention makes the location unknown.
	if path := volumePath("tools", "old", []Mount{{Zone: "tools", App: "clock", Kind: config.VolumeNamed, Name: "x", Path: "/elsewhere/x/_data"}}); path != "" {
		t.Errorf("guessed %q", path)
	}
}

func TestBuildContainerUser(t *testing.T) {
	f := host()
	f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\nUser=daemon\nGroup=100\n")
	p := observe(t, f).build(Scope{App: "clock"})
	if a := p.Apps[0]; a.User != "daemon" || a.Group != "100" {
		t.Errorf("app %+v", a)
	}
	f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\nUser=daemon\nPodmanArgs=--user=0\n")
	if a := observe(t, f).build(Scope{App: "clock"}).Apps[0]; a.User != "" || a.Group != "" {
		t.Errorf("guessed a user: %+v", a)
	}
	if a := observe(t, host()).build(Scope{App: "db"}).Apps[0]; a.User != "" {
		t.Errorf("image user invented: %+v", a)
	}
}

func TestBuildNestedSources(t *testing.T) {
	f := host()
	set := func(container, conf string) {
		f["zones/tools/clock/clock.container"] = file("[Container]\nImage=example/clock:1\n" + container)
		f["zones/tools/clock/hive.conf"] = file(conf)
	}
	// A copied path below an excluded one, in two apps of two zones.
	set("Volume=/srv/data/clock:/clock\n", "[backup]\nbind:/clock = files\n")
	f["zones/data/web/web.container"] = file("[Container]\nImage=example/web:1\nVolume=/srv/data:/data\n")
	f["zones/data/web/hive.conf"] = file("[backup]\nbind:/data = disposable\n")
	in := observe(t, f)
	want := "/srv/data/clock (tools/clock, files) lies inside /srv/data (data/web, disposable)"
	problems(t, in.build(Scope{}), want)
	problems(t, in.build(Scope{App: "clock"}), want)
	problems(t, in.build(Scope{Zone: "data"}), want)
	problems(t, in.build(Scope{App: "db"}))

	// The inverse: a live export below a copied path.
	f["zones/data/web/hive.conf"] = file("[backup]\nbind:/data = files\n")
	set("Volume=/srv/data/db:/db\n", "[backup]\nbind:/db = script\n")
	f["zones/tools/clock/backup.sh"] = file("#!/bin/sh\ndump\n")
	problems(t, observe(t, f).build(Scope{App: "clock"}), "/srv/data/db (tools/clock, script) lies inside /srv/data (data/web, files)")

	// Nested copies of one policy are compatible.
	delete(f, "zones/tools/clock/backup.sh")
	set("Volume=/srv/data/clock:/clock\n", "[backup]\nbind:/clock = files\n")
	problems(t, observe(t, f).build(Scope{}))

	// Podman's storage of a zone is not a bind source Hive can classify.
	set("Volume=/var/lib/hive/zones/data/.local/share/containers/storage/volumes/db-data/_data:/db\n", "[backup]\nbind:/db = files\n")
	problems(t, observe(t, f).build(Scope{App: "clock"}), "reaches into Podman's storage of a zone")
}

func TestBuildEmptyHooks(t *testing.T) {
	f := host()
	f["zones/data/db/backup.sh"] = file(" \n\t\n")
	f["zones/data/db/verify.sh"] = file("")
	problems(t, observe(t, f).build(Scope{App: "db"}), "zones/data/db/backup.sh is empty", "zones/data/db/verify.sh is empty")
	f = host()
	delete(f, "zones/data/db/backup.sh")
	delete(f, "zones/data/db/verify.sh")
	f["zones/data/backup.sh"] = file("#!/bin/sh\nexport\n")
	f["zones/data/verify.sh"] = file("\n")
	f["zones/data/web/hive.conf"] = file("[folders]\nmusic = /srv/music\n[backup]\nweb-data = files\nbind:/cache = disposable\nfolder:music = files\n")
	problems(t, observe(t, f).build(Scope{Zone: "data"}), "zones/data/verify.sh is empty")
}

func TestPlanConfigRevision(t *testing.T) {
	p := observe(t, host()).build(Scope{})
	data, _ := json.Marshal(p)
	if strings.Contains(string(data), "configRevision") {
		t.Errorf("empty revision in JSON: %s", data)
	}
	q := p
	q.ConfigRevision = "0123abc"
	if data, _ := json.Marshal(q); !strings.Contains(string(data), `"configRevision":"0123abc"`) || p.SameInputs(q) {
		t.Errorf("revision %s", data)
	}
}
