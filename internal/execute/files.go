package execute

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
)

// newName is the name a file is written under before it takes its place.
// It starts with a dot and ends with nothing that systemd, Quadlet or Caddy
// reads, so a half-written file is never taken for a real one.
func newName(path string) string {
	return filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".hive-new")
}

// installFile writes a file under another name, with its owner and mode,
// and moves it into place in one step: whoever reads the path sees the old
// file or the new one, never half of one.
func installFile(f *plan.File) error {
	if err := os.MkdirAll(filepath.Dir(f.Path), 0o755); err != nil {
		return err
	}
	return writeFile(f.Path, f.Content, f.Mode, f.UID, f.GID)
}

func writeFile(path string, content []byte, mode fs.FileMode, uid, gid int) (err error) {
	tmp := newName(path)
	// An earlier run that was interrupted may have left one.
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			file.Close()
			os.Remove(tmp)
		}
	}()
	if _, err = file.Write(content); err != nil {
		return err
	}
	if err = file.Chown(uid, gid); err != nil {
		return err
	}
	// After the owner: changing the owner can take bits of the mode away.
	if err = file.Chmod(mode); err != nil {
		return err
	}
	if err = file.Sync(); err != nil {
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	// A folder in the file's place cannot be replaced by a move.
	if info, statErr := os.Lstat(path); statErr == nil && info.IsDir() {
		if err = os.RemoveAll(path); err != nil {
			return err
		}
	}
	return os.Rename(tmp, path)
}

// createDir creates a folder with its owner and mode. Its parents are
// created as root's, readable by all, as "install -d" does.
func createDir(d *plan.Dir) error {
	if err := os.MkdirAll(filepath.Dir(d.Path), 0o755); err != nil {
		return err
	}
	if err := os.Mkdir(d.Path, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return setOwnerMode(d)
}

func setOwnerMode(d *plan.Dir) error {
	info, err := os.Lstat(d.Path)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is not a folder", d.Path)
	}
	if err := os.Lchown(d.Path, d.UID, d.GID); err != nil {
		return err
	}
	return os.Chmod(d.Path, d.Mode)
}

// makeLink creates a symbolic link, or replaces what is in its place, in
// one step.
func makeLink(l *plan.Link) error {
	if err := os.MkdirAll(filepath.Dir(l.Path), 0o755); err != nil {
		return err
	}
	tmp := newName(l.Path)
	if err := os.Remove(tmp); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Symlink(l.Target, tmp); err != nil {
		return err
	}
	if info, err := os.Lstat(l.Path); err == nil && info.IsDir() {
		if err := os.RemoveAll(l.Path); err != nil {
			os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, l.Path); err != nil {
		os.Remove(tmp)
		return err
	}
	return nil
}

// owned are the folders in which hive removes what the plan does not hold.
// Nothing is ever removed anywhere else, whatever a change says.
var owned = []string{
	plan.EtcDir + "/zone-units",
	plan.QuadletsDir,
	plan.CaddyDir + "/sites",
}

// remove deletes a path and all below it.
func remove(path string) error {
	clean := filepath.Clean(path)
	for _, dir := range owned {
		if clean == path && strings.HasPrefix(clean, dir+"/") {
			return os.RemoveAll(clean)
		}
	}
	return fmt.Errorf("%s is not in a folder that hive owns, so it is not removed", path)
}

// denyCron lists a user in /etc/cron.deny: cron then refuses its crontab.
func denyCron(user string) error {
	content, err := os.ReadFile(plan.CronDeny)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if state.HasLine(content, user) {
		return nil
	}
	if len(content) > 0 && !bytes.HasSuffix(content, []byte("\n")) {
		content = append(content, '\n')
	}
	return writeFile(plan.CronDeny, append(content, user+"\n"...), 0o644, 0, 0)
}

// allowCron takes a user's line out of /etc/cron.deny again.
func allowCron(user string) error {
	content, err := os.ReadFile(plan.CronDeny)
	if errors.Is(err, fs.ErrNotExist) || (err == nil && !state.HasLine(content, user)) {
		return nil
	}
	if err != nil {
		return err
	}
	var kept []string
	for _, line := range strings.SplitAfter(string(content), "\n") {
		if strings.TrimSuffix(line, "\n") != user {
			kept = append(kept, line)
		}
	}
	return writeFile(plan.CronDeny, []byte(strings.Join(kept, "")), 0o644, 0, 0)
}
