package execute

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
)

func testRecord() recovery.Record {
	return recovery.Record{
		Key:      recovery.Key{Zone: "apps", App: "notes", Source: "registry.example/notes:latest", UID: 2001},
		Attempt:  strings.Repeat("3", 32),
		Rejected: []recovery.Image{{ID: strings.Repeat("b", 64), Digest: "sha256:" + strings.Repeat("b", 64)}},
		Version:  1, Current: strings.Repeat("a", 64), CurrentDigest: "sha256:" + strings.Repeat("a", 64), Held: true, Pending: strings.Repeat("b", 64),
	}
}

func TestReleaseLease(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	r := testRecord()
	check := func(want recovery.Record, wantLocked bool) {
		t.Helper()
		actual, locked, err := readRelease(dir, uid, gid, r.Key)
		if err != nil || !actual.Equal(want) || locked != wantLocked {
			t.Fatal(actual, locked, err)
		}
	}
	check(recovery.Record{}, false)
	lease, err := publishRelease(dir, uid, gid, r)
	if err != nil {
		t.Fatal(err)
	}
	check(r, true)
	check(r, true) // Readers closing their descriptions cannot drop a lease.
	if err := lease.Close(); err != nil {
		t.Fatal(err)
	}
	check(r, false)
	lease, err = publishRelease(dir, uid, gid, r)
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Close()
	check(r, true)
	committed := r
	committed.Attempt, committed.Rejected = "", nil
	committed.Previous, committed.Current, committed.Pending = r.Current, r.Pending, ""
	committed.PreviousDigest, committed.CurrentDigest = r.CurrentDigest, "sha256:"+r.Pending
	file, err := publishRelease(dir, uid, gid, committed)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	// The old lease still exists but no longer selects a trial.
	check(committed, false)
	other := r.Key
	other.Source = "registry.example/notes:other"
	if _, _, err := readRelease(dir, uid, gid, other); err == nil {
		t.Fatal("reused a record for another image")
	}
	if _, _, err := readRelease(dir, uid, gid+1, r.Key); err == nil {
		t.Fatal("accepted the wrong group")
	}
}

func TestReleaseRefusals(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	r := testRecord()
	bad := r
	bad.App = "../escape"
	if _, err := publishRelease(dir, uid, gid, bad); err == nil {
		t.Fatal("accepted unsafe name")
	}
	bad = r
	bad.Pending = "-option"
	if _, err := publishRelease(dir, uid, gid, bad); err == nil {
		t.Fatal("accepted unsafe candidate")
	}
	bad = r
	bad.Held = false
	if _, err := publishRelease(dir, uid, gid, bad); err == nil {
		t.Fatal("accepted unheld pending record")
	}
	path := filepath.Join(dir, releaseName(r.Key))
	if err := os.Symlink(filepath.Join(dir, "missing"), path); err != nil {
		t.Fatal(err)
	}
	refused := func() {
		t.Helper()
		if _, _, err := readRelease(dir, uid, gid, r.Key); err == nil {
			t.Fatal("unsafe or malformed record accepted")
		}
	}
	refused()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	for _, data := range []string{"{}", "{", "null", strings.Repeat(" ", maxRecordBytes+1)} {
		if err := os.WriteFile(path, []byte(data), 0640); err != nil {
			t.Fatal(err)
		}
		refused()
	}
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	if _, err := publishRelease(dir, uid, gid, r); err == nil {
		t.Fatal("published in a writable directory")
	}
}

func TestSelectorRejectsNonZoneOrInvalidKey(t *testing.T) {
	for _, args := range [][]string{nil, {"apps", "../../bad", "registry.example/app:latest"}, {"apps", "notes", "-source"}} {
		if err := SelectRelease(args); err == nil {
			t.Fatal(args)
		}
	}
}

func TestReleaseRetirementAndPrune(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	uid, gid := os.Getuid(), os.Getgid()
	r := testRecord()
	publish := func(record recovery.Record) {
		t.Helper()
		file, err := publishRelease(dir, uid, gid, record)
		if err != nil {
			t.Fatal(err)
		}
		if err := file.Close(); err != nil {
			t.Fatal(err)
		}
	}
	publish(r)
	if err := retireRelease(dir, uid, gid, r); err == nil {
		t.Fatal("retired a pending promotion")
	}
	r.Pending, r.Attempt = "", ""
	publish(r)
	stale := r
	stale.Held = false
	if err := retireRelease(dir, uid, gid, stale); err == nil {
		t.Fatal("retired a changed record")
	}
	if err := retireRelease(dir, uid, gid, r); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, releaseName(r.Key))
	if _, err := os.Stat(name + ".retired"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(name); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	other := r
	other.Zone = "apps-two"
	other.Source = "other.example/notes:stable"
	publish(other)
	z := &plan.Zone{Name: r.Zone, UID: r.UID}
	if sources, err := releaseSources(dir, uid, gid, z); err != nil || len(sources) != 1 || !sources[r.Source] {
		t.Fatal("retirement did not preserve the right zone's tag", sources, err)
	}
	if err := os.Symlink(filepath.Join(dir, releaseName(other.Key)), name); err != nil {
		t.Fatal(err)
	}
	if _, err := releaseSources(dir, uid, gid, z); err == nil {
		t.Fatal("allowed a link during preflight")
	}
	if err := pruneReleases(dir, uid, gid, r.Zone); err == nil {
		t.Fatal("allowed a link")
	}
	if err := os.Remove(name); err != nil {
		t.Fatal(err)
	}
	publish(r)
	if err := pruneReleases(dir, uid, gid, "../apps"); err == nil {
		t.Fatal("unsafe name")
	}
	if err := pruneReleases(dir, uid, gid, r.Zone); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{name, name + ".retired"} {
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}
	if got, _, err := readRelease(dir, uid, gid, other.Key); err != nil || !got.Equal(other) {
		t.Fatal(got, err)
	}
}
func TestOneStartPerAttempt(t *testing.T) {
	dir := t.TempDir()
	r := testRecord()
	try := func(ok bool) {
		t.Helper()
		err := consumeAttempt(dir, r)
		if (err == nil) != ok {
			t.Fatalf("expected success %v, got %v", ok, err)
		}
	}
	try(true)
	try(false)
	r.Attempt = strings.Repeat("4", 32)
	try(true)
	try(false)
	other := filepath.Join(dir, "hive-other.attempt")
	if err := os.Symlink(filepath.Join(dir, "hive-"+r.App+".attempt"), other); err != nil {
		t.Fatal(err)
	}
	r.App = "other"
	r.Attempt = strings.Repeat("5", 32)
	try(false)
}
