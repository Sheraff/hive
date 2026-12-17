package execute

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// These are the file operations that the recovery hold, the capture journal
// and the release records have in common. What may replace what, and what a
// missing file means, stays with each of them.

var (
	errUnsafeDir    = errors.New("unsafe directory")
	errUnsafeFile   = errors.New("unsafe file")
	errFileTooLarge = errors.New("file is too large")
	errUnreadable   = errors.New("cannot read file")
)

// makeDurableDir creates a directory with exactly this mode, whatever the
// umask, and makes its name durable. An existing one is left as it is.
func makeDurableDir(dir string, mode fs.FileMode) error {
	if err := os.Mkdir(dir, mode); errors.Is(err, fs.ErrExist) {
		return nil
	} else if err != nil {
		return err
	}
	if err := os.Chmod(dir, mode); err != nil {
		return err
	}
	parent, err := os.Open(filepath.Dir(dir))
	if err != nil {
		return err
	}
	defer parent.Close()
	return parent.Sync()
}

// lockOwnedDir opens a directory that only its owner can write to, and waits
// for its lock. Closing the directory releases the lock. Locking a file in it
// instead would lose the lock when that file is renamed. Never call it while
// holding the lock: the second one would wait for the first.
func lockOwnedDir(dir string, owner uint32) (*os.File, error) {
	fd, err := unix.Open(dir, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	d := os.NewFile(uintptr(fd), dir)
	var info unix.Stat_t
	if unix.Fstat(fd, &info) != nil || info.Uid != owner || info.Mode&0022 != 0 {
		d.Close()
		return nil, errUnsafeDir
	}
	if err := unix.Flock(fd, unix.LOCK_EX); err != nil {
		d.Close()
		return nil, err
	}
	return d, nil
}

// readOwnerFile reads a regular file with mode 0600 and a single name. It
// takes no lock, so it also works while the caller holds the directory's.
// An error from opening the file is returned as it is.
func readOwnerFile(path string, owner uint32, limit int64) ([]byte, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var info unix.Stat_t
	if unix.Fstat(fd, &info) != nil || info.Uid != owner || info.Mode != unix.S_IFREG|0600 || info.Nlink != 1 {
		return nil, errUnsafeFile
	}
	if info.Size > limit {
		return nil, errFileTooLarge
	}
	raw, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, errUnreadable
	}
	if int64(len(raw)) > limit {
		return nil, errFileTooLarge
	}
	return raw, nil
}

// decodeWhole accepts one JSON document with known fields and nothing after it.
func decodeWhole(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.Decode(new(any)) != io.EOF {
		return errors.New("more than one document")
	}
	return nil
}

// writeSyncedTemp writes a new file in dir that is ready to be renamed: its
// content is durable and its mode is 0600 whatever the umask. The caller
// removes it if it is not renamed.
func writeSyncedTemp(dir, pattern string, content []byte) (string, error) {
	f, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	if err = f.Chmod(0600); err == nil {
		if _, err = f.Write(content); err == nil {
			err = f.Sync()
		}
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}
