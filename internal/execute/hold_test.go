package execute

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/assets"
	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/buildinfo"
)

func testHold(t *testing.T) RecoveryHold {
	t.Helper()
	return RecoveryHold{Path: filepath.Join(t.TempDir(), "hive", "restore.json")}
}

// A rescue system can put just this marker in the new filesystem before
// its first boot. Keep that small interface independent of the manifest.
func TestOfflineRecoveryHold(t *testing.T) {
	h := testHold(t)
	const marker = "{\"phase\":\"held\"}\n"
	if err := os.Mkdir(filepath.Dir(h.Path), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.Path, []byte(marker), 0600); err != nil {
		t.Fatal(err)
	}
	if !h.Active() {
		t.Fatal("rescue marker did not block changes")
	}
	if err := h.Begin(); err != nil {
		t.Fatalf("setup could not adopt the rescue hold: %v", err)
	}
	if got, err := os.ReadFile(h.Path); err != nil || string(got) != marker {
		t.Fatalf("setup changed the rescue marker: %q, %v", got, err)
	}
	if h.Clear() == nil {
		t.Fatal("an offline hold could be released before importing")
	}
	if err := h.Importing(); err != nil {
		t.Fatalf("could not import after rescue setup: %v", err)
	}
}

func TestRecoveryHold(t *testing.T) {
	h := testHold(t)
	check := func(want string) {
		t.Helper()
		// A new process sees the same phase.
		onBoot := RecoveryHold{Path: h.Path}
		got, err := onBoot.State()
		if err != nil || got.Phase != want || onBoot.Active() != (want != "") {
			t.Fatalf("want %q, got %+v (%v)", want, got, err)
		}
	}
	check("")
	if h.Importing() == nil || h.Clear() == nil {
		t.Fatal("an empty machine could skip recovery setup")
	}
	if err := h.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := h.Begin(); err != nil {
		t.Fatalf("cannot retry interrupted setup: %v", err)
	}
	check("held")
	if h.Clear() == nil {
		t.Fatal("released without importing")
	}
	if err := h.Importing(); err != nil {
		t.Fatal(err)
	}
	check("importing")
	if h.Begin() == nil || h.Importing() == nil || h.Clear() == nil {
		t.Fatal("an interrupted import could be overwritten or released")
	}
	hash := strings.Repeat("3", 64)
	m := backup.Manifest{
		Schema: backup.Schema, Generation: "20261214T023011Z-1234abcd",
		Created: time.Date(2026, 12, 14, 2, 30, 11, 0, time.UTC),
		Hive:    buildinfo.Info{SHA256: hash}, ConfigSHA256: hash,
		Plan: backup.Plan{ConfigSHA256: hash, Apps: []backup.App{}, Mounts: []backup.Mount{},
			Stores: []backup.Store{}, Stops: []backup.Stop{}, Problems: []string{}},
		Artifacts: []backup.Artifact{},
	}
	sum, err := backup.ManifestSum(m)
	if err != nil {
		t.Fatal(err)
	}
	if h.Ready(m, "wrong") == nil {
		t.Fatal("accepted a different generation")
	}
	check("importing")
	if err := h.Ready(m, sum); err != nil {
		t.Fatal(err)
	}
	check("ready")
	st, err := h.State()
	if err != nil || st.Manifest.Generation != m.Generation || st.ManifestSHA256 != sum {
		t.Fatalf("lost pinned point across reboot: %+v %v", st, err)
	}
	if h.Ready(m, sum) == nil || h.Begin() == nil {
		t.Fatal("ready generation could be replaced")
	}
	if h.Clear() == nil {
		t.Fatal("the hold was lifted before a release began")
	}
	other := m
	other.Generation = "20261214T023011Z-1234abce"
	otherSum, err := backup.ManifestSum(other)
	if err != nil {
		t.Fatal(err)
	}
	if h.Releasing(other, otherSum) == nil || h.Releasing(m, "wrong") == nil {
		t.Fatal("released another generation")
	}
	check("ready")
	if err := h.Releasing(m, sum); err != nil {
		t.Fatal(err)
	}
	check("releasing")
	if st, err := h.State(); err != nil || st.ManifestSHA256 != sum || st.Manifest.Generation != m.Generation {
		t.Fatalf("lost the generation of the release: %+v %v", st, err)
	}
	if h.Ready(m, sum) == nil || h.Releasing(m, sum) == nil || h.Begin() == nil || h.Importing() == nil {
		t.Fatal("a release that began could be taken back")
	}
	if err := h.Clear(); err != nil {
		t.Fatal(err)
	}
	check("")
}

func TestInterruptedImportCannotBeRetried(t *testing.T) {
	h := testHold(t)
	if err := h.Begin(); err != nil {
		t.Fatal(err)
	}
	var began atomic.Int32
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			if h.Importing() == nil {
				began.Add(1)
			}
		})
	}
	wg.Wait()
	if began.Load() != 1 {
		t.Fatalf("%d imports began", began.Load())
	}
}

func TestUnreadableRecoveryStateIsHeld(t *testing.T) {
	for _, raw := range []string{"", "{}", `{"phase":"ready"}`, `{"phase":"releasing"}`, `{"phase":"held"}{}`,
		`{"phase":"unknown"}`, `{"phase":"held","extra":true}`} {
		h := testHold(t)
		if err := h.Begin(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(h.Path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := h.State(); err == nil || !h.Active() || h.Begin() == nil || h.Importing() == nil || h.Clear() == nil {
			t.Fatalf("corrupt recovery marker %q no longer holds the machine", raw)
		}
	}
	h := testHold(t)
	if err := h.Begin(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(h.Path, 0666); err != nil {
		t.Fatal(err)
	}
	if _, err := h.State(); err == nil || !h.Active() {
		t.Fatal("unsafe marker accepted")
	}
	if err := os.Rename(h.Path, h.Path+".original"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(h.Path+".original", h.Path); err != nil {
		t.Fatal(err)
	}
	if _, err := h.State(); err == nil || !h.Active() {
		t.Fatal("symlink accepted")
	}
}

func TestRecoverySettingsBeforeSetup(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "hive")
	path := filepath.Join(dir, "hive.conf")
	check := func(want string) {
		t.Helper()
		err := recoverySettings(path)
		if want == "" && err != nil || want != "" && (err == nil || !strings.Contains(err.Error(), want)) {
			t.Fatalf("recoverySettings: %v, want %q", err, want)
		}
	}
	check("") // a fresh install
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	check("0755")
	if err := os.Chmod(dir, 0711); err != nil {
		t.Fatal(err)
	}
	check("")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	check("0644")
	if err := os.Chmod(path, 0664); err != nil {
		t.Fatal(err)
	}
	check("only by root")
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	check("")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if err := recoverySettings(link); err == nil {
		t.Fatal("accepted a link to the settings file")
	}
}

func TestRecoverySetupRequiresEmptyHost(t *testing.T) {
	root := t.TempDir()
	homes, units, views := root+"/zones", root+"/quadlets", root+"/folders"
	if err := emptyRecoveryTarget(homes, units, views); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(units+"/1001", 0755); err != nil {
		t.Fatal(err)
	}
	if err := emptyRecoveryTarget(homes, units, views); err != nil {
		t.Fatalf("refused an unrelated user's units: %v", err)
	}
	if err := os.MkdirAll(units+"/2001", 0755); err != nil {
		t.Fatal(err)
	}
	if err := emptyRecoveryTarget(homes, units, views); err == nil {
		t.Fatal("recovery setup ignored old Quadlets")
	}
	if err := os.MkdirAll(homes+"/recipes", 0755); err != nil {
		t.Fatal(err)
	}
	if err := emptyRecoveryTarget(homes, units+"-empty", views); err == nil {
		t.Fatal("recovery setup ignored old storage")
	}
	if err := os.MkdirAll(views+"/old", 0755); err != nil {
		t.Fatal(err)
	}
	if err := emptyRecoveryTarget(homes+"-empty", units+"-empty", views); err == nil {
		t.Fatal("recovery setup ignored old views")
	}
	if err := os.Symlink(units+"/1001", homes+"-link"); err != nil {
		t.Fatal(err)
	}
	if err := emptyRecoveryTarget(homes+"-link", units+"-empty", views+"-empty"); err == nil {
		t.Fatal("recovery setup followed a linked storage directory")
	}
}

func TestUpdateServiceSkipsHeldHost(t *testing.T) {
	if !strings.Contains(string(assets.Read(assets.UpdateUnit)), "\nConditionPathExists=!"+holdPath+"\n") {
		t.Fatal("update timer can request an update while recovery is held")
	}
}
