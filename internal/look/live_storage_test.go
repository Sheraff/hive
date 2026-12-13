package look

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/plan"
)

func TestLiveStorageRejectsPartialMetadata(t *testing.T) {
	const ref = `{"name":"shared","container":"notes","target":"/db","state":"running","rw":true}`
	const volume = `{"name":"shared","anonymous":false}`
	for _, bad := range []string{
		"garbage", ref, volume + volume, volume + `{"name":"bad","anonymous":false,"Options":"never print this"}`,
		strings.Replace(volume, "shared", "../other", 1), strings.Replace(ref, "/db", "relative", 1) + volume,
		strings.Repeat(ref, 1024) + volume,
	} {
		var z StorageZone
		if err := z.ParseVolumes(bad); err == nil || len(z.Volumes) != 0 || strings.Contains(err.Error(), "never print this") {
			t.Errorf("accepted or leaked metadata: %v", err)
		}
	}
	var z StorageZone
	if err := z.ParseVolumes(ref + volume + `{"name":"anon","anonymous":true}`); err != nil || len(z.Volumes) != 1 || z.Volumes[0].References[0].Access != "rw" {
		t.Fatal(z, err)
	}
}

func TestVolumeComparisons(t *testing.T) {
	const a = "app"
	use := VolumeUse{Container: a, Target: "/db", Access: "rw"}
	ref := use
	ref.State = "exited"
	for _, tt := range []struct {
		declared, actual []VolumeUse
		want             string
	}{
		{nil, nil, "retained"},
		{[]VolumeUse{use}, nil, "unattached"},
		{nil, []VolumeUse{ref}, "unclaimed"},
		{[]VolumeUse{use}, []VolumeUse{ref}, "matching"},
		{[]VolumeUse{use}, []VolumeUse{ref, ref}, "different"},
		{[]VolumeUse{{Container: a, Target: "/db", Access: "ro"}}, []VolumeUse{ref}, "different"},
		{[]VolumeUse{{Container: a, Target: "/db", Access: "unknown"}}, []VolumeUse{ref}, "unknown"},
	} {
		v := LiveVolume{Present: true, References: tt.actual, Claims: tt.declared}
		if got := v.compare(); got != tt.want {
			t.Errorf("%+v => %s, want %s", v, got, tt.want)
		}
	}
}

func TestLiveStorageFilter(t *testing.T) {
	d := &plan.Desired{Zones: []plan.Zone{
		{Name: "library", Apps: []plan.App{{Name: "reader"}}},
		{Name: "offline", Apps: []plan.App{{Name: "work"}}},
		{Name: "planned", Apps: []plan.App{{Name: "future"}}},
	}}
	newReport := func() LiveStorage {
		return LiveStorage{Zones: []StorageZone{
			{Zone: "offline", Problem: "zone stopped"},
			{Zone: "library", Volumes: []LiveVolume{
				{Name: "old", Present: true, Comparison: "retained"},
				{Name: "books", Present: true, Claims: []VolumeUse{{Container: "reader"}, {Container: "indexer"}}, References: []VolumeUse{{Container: "worker", State: "exited"}}},
			}},
		}}
	}
	s := newReport()
	if !s.ForApp(d, "reader") || !s.Complete || len(s.Zones) != 1 || len(s.Zones[0].Volumes) != 1 {
		t.Fatal(s)
	}
	got := s.Zones[0].Volumes[0]
	if got.Name != "books" || len(got.Claims) != 2 || got.References[0].State != "exited" {
		t.Fatal(got)
	}
	for _, name := range []string{"work", "future"} {
		s = newReport()
		if !s.ForApp(d, name) || s.Complete || s.Zones[0].Problem == "" {
			t.Fatal(name, s)
		}
	}
	if s.ForApp(d, "gone") {
		t.Fatal("identified missing app")
	}
}

func TestMissingStorageZone(t *testing.T) {
	d := &plan.Desired{Zones: []plan.Zone{{Name: "media", Apps: []plan.App{{Name: "reader"}}}}}
	for _, named := range []bool{false, true} {
		s := LiveStorage{Complete: true}
		if named {
			s.Compare(Storage{Mounts: []StorageMount{{Zone: "media", App: "reader", Kind: config.VolumeNamed, Name: "books"}}})
		}
		if !s.ForApp(d, "reader") || s.Complete || len(s.Zones) != 1 || !strings.Contains(s.Zones[0].Problem, "hive apply --zone media --dry-run") {
			t.Fatal(s)
		}
	}
}

func TestLiveStorageOlderServiceCannotConfirmAbsence(t *testing.T) {
	d := &plan.Desired{Zones: []plan.Zone{{Name: "media", Apps: []plan.App{{Name: "reader"}}}}}
	for _, s := range []LiveStorage{{}, {ViewSource: "mountinfo"}, {Views: []LiveView{}}} {
		s.Complete = true
		s.Zones = []StorageZone{{Zone: "media"}}
		s.CompareViews(d)
		if !s.ForApp(d, "reader") || s.Complete || s.ViewProblem == "" {
			t.Fatal(s)
		}
		var out strings.Builder
		s.Write(&out)
		if strings.Contains(out.String(), "No shared folder views mounted") || !strings.Contains(out.String(), "UNKNOWN") {
			t.Fatal(out.String())
		}
	}
}

func TestUndeclaredMountGuidance(t *testing.T) {
	for _, want := range []string{"none", "unknown", "ro", "rw"} {
		var out strings.Builder
		LiveStorage{Views: []LiveView{{View: "app/library", Access: "ro", DeclaredAccess: want}}}.Write(&out)
		if strings.Contains(out.String(), "restore its config") != (want == "none") {
			t.Fatal(out.String())
		}
	}
}
