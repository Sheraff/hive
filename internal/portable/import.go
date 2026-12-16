package portable

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// This is the one file of the package that writes, and only inside the
// folder that Import is given, through an os.Root: nothing it creates or
// changes can be outside that folder, and no link is followed out of it.

// Import extracts an archive into dir, an existing, empty folder that is
// not a symbolic link, then reads the folder back and compares it with the
// archive, the root folder's own mode, owner and time included. It never
// replaces or merges into anything: every entry is created new.
//
// For a volume (owner false), Import runs inside the zone's Podman user
// namespace, where it can give each entry its recorded numeric owner. It
// refuses to run as the machine's real root. For an owner's folder (owner
// true), it runs as the owner, never as root or in a user namespace, and
// every entry becomes the current owner's, whatever their user ID was when
// the archive was made. The archive must have been made the same way.
//
// The archive is checked while it is extracted. If Import fails, dir may
// be left partly filled, with folders still open to the importer: the
// caller must empty or recreate it before trying again. Import does not
// clean it up.
func Import(ctx context.Context, dir string, owner bool, src io.Reader) error {
	im := &importer{owner: owner}
	if owner {
		if err := requireOwner(); err != nil {
			return err
		}
		im.uid, im.gid = os.Geteuid(), os.Getegid()
	} else {
		uid, initial, err := realUser()
		if err != nil {
			return err
		}
		if uid == 0 && initial {
			return errors.New("refusing to extract an archive as the machine's root: run inside the zone's user namespace")
		}
	}
	if err := im.open(dir); err != nil {
		return err
	}
	defer im.close()
	want, err := readArchive(ctx, src, ownerMode(owner), im)
	if err != nil {
		return fmt.Errorf("importing into %s failed, which may be left partly filled: %w", dir, err)
	}
	im.close()
	got, err := scan(ctx, dir, owner, func(*entry) (io.Writer, error) { return nil, nil })
	if err != nil {
		return fmt.Errorf("reading %s back after the import: %w", dir, err)
	}
	if got != want {
		return fmt.Errorf("%s does not match the archive after the import: got %+v, want %+v", dir, got, want)
	}
	return nil
}

// importer creates the entries of an archive in a folder.
type importer struct {
	root     *os.Root
	owner    bool
	uid, gid int // the owner's, when owner is true
	file     *os.File
}

// open opens the target folder, which must exist, not be a link, be empty,
// and for an owner's folder belong to the owner.
func (im *importer) open(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, err := statOf(info)
	if err != nil {
		return err
	}
	if !st.isDir() {
		return fmt.Errorf("%s is a %s, not a folder", dir, st.kindName())
	}
	if im.owner && (int(st.uid) != im.uid || int(st.gid) != im.gid) {
		return fmt.Errorf("%s belongs to %d:%d, not to the owner %d:%d", dir, st.uid, st.gid, im.uid, im.gid)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	im.root = root
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	opened, err := fstat(f)
	if err != nil {
		return err
	}
	if opened.dev != st.dev || opened.ino != st.ino {
		return fmt.Errorf("%s %w", dir, errChanged)
	}
	switch names, err := f.Readdirnames(1); {
	case err == nil:
		return fmt.Errorf("%s is not empty (it has %q): an archive is only imported into an empty folder", dir, names[0])
	case err != io.EOF:
		return fmt.Errorf("listing %s: %w", dir, err)
	}
	return nil
}

func (im *importer) close() {
	if im.file != nil {
		im.file.Close()
		im.file = nil
	}
	if im.root != nil {
		im.root.Close()
		im.root = nil
	}
}

// ids are the owner and group to give an entry.
func (im *importer) ids(e *entry) (int, int) {
	if im.owner {
		return im.uid, im.gid
	}
	return e.uid, e.gid
}

func fileMode(perm uint32) os.FileMode {
	m := os.FileMode(perm & 0o777)
	if perm&0o4000 != 0 {
		m |= os.ModeSetuid
	}
	if perm&0o2000 != 0 {
		m |= os.ModeSetgid
	}
	if perm&0o1000 != 0 {
		m |= os.ModeSticky
	}
	return m
}

// begin creates an entry. A folder stays open to the importer (0700) until
// everything in it exists; its status is set by closeDir.
func (im *importer) begin(e *entry) (io.Writer, error) {
	if err := e.check(); err != nil {
		return nil, err
	}
	switch e.kind {
	case kindDir:
		if e.isRoot() {
			return nil, nil
		}
		return nil, im.root.Mkdir(e.rel, 0o700)
	case kindFile:
		f, err := im.root.OpenFile(e.rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return nil, err
		}
		im.file = f
		return f, nil
	case kindSymlink:
		if err := im.root.Symlink(e.target, e.rel); err != nil {
			return nil, err
		}
		uid, gid := im.ids(e)
		return nil, im.root.Lchown(e.rel, uid, gid)
	case kindLink:
		return nil, im.root.Link(e.target, e.rel)
	}
	return nil, fmt.Errorf("unexpected entry %q", e.rel)
}

// end sets a file's status once its content is written: owner first, which
// clears set-ID bits, then mode, then time.
func (im *importer) end(e *entry) error {
	if e.kind != kindFile {
		return nil
	}
	f := im.file
	im.file = nil
	uid, gid := im.ids(e)
	err := f.Chown(uid, gid)
	if err == nil {
		err = f.Chmod(fileMode(e.mode))
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = im.root.Chtimes(e.rel, time.Time{}, e.mtime)
	}
	if err != nil {
		return fmt.Errorf("setting %q: %w", e.rel, err)
	}
	return nil
}

// closeDir sets a folder's status once everything in it exists.
func (im *importer) closeDir(e *entry) error {
	d, err := im.root.Open(e.rel)
	if err == nil {
		err = d.Sync()
		if cerr := d.Close(); err == nil {
			err = cerr
		}
	}
	uid, gid := im.ids(e)
	if err == nil {
		err = im.root.Lchown(e.rel, uid, gid)
	}
	if err == nil {
		err = im.root.Chmod(e.rel, fileMode(e.mode))
	}
	if err == nil {
		err = im.root.Chtimes(e.rel, time.Time{}, e.mtime)
	}
	if err != nil {
		return fmt.Errorf("setting %q: %w", e.rel, err)
	}
	return nil
}
