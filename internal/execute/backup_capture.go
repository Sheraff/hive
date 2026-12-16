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
	"regexp"

	"golang.org/x/sys/unix"

	"github.com/Sheraff/hive/internal/zone"
)

// CaptureJournal remembers, across a crash of the service and a reboot,
// which apps of a zone a cold backup capture stopped. It is written before
// the first unit stops and removed once their start has been requested
// again, so that the next run of the service can start them (the
// interrupted capture itself is never resumed). It holds names and image
// identities only: no data, no paths and nothing a caller chose.
type CaptureJournal struct {
	// Path is set by tests. A service request never supplies a path.
	Path string
}

const (
	captureJournalPath  = "/var/lib/hive/capture.json"
	captureJournalLimit = 64 << 10
	captureSchema       = 1
)

// CaptureStop is one interruption: the apps of one zone that were active
// when the capture stopped them, with the container and image each ran.
type CaptureStop struct {
	Schema int          `json:"schema"`
	ID     string       `json:"id"`
	Zone   string       `json:"zone"`
	UID    int          `json:"uid"`
	Apps   []CaptureApp `json:"apps"`
}

// CaptureApp is one stopped app. Its unit is Name + ".service".
type CaptureApp struct {
	Name        string `json:"name"`
	ImageID     string `json:"imageId"`
	ContainerID string `json:"containerId"`
}

var (
	captureID = regexp.MustCompile(`^[0-9a-f]{32}$`)
	fullID    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Check validates a record before it is written and after it is read.
func (c CaptureStop) Check() error {
	bad := errors.New("invalid interrupted capture record")
	if c.Schema != captureSchema || !captureID.MatchString(c.ID) || !zone.ValidName(c.Zone) || !zone.IsUID(c.UID) || len(c.Apps) == 0 || len(c.Apps) > 256 {
		return bad
	}
	seen := map[string]bool{}
	for _, a := range c.Apps {
		if !zone.ValidName(a.Name) || seen[a.Name] || !fullID.MatchString(a.ImageID) || !fullID.MatchString(a.ContainerID) {
			return bad
		}
		seen[a.Name] = true
	}
	return nil
}

// Units are the systemd units of the stopped apps, in record order.
func (c CaptureStop) Units() []string {
	units := make([]string, len(c.Apps))
	for i, a := range c.Apps {
		units[i] = a.Name + ".service"
	}
	return units
}

func (j CaptureJournal) path() string {
	if j.Path != "" {
		return j.Path
	}
	return captureJournalPath
}

func (j CaptureJournal) owner() uint32 {
	if j.Path != "" {
		return uint32(os.Geteuid())
	}
	return 0
}

// Read returns the pending interruption, if any. An unsafe or unreadable
// record is an error, never "nothing pending".
func (j CaptureJournal) Read() (CaptureStop, bool, error) {
	var zero CaptureStop
	fd, err := unix.Open(j.path(), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return zero, false, nil
	}
	if err != nil {
		return zero, false, fmt.Errorf("cannot open the interrupted capture record: %w", err)
	}
	f := os.NewFile(uintptr(fd), j.path())
	defer f.Close()
	var info unix.Stat_t
	if unix.Fstat(fd, &info) != nil || info.Uid != j.owner() || info.Mode != unix.S_IFREG|0600 || info.Nlink != 1 || info.Size > captureJournalLimit {
		return zero, false, errors.New("unsafe interrupted capture record")
	}
	raw, err := io.ReadAll(io.LimitReader(f, captureJournalLimit+1))
	if err != nil || len(raw) > captureJournalLimit {
		return zero, false, errors.New("cannot read the interrupted capture record")
	}
	var c CaptureStop
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&c) != nil || dec.Decode(new(any)) != io.EOF {
		return zero, false, errors.New("invalid interrupted capture record")
	}
	if err := c.Check(); err != nil {
		return zero, false, err
	}
	return c, true, nil
}

// Begin durably records an interruption before anything stops. It refuses
// while another one is recorded: that one must be finished first.
func (j CaptureJournal) Begin(c CaptureStop) error {
	if err := c.Check(); err != nil {
		return err
	}
	b, err := json.Marshal(c)
	if err != nil || len(b) >= captureJournalLimit {
		return errors.New("cannot encode the interrupted capture record")
	}
	return j.locked(true, func(d *os.File) error {
		if _, found, err := j.Read(); err != nil {
			return err
		} else if found {
			return errors.New("an earlier interrupted capture is still recorded")
		}
		tmp, err := os.CreateTemp(filepath.Dir(j.path()), ".capture-")
		if err != nil {
			return err
		}
		defer os.Remove(tmp.Name())
		if err = tmp.Chmod(0600); err == nil {
			if _, err = tmp.Write(append(b, '\n')); err == nil {
				err = tmp.Sync()
			}
		}
		if closeErr := tmp.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			return err
		}
		// Never replace a record that appeared meanwhile.
		if err := unix.Renameat2(unix.AT_FDCWD, tmp.Name(), unix.AT_FDCWD, j.path(), unix.RENAME_NOREPLACE); err != nil {
			return err
		}
		return d.Sync()
	})
}

// Clear removes the record with this ID once the start of its apps has
// been requested. An absent record is already clear; another one is left
// in place.
func (j CaptureJournal) Clear(id string) error {
	return j.locked(false, func(d *os.File) error {
		c, found, err := j.Read()
		if err != nil || !found {
			return err
		}
		if c.ID != id {
			return errors.New("a different interrupted capture is recorded")
		}
		if err := os.Remove(j.path()); err != nil {
			return err
		}
		return d.Sync()
	})
}

// locked runs change with the record's directory open and locked, after
// checking that only its owner can write to it.
func (j CaptureJournal) locked(create bool, change func(d *os.File) error) error {
	dir := filepath.Dir(j.path())
	if create {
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
	if errors.Is(err, fs.ErrNotExist) && !create {
		return nil
	}
	if err != nil {
		return err
	}
	d := os.NewFile(uintptr(fd), dir)
	defer d.Close()
	var info unix.Stat_t
	if unix.Fstat(fd, &info) != nil || info.Uid != j.owner() || info.Mode&0022 != 0 {
		return errors.New("unsafe directory for the interrupted capture record")
	}
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		return err
	}
	return change(d)
}
