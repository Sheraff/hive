// Package portable copies a folder of application data to a stream and back,
// in a form that does not depend on where the folder lived: the files of a
// named volume, read inside the zone's Podman user namespace, or a shared
// folder of the owner on the host.
//
// The stream is a standard POSIX (PAX) tar archive that any tar program can
// list or extract, with a few rules that make it checkable on its own:
//
//   - The first entry is the root folder, "./", with its mode, owner, group
//     and modification time, and two records: the format version and how
//     owners are recorded ("absolute" IDs, or "relative" to the owner).
//   - Every other entry is named "./<path>" (a folder "./<path>/"), comes
//     after its parent folder, and the entries are in one canonical order:
//     depth first, names sorted by their bytes. A path appears once.
//   - Only folders, regular files, symbolic links that stay inside the root
//     and hard links to an earlier file of the archive are allowed. Devices,
//     pipes, sockets, extended attributes, ACLs and every other kind of
//     metadata that could not be restored as recorded are refused.
//   - The last entry is a PAX global header with the number of entries, the
//     number of content bytes and a SHA-256 digest of the whole tree (see
//     Summary.SHA256), followed by the two zero blocks that end a tar
//     archive and nothing else. A cut or extended stream is refused.
//
// Export writes such an archive in one pass, Verify checks one without
// writing anything, and Import extracts one into an empty folder, then reads
// the folder back and compares it with the archive.
package portable

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"
	"strings"
	"time"
)

// Summary describes the tree that an archive holds. Two trees with the same
// summary have the same names, kinds, contents, link targets, hard links,
// modes, owners and modification times (a symbolic link's own mode and time
// are not part of it: Linux does not keep the one and Go cannot set the
// other).
type Summary struct {
	// UID and GID own the root folder. With owner-relative archives both
	// are 0, which stands for the owner who exports or imports.
	UID int `json:"uid"`
	GID int `json:"gid"`
	// Mode holds the root folder's permission bits, with set-user-ID,
	// set-group-ID and sticky (07777).
	Mode uint32 `json:"mode"`
	// Entries counts every entry, the root and hard links included.
	Entries int `json:"entries"`
	// Bytes counts the content of regular files, each file once.
	Bytes int64 `json:"bytes"`
	// SHA256 is the lowercase hex digest of the canonical description of
	// the tree: every entry in order, with its path, kind, mode, owner,
	// group, modification time (nanoseconds), size and content digest, the
	// target of each link, and how owners are recorded.
	SHA256 string `json:"sha256"`
}

// PAX records of the format. Other tar programs ignore them.
const (
	keyVersion = "HIVE.portable.version" // on the root: formatVersion
	keyOwner   = "HIVE.portable.owner"   // on the root: ownerAbsolute or ownerRelative
	keyLink    = "HIVE.portable.link"    // on a file that later hard links name: linkHead
	keyEntries = "HIVE.portable.entries" // trailer
	keyBytes   = "HIVE.portable.bytes"   // trailer
	keySHA256  = "HIVE.portable.sha256"  // trailer

	formatVersion = "1"
	linkHead      = "head"

	// ownerAbsolute archives keep numeric IDs as read (inside the zone's
	// user namespace for a volume). ownerRelative archives belong to the
	// owner: every entry is the owner's, recorded as 0:0, and restored to
	// whoever imports.
	ownerAbsolute = "absolute"
	ownerRelative = "relative"
)

func ownerMode(owner bool) string {
	if owner {
		return ownerRelative
	}
	return ownerAbsolute
}

// Limits that bound what an archive or a tree may make this package hold or
// do. They are variables only so that tests can lower them.
var (
	maxEntries    = 1 << 24 // entries in one archive
	maxDirEntries = 1 << 20 // names in one folder (Export holds them to sort)
	maxLinkHeads  = 1 << 20 // files with more than one name
	maxDepth      = 256     // folders between the root and an entry
)

const (
	maxPath   = 4095 // bytes of a path below the root, as PATH_MAX
	maxName   = 255  // bytes of one name
	maxTarget = 4095 // bytes of a symbolic link's target
	maxID     = 1<<32 - 2
	chunk     = 256 << 10 // copy buffer
)

// Kinds of entries.
const (
	kindDir     = 'd'
	kindFile    = 'f'
	kindSymlink = 'l'
	kindLink    = 'h' // a hard link to an earlier file
)

// entry is one entry of a tree, as read from a folder or an archive.
type entry struct {
	kind  byte
	rel   string // "." for the root, else a clean relative path
	mode  uint32 // 07777 bits
	uid   int
	gid   int
	mtime time.Time
	// target is a symbolic link's target, or a hard link's earlier file.
	target string
	size   int64
	sha    string // hex digest of a file's content
	head   bool   // a file that has other names
}

func (e *entry) isRoot() bool { return e.rel == "." }

// name is the entry's name in an archive.
func (e *entry) name() string {
	switch {
	case e.isRoot():
		return "./"
	case e.kind == kindDir:
		return "./" + e.rel + "/"
	}
	return "./" + e.rel
}

// digester computes Summary.SHA256, Entries and Bytes.
type digester struct {
	h       hash.Hash
	entries int
	bytes   int64
	buf     []byte
}

func newDigester(owners string) *digester {
	d := &digester{h: sha256.New()}
	d.h.Write([]byte("hive-portable\x00" + formatVersion + "\x00" + owners + "\x00"))
	return d
}

// add appends one entry. Paths and targets have no NUL, and the fields
// after the kind are fixed for each kind, so the encoding is unambiguous.
func (d *digester) add(e *entry) {
	b := append(d.buf[:0], e.kind, 0)
	b = append(b, e.rel...)
	b = append(b, 0)
	switch e.kind {
	case kindDir, kindFile:
		b = strconv.AppendUint(b, uint64(e.mode), 8)
		b = append(b, 0)
		b = strconv.AppendInt(b, int64(e.uid), 10)
		b = append(b, 0)
		b = strconv.AppendInt(b, int64(e.gid), 10)
		b = append(b, 0)
		b = strconv.AppendInt(b, e.mtime.UnixNano(), 10)
		b = append(b, 0)
		if e.kind == kindFile {
			b = strconv.AppendInt(b, e.size, 10)
			b = append(b, 0)
			b = append(b, e.sha...)
			b = append(b, 0)
			d.bytes += e.size
		}
	case kindSymlink:
		b = strconv.AppendInt(b, int64(e.uid), 10)
		b = append(b, 0)
		b = strconv.AppendInt(b, int64(e.gid), 10)
		b = append(b, 0)
		b = append(b, e.target...)
		b = append(b, 0)
	case kindLink:
		b = append(b, e.target...)
		b = append(b, 0)
	}
	d.h.Write(b)
	d.buf = b
	d.entries++
}

func (d *digester) sum() string { return hex.EncodeToString(d.h.Sum(nil)) }

// checkRel reports whether rel is a path this package accepts below the
// root: clean, relative, with no empty, "." or ".." name, no NUL, and
// within the limits.
func checkRel(rel string) error {
	if rel == "" || len(rel) > maxPath {
		return fmt.Errorf("path of %d bytes is empty or too long", len(rel))
	}
	depth := 0
	for name := range strings.SplitSeq(rel, "/") {
		switch {
		case name == "" || name == "." || name == "..":
			return fmt.Errorf("path %q is not clean", rel)
		case len(name) > maxName:
			return fmt.Errorf("path %q has a name longer than %d bytes", rel, maxName)
		case strings.IndexByte(name, 0) >= 0:
			return fmt.Errorf("path %q has a NUL byte", rel)
		}
		depth++
	}
	if depth > maxDepth+1 {
		return fmt.Errorf("path %q is more than %d folders deep", rel, maxDepth)
	}
	return nil
}

// checkSymlink accepts a symbolic link's target only if it is relative and
// stays inside the root, whatever the other links of the tree are: after
// its leading "..", which climb no higher than the root through the link's
// own (real) parent folders, it only descends. An empty name or "." is
// allowed anywhere and changes nothing.
func checkSymlink(rel, target string) error {
	switch {
	case target == "" || len(target) > maxTarget:
		return fmt.Errorf("symbolic link %q has a target of %d bytes", rel, len(target))
	case strings.IndexByte(target, 0) >= 0:
		return fmt.Errorf("symbolic link %q has a NUL byte in its target", rel)
	case target[0] == '/':
		return fmt.Errorf("symbolic link %q points to the absolute path %q: only relative links inside the folder are supported", rel, target)
	}
	depth := strings.Count(rel, "/") // folders above the link, below the root
	up, descended := 0, false
	for name := range strings.SplitSeq(target, "/") {
		switch name {
		case "", ".":
		case "..":
			if descended {
				return fmt.Errorf("symbolic link %q points to %q, which climbs after it descends: unsupported", rel, target)
			}
			up++
			if up > depth {
				return fmt.Errorf("symbolic link %q points to %q, outside the folder", rel, target)
			}
		default:
			descended = true
		}
	}
	return nil
}

// before reports whether path a comes before path b in the canonical order:
// depth first, names compared by their bytes. A folder comes just before
// what it holds. Neither is the root.
func before(a, b string) bool {
	n := min(len(a), len(b))
	for i := range n {
		x, y := a[i], b[i]
		if x == y {
			continue
		}
		// "/" ends a name: it sorts before every byte a name can have.
		if x == '/' {
			return true
		}
		if y == '/' {
			return false
		}
		return x < y
	}
	return len(a) < len(b)
}

// parent returns the folder that holds rel ("." for the root).
func parent(rel string) string {
	if i := strings.LastIndexByte(rel, '/'); i >= 0 {
		return rel[:i]
	}
	return "."
}

// within reports whether rel is dir or inside it.
func within(rel, dir string) bool {
	return dir == "." || rel == dir || strings.HasPrefix(rel, dir+"/")
}

// Times outside this range do not survive Go's conversion to nanoseconds
// when they are set again.
var (
	minTime = time.Unix(0, -1<<63+1)
	maxTime = time.Unix(0, 1<<63-1)
)

func checkTime(rel string, t time.Time) error {
	if t.Before(minTime) || t.After(maxTime) {
		return fmt.Errorf("%q has the unsupported modification time %v", rel, t)
	}
	return nil
}

// errChanged marks a source that changed while it was read.
var errChanged = errors.New("changed while it was read")

// check repeats, where something is created, the rules that keep it inside
// the folder: the reader has already enforced them.
func (e *entry) check() error {
	if e.isRoot() {
		return nil
	}
	if err := checkRel(e.rel); err != nil {
		return err
	}
	switch e.kind {
	case kindSymlink:
		return checkSymlink(e.rel, e.target)
	case kindLink:
		return checkRel(e.target)
	}
	return nil
}
