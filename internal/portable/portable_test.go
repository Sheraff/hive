package portable

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
)

// The tests work in temporary folders only.

func skipIfRoot(t *testing.T) {
	t.Helper()
	if _, initial, err := realUser(); err != nil || os.Geteuid() == 0 || !initial {
		t.Skip("needs an ordinary user on the machine itself")
	}
}

// tempDir is a temporary folder that the test can always remove, whatever
// modes it was given.
func tempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "portable-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				os.Chmod(path, 0o700)
			}
			return nil
		})
		// Walk again: folders that could not be listed are now open.
		filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if d != nil && d.IsDir() {
				os.Chmod(path, 0o700)
			}
			return nil
		})
		os.RemoveAll(dir)
	})
	return dir
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	must(t, os.MkdirAll(filepath.Dir(path), 0o755))
	must(t, os.WriteFile(path, []byte(content), 0o600))
	must(t, os.Chmod(path, mode))
}

var stamp = time.Unix(1_700_000_000, 123_456_789)

// richTree fills dir with what a data folder may hold: hidden and empty
// files, nested folders, restrictive and special modes, hard links in one
// folder and across folders, contained relative links, odd and long names,
// names that sort around "/", a larger file and precise times. Everything
// is the caller's.
func richTree(t *testing.T, dir string) {
	t.Helper()
	write(t, filepath.Join(dir, ".hidden"), "secret\n", 0o600)
	write(t, filepath.Join(dir, "empty"), "", 0o644)
	write(t, filepath.Join(dir, "dir/nested/deep/file.txt"), "deep\n", 0o640)
	write(t, filepath.Join(dir, "a/b"), "in a\n", 0o644)
	write(t, filepath.Join(dir, "a-c"), "next to a\n", 0o644)
	write(t, filepath.Join(dir, "a.d"), "after a\n", 0o644)
	write(t, filepath.Join(dir, "ro/inside"), "read only\n", 0o400)
	write(t, filepath.Join(dir, "links/a"), "linked\n", 0o664)
	must(t, os.Link(filepath.Join(dir, "links/a"), filepath.Join(dir, "links/b")))
	must(t, os.MkdirAll(filepath.Join(dir, "other"), 0o755))
	must(t, os.Link(filepath.Join(dir, "links/a"), filepath.Join(dir, "other/c")))
	must(t, os.Symlink("dir/nested", filepath.Join(dir, "sym")))
	must(t, os.Symlink("../a-c", filepath.Join(dir, "dir/up")))
	must(t, os.Symlink("nothere", filepath.Join(dir, "dangling")))
	must(t, os.Symlink("./dir//nested/./", filepath.Join(dir, "odd-but-inside")))
	write(t, filepath.Join(dir, "tool"), "#!/bin/true\n", 0o755|os.ModeSetuid)
	write(t, filepath.Join(dir, "bin\xff\xfe"), "not utf-8\n", 0o644)
	write(t, filepath.Join(dir, "new\nline"), "newline\n", 0o644)
	long := strings.Repeat("l", 200)
	write(t, filepath.Join(dir, long, long, "file"), "long path\n", 0o644)
	big := make([]byte, 3<<20+17)
	for i := range big {
		big[i] = byte(i*7 + i>>11)
	}
	must(t, os.WriteFile(filepath.Join(dir, "big.bin"), big, 0o644))
	must(t, os.MkdirAll(filepath.Join(dir, "shared"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, "emptydir"), 0o755))
	must(t, os.MkdirAll(filepath.Join(dir, "tmp"), 0o755))
	// Times, deepest first, then modes that close folders.
	var paths []string
	filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		must(t, err)
		paths = append(paths, path)
		return nil
	})
	for i := len(paths) - 1; i >= 0; i-- {
		info, err := os.Lstat(paths[i])
		must(t, err)
		if info.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		must(t, os.Chtimes(paths[i], stamp, stamp.Add(time.Duration(i)*time.Second+time.Duration(i))))
	}
	for path, mode := range map[string]os.FileMode{
		"shared": 0o770 | os.ModeSetgid, "tmp": 0o777 | os.ModeSticky, "ro": 0o500, ".": 0o750,
	} {
		p := filepath.Join(dir, path)
		info, err := os.Lstat(p)
		must(t, err)
		must(t, os.Chmod(p, mode))
		must(t, os.Chtimes(p, stamp, info.ModTime()))
	}
}

// node is what the tests compare of a file, read independently of the
// package.
type node struct {
	kind     string
	perm     uint32
	uid, gid uint32
	mtime    int64
	content  string
	target   string
	inode    string // the first path with the same inode
}

func readTree(t *testing.T, dir string) map[string]node {
	t.Helper()
	tree := map[string]node{}
	first := map[uint64]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, path)
		info, err := os.Lstat(path)
		if err != nil {
			return err
		}
		st := info.Sys().(*syscall.Stat_t)
		n := node{perm: st.Mode & 0o7777, uid: st.Uid, gid: st.Gid, mtime: info.ModTime().UnixNano()}
		switch {
		case info.IsDir():
			n.kind = "dir"
		case info.Mode()&fs.ModeSymlink != 0:
			n.kind, n.perm, n.mtime = "symlink", 0, 0
			n.target, err = os.Readlink(path)
		case info.Mode().IsRegular():
			n.kind = "file"
			var data []byte
			data, err = os.ReadFile(path)
			n.content = string(data)
			if f, ok := first[st.Ino]; ok {
				n.inode = f
			} else {
				first[st.Ino] = rel
				n.inode = rel
			}
		default:
			n.kind = "other"
		}
		tree[rel] = n
		return err
	})
	must(t, err)
	return tree
}

func sameTree(t *testing.T, a, b string, owner bool) {
	t.Helper()
	ta, tb := readTree(t, a), readTree(t, b)
	if len(ta) != len(tb) {
		t.Errorf("%d entries, want %d", len(tb), len(ta))
	}
	for rel, want := range ta {
		got, ok := tb[rel]
		if !ok {
			t.Errorf("%q is missing", rel)
			continue
		}
		if owner {
			want.uid, want.gid = uint32(os.Geteuid()), uint32(os.Getegid())
		}
		if got != want {
			t.Errorf("%q is %+v, want %+v", rel, got, want)
		}
	}
}

func export(t *testing.T, dir string, owner bool) []byte {
	t.Helper()
	var buf bytes.Buffer
	must(t, Export(context.Background(), dir, owner, &buf))
	return buf.Bytes()
}

func roundTrip(t *testing.T, owner bool) {
	src := tempDir(t)
	richTree(t, src)
	data := export(t, src, owner)

	sum, err := Verify(context.Background(), bytes.NewReader(data))
	must(t, err)
	direct, err := scan(context.Background(), src, owner, func(*entry) (io.Writer, error) { return nil, nil })
	must(t, err)
	if sum != direct {
		t.Fatalf("Verify says %+v, the folder %+v", sum, direct)
	}
	if sum.Mode != 0o750 || sum.Bytes < 3<<20 || sum.Entries < 30 || len(sum.SHA256) != 64 {
		t.Errorf("summary %+v", sum)
	}
	if owner && (sum.UID != 0 || sum.GID != 0) {
		t.Errorf("an owner's archive records the root as %d:%d", sum.UID, sum.GID)
	}

	dst := tempDir(t)
	must(t, Import(context.Background(), dst, owner, bytes.NewReader(data)))
	sameTree(t, src, dst, owner)

	// The same tree gives the same summary. (Not quite the same bytes: a
	// symbolic link's own time is written but cannot be restored.)
	again, err := Verify(context.Background(), bytes.NewReader(export(t, dst, owner)))
	must(t, err)
	if again != sum {
		t.Errorf("exporting the imported folder gives %+v, want %+v", again, sum)
	}
}

func TestRoundTripOwnersFolder(t *testing.T) {
	skipIfRoot(t)
	roundTrip(t, true)
}

func TestRoundTripVolume(t *testing.T) {
	skipIfRoot(t) // a single owner, the caller: see the user namespace test
	roundTrip(t, false)
}

func TestEmptyFolder(t *testing.T) {
	skipIfRoot(t)
	src := tempDir(t)
	must(t, os.Chmod(src, 0o711))
	data := export(t, src, true)
	sum, err := Verify(context.Background(), bytes.NewReader(data))
	must(t, err)
	if sum.Entries != 1 || sum.Bytes != 0 || sum.Mode != 0o711 {
		t.Errorf("summary %+v", sum)
	}
	dst := tempDir(t)
	must(t, Import(context.Background(), dst, true, bytes.NewReader(data)))
	sameTree(t, src, dst, true)
}

func TestSummaryJSON(t *testing.T) {
	got, err := json.Marshal(Summary{UID: 1, GID: 2, Mode: 0o755, Entries: 3, Bytes: 4, SHA256: "ab"})
	must(t, err)
	want := `{"uid":1,"gid":2,"mode":493,"entries":3,"bytes":4,"sha256":"ab"}`
	if string(got) != want {
		t.Errorf("got %s, want %s", got, want)
	}
}

// The digest tells trees apart by every property it covers.
func TestDigestCoversTheTree(t *testing.T) {
	skipIfRoot(t)
	base := func(t *testing.T) string {
		dir := tempDir(t)
		write(t, filepath.Join(dir, "d/f"), "content", 0o644)
		write(t, filepath.Join(dir, "g"), "other", 0o644)
		must(t, os.Symlink("d/f", filepath.Join(dir, "s")))
		for _, p := range []string{"d/f", "g", "d", "."} {
			must(t, os.Chtimes(filepath.Join(dir, p), stamp, stamp))
		}
		return dir
	}
	digest := func(dir string) string {
		sum, err := scan(context.Background(), dir, true, func(*entry) (io.Writer, error) { return nil, nil })
		must(t, err)
		return sum.SHA256
	}
	reference := digest(base(t))
	changes := map[string]func(dir string){
		"content": func(dir string) {
			must(t, os.WriteFile(filepath.Join(dir, "d/f"), []byte("Content"), 0o644))
			must(t, os.Chtimes(filepath.Join(dir, "d/f"), stamp, stamp))
		},
		"file mode": func(dir string) { must(t, os.Chmod(filepath.Join(dir, "g"), 0o640)) },
		"root mode": func(dir string) { must(t, os.Chmod(dir, 0o701)) },
		"file time": func(dir string) { must(t, os.Chtimes(filepath.Join(dir, "g"), stamp, stamp.Add(1))) },
		"root time": func(dir string) { must(t, os.Chtimes(dir, stamp, stamp.Add(time.Second))) },
		"link target": func(dir string) {
			must(t, os.Remove(filepath.Join(dir, "s")))
			must(t, os.Symlink("d/./f", filepath.Join(dir, "s")))
			must(t, os.Chtimes(dir, stamp, stamp))
		},
		"hard link": func(dir string) {
			must(t, os.Remove(filepath.Join(dir, "g")))
			must(t, os.Link(filepath.Join(dir, "d/f"), filepath.Join(dir, "g")))
			must(t, os.Chtimes(dir, stamp, stamp))
		},
	}
	for name, change := range changes {
		t.Run(name, func(t *testing.T) {
			dir := base(t)
			if digest(dir) != reference {
				t.Fatal("the same tree has another digest")
			}
			change(dir)
			if digest(dir) == reference {
				t.Error("the digest did not change")
			}
		})
	}
	// Owners are part of it: the same tree read as numeric owners differs.
	sum, err := scan(context.Background(), base(t), false, func(*entry) (io.Writer, error) { return nil, nil })
	must(t, err)
	if sum.SHA256 == reference {
		t.Error("an owner's folder and a volume share a digest")
	}
}

func smallArchive(t *testing.T) []byte {
	t.Helper()
	skipIfRoot(t)
	dir := tempDir(t)
	write(t, filepath.Join(dir, "d/f"), strings.Repeat("x", 1500), 0o644)
	write(t, filepath.Join(dir, "g"), "y", 0o644)
	must(t, os.Link(filepath.Join(dir, "g"), filepath.Join(dir, "h")))
	must(t, os.Symlink("g", filepath.Join(dir, "s")))
	return export(t, dir, true)
}

func TestVerifyRefusesCutAndExtendedArchives(t *testing.T) {
	data := smallArchive(t)
	// The trailer and end blocks may arrive one byte at a time, or in
	// the same read as the end of the stream.
	for _, src := range []io.Reader{bytes.NewReader(data), iotest.OneByteReader(bytes.NewReader(data)), iotest.DataErrReader(bytes.NewReader(data))} {
		_, err := Verify(t.Context(), src)
		must(t, err)
	}
	for n := 0; n < len(data); n += 128 {
		if _, err := Verify(context.Background(), bytes.NewReader(data[:n])); err == nil {
			t.Errorf("an archive cut at %d of %d bytes passes", n, len(data))
		}
	}
	for _, cut := range []int{1, 511, 512, 513, 1023, 1024} {
		if _, err := Verify(context.Background(), bytes.NewReader(data[:len(data)-cut])); err == nil {
			t.Errorf("an archive without its last %d bytes passes", cut)
		}
	}
	for _, extra := range []string{"\x00", "x", strings.Repeat("\x00", 512), strings.Repeat("\x00", 10240)} {
		if _, err := Verify(context.Background(), bytes.NewReader(append(bytes.Clone(data), extra...))); err == nil {
			t.Errorf("an archive followed by %d bytes passes", len(extra))
		}
	}
}

func TestVerifyRefusesDamage(t *testing.T) {
	data := smallArchive(t)
	i := bytes.Index(data, []byte(strings.Repeat("x", 1500)))
	if i < 0 {
		t.Fatal("no content found")
	}
	damaged := bytes.Clone(data)
	damaged[i+700] = 'z'
	_, err := Verify(context.Background(), bytes.NewReader(damaged))
	if err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("a changed byte of content: %v", err)
	}
	// And Import notices it too, after writing what it read.
	skipIfRoot(t)
	dst := tempDir(t)
	if err := Import(context.Background(), dst, true, bytes.NewReader(damaged)); err == nil {
		t.Error("Import takes a damaged archive")
	}
}

// item is one entry of a crafted archive.
type item struct {
	hdr  tar.Header
	body string
	raw  []byte // a USTAR entry written as is
}

// rawItem is a USTAR entry that Go's writer would refuse to write.
func rawItem(name string, typeflag byte, body string) item {
	blk := make([]byte, 512)
	copy(blk[0:], name)
	copy(blk[100:], "0000644\x00")
	copy(blk[108:], "0000000\x00")
	copy(blk[116:], "0000000\x00")
	copy(blk[124:], fmt.Sprintf("%011o\x00", len(body)))
	copy(blk[136:], fmt.Sprintf("%011o\x00", stamp.Unix()))
	blk[156] = typeflag
	copy(blk[257:], "ustar\x0000")
	copy(blk[148:], "        ")
	sum := 0
	for _, b := range blk {
		sum += int(b)
	}
	copy(blk[148:], fmt.Sprintf("%06o\x00 ", sum))
	data := append(blk, body...)
	return item{raw: append(data, make([]byte, (512-len(body)%512)%512)...)}
}

func dirItem(name string) item {
	return item{hdr: tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o755, ModTime: stamp, Format: tar.FormatPAX}}
}

func fileItem(name, body string) item {
	return item{hdr: tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), ModTime: stamp, Format: tar.FormatPAX}, body: body}
}

func rootItem() item {
	it := dirItem("./")
	it.hdr.PAXRecords = map[string]string{keyVersion: formatVersion, keyOwner: ownerRelative}
	return it
}

// craft writes items as an archive, with the trailer they would have if
// they were valid, then edit (if any) applied to the trailer's records.
func craft(t *testing.T, items []item, edit func(map[string]string)) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	d := newDigester(ownerRelative)
	for _, it := range items {
		if it.raw != nil {
			must(t, tw.Flush())
			buf.Write(it.raw)
			continue
		}
		hdr := it.hdr
		must(t, tw.WriteHeader(&hdr))
		_, err := io.WriteString(tw, it.body)
		must(t, err)
		rel := strings.TrimSuffix(strings.TrimPrefix(hdr.Name, "./"), "/")
		if rel == "" {
			rel = "."
		}
		e := &entry{rel: rel, mode: uint32(hdr.Mode), uid: hdr.Uid, gid: hdr.Gid, mtime: hdr.ModTime}
		switch hdr.Typeflag {
		case tar.TypeDir:
			e.kind = kindDir
		case tar.TypeReg:
			sum := sha256.Sum256([]byte(it.body))
			e.kind, e.size, e.sha = kindFile, hdr.Size, hex.EncodeToString(sum[:])
		case tar.TypeSymlink:
			e.kind, e.target, e.mode = kindSymlink, hdr.Linkname, 0
		case tar.TypeLink:
			e = &entry{kind: kindLink, rel: rel, target: strings.TrimPrefix(hdr.Linkname, "./")}
		}
		d.add(e)
	}
	records := map[string]string{keyEntries: strconv.Itoa(d.entries), keyBytes: strconv.FormatInt(d.bytes, 10), keySHA256: d.sum()}
	if edit != nil {
		edit(records)
	}
	must(t, tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, Format: tar.FormatPAX, PAXRecords: records}))
	must(t, tw.Close())
	return buf.Bytes()
}

func TestCraftedArchives(t *testing.T) {
	valid := []item{rootItem(), dirItem("./d/"), fileItem("./d/f", "x"), fileItem("./g", "y")}
	if _, err := Verify(context.Background(), bytes.NewReader(craft(t, valid, nil))); err != nil {
		t.Fatalf("the crafted base archive: %v", err)
	}
	with := func(edit func(*tar.Header)) item {
		it := fileItem("./x", "data")
		edit(&it.hdr)
		if it.hdr.Size == 0 {
			it.body = ""
		}
		return it
	}
	symlink := func(name, target string) item {
		return item{hdr: tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777, ModTime: stamp, Format: tar.FormatPAX}}
	}
	hardlink := func(name, target string) item {
		return item{hdr: tar.Header{Name: name, Typeflag: tar.TypeLink, Linkname: target, ModTime: stamp, Format: tar.FormatPAX}}
	}
	head := fileItem("./a", "shared")
	head.hdr.PAXRecords = map[string]string{keyLink: linkHead}
	root := rootItem()

	cases := map[string][]item{
		"parent path":            {root, fileItem("./../x", "a")},
		"absolute path":          {root, fileItem("/x", "a")},
		"bare name":              {root, fileItem("x", "a")},
		"dot dot inside":         {root, dirItem("./a/"), fileItem("./a/../b", "a")},
		"double slash":           {root, dirItem("./a/"), fileItem("./a//b", "a")},
		"dot name":               {root, fileItem("./.", "a")},
		"repeated entry":         {root, fileItem("./x", "a"), fileItem("./x", "b")},
		"repeated folder":        {root, dirItem("./a/"), dirItem("./a/")},
		"out of order":           {root, fileItem("./b", "a"), fileItem("./a", "b")},
		"slash order":            {root, fileItem("./a-c", "a"), dirItem("./a/"), fileItem("./a/b", "b")},
		"missing parent":         {root, fileItem("./a/b", "a")},
		"left folder reentered":  {root, dirItem("./a/"), fileItem("./a/x", "1"), fileItem("./b", "2"), fileItem("./a/y", "3")},
		"file under a file":      {root, fileItem("./a", "a"), fileItem("./a/b", "b")},
		"file under a link":      {root, symlink("./a", "d"), fileItem("./a/b", "b")},
		"folder without slash":   {root, with(func(h *tar.Header) { h.Typeflag, h.Size = tar.TypeDir, 0 })},
		"file with slash":        {root, rawItem("./x/", tar.TypeReg, "data")},
		"folder with content":    {root, rawItem("./x/", tar.TypeDir, "data")},
		"absolute link":          {root, symlink("./s", "/etc/passwd")},
		"escaping link":          {root, symlink("./s", "../outside")},
		"climbing link":          {root, dirItem("./d/"), symlink("./d/s", "x/../../..")},
		"empty link":             {root, symlink("./s", "")},
		"hard link to nothing":   {root, hardlink("./b", "./a")},
		"hard link without head": {root, fileItem("./a", "x"), hardlink("./b", "./a")},
		"hard link to a folder":  {root, dirItem("./a/"), hardlink("./b", "./a")},
		"hard link to a later":   {root, hardlink("./0", "./a"), head},
		"hard link outside":      {root, head, hardlink("./b", "../a")},
		"device":                 {root, with(func(h *tar.Header) { h.Typeflag, h.Size = tar.TypeChar, 0 })},
		"device numbers":         {root, with(func(h *tar.Header) { h.Devmajor = 1 })},
		"block device":           {root, with(func(h *tar.Header) { h.Typeflag, h.Size = tar.TypeBlock, 0 })},
		"fifo":                   {root, with(func(h *tar.Header) { h.Typeflag, h.Size = tar.TypeFifo, 0 })},
		"extended attribute":     {root, with(func(h *tar.Header) { h.PAXRecords = map[string]string{"SCHILY.xattr.user.x": "1"} })},
		"acl":                    {root, with(func(h *tar.Header) { h.PAXRecords = map[string]string{"SCHILY.acl.access": "user::rw-"} })},
		"unknown record":         {root, with(func(h *tar.Header) { h.PAXRecords = map[string]string{"VENDOR.thing": "1"} })},
		"access time":            {root, with(func(h *tar.Header) { h.AccessTime = stamp })},
		"user name":              {root, with(func(h *tar.Header) { h.Uname = "someone" })},
		"type bits in mode":      {root, with(func(h *tar.Header) { h.Mode = 0o100644 })},
		"other owner":            {root, with(func(h *tar.Header) { h.Uid = 1000 })},
		"other group":            {root, with(func(h *tar.Header) { h.Gid = 5 })},
		"link record on folder": {root, func() item {
			it := dirItem("./x/")
			it.hdr.PAXRecords = map[string]string{keyLink: linkHead}
			return it
		}()},
		"gnu format":           {root, with(func(h *tar.Header) { h.Format = tar.FormatGNU })},
		"huge time":            {root, with(func(h *tar.Header) { h.ModTime = time.Unix(1<<40, 0) })},
		"long name":            {root, fileItem("./"+strings.Repeat("n", 256), "a")},
		"root not first":       {fileItem("./x", "a"), root},
		"root twice":           {root, root},
		"root as file":         {rawItem("./", tar.TypeReg, "")},
		"root without version": {dirItem("./")},
		"root of another version": {func() item {
			it := rootItem()
			it.hdr.PAXRecords = map[string]string{keyVersion: "2", keyOwner: ownerRelative}
			return it
		}()},
	}
	reasons := map[string]string{
		"parent path": "not clean", "absolute path": `does not start with "./"`, "bare name": `does not start with "./"`,
		"dot dot inside": "not clean", "double slash": "not clean", "dot name": "not clean",
		"repeated entry": "out of order or repeated", "repeated folder": "out of order or repeated",
		"out of order": "out of order", "slash order": "out of order", "left folder reentered": "out of order",
		"missing parent": "without its folder", "file under a file": "without its folder", "file under a link": "without its folder",
		"folder without slash": "does not match its type", "file with slash": "does not match its type",
		"folder with content": "has a size",
		"absolute link":       "absolute path", "escaping link": "outside the folder", "climbing link": "climbs after", "empty link": "target of 0 bytes",
		"hard link to nothing": "not an earlier file", "hard link without head": "not an earlier file", "hard link to a folder": "not an earlier file",
		"hard link to a later": "not an earlier file", "hard link outside": "not an earlier file",
		"device": "unsupported type", "block device": "unsupported type", "fifo": "unsupported type", "device numbers": "device numbers",
		"extended attribute": "would be lost", "acl": "would be lost", "unknown record": "would be lost", "access time": `"atime"`,
		"user name": "user or group names", "type bits in mode": "unsupported mode",
		"other owner": "in an owner's folder", "other group": "in an owner's folder",
		"link record on folder": "invalid link record", "gnu format": "not a POSIX", "huge time": "modification time",
		"long name": "longer than 255", "root not first": "not the root folder", "root twice": "does not match its type",
		"root as file": "not the root folder", "root without version": "format version", "root of another version": "format version",
	}
	for name, items := range cases {
		t.Run(name, func(t *testing.T) {
			reason, ok := reasons[name]
			if !ok {
				t.Fatal("no expected reason")
			}
			data := craft(t, items, nil)
			_, err := Verify(context.Background(), bytes.NewReader(data))
			if err == nil || !strings.Contains(err.Error(), reason) {
				t.Errorf("got %v, want an error with %q", err, reason)
			}
		})
	}

	trailers := map[string]func(map[string]string){
		"wrong digest":  func(r map[string]string) { r[keySHA256] = strings.Repeat("0", 64) },
		"wrong count":   func(r map[string]string) { r[keyEntries] = "3" },
		"wrong bytes":   func(r map[string]string) { r[keyBytes] = "3" },
		"no digest":     func(r map[string]string) { delete(r, keySHA256) },
		"extra record":  func(r map[string]string) { r["comment"] = "x" },
		"short digest":  func(r map[string]string) { r[keySHA256] = "ab" },
		"capital hex":   func(r map[string]string) { r[keySHA256] = strings.ToUpper(r[keySHA256]) },
		"count as text": func(r map[string]string) { r[keyEntries] = "four" },
	}
	for name, edit := range trailers {
		t.Run(name, func(t *testing.T) {
			if _, err := Verify(context.Background(), bytes.NewReader(craft(t, valid, edit))); err == nil {
				t.Error("passes")
			}
		})
	}

	t.Run("no trailer", func(t *testing.T) {
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		for _, it := range valid {
			must(t, tw.WriteHeader(&it.hdr))
			io.WriteString(tw, it.body)
		}
		must(t, tw.Close())
		if _, err := Verify(context.Background(), bytes.NewReader(buf.Bytes())); err == nil {
			t.Error("passes")
		}
	})
	t.Run("entries after the trailer", func(t *testing.T) {
		data := craft(t, valid, nil)
		data = data[:len(data)-1024]
		var buf bytes.Buffer
		tw := tar.NewWriter(&buf)
		it := fileItem("./z", "late")
		must(t, tw.WriteHeader(&it.hdr))
		io.WriteString(tw, it.body)
		must(t, tw.Close())
		if _, err := Verify(context.Background(), bytes.NewReader(append(data, buf.Bytes()...))); err == nil {
			t.Error("passes")
		}
	})
	t.Run("not an archive", func(t *testing.T) {
		for _, data := range []string{"", "hello", strings.Repeat("\x00", 1024)} {
			if _, err := Verify(context.Background(), strings.NewReader(data)); err == nil {
				t.Errorf("%q passes", data)
			}
		}
	})
	t.Run("valid links", func(t *testing.T) {
		items := []item{root, head, dirItem("./d/"), symlink("./d/s", "../a"), symlink("./d/t", "../d/s"), hardlink("./z", "./a")}
		if _, err := Verify(context.Background(), bytes.NewReader(craft(t, items, nil))); err != nil {
			t.Error(err)
		}
	})
}

// Nothing of a crafted archive reaches outside the folder it is imported
// into, and Import stops at the first entry it refuses.
func TestImportStaysInside(t *testing.T) {
	skipIfRoot(t)
	base := tempDir(t)
	dst := filepath.Join(base, "dst")
	must(t, os.Mkdir(dst, 0o700))
	link := item{hdr: tar.Header{Name: "./s", Typeflag: tar.TypeSymlink, Linkname: "../", ModTime: stamp, Format: tar.FormatPAX}}
	for name, items := range map[string][]item{
		"parent path":   {rootItem(), fileItem("./../escaped", "a")},
		"escaping link": {rootItem(), link, fileItem("./s/escaped", "a")},
	} {
		t.Run(name, func(t *testing.T) {
			if err := Import(context.Background(), dst, true, bytes.NewReader(craft(t, items, nil))); err == nil {
				t.Error("passes")
			}
			if _, err := os.Lstat(filepath.Join(base, "escaped")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("something was written outside: %v", err)
			}
			entries, err := os.ReadDir(dst)
			must(t, err)
			if len(entries) != 0 {
				t.Errorf("the refused entry was created: %v", entries)
			}
		})
	}
}

func TestImportNeedsAnEmptyFolder(t *testing.T) {
	data := smallArchive(t)
	base := tempDir(t)
	full := filepath.Join(base, "full")
	write(t, filepath.Join(full, "keep"), "mine", 0o600)
	hidden := filepath.Join(base, "hidden")
	write(t, filepath.Join(hidden, ".keep"), "mine", 0o600)
	file := filepath.Join(base, "file")
	write(t, file, "", 0o600)
	link := filepath.Join(base, "link")
	must(t, os.Mkdir(filepath.Join(base, "empty"), 0o700))
	must(t, os.Symlink("empty", link))
	for name, dir := range map[string]string{
		"not empty": full, "hidden file": hidden, "a file": file, "a link": link, "missing": filepath.Join(base, "missing"),
	} {
		t.Run(name, func(t *testing.T) {
			if err := Import(context.Background(), dir, true, bytes.NewReader(data)); err == nil {
				t.Error("passes")
			}
		})
	}
	if data, err := os.ReadFile(filepath.Join(full, "keep")); err != nil || string(data) != "mine" {
		t.Errorf("the folder's file changed: %q, %v", data, err)
	}
	if entries, _ := os.ReadDir(filepath.Join(base, "empty")); len(entries) != 0 {
		t.Error("Import followed the link")
	}
}

func TestImportMatchesHowOwnersAreRecorded(t *testing.T) {
	skipIfRoot(t)
	src := tempDir(t)
	write(t, filepath.Join(src, "f"), "x", 0o644)
	volume, folder := export(t, src, false), export(t, src, true)
	if err := Import(context.Background(), tempDir(t), true, bytes.NewReader(volume)); err == nil {
		t.Error("a volume's archive is imported as an owner's folder")
	}
	if err := Import(context.Background(), tempDir(t), false, bytes.NewReader(folder)); err == nil {
		t.Error("an owner's archive is imported as a volume")
	}
}

func TestExportRefuses(t *testing.T) {
	skipIfRoot(t)
	cases := map[string]func(t *testing.T, dir string){
		"named pipe": func(t *testing.T, dir string) { must(t, syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600)) },
		"socket": func(t *testing.T, dir string) {
			l, err := net.Listen("unix", filepath.Join(dir, "sock"))
			must(t, err)
			t.Cleanup(func() { l.Close() })
		},
		"absolute link":  func(t *testing.T, dir string) { must(t, os.Symlink("/etc/hostname", filepath.Join(dir, "s"))) },
		"escaping link":  func(t *testing.T, dir string) { must(t, os.Symlink("../x", filepath.Join(dir, "s"))) },
		"climbing link":  func(t *testing.T, dir string) { must(t, os.Symlink("d/../../x", filepath.Join(dir, "s"))) },
		"unreadable":     func(t *testing.T, dir string) { write(t, filepath.Join(dir, "f"), "x", 0) },
		"closed folder":  func(t *testing.T, dir string) { must(t, os.Mkdir(filepath.Join(dir, "d"), 0)) },
		"linked symlink": func(t *testing.T, dir string) { linkedSymlink(t, dir) },
		"xattr":          func(t *testing.T, dir string) { setXattr(t, filepath.Join(dir, "f")) },
		"xattr on root":  func(t *testing.T, dir string) { setXattr(t, dir) },
		"other group":    func(t *testing.T, dir string) { otherGroup(t, filepath.Join(dir, "f")) },
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := tempDir(t)
			write(t, filepath.Join(dir, "a"), "fine", 0o644)
			setup(t, dir)
			var buf bytes.Buffer
			err := Export(context.Background(), dir, true, &buf)
			if err == nil {
				t.Fatal("passes")
			}
			t.Log(err)
		})
	}
	t.Run("a link as the folder", func(t *testing.T) {
		dir := tempDir(t)
		must(t, os.Mkdir(filepath.Join(dir, "real"), 0o700))
		must(t, os.Symlink("real", filepath.Join(dir, "link")))
		if err := Export(context.Background(), filepath.Join(dir, "link"), true, io.Discard); err == nil {
			t.Error("passes")
		}
	})
}

func linkedSymlink(t *testing.T, dir string) {
	must(t, os.Symlink("a", filepath.Join(dir, "s")))
	// link(2) without AT_SYMLINK_FOLLOW names the link itself.
	must(t, os.Link(filepath.Join(dir, "s"), filepath.Join(dir, "t")))
	info, err := os.Lstat(filepath.Join(dir, "t"))
	must(t, err)
	if info.Mode()&fs.ModeSymlink == 0 {
		t.Skip("this system follows the link")
	}
}

func setXattr(t *testing.T, path string) {
	if _, err := os.Lstat(path); err != nil {
		write(t, path, "x", 0o644)
	}
	if err := syscall.Setxattr(path, "user.test", []byte("1"), 0); err != nil {
		t.Skipf("no user extended attributes here: %v", err)
	}
}

func otherGroup(t *testing.T, path string) {
	write(t, path, "x", 0o644)
	groups, err := os.Getgroups()
	must(t, err)
	for _, g := range groups {
		if g != os.Getegid() && os.Chown(path, -1, g) == nil {
			return
		}
	}
	t.Skip("the user has no other group")
}

// A file or folder that changes while it is read fails the export.
func TestExportNoticesChanges(t *testing.T) {
	skipIfRoot(t)
	cases := map[string]func(dir string){
		"file grows": func(dir string) {
			f, err := os.OpenFile(filepath.Join(dir, "d/f"), os.O_APPEND|os.O_WRONLY, 0)
			must(t, err)
			f.WriteString("more")
			f.Close()
		},
		"file rewritten": func(dir string) {
			time.Sleep(20 * time.Millisecond) // past the kernel's clock tick
			must(t, os.WriteFile(filepath.Join(dir, "d/f"), []byte("12345"), 0o644))
		},
		"file replaced": func(dir string) {
			must(t, os.Rename(filepath.Join(dir, "d/g"), filepath.Join(dir, "d/f")))
		},
		"name added": func(dir string) { write(t, filepath.Join(dir, "d/new"), "x", 0o644) },
		"mode":       func(dir string) { must(t, os.Chmod(filepath.Join(dir, "d/f"), 0o600)) },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			dir := tempDir(t)
			write(t, filepath.Join(dir, "d/f"), "12345", 0o644)
			write(t, filepath.Join(dir, "d/g"), "other", 0o644)
			testHook = func(rel string) {
				if rel == "d/f" {
					change(dir)
				}
			}
			defer func() { testHook = nil }()
			err := Export(context.Background(), dir, true, io.Discard)
			if err == nil {
				t.Fatal("passes")
			}
			t.Log(err)
		})
	}
}

func TestCanceled(t *testing.T) {
	data := smallArchive(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dir := tempDir(t)
	write(t, filepath.Join(dir, "f"), "x", 0o644)
	if err := Export(ctx, dir, true, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("Export: %v", err)
	}
	if _, err := Verify(ctx, bytes.NewReader(data)); !errors.Is(err, context.Canceled) {
		t.Errorf("Verify: %v", err)
	}
	if err := Import(ctx, tempDir(t), true, bytes.NewReader(data)); !errors.Is(err, context.Canceled) {
		t.Errorf("Import: %v", err)
	}
}

func TestLimits(t *testing.T) {
	data := smallArchive(t)
	defer func(e, d int) { maxEntries, maxDepth = e, d }(maxEntries, maxDepth)
	maxEntries = 3
	if _, err := Verify(context.Background(), bytes.NewReader(data)); err == nil {
		t.Error("Verify passes too many entries")
	}
	dir := tempDir(t)
	write(t, filepath.Join(dir, "a/b/c/d"), "x", 0o644)
	if err := Export(context.Background(), dir, true, io.Discard); err == nil {
		t.Error("Export passes too many entries")
	}
	maxEntries = 100
	maxDepth = 2
	if err := Export(context.Background(), dir, true, io.Discard); err == nil {
		t.Error("Export passes a deep tree")
	}
	items := []item{rootItem(), dirItem("./a/"), dirItem("./a/b/"), dirItem("./a/b/c/"), fileItem("./a/b/c/d", "x")}
	if _, err := Verify(context.Background(), bytes.NewReader(craft(t, items, nil))); err == nil {
		t.Error("Verify passes a deep tree")
	}
}

func TestOutputFailure(t *testing.T) {
	skipIfRoot(t)
	dir := tempDir(t)
	write(t, filepath.Join(dir, "f"), strings.Repeat("x", 1<<20), 0o644)
	if err := Export(context.Background(), dir, true, failingWriter{}); err == nil {
		t.Error("a failing output passes")
	}
}

type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, errors.New("disk full") }

func TestInitialMap(t *testing.T) {
	for m, want := range map[string]bool{
		"         0          0 4294967295\n":        true,
		"0 1000 1\n1 100000 65536\n":                false,
		"0 0 1\n":                                   false,
		"         0          0 4294967295\n1 1 1\n": false,
		"": false,
	} {
		if got := isInitialMap(m); got != want {
			t.Errorf("%q: %v, want %v", m, got, want)
		}
	}
}

func TestOrder(t *testing.T) {
	ordered := []string{"a", "a/b", "a/b/c", "a-c", "a.d", "b", "ba", "b\xff"}
	for i := range ordered {
		for j := range ordered {
			if got := before(ordered[i], ordered[j]); got != (i < j) {
				t.Errorf("before(%q, %q) = %v", ordered[i], ordered[j], got)
			}
		}
	}
}

func TestSymlinkRule(t *testing.T) {
	for _, c := range []struct {
		rel, target string
		ok          bool
	}{
		{"s", "a", true}, {"s", "./a/b", true}, {"s", ".", true}, {"d/s", "..", true},
		{"d/s", "../x", true}, {"d/e/s", "../../x/y", true}, {"s", "a//b/", true},
		{"s", "..", false}, {"s", "../x", false}, {"d/s", "../..", false},
		{"s", "/x", false}, {"s", "a/../b", false}, {"d/s", "x/../..", false}, {"s", "", false},
	} {
		if err := checkSymlink(c.rel, c.target); (err == nil) != c.ok {
			t.Errorf("%q -> %q: %v", c.rel, c.target, err)
		}
	}
}

// In a user namespace like a zone's (an ID range from /etc/subuid), a
// volume with mixed owners and groups, set-ID bits and restrictive modes
// comes back exactly, the root's owner included. The test runs itself
// again under unshare(1), when the machine allows it.
func TestUserNamespace(t *testing.T) {
	if os.Getenv("PORTABLE_IN_NAMESPACE") == "1" {
		inNamespace(t)
		return
	}
	skipIfRoot(t)
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("no unshare")
	}
	probe := exec.Command(unshare, "--user", "--map-root-user", "--map-auto", "true")
	if out, err := probe.CombinedOutput(); err != nil {
		t.Skipf("no user namespace with a range of IDs: %v %s", err, out)
	}
	cmd := exec.Command(unshare, "--user", "--map-root-user", "--map-auto", "--", os.Args[0], "-test.run=^TestUserNamespace$", "-test.v")
	cmd.Env = append(os.Environ(), "PORTABLE_IN_NAMESPACE=1")
	out, err := cmd.CombinedOutput()
	t.Logf("%s", out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(out, []byte("namespace checks done")) {
		t.Fatal("the test did not run in the namespace")
	}
}

func inNamespace(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Fatal("not root in the namespace")
	}
	src := tempDir(t)
	richTree(t, src)
	for path, ids := range map[string][2]int{
		".": {1000, 1000}, "dir": {33, 33}, "dir/nested/deep/file.txt": {999, 5}, "empty": {0, 0},
		"sym": {12, 13}, "links/a": {2000, 2001}, "ro/inside": {70, 70}, "tool": {1, 1},
	} {
		must(t, os.Lchown(filepath.Join(src, path), ids[0], ids[1]))
	}
	// chown clears set-ID bits: put back those of the tree.
	must(t, os.Chmod(filepath.Join(src, "tool"), 0o755|os.ModeSetuid))
	write(t, filepath.Join(src, "secret"), "only root", 0)
	must(t, os.Chtimes(src, stamp, stamp))

	data := export(t, src, false)
	sum, err := Verify(context.Background(), bytes.NewReader(data))
	must(t, err)
	if sum.UID != 1000 || sum.GID != 1000 {
		t.Errorf("summary %+v", sum)
	}
	dst := tempDir(t)
	must(t, os.Chown(dst, 4, 4))
	must(t, Import(context.Background(), dst, false, bytes.NewReader(data)))
	sameTree(t, src, dst, false)

	// An owner's folder is never handled in a user namespace.
	if err := Export(context.Background(), src, true, io.Discard); err == nil {
		t.Error("an owner's export runs as root in a namespace")
	}
	if err := Import(context.Background(), tempDir(t), true, bytes.NewReader(data)); err == nil {
		t.Error("an owner's import runs as root in a namespace")
	}
	fmt.Println("namespace checks done")
}
