package execute

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"

	"golang.org/x/sys/unix"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/zone"
)

// A rescue tool may have restored the settings with its private umask.
// Root can still read them, but the owner's next command cannot. Check
// existing paths before creating the hold. Never change permissions on
// restored files or on the neighbouring secrets and registry folders.
func recoverySettings(path string) error {
	for _, p := range []string{filepath.Dir(path), path} {
		var st unix.Stat_t
		if err := unix.Lstat(p, &st); errors.Is(err, fs.ErrNotExist) {
			continue // setup creates missing paths with its own modes
		} else if err != nil {
			return err
		}
		if st.Uid != uint32(os.Geteuid()) || st.Mode&0022 != 0 {
			return fmt.Errorf("recovery needs %s owned by root and writable only by root", p)
		}
		if p != path {
			if st.Mode&unix.S_IFMT != unix.S_IFDIR || st.Mode&0001 == 0 {
				return fmt.Errorf("recovery needs a real directory at %s that the owner and zones can traverse (normally 0755)", p)
			}
		} else if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0004 == 0 {
			return fmt.Errorf("recovery needs a regular settings file at %s that the owner can read (normally 0644)", p)
		}
	}
	return nil
}

// A hold cannot stop existing units. A recovered operating system may
// already have the accounts in /etc/passwd. The restore checks those
// against its configuration before importing anything.
func emptyRecoveryTarget(homes, quadlets, views string) error {
	for _, dir := range []string{homes, quadlets, views} {
		info, err := os.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !info.IsDir() {
			return fmt.Errorf("recovery needs %s to be a real directory", dir)
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			return err
		}
		for _, e := range entries {
			uid, err := strconv.Atoi(e.Name())
			if dir != quadlets || err == nil && zone.IsUID(uid) {
				return fmt.Errorf("recovery needs empty zones. Found %s", filepath.Join(dir, e.Name()))
			}
		}
	}
	return nil
}

// RecoveryHold persists across service restarts and reboots. During import
// there are no installed app units. Only an explicit release of a ready
// generation can install them, and it records that it began (releasing)
// before it does: a ready machine has never started an app. Losing an
// import never grants permission to start with whatever happened to make it
// to disk.
type RecoveryHold struct {
	// Path is set by tests. A service request never supplies a path.
	Path string
}

const holdPath = "/var/lib/hive/restore.json"
const holdLimit = 64 << 20

// RecoveryState contains no app data. Keep the approved plan for the
// recheck at release, so even after a reboot the owner need not resend it.
type RecoveryState struct {
	Phase          string          `json:"phase"`
	Manifest       backup.Manifest `json:"manifest,omitzero"`
	ManifestSHA256 string          `json:"manifestSHA256,omitempty"`
}

func (h RecoveryHold) path() string {
	if h.Path != "" {
		return h.Path
	}
	return holdPath
}

// Active is the inexpensive check on ordinary mutations. Unreadable state
// also blocks them. Only the restore and release operations need to read it.
func (h RecoveryHold) Active() bool {
	_, err := os.Lstat(h.path())
	return !errors.Is(err, fs.ErrNotExist)
}

func (h RecoveryHold) owner() uint32 {
	if h.Path != "" {
		return uint32(os.Geteuid())
	}
	return 0
}

// State returns a zero value only when the marker is absent. In particular,
// a broken marker never means that an import may begin again.
func (h RecoveryHold) State() (RecoveryState, error) {
	var zero RecoveryState
	fd, err := unix.Open(h.path(), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return zero, nil
	}
	if err != nil {
		return zero, fmt.Errorf("cannot open recovery hold: %w", err)
	}
	f := os.NewFile(uintptr(fd), h.path())
	defer f.Close()
	var info unix.Stat_t
	if unix.Fstat(fd, &info) != nil || info.Uid != h.owner() || info.Mode != unix.S_IFREG|0600 || info.Nlink != 1 {
		return zero, errors.New("unsafe recovery hold file")
	}
	raw, err := io.ReadAll(io.LimitReader(f, holdLimit+1))
	if err != nil || len(raw) > holdLimit {
		return zero, errors.New("cannot read recovery hold file")
	}
	var st RecoveryState
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&st) != nil || decoder.Decode(new(any)) != io.EOF {
		return zero, errors.New("invalid recovery hold file")
	}
	if err := st.check(); err != nil {
		return zero, err
	}
	return st, nil
}

func (st RecoveryState) check() error {
	switch st.Phase {
	case "held", "importing":
		if st.ManifestSHA256 == "" && st.Manifest.Schema == 0 {
			return nil
		}
	case "ready", "releasing":
		if sum, err := backup.ManifestSum(st.Manifest); err == nil && sum == st.ManifestSHA256 {
			if st.Manifest.Plan.Scope == (backup.Scope{}) {
				return backup.ValidateManifest(st.Manifest)
			}
		}
	}
	return errors.New("invalid recovery phase or generation in recovery hold")
}

// Begin is called by setup before enabling even the service socket.
func (h RecoveryHold) Begin() error {
	return h.transition("", RecoveryState{Phase: "held"})
}

// Importing must be durable before creating the first store or account.
func (h RecoveryHold) Importing() error {
	return h.transition("held", RecoveryState{Phase: "importing"})
}

// Ready can only be reached by completing the import in one run.
func (h RecoveryHold) Ready(m backup.Manifest, sum string) error {
	return h.transition("importing", RecoveryState{Phase: "ready", Manifest: m, ManifestSHA256: sum})
}

// Releasing must be durable before the first app can be installed or
// started. A release that fails later stays here, and goes on from here.
func (h RecoveryHold) Releasing(m backup.Manifest, sum string) error {
	return h.transition("ready", RecoveryState{Phase: "releasing", Manifest: m, ManifestSHA256: sum})
}

func (h RecoveryHold) Clear() error {
	return h.transition("releasing", RecoveryState{})
}

func (h RecoveryHold) transition(from string, next RecoveryState) error {
	dir := filepath.Dir(h.path())
	if from == "" {
		if err := os.Mkdir(dir, 0755); err == nil {
			if err := os.Chmod(dir, 0755); err != nil {
				return err
			}
			parent, err := os.Open(filepath.Dir(dir))
			if err != nil {
				return err
			}
			err = parent.Sync()
			parent.Close()
			if err != nil {
				return err
			}
		} else if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return err
	}
	d := os.NewFile(uintptr(fd), dir)
	defer d.Close()
	var info unix.Stat_t
	if unix.Fstat(fd, &info) != nil || info.Uid != h.owner() || info.Mode&0022 != 0 {
		return errors.New("unsafe recovery hold directory")
	}
	// Also serialize against a separate invocation of setup. A lock on the
	// file itself would be lost at the rename.
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		return err
	}
	st, err := h.State()
	if err != nil {
		return err
	}
	if st.Phase != from {
		if from == "" && st.Phase == "held" {
			return nil // setup was interrupted before any import
		}
		return fmt.Errorf("cannot change the recovery hold from %q to %q", st.Phase, next.Phase)
	}
	if next.Phase == "releasing" && next.ManifestSHA256 != st.ManifestSHA256 {
		return errors.New("the recovery hold is ready for another generation")
	}
	if next.Phase == "" {
		if err := os.Remove(h.path()); err != nil {
			return err
		}
		return d.Sync()
	}
	if err := next.check(); err != nil {
		return err
	}
	b, err := json.Marshal(next)
	if err != nil || len(b) >= holdLimit {
		return errors.New("cannot encode recovery hold")
	}
	tmp, err := os.CreateTemp(dir, ".restore-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(append(b, '\n')); err == nil {
		err = tmp.Sync()
	}
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(tmp.Name(), h.path()); err != nil {
		return err
	}
	return d.Sync()
}
