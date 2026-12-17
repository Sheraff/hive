package portable

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// Verify reads a whole archive and checks it without writing anything:
// its form, every rule of the format, every file's content against the
// digest that ends it, and that it ends exactly where it should. It returns
// the summary of the tree the archive holds.
func Verify(ctx context.Context, src io.Reader) (Summary, error) {
	sum, err := readArchive(ctx, src, "", nil)
	if err != nil {
		return Summary{}, fmt.Errorf("invalid archive: %w", err)
	}
	return sum, nil
}

// handler receives the entries of an archive as they are checked. Verify
// has none; Import creates them.
type handler interface {
	// begin is called for each entry once it is checked. For a regular
	// file, its content is then copied to the writer returned (if any).
	begin(e *entry) (io.Writer, error)
	// end is called once an entry, and a file's content, is complete.
	end(e *entry) error
	// closeDir is called once everything a folder holds has been read,
	// deepest first; the root is closed last, once the whole archive has
	// been checked.
	closeDir(e *entry) error
}

// The PAX records that an entry may carry: those that Go's tar writes for
// long names, large numbers and precise times, and the format's own.
var entryRecords = map[string]bool{
	"path": true, "linkpath": true, "size": true, "uid": true, "gid": true, "mtime": true,
	keyLink: true,
}

// tracker sees how the stream ends: tar.Reader also reports a clean end
// when the stream stops after one zero block, or none.
type tracker struct {
	r      io.Reader
	n      int64 // bytes read
	ending bool  // the required summary has been read
	zeros  int64 // zero bytes at the end of what was read
}

func (t *tracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	t.n += int64(n)
	if !t.ending {
		return n, err
	}
	tail := len(p[:n]) - len(bytes.TrimRight(p[:n], "\x00"))
	if tail == n {
		t.zeros += int64(n)
	} else {
		t.zeros = int64(tail)
	}
	return n, err
}

// readArchive checks the archive src and hands its entries to h (none for
// Verify). With want set, the archive must record owners that way.
func readArchive(ctx context.Context, src io.Reader, want string, h handler) (Summary, error) {
	br := bufio.NewReaderSize(src, 64<<10)
	tk := &tracker{r: br}
	tr := tar.NewReader(tk)
	a := &archive{ctx: ctx, tr: tr, h: h, heads: map[string]bool{}, buf: make([]byte, chunk)}

	hdr, err := a.next()
	if err != nil {
		return Summary{}, err
	}
	root, err := a.root(hdr, want)
	if err != nil {
		return Summary{}, err
	}
	if err := a.handle(root, hdr); err != nil {
		return Summary{}, err
	}
	for {
		hdr, err := a.next()
		if err != nil {
			return Summary{}, err
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			if err := a.trailer(hdr); err != nil {
				return Summary{}, err
			}
			break
		}
		e, err := a.parse(hdr)
		if err != nil {
			return Summary{}, err
		}
		if err := a.handle(e, hdr); err != nil {
			return Summary{}, err
		}
	}
	// Only the bytes after the summary can be the two final zero blocks.
	// Avoid scanning the contents of every file for trailing zeros.
	tk.ending = true
	if _, err := tr.Next(); err != io.EOF {
		if err == nil {
			return Summary{}, errors.New("entries follow the trailer")
		}
		return Summary{}, fmt.Errorf("after the trailer: %w", err)
	}
	if tk.zeros < 2*512 || tk.n%512 != 0 {
		return Summary{}, errors.New("the archive is cut short: it does not end with two zero blocks")
	}
	if _, err := br.ReadByte(); err != io.EOF {
		if err != nil {
			return Summary{}, fmt.Errorf("after the end of the archive: %w", err)
		}
		return Summary{}, errors.New("data follows the end of the archive")
	}
	for len(a.stack) > 0 {
		if err := a.pop(); err != nil {
			return Summary{}, err
		}
	}
	a.sum.Entries, a.sum.Bytes, a.sum.SHA256 = a.dig.entries, a.dig.bytes, a.dig.sum()
	return a.sum, nil
}

// archive is the state of an archive being read.
type archive struct {
	ctx    context.Context
	tr     *tar.Reader
	h      handler
	dig    *digester
	owners string
	stack  []*entry // the folders that hold the last entry, root first
	last   string   // the last path below the root
	heads  map[string]bool
	buf    []byte
	sum    Summary
}

func (a *archive) next() (*tar.Header, error) {
	if err := a.ctx.Err(); err != nil {
		return nil, err
	}
	hdr, err := a.tr.Next()
	switch {
	case err == io.EOF:
		return nil, errors.New("the archive is cut short: it ends before its trailer")
	case errors.Is(err, io.ErrUnexpectedEOF):
		return nil, errors.New("the archive is cut short in the middle of an entry")
	case err != nil:
		return nil, fmt.Errorf("reading the archive: %w", err)
	}
	return hdr, nil
}

// root checks the first entry: the root folder and the format's records.
func (a *archive) root(hdr *tar.Header, want string) (*entry, error) {
	if hdr.Typeflag != tar.TypeDir || hdr.Name != "./" {
		return nil, fmt.Errorf("the first entry is %q, not the root folder \"./\"", hdr.Name)
	}
	if v := hdr.PAXRecords[keyVersion]; v != formatVersion {
		return nil, fmt.Errorf("unsupported format version %q, want %q", v, formatVersion)
	}
	a.owners = hdr.PAXRecords[keyOwner]
	if a.owners != ownerAbsolute && a.owners != ownerRelative {
		return nil, fmt.Errorf("unsupported owner record %q", a.owners)
	}
	if want != "" && a.owners != want {
		if want == ownerRelative {
			return nil, errors.New("the archive keeps numeric owners (a volume's), not an owner's folder")
		}
		return nil, errors.New("the archive is an owner's folder, not a volume's with numeric owners")
	}
	a.dig = newDigester(a.owners)
	e, err := a.common(hdr, ".", map[string]bool{keyVersion: true, keyOwner: true})
	if err != nil {
		return nil, err
	}
	e.kind = kindDir
	a.sum.UID, a.sum.GID, a.sum.Mode = e.uid, e.gid, e.mode
	return e, nil
}

// common checks the fields every entry shares, with the records it may
// have besides entryRecords.
func (a *archive) common(hdr *tar.Header, rel string, extra map[string]bool) (*entry, error) {
	if hdr.Format&(tar.FormatUSTAR|tar.FormatPAX) == 0 {
		return nil, fmt.Errorf("%q is not a POSIX (USTAR or PAX) tar entry", hdr.Name)
	}
	for k := range hdr.PAXRecords {
		if !entryRecords[k] && !extra[k] {
			return nil, fmt.Errorf("%q has the record %q, which would be lost (extended attributes, ACLs, sparse files and access times are unsupported)", hdr.Name, k)
		}
	}
	if v, ok := hdr.PAXRecords[keyLink]; ok && (v != linkHead || hdr.Typeflag != tar.TypeReg) {
		return nil, fmt.Errorf("%q has an invalid link record", hdr.Name)
	}
	switch {
	case hdr.Mode < 0 || hdr.Mode > 0o7777:
		return nil, fmt.Errorf("%q has the unsupported mode %#o", hdr.Name, hdr.Mode)
	case hdr.Uid < 0 || hdr.Uid > maxID || hdr.Gid < 0 || hdr.Gid > maxID:
		return nil, fmt.Errorf("%q has the unsupported owner %d:%d", hdr.Name, hdr.Uid, hdr.Gid)
	case a.owners == ownerRelative && (hdr.Uid != 0 || hdr.Gid != 0):
		return nil, fmt.Errorf("%q has the owner %d:%d in an owner's folder, where every entry is the owner's (0:0)", hdr.Name, hdr.Uid, hdr.Gid)
	case hdr.Uname != "" || hdr.Gname != "":
		return nil, fmt.Errorf("%q has user or group names", hdr.Name)
	case hdr.Devmajor != 0 || hdr.Devminor != 0:
		return nil, fmt.Errorf("%q has device numbers", hdr.Name)
	case !hdr.AccessTime.IsZero() || !hdr.ChangeTime.IsZero():
		return nil, fmt.Errorf("%q has access or change times", hdr.Name)
	case len(hdr.Xattrs) > 0:
		return nil, fmt.Errorf("%q has extended attributes", hdr.Name)
	}
	if err := checkTime(rel, hdr.ModTime); err != nil {
		return nil, err
	}
	if hdr.Typeflag != tar.TypeReg && (hdr.Size != 0) {
		return nil, fmt.Errorf("%q has a size but is not a regular file", hdr.Name)
	}
	if hdr.Typeflag != tar.TypeSymlink && hdr.Typeflag != tar.TypeLink && hdr.Linkname != "" {
		return nil, fmt.Errorf("%q has a link target but is not a link", hdr.Name)
	}
	return &entry{rel: rel, mode: uint32(hdr.Mode), uid: hdr.Uid, gid: hdr.Gid, mtime: hdr.ModTime}, nil
}

// parse checks an entry other than the root, its name and its place.
func (a *archive) parse(hdr *tar.Header) (*entry, error) {
	if a.dig.entries >= maxEntries {
		return nil, fmt.Errorf("more than %d entries", maxEntries)
	}
	name, ok := strings.CutPrefix(hdr.Name, "./")
	if !ok {
		return nil, fmt.Errorf("the name %q does not start with \"./\"", hdr.Name)
	}
	rel, isDir := strings.CutSuffix(name, "/")
	if isDir != (hdr.Typeflag == tar.TypeDir) {
		return nil, fmt.Errorf("the name %q does not match its type: only folders end with \"/\"", hdr.Name)
	}
	if err := checkRel(rel); err != nil {
		return nil, err
	}
	if a.last != "" && !before(a.last, rel) {
		return nil, fmt.Errorf("%q comes after %q: the entries are out of order or repeated", rel, a.last)
	}
	e, err := a.common(hdr, rel, nil)
	if err != nil {
		return nil, err
	}
	switch hdr.Typeflag {
	case tar.TypeDir:
		e.kind = kindDir
	case tar.TypeReg:
		e.kind, e.size, e.head = kindFile, hdr.Size, hdr.PAXRecords[keyLink] == linkHead
		if e.head {
			if len(a.heads) >= maxLinkHeads {
				return nil, fmt.Errorf("more than %d files with several names", maxLinkHeads)
			}
		}
	case tar.TypeSymlink:
		if err := checkSymlink(rel, hdr.Linkname); err != nil {
			return nil, err
		}
		e.kind, e.target, e.mode = kindSymlink, hdr.Linkname, 0
	case tar.TypeLink:
		target, ok := strings.CutPrefix(hdr.Linkname, "./")
		if !ok || !a.heads[target] {
			return nil, fmt.Errorf("hard link %q points to %q, which is not an earlier file with several names", rel, hdr.Linkname)
		}
		e = &entry{kind: kindLink, rel: rel, target: target}
	default:
		return nil, fmt.Errorf("%q is of the unsupported type %q (devices, pipes and sparse files are refused)", rel, hdr.Typeflag)
	}
	// Its parent is the deepest open folder, once every folder that does
	// not hold it is closed.
	dir := parent(rel)
	for len(a.stack) > 0 && !within(dir, a.stack[len(a.stack)-1].rel) {
		if err := a.pop(); err != nil {
			return nil, err
		}
	}
	if top := a.stack[len(a.stack)-1]; top.rel != dir {
		return nil, fmt.Errorf("%q comes without its folder %q", rel, dir)
	}
	a.last = rel
	return e, nil
}

// handle hands a checked entry over and reads a file's content.
func (a *archive) handle(e *entry, hdr *tar.Header) error {
	var w io.Writer
	if a.h != nil {
		var err error
		if w, err = a.h.begin(e); err != nil {
			return err
		}
	}
	if e.kind == kindFile {
		if w == nil {
			w = io.Discard
		}
		sha := sha256.New()
		n, err := io.CopyBuffer(io.MultiWriter(w, sha), &ctxReader{a.ctx, a.tr}, a.buf)
		switch {
		case errors.Is(err, io.ErrUnexpectedEOF):
			return fmt.Errorf("the archive is cut short in the content of %q", e.rel)
		case err != nil:
			return fmt.Errorf("copying %q: %w", e.rel, err)
		case n != hdr.Size:
			return fmt.Errorf("%q has %d of its %d bytes", e.rel, n, hdr.Size)
		}
		e.sha = hex.EncodeToString(sha.Sum(nil))
		if e.head {
			a.heads[e.rel] = true
		}
	}
	a.dig.add(e)
	if a.h != nil {
		if err := a.h.end(e); err != nil {
			return err
		}
	}
	if e.kind == kindDir {
		a.stack = append(a.stack, e)
	}
	return nil
}

func (a *archive) pop() error {
	e := a.stack[len(a.stack)-1]
	a.stack = a.stack[:len(a.stack)-1]
	if a.h != nil {
		return a.h.closeDir(e)
	}
	return nil
}

// trailer checks the records that end the archive against what was read.
func (a *archive) trailer(hdr *tar.Header) error {
	want := map[string]bool{keyEntries: true, keyBytes: true, keySHA256: true}
	for k := range hdr.PAXRecords {
		if !want[k] {
			return fmt.Errorf("the trailer has the unexpected record %q", k)
		}
	}
	entries, err1 := strconv.Atoi(hdr.PAXRecords[keyEntries])
	size, err2 := strconv.ParseInt(hdr.PAXRecords[keyBytes], 10, 64)
	sum := hdr.PAXRecords[keySHA256]
	switch {
	case err1 != nil || err2 != nil || len(sum) != 64:
		return errors.New("the trailer is incomplete")
	case entries != a.dig.entries:
		return fmt.Errorf("the trailer counts %d entries, the archive has %d", entries, a.dig.entries)
	case size != a.dig.bytes:
		return fmt.Errorf("the trailer counts %d bytes, the archive has %d", size, a.dig.bytes)
	case sum != a.dig.sum():
		return fmt.Errorf("the archive's digest is %s, its trailer records %s: its content is damaged", a.dig.sum(), sum)
	}
	return nil
}
