package backup

import (
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
)

// fullPlan sets every field, so that a field added later is tested too.
func fullPlan() Plan {
	return Plan{
		Scope: Scope{App: "web", Zone: "data"}, ConfigSHA256: "config", ConfigRevision: "revision",
		Apps: []App{{Zone: "data", Name: "web", ZoneUser: "hive-data", ZoneUID: 2001, Image: "example/web:1", RunningImage: "example.org/web:1",
			ImageID: "image", Version: "1.2", ReleaseDigest: "release", LocalImage: true, PreviousImageID: "previous", PinnedDigest: "pin",
			ContainerID: "container", StartedAt: 1700000000, State: "running", User: "1000", Group: "1000", Secrets: []string{"password"}, Network: "host"}},
		Mounts: []Mount{{Zone: "data", App: "web", Kind: "shared", Key: "folder:music", Name: "music", Path: "/srv/music", Target: "/music",
			View: "/views/web/music", Access: "ro", Chown: true, Policy: PolicyFiles, Store: "data/shared/music", Live: "ro", SharedWith: []string{"data/db"}}},
		Stores: []Store{{ID: "data/shared/music", Zone: "data", Kind: StoreShared, Name: "music", Path: "/srv/music", Policy: PolicyFiles, External: true}},
		Stops:  []Stop{{Zone: "data", Apps: []string{"web"}}},
	}
}

// leaves calls visit for every settable scalar under v, and for every list
// that can grow, with the path of its fields.
func leaves(v reflect.Value, path string, visit func(path string, change func())) {
	switch v.Kind() {
	case reflect.Struct:
		for i := range v.NumField() {
			leaves(v.Field(i), strings.TrimPrefix(path+"."+v.Type().Field(i).Name, "."), visit)
		}
	case reflect.Slice:
		visit(path+"+", func() { v.Set(reflect.Append(v, reflect.Zero(v.Type().Elem()))) })
		for i := range v.Len() {
			leaves(v.Index(i), path, visit)
		}
	case reflect.String:
		visit(path, func() { v.SetString(v.String() + "x") })
	case reflect.Int, reflect.Int64:
		visit(path, func() { v.SetInt(v.Int() + 1) })
	case reflect.Bool:
		visit(path, func() { v.SetBool(!v.Bool()) })
	case reflect.Pointer:
		visit(path, func() { v.Set(reflect.New(v.Type().Elem())) })
	default:
		panic("unhandled field " + path)
	}
}

func TestPlanSHA256(t *testing.T) {
	want := fullPlan().SHA256()
	// The digest is an interface between a plan and a later prepare. A new
	// value here means that approvals given to an older Hive are refused.
	if want != "23f0c133a5d728a5f7c2f027278738bd2ddd44b733bd580b3f576caac2e86c5f" {
		t.Errorf("digest %s", want)
	}
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(want) {
		t.Fatalf("digest %q", want)
	}
	var paths []string
	p := fullPlan()
	leaves(reflect.ValueOf(&p).Elem(), "", func(path string, _ func()) { paths = append(paths, path) })
	if len(paths) < 45 {
		t.Fatalf("only %d fields: %v", len(paths), paths)
	}
	for i, path := range paths {
		p := fullPlan()
		n := 0
		leaves(reflect.ValueOf(&p).Elem(), "", func(_ string, change func()) {
			if n++; n == i+1 {
				change()
			}
		})
		got := p.SHA256()
		switch path {
		case "ConfigRevision":
			if got != want {
				t.Error("a commit of the same content changed the digest")
			}
		case "Problems+", "Failure":
			if got != "" {
				t.Errorf("a plan with %s has the digest %q", path, got)
			}
		default:
			if got == want || got == "" {
				t.Errorf("a change of %s gives the digest %q", path, got)
			}
		}
	}
}

// Absent and empty lists are one spelling: a decoded plan, or one a caller
// tidied up, keeps its digest.
func TestPlanSHA256EmptyLists(t *testing.T) {
	a := Plan{ConfigSHA256: "config", Stops: []Stop{{Zone: "data"}}}
	b := Plan{ConfigSHA256: "config", Apps: []App{}, Mounts: []Mount{}, Stores: []Store{}, Stops: []Stop{{Zone: "data", Apps: []string{}}}, Problems: []string{}}
	if a.SHA256() == "" || a.SHA256() != b.SHA256() {
		t.Errorf("%q and %q", a.SHA256(), b.SHA256())
	}
}

func TestBuildDigest(t *testing.T) {
	in := observe(t, host())
	want := in.build(Scope{}).SHA256()
	if want == "" || want == in.build(Scope{Zone: "data"}).SHA256() {
		t.Fatalf("digest %q ignores the scope", want)
	}
	// What only varies with time or load is no input.
	in.status.Time = in.status.Time.Add(1e12)
	a := in.statusApp("web")
	a.CPUPercent, a.MemoryBytes = new(float64), new(int64)
	a.Notes, a.Since, a.Restarts, a.Health = []string{"note"}, 12, 3, "healthy"
	a.Container.Status = "Up 3 days (healthy)"
	if got := in.build(Scope{}).SHA256(); got != want {
		t.Error("volatile observations changed the digest")
	}
	for name, edit := range map[string]func(*look.App){
		"container": func(a *look.App) { a.Container.ID = "ctr-new" },
		"start":     func(a *look.App) { a.Container.StartedAt++ },
		"image":     func(a *look.App) { a.ImageID = "image-new" },
		"stopped":   func(a *look.App) { a.State, a.Container.State = look.Stopped, "exited" },
		"release":   func(a *look.App) { a.Release.VerifiedDigest = "sha256:new" },
	} {
		in := observe(t, host())
		edit(in.statusApp("web"))
		p := in.build(Scope{})
		problems(t, p)
		if p.SHA256() == want {
			t.Errorf("%s: same digest", name)
		}
	}
	in = observe(t, host())
	in.statusApp("web").Release.Pending = true
	if p := in.build(Scope{}); p.SHA256() != "" || p.Failure != nil || p.Inconclusive() {
		t.Errorf("a refused plan: %q %+v", p.SHA256(), p.Failure)
	}
}

func TestBuildReadiness(t *testing.T) {
	zone := Scope{Zone: "data"}
	for _, tt := range []struct {
		name  string
		edit  func(*inputs)
		scope Scope
		code  string // "": the plan stays ready
		app   string
		want  string
	}{
		{"healthy", func(in *inputs) { in.statusApp("db").Health = "healthy" }, zone, "", "", ""},
		{"unhealthy", func(in *inputs) { in.statusApp("db").Health = "unhealthy" }, zone, CodeAppUnhealthy, "db", "data/db: its health check fails"},
		// web has no cold data, but stops with its zone.
		{"unhealthy peer", func(in *inputs) { in.statusApp("web").Health = "unhealthy" }, zone, CodeAppUnhealthy, "web", "data/web: its health check fails"},
		{"unhealthy peer, host", func(in *inputs) { in.statusApp("web").Health = "unhealthy" }, Scope{}, CodeAppUnhealthy, "web", "data/web: its health check fails"},
		{"unhealthy peer out of scope", func(in *inputs) { in.statusApp("web").Health = "unhealthy" }, Scope{App: "db"}, CodeAppUnhealthy, "web", "data/web: its health check fails"},
		{"starting", func(in *inputs) { in.statusApp("db").Health = "starting" }, zone, CodeAppStarting, "db", "data/db: its health check has not passed yet"},
		{"health unreadable", func(in *inputs) { in.statusApp("db").Health = "other" }, zone, CodeObservationFailed, "db", "Podman did not confirm"},
		{"unconfirmed container", func(in *inputs) { in.statusApp("db").Container.ID = "" }, zone, CodeObservationFailed, "db", "data/db: has no container"},
		{"unknown image", func(in *inputs) { in.statusApp("web").ImageID = "" }, zone, CodeObservationFailed, "web", "image of its container is unknown"},
		{"unit starting", func(in *inputs) { in.statusApp("web").State = look.Starting }, zone, CodeAppStarting, "web", "web is starting"},
		{"unit restarting", func(in *inputs) { in.statusApp("web").State = look.Restarting }, zone, CodeAppNotRunning, "web", "web is restarting"},
		{"unit unknown", func(in *inputs) { in.statusApp("web").State = look.Unknown }, zone, CodeObservationFailed, "web", "web is unknown"},
		{"unclean stop", func(in *inputs) { in.statusApp("db").State = look.Failed }, zone, CodeAppNotRunning, "db", "needs a clean stop"},
		{"zone unknown", func(in *inputs) { in.status.Zones[0].State = look.ZoneUnknown }, zone, CodeObservationFailed, "", "Zone data is unknown"},
		{"inventory unread", func(in *inputs) { in.zone("data").Problem = "Cannot read." }, zone, CodeObservationFailed, "", "No complete storage inventory for zone data"},
		// A fact outranks whatever could not be read, in any order.
		{"unknown, then unhealthy", func(in *inputs) {
			in.statusApp("db").State = look.Unknown
			in.statusApp("web").Health = "unhealthy"
		}, zone, CodeAppUnhealthy, "web", "db is unknown"},
		{"unhealthy, then unknown", func(in *inputs) {
			in.statusApp("db").Health = "unhealthy"
			in.statusApp("web").State = look.Unknown
		}, zone, CodeAppUnhealthy, "db", "web is unknown"},

		// Nothing that a backup would not interrupt is refused.
		{"no stop in scope", func(in *inputs) { in.statusApp("web").Health = "unhealthy" }, Scope{App: "web"}, "", "", ""},
		{"other zone", func(in *inputs) { in.statusApp("clock").Health = "unhealthy" }, Scope{}, "", "", ""},
		{"out of scope", func(in *inputs) { in.statusApp("db").Health = "unhealthy" }, Scope{Zone: "tools"}, "", "", ""},
		{"stopped peer", func(in *inputs) {
			a := in.statusApp("web")
			a.State, a.Container.State, a.Health = look.Stopped, "exited", "unhealthy"
		}, zone, "", "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in := observe(t, host())
			tt.edit(in)
			p := in.build(tt.scope)
			if tt.code == "" {
				problems(t, p)
				if p.Failure != nil || p.SHA256() == "" {
					t.Fatalf("%+v %q", p.Failure, p.SHA256())
				}
				return
			}
			problems(t, p, tt.want)
			f := p.Failure
			if f == nil || f.Code != tt.code || f.Phase != PhasePlan || f.App != tt.app || f.Zone != "data" || !slices.Contains(p.Problems, f.Error()) {
				t.Fatalf("failure %+v of %q", f, p.Problems)
			}
			if p.SHA256() != "" || p.Inconclusive() != (tt.code == CodeObservationFailed) {
				t.Errorf("digest %q, inconclusive %v", p.SHA256(), p.Inconclusive())
			}
		})
	}
	// A zone that is down is a fact, although it has no inventory either.
	in := observe(t, host())
	in.status.Zones[0].State = look.ZoneStopped
	in.zone("data").Problem = "Zone stopped. No live observations."
	if p := in.build(zone); len(p.Problems) == 0 || p.Failure != nil {
		t.Errorf("%+v %q", p.Failure, p.Problems)
	}
}
