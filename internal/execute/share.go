package execute

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"syscall"

	"github.com/Sheraff/hive/internal/config"
	"golang.org/x/sys/unix"
)

// WriteShare edits only the draft as the caller, with LockApps held.
// Prepare both files before publishing either. Publish the Quadlet first:
// if interrupted the new view has no declaration, so config.Load refuses
// it. Doing this the other way round would expose a view to the zone
// even before the container used it.
func WriteShare(folder string, p *config.SharePlan) error {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	unit, unitMode, err := stageDraft(root, p.Container)
	if err != nil {
		return err
	}
	defer root.Remove(unit)
	conf, confMode, err := stageDraft(root, p.Conf)
	if err != nil {
		return err
	}
	defer root.Remove(conf)
	// Supplement the lock on cooperating editors with a stale-input check.
	for i, e := range []config.DraftEdit{p.Container, p.Conf} {
		mode, err := draftMode(root, e)
		if err != nil {
			return err
		}
		if mode != []fs.FileMode{unitMode, confMode}[i] {
			return fmt.Errorf("%s changed permissions during this edit. Review the draft and try again", e.File)
		}
	}
	if err := root.Rename(unit, p.Container.File); err != nil {
		return err
	}
	if p.Conf.Before == nil {
		err = root.Link(conf, p.Conf.File) // never overwrite a newly created file
	} else {
		err = root.Rename(conf, p.Conf.File)
	}
	if err != nil {
		return fmt.Errorf("updated %s but could not publish %s. Restore the draft or complete the [folders] edit before applying: %w", p.Container.File, p.Conf.File, err)
	}
	return nil
}

// CheckShareInputs reports existing draft files that would prevent a
// write. A preview never creates files to test the directory or its ACL.
func CheckShareInputs(folder string, p *config.SharePlan) error {
	root, err := os.OpenRoot(folder)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, e := range []config.DraftEdit{p.Container, p.Conf} {
		if _, err := draftMode(root, e); err != nil {
			return err
		}
	}
	return nil
}

// Restrict the helper to ordinary owner-edited files. It cannot safely
// copy ownership or hard links from a different installation.
func draftMode(root *os.Root, e config.DraftEdit) (fs.FileMode, error) {
	info, err := root.Lstat(e.File)
	if e.Before == nil && errors.Is(err, fs.ErrNotExist) {
		return 0600, nil
	}
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s must be a plain file", e.File)
	}
	f, err := root.OpenFile(e.File, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if err := checkDraftAccess(f); err != nil {
		return 0, err
	}
	opened, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if opened.Mode().Perm()&0200 == 0 {
		return 0, fmt.Errorf("%s is read-only for its owner. Review permissions or edit a writable checkout", e.File)
	}
	if e.Before != nil && os.SameFile(info, opened) {
		got, err := io.ReadAll(io.LimitReader(f, int64(len(e.Before))+1))
		if err != nil {
			return 0, err
		}
		if bytes.Equal(got, e.Before) {
			return opened.Mode().Perm(), nil
		}
	}
	return 0, fmt.Errorf("%s changed during this edit. Review the draft and try again", e.File)
}

// A newly created inode can have a different group or inherit a
// directory ACL. Refuse either before writing or relaxing the mode.
func checkDraftAccess(f *os.File) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || !info.Mode().IsRegular() || st.Nlink != 1 || int(st.Uid) != os.Geteuid() || int(st.Gid) != os.Getegid() || info.Mode() != info.Mode().Perm() {
		return fmt.Errorf("%s must be a regular file owned by the caller and their primary group, without hard links or special mode bits", f.Name())
	}
	if _, err := unix.Fgetxattr(int(f.Fd()), "system.posix_acl_access", nil); !errors.Is(err, unix.ENODATA) && !errors.Is(err, unix.EOPNOTSUPP) {
		return fmt.Errorf("cannot safely preserve access rules on %s. Review the ACL and edit manually", f.Name())
	}
	return nil
}

func stageDraft(root *os.Root, e config.DraftEdit) (string, fs.FileMode, error) {
	mode, err := draftMode(root, e)
	if err != nil {
		return "", 0, err
	}
	name := path.Join(path.Dir(e.File), ".hive-share-"+rand.Text())
	f, err := root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return "", 0, err
	}
	if err = checkDraftAccess(f); err == nil {
		_, err = f.Write(e.After)
	}
	if err == nil {
		err = f.Chmod(mode)
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		root.Remove(name)
		return "", 0, err
	}
	return name, mode, nil
}
