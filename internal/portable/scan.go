package portable

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// This file reads a folder, and nothing in it writes. It is the only file
// of the package with package syscall, for three things that os does not
// give: the numbers of a file's status (owner, device, inode, links, change
// time), opening a file read-only without following a link or waiting on a
// pipe, and listing a file's extended attributes.

// fileStat is what the package compares of a file's status.
type fileStat struct {
	dev, ino, nlink uint64
	mode            uint32 // st_mode: type and permissions
	uid, gid        uint32
	size            int64
	mtime, ctime    syscall.Timespec
}

func statOf(info os.FileInfo) (fileStat, error) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileStat{}, fmt.Errorf("no file status for %q on this system", info.Name())
	}
	return fileStat{
		dev: st.Dev, ino: st.Ino, nlink: uint64(st.Nlink),
		mode: st.Mode, uid: st.Uid, gid: st.Gid, size: st.Size,
		mtime: st.Mtim, ctime: st.Ctim,
	}, nil
}

func (s fileStat) isDir() bool     { return s.mode&syscall.S_IFMT == syscall.S_IFDIR }
func (s fileStat) isRegular() bool { return s.mode&syscall.S_IFMT == syscall.S_IFREG }
func (s fileStat) isSymlink() bool { return s.mode&syscall.S_IFMT == syscall.S_IFLNK }
func (s fileStat) perm() uint32    { return s.mode & 0o7777 }
func (s fileStat) modTime() time.Time {
	return time.Unix(s.mtime.Sec, s.mtime.Nsec)
}

// kindName names a file type for an error.
func (s fileStat) kindName() string {
	switch s.mode & syscall.S_IFMT {
	case syscall.S_IFDIR:
		return "folder"
	case syscall.S_IFREG:
		return "regular file"
	case syscall.S_IFLNK:
		return "symbolic link"
	case syscall.S_IFIFO:
		return "named pipe"
	case syscall.S_IFSOCK:
		return "socket"
	case syscall.S_IFCHR:
		return "character device"
	case syscall.S_IFBLK:
		return "block device"
	}
	return fmt.Sprintf("file of type %#o", s.mode&syscall.S_IFMT)
}

// fstat returns the status of an open file.
func fstat(f *os.File) (fileStat, error) {
	info, err := f.Stat()
	if err != nil {
		return fileStat{}, err
	}
	return statOf(info)
}

// openRead opens name in r to read it, without following a link and
// without waiting if it is a pipe.
func openRead(r *os.Root, name string) (*os.File, error) {
	return r.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

// checkXattrs refuses a file with any extended attribute: user data, an
// ACL, a capability or a security label would be lost by the archive. It
// lists the attributes of the open file through /proc, so that the name
// cannot be swapped under it. (A symbolic link cannot have user attributes
// on Linux, and the standard library cannot list the others of a link
// without following it; links are not checked.)
func checkXattrs(f *os.File, rel string) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var size int
	var lerr error
	var names []byte
	err = rc.Control(func(fd uintptr) {
		path := "/proc/self/fd/" + strconv.FormatUint(uint64(fd), 10)
		size, lerr = syscall.Listxattr(path, nil)
		if lerr == nil && size > 0 {
			names = make([]byte, size)
			size, lerr = syscall.Listxattr(path, names)
		}
	})
	switch {
	case err != nil:
		return err
	case errors.Is(lerr, syscall.ENOTSUP):
		return nil // the file system has none
	case errors.Is(lerr, syscall.ERANGE):
		return fmt.Errorf("%q has extended attributes, which the archive cannot keep", rel)
	case lerr != nil:
		return fmt.Errorf("listing the extended attributes of %q (through /proc): %w", rel, lerr)
	case size > 0:
		list := strings.Split(string(bytes.TrimRight(names[:size], "\x00")), "\x00")
		return fmt.Errorf("%q has extended attributes %q (ACLs, capabilities, labels or user data), which the archive cannot keep", rel, list)
	}
	return nil
}

// sameState reports whether a file's status is unchanged, but for the
// time it was last read.
func sameState(a, b fileStat) bool { return a == b }

// scanner walks a folder in the canonical order and describes each entry.
type scanner struct {
	ctx   context.Context
	owner bool
	uid   uint32 // the owner, when owner is true
	gid   uint32
	dev   uint64 // the root's file system
	emit  func(*entry) (io.Writer, error)
	dig   *digester
	heads map[[2]uint64]string // a file with more names, by device and inode
	buf   []byte
	sum   Summary
}

// testHook, if set, is called before a regular file is opened.
var testHook func(rel string)

// scan reads the folder dir, which must not be a symbolic link, and calls
// emit for each entry in the canonical order. For a regular file, the
// content is copied to the writer that emit returns (nil discards it). It
// fails if anything cannot be read or kept, or changes while it is read.
// With owner, every entry must belong to the caller's user and group, and
// is described as 0:0.
func scan(ctx context.Context, dir string, owner bool, emit func(*entry) (io.Writer, error)) (Summary, error) {
	s := &scanner{
		ctx: ctx, owner: owner, emit: emit,
		dig:   newDigester(ownerMode(owner)),
		heads: map[[2]uint64]string{},
		buf:   make([]byte, chunk),
	}
	if owner {
		s.uid, s.gid = uint32(os.Geteuid()), uint32(os.Getegid())
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return Summary{}, err
	}
	st, err := statOf(info)
	if err != nil {
		return Summary{}, err
	}
	if !st.isDir() {
		return Summary{}, fmt.Errorf("%s is a %s, not a folder", dir, st.kindName())
	}
	s.dev = st.dev
	root, err := os.OpenRoot(dir)
	if err != nil {
		return Summary{}, err
	}
	defer root.Close()
	if err := s.folder(root, ".", st); err != nil {
		return Summary{}, err
	}
	s.sum.Entries, s.sum.Bytes, s.sum.SHA256 = s.dig.entries, s.dig.bytes, s.dig.sum()
	return s.sum, nil
}

func (s *scanner) ids(rel string, st fileStat) (int, int, error) {
	if !s.owner {
		if st.uid > maxID || st.gid > maxID {
			return 0, 0, fmt.Errorf("%q has an unsupported owner %d:%d", rel, st.uid, st.gid)
		}
		return int(st.uid), int(st.gid), nil
	}
	if st.uid != s.uid || st.gid != s.gid {
		return 0, 0, fmt.Errorf("%q belongs to %d:%d, not to the owner %d:%d: an owner's folder must hold only the owner's files", rel, st.uid, st.gid, s.uid, s.gid)
	}
	return 0, 0, nil
}

// common checks what every entry must satisfy.
func (s *scanner) common(rel string, st fileStat) error {
	if err := s.ctx.Err(); err != nil {
		return err
	}
	if st.dev != s.dev {
		return fmt.Errorf("%q is on another file system (a mount point): unsupported", rel)
	}
	if s.dig.entries >= maxEntries {
		return fmt.Errorf("more than %d entries", maxEntries)
	}
	return checkTime(rel, st.modTime())
}

// add emits a described entry.
func (s *scanner) add(e *entry) (io.Writer, error) {
	if e.isRoot() {
		s.sum.UID, s.sum.GID, s.sum.Mode = e.uid, e.gid, e.mode
	}
	return s.emit(e)
}

// folder describes the folder r, at rel, that was found with status want,
// then what it holds.
func (s *scanner) folder(r *os.Root, rel string, want fileStat) error {
	if err := s.common(rel, want); err != nil {
		return err
	}
	f, err := openRead(r, ".")
	if err != nil {
		return fmt.Errorf("opening %q: %w", rel, err)
	}
	st, err := fstat(f)
	if err == nil && !sameState(st, want) {
		err = fmt.Errorf("%q %w", rel, errChanged)
	}
	if err == nil {
		err = checkXattrs(f, rel)
	}
	var names []string
	if err == nil {
		names, err = readNames(f, rel)
	}
	f.Close()
	if err != nil {
		return err
	}
	uid, gid, err := s.ids(rel, st)
	if err != nil {
		return err
	}
	e := &entry{kind: kindDir, rel: rel, mode: st.perm(), uid: uid, gid: gid, mtime: st.modTime()}
	if _, err := s.add(e); err != nil {
		return err
	}
	s.dig.add(e)
	slices.Sort(names)
	for _, name := range names {
		child := name
		if rel != "." {
			child = rel + "/" + name
		}
		if err := checkRel(child); err != nil {
			return err
		}
		info, err := r.Lstat(name)
		if err != nil {
			return fmt.Errorf("reading %q: %w", child, err)
		}
		cst, err := statOf(info)
		if err != nil {
			return err
		}
		switch {
		case cst.isDir():
			sub, err := r.OpenRoot(name)
			if err != nil {
				return fmt.Errorf("opening %q: %w", child, err)
			}
			err = s.folder(sub, child, cst)
			sub.Close()
			if err != nil {
				return err
			}
		case cst.isRegular():
			if err := s.file(r, name, child, cst); err != nil {
				return err
			}
		case cst.isSymlink():
			if err := s.symlink(r, name, child, cst); err != nil {
				return err
			}
		default:
			return fmt.Errorf("%q is a %s: unsupported", child, cst.kindName())
		}
	}
	// Nothing was added, removed or changed in the folder meanwhile. Its
	// names are listed again: a change can leave its times as they were,
	// which the kernel keeps to a clock tick.
	f, err = openRead(r, ".")
	if err != nil {
		return fmt.Errorf("opening %q: %w", rel, err)
	}
	end, err := fstat(f)
	var again []string
	if err == nil {
		again, err = readNames(f, rel)
	}
	f.Close()
	if err != nil {
		return err
	}
	slices.Sort(again)
	if !sameState(end, st) || !slices.Equal(again, names) {
		return fmt.Errorf("%q %w", rel, errChanged)
	}
	return nil
}

func readNames(f *os.File, rel string) ([]string, error) {
	var names []string
	for {
		batch, err := f.Readdirnames(4096)
		names = append(names, batch...)
		if len(names) > maxDirEntries {
			return nil, fmt.Errorf("%q holds more than %d names", rel, maxDirEntries)
		}
		if err == io.EOF {
			return names, nil
		}
		if err != nil {
			return nil, fmt.Errorf("listing %q: %w", rel, err)
		}
	}
}

// file describes the regular file name of r, at rel, found with status
// want, and copies its content.
func (s *scanner) file(r *os.Root, name, rel string, want fileStat) error {
	if err := s.common(rel, want); err != nil {
		return err
	}
	uid, gid, err := s.ids(rel, want)
	if err != nil {
		return err
	}
	if want.nlink > 1 {
		key := [2]uint64{want.dev, want.ino}
		if head, ok := s.heads[key]; ok {
			e := &entry{kind: kindLink, rel: rel, target: head}
			if _, err := s.add(e); err != nil {
				return err
			}
			s.dig.add(e)
			return nil
		}
	}
	if testHook != nil {
		testHook(rel)
	}
	f, err := openRead(r, name)
	if err != nil {
		return fmt.Errorf("opening %q: %w", rel, err)
	}
	defer f.Close()
	st, err := fstat(f)
	if err != nil {
		return fmt.Errorf("reading %q: %w", rel, err)
	}
	if !sameState(st, want) {
		return fmt.Errorf("%q %w", rel, errChanged)
	}
	if err := checkXattrs(f, rel); err != nil {
		return err
	}
	e := &entry{kind: kindFile, rel: rel, mode: st.perm(), uid: uid, gid: gid, mtime: st.modTime(), size: st.size}
	if st.nlink > 1 {
		if len(s.heads) >= maxLinkHeads {
			return fmt.Errorf("more than %d files with several names", maxLinkHeads)
		}
		s.heads[[2]uint64{st.dev, st.ino}] = rel
		e.head = true
	}
	w, err := s.add(e)
	if err != nil {
		return err
	}
	if w == nil {
		w = io.Discard
	}
	h := sha256.New()
	n, err := io.CopyBuffer(io.MultiWriter(w, h), &ctxReader{s.ctx, io.LimitReader(f, st.size)}, s.buf)
	if err != nil {
		return fmt.Errorf("copying %q: %w", rel, err)
	}
	if n != st.size {
		return fmt.Errorf("%q %w: %d of %d bytes", rel, errChanged, n, st.size)
	}
	if m, err := f.Read(s.buf[:1]); m != 0 || err != io.EOF {
		if err != nil && err != io.EOF {
			return fmt.Errorf("reading %q: %w", rel, err)
		}
		return fmt.Errorf("%q %w: longer than %d bytes", rel, errChanged, st.size)
	}
	if end, err := fstat(f); err != nil || !sameState(end, st) {
		return fmt.Errorf("%q %w", rel, errChanged)
	}
	e.sha = hex.EncodeToString(h.Sum(nil))
	s.dig.add(e)
	return nil
}

// symlink describes the symbolic link name of r, at rel.
func (s *scanner) symlink(r *os.Root, name, rel string, want fileStat) error {
	if err := s.common(rel, want); err != nil {
		return err
	}
	if want.nlink > 1 {
		return fmt.Errorf("symbolic link %q has %d names: hard links to a symbolic link are unsupported", rel, want.nlink)
	}
	uid, gid, err := s.ids(rel, want)
	if err != nil {
		return err
	}
	target, err := r.Readlink(name)
	if err != nil {
		return fmt.Errorf("reading %q: %w", rel, err)
	}
	info, err := r.Lstat(name)
	if err != nil {
		return fmt.Errorf("reading %q: %w", rel, err)
	}
	if end, err := statOf(info); err != nil || !sameState(end, want) {
		return fmt.Errorf("%q %w", rel, errChanged)
	}
	if err := checkSymlink(rel, target); err != nil {
		return err
	}
	e := &entry{kind: kindSymlink, rel: rel, uid: uid, gid: gid, mtime: want.modTime(), target: target}
	if _, err := s.add(e); err != nil {
		return err
	}
	s.dig.add(e)
	return nil
}

// ctxReader stops reading when its context ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c *ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// realUser reports the effective user and whether the process runs in the
// machine's own user namespace, whose map is the identity on every ID.
func realUser() (uid int, initial bool, err error) {
	data, err := os.ReadFile("/proc/self/uid_map")
	if err != nil {
		return 0, false, fmt.Errorf("reading the user namespace: %w", err)
	}
	return os.Geteuid(), isInitialMap(string(data)), nil
}

func isInitialMap(m string) bool {
	return strings.Join(strings.Fields(m), " ") == "0 0 4294967295"
}

// requireOwner refuses anything but the owner's own, unprivileged account,
// on the machine itself: the identity that owner-relative archives use.
func requireOwner() error {
	uid, initial, err := realUser()
	switch {
	case err != nil:
		return err
	case uid == 0:
		return errors.New("an owner's folder is read and written as the owner, never as root")
	case !initial:
		return errors.New("an owner's folder is read and written as the owner on the machine, not inside a user namespace")
	}
	return nil
}
