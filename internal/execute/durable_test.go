package execute

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The umask belongs to the whole process, so this test sets it in one of
// its own.
func TestRecordsIgnoreTheUmask(t *testing.T) {
	const variable = "HIVE_TEST_UMASK_DIR"
	root := os.Getenv(variable)
	if root == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRecordsIgnoreTheUmask$", "-test.v")
		cmd.Env = append(os.Environ(), variable+"="+t.TempDir())
		out, err := cmd.CombinedOutput()
		if err != nil || !strings.Contains(string(out), "--- PASS: TestRecordsIgnoreTheUmask") {
			t.Fatalf("%v\n%s", err, out)
		}
		return
	}
	unix.Umask(0277)
	// As on a real machine, the hold and the journal share a directory.
	h := RecoveryHold{Path: filepath.Join(root, "state", "restore.json")}
	j := CaptureJournal{Path: filepath.Join(root, "state", "capture.json")}
	if err := h.Begin(); err != nil {
		t.Fatal(err)
	}
	if st, err := h.State(); err != nil || st.Phase != "held" {
		t.Fatal("cannot read back a new hold", st.Phase, err)
	}
	if err := h.Importing(); err != nil {
		t.Fatal(err)
	}
	if st, err := h.State(); err != nil || st.Phase != "importing" {
		t.Fatal("cannot read back a replaced hold", st.Phase, err)
	}
	if err := j.Begin(captureStop()); err != nil {
		t.Fatal(err)
	}
	if _, found, err := j.Read(); err != nil || !found {
		t.Fatal("cannot read back the journal", found, err)
	}
	releases := filepath.Join(root, "releases")
	f, err := publishRelease(releases, os.Getuid(), os.Getgid(), testRecord())
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	for path, want := range map[string]fs.FileMode{
		h.Path: 0600, j.Path: 0600, filepath.Dir(h.Path): 0755, releases: 0711,
	} {
		if info, err := os.Lstat(path); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: want mode %o, got %v (%v)", path, want, info, err)
		}
	}
}

// A capture with no record is already cleared. A hold that is not there
// cannot be released. Neither creates the directory.
func TestClearingWhatIsMissing(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	h := RecoveryHold{Path: filepath.Join(dir, "restore.json")}
	j := CaptureJournal{Path: filepath.Join(dir, "capture.json")}
	check := func() {
		t.Helper()
		if err := j.Clear(captureStop().ID); err != nil {
			t.Fatal("clearing no record", err)
		}
		if h.Clear() == nil {
			t.Fatal("released a missing hold")
		}
	}
	check()
	if _, err := os.Lstat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("clearing created the directory", err)
	}
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestOneLockForBothWritersAndNoneForReaders(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	if err := makeDurableDir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	h := RecoveryHold{Path: filepath.Join(dir, "restore.json")}
	j := CaptureJournal{Path: filepath.Join(dir, "capture.json")}
	d, err := lockOwnedDir(dir, uint32(os.Geteuid()))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	done := make(chan error, 2)
	go func() { done <- h.Begin() }()
	go func() { done <- j.Begin(captureStop()) }()
	select {
	case err := <-done:
		t.Fatal("a writer did not wait for the lock", err)
	case <-time.After(50 * time.Millisecond):
	}
	// These would wait forever if they took the lock.
	if st, err := h.State(); err != nil || st.Phase != "" {
		t.Fatal(st.Phase, err)
	}
	if _, found, err := j.Read(); err != nil || found {
		t.Fatal(found, err)
	}
	d.Close()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
}

func TestReadOwnerFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "record")
	owner := uint32(os.Geteuid())
	check := func(limit int64, want error) {
		t.Helper()
		raw, err := readOwnerFile(path, owner, limit)
		if !errors.Is(err, want) || want == nil && string(raw) != "1234" {
			t.Fatalf("want %v, got %q, %v", want, raw, err)
		}
	}
	check(4, fs.ErrNotExist)
	if err := os.WriteFile(path, []byte("1234"), 0600); err != nil {
		t.Fatal(err)
	}
	check(4, nil)
	check(3, errFileTooLarge)
	if _, err := readOwnerFile(path, owner+1, 4); !errors.Is(err, errUnsafeFile) {
		t.Fatal("accepted another owner", err)
	}
	if err := os.Link(path, path+".other"); err != nil {
		t.Fatal(err)
	}
	check(4, errUnsafeFile)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path+".other", path); err != nil {
		t.Fatal(err)
	}
	check(4, unix.ELOOP)
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	check(4, errUnsafeFile) // and does not wait for a writer
}
