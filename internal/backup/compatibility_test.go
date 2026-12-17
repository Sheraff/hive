package backup

import (
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
)

// This synthetic example of the format in e95c983 was encoded and
// checksummed independently, then checked against that commit. It contains
// only text. The archives listed in the manifest never existed.
// Keep the original files unchanged when Hive evolves.
const (
	frozenDir      = "testdata/schema2"
	frozenManifest = "3c04b015dbabf0c04dc0b306e9bd85beed282d719c9f89f8d8d889c66d92024a"
	frozenConfig   = "b59662b14dbc615879a8c8797936a663d79185121e595d6116d00b8139a8a71b"
)

// The images of the frozen generation.
var (
	frozenCurrent  = strings.Repeat("a1", 32)
	frozenPrevious = strings.Repeat("b2", 32)
	frozenWorker   = strings.Repeat("c3", 32)
)

// frozenStores is what the frozen configuration classifies: a disposable
// bind mount, a shared folder left to the external system, one that Hive
// copies cold, a named volume that is cold by default and a retained one.
func frozenStores() []Store {
	return []Store{
		{ID: "media/bind/worker/cache", Zone: "media", Kind: "bind", Name: "worker/cache", Path: "/srv/cache", Policy: "disposable"},
		{ID: "media/shared/originals", Zone: "media", Kind: "shared", Name: "originals", Path: "/srv/photos", Policy: "files", External: true},
		{ID: "media/shared/vault", Zone: "media", Kind: "shared", Name: "vault", Path: "/srv/vault", Policy: "cold"},
		{ID: "media/volume/album-data", Zone: "media", Kind: "volume", Name: "album-data", Policy: "cold"},
		{ID: "media/volume/old-index", Zone: "media", Kind: "volume", Name: "old-index", Policy: "cold"},
	}
}

// readFrozen uses the same canonical bytes and checksum line as Verify.
// Pin the original checksum separately so changing both files cannot
// silently move the compatibility test to the current encoding.
func readFrozen(t *testing.T) Manifest {
	t.Helper()
	m, sum, err := readManifest(frozenDir)
	if err != nil {
		t.Fatalf("this Hive refuses a schema 2 manifest of e95c983: %v", err)
	}
	if sum != frozenManifest {
		t.Fatalf("the frozen manifest was edited: its SHA-256 is %s", sum)
	}
	return m
}

func TestHistoricalManifest(t *testing.T) {
	m := readFrozen(t)
	if sum, err := ManifestSum(m); err != nil || sum != frozenManifest {
		t.Fatalf("re-encoded manifest has SHA-256 %q: %v", sum, err)
	}
	if m.Hive.Revision != "e95c9834ac1b4687d75e6c5bfdf69ab724e777d9" ||
		len(m.Plan.Apps) != 2 || m.Plan.Apps[0].ImageID != frozenCurrent || m.Plan.Apps[1].ImageID != frozenWorker ||
		!reflect.DeepEqual(m.Plan.Stops, []Stop{{Zone: "media", Apps: []string{"album"}}}) {
		t.Fatalf("unexpected build, images or stops: %+v", m)
	}
}

func TestHistoricalReceipt(t *testing.T) {
	m := readFrozen(t)
	r, err := ReadReceipt(filepath.Join(frozenDir, "receipt.json"))
	if err != nil {
		t.Fatal(err)
	}
	want := Receipt{Schema: 2, Generation: "20260102T030405Z-5c4e3a20", ManifestSHA256: frozenManifest, External: []string{"media/shared/originals"}}
	if !reflect.DeepEqual(r, want) {
		t.Errorf("read %+v, want %+v", r, want)
	}
	if err := ValidateReceipt(m, frozenManifest, r); err != nil {
		t.Errorf("the receipt is refused: %v", err)
	}
	// It still confirms the external folder, and only that.
	for _, external := range [][]string{{}, {"media/shared/vault"}, {"media/shared/originals", "media/shared/vault"}} {
		r.External = external
		if err := ValidateReceipt(m, frozenManifest, r); err == nil {
			t.Errorf("a receipt for %v is accepted", external)
		}
	}
}

func TestHistoricalConfig(t *testing.T) {
	cfg, bad := config.Load(os.DirFS(filepath.Join(frozenDir, "config")))
	if len(bad) > 0 {
		t.Fatal(bad)
	}
	m := readFrozen(t)
	if got := cfg.BackupDigest(); got != frozenConfig || m.ConfigSHA256 != got {
		t.Errorf("the configuration has digest %s, the manifest %s, want %s", got, m.ConfigSHA256, frozenConfig)
	}

	// As on a new machine, where only the configuration is left.
	owner := plan.Owner{Name: "ada", Found: true, UID: 1000, GID: 1000, Home: "/home/ada"}
	desired, bad := plan.Build(cfg, map[string]int{"media": 2001}, nil, "", plan.Sharing{Owner: owner, Config: "/srv/hive"})
	if len(bad) > 0 {
		t.Fatal(bad)
	}
	declared, _ := look.InspectStorage("/srv/hive", desired, "", "")
	declared.Offline = true
	stores, err := ConfigStores(cfg, declared)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stores, frozenStores()) {
		t.Errorf("the configuration gives\n%+v\nwant\n%+v", stores, frozenStores())
	}
	if !reflect.DeepEqual(stores, m.Plan.Stores) {
		t.Errorf("the configuration gives\n%+v\nthe manifest\n%+v", stores, m.Plan.Stores)
	}
}

func TestHistoricalRelease(t *testing.T) {
	m := readFrozen(t)
	if len(m.Releases) != 1 || m.Releases[0].Previous != frozenPrevious || !m.Releases[0].Held {
		t.Fatalf("unexpected saved release: %+v", m.Releases)
	}
	r := m.Releases[0]
	if got, want := r.RestoreTarget(), (recovery.Image{ID: frozenCurrent, Digest: "sha256:" + strings.Repeat("a9", 32)}); got != want {
		t.Errorf("a restore would start %+v, want %+v", got, want)
	}
	if got, want := r.Pin(), "registry.example/team/album@sha256:"+strings.Repeat("a9", 32); got != want {
		t.Errorf("pin %s, want %s", got, want)
	}
	if !r.Rejects(recovery.Image{ID: strings.Repeat("e1", 32)}) || r.Rejects(recovery.Image{ID: frozenPrevious}) {
		t.Errorf("rejected images %+v", r.Rejected)
	}

	// The rollback image is part of the backup, although no app runs it:
	// neither its archive nor its mention may be missing.
	rollback := "image/" + frozenPrevious
	for name, tt := range map[string]struct {
		edit func(*Manifest)
		want string
	}{
		"without its archive": {func(m *Manifest) {
			m.Artifacts = slices.DeleteFunc(m.Artifacts, func(a Artifact) bool { return a.ID == rollback })
		}, "no artifact for " + rollback},
		"not in the record": {func(m *Manifest) { m.Releases[0].Previous, m.Releases[0].PreviousDigest = "", "" }, "different rollback image"},
		"without a record":  {func(m *Manifest) { m.Releases = nil }, "media/album has no release record"},
	} {
		changed := readFrozen(t)
		tt.edit(&changed)
		if err := ValidateManifest(changed); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: got %v, want %q", name, err, tt.want)
		}
	}
}
