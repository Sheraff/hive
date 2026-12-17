package portable

import (
	"archive/tar"
	"bytes"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// estimate walks dir as the callers of Estimate do. It returns the number
// of entries too.
func estimate(t *testing.T, dir string) (int64, int) {
	t.Helper()
	var e Estimate
	entries := 0
	must(t, filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		entries++
		return e.Add(rel, info)
	}))
	return e.Bytes(), entries
}

// A fractional timestamp adds two blocks even for an empty file.
func TestEstimateIncludesPreciseTimes(t *testing.T) {
	dir := tempDir(t)
	file := filepath.Join(dir, "empty")
	write(t, file, "", 0o600)
	archive := func(when time.Time) int64 {
		must(t, os.Chtimes(file, when, when))
		return int64(len(export(t, dir, false)))
	}
	whole, fractional := archive(time.Unix(stamp.Unix(), 0)), archive(stamp)
	got, _ := estimate(t, dir)
	if got != fractional {
		t.Errorf("estimate %d, the archive with precise times takes %d", got, fractional)
	}
	if fractional-whole != 2*block {
		t.Errorf("the archive takes %d bytes with whole seconds, %d with precise times", whole, fractional)
	}
}

func TestEstimateCoversNamesLinksAndContent(t *testing.T) {
	dir := tempDir(t)
	richTree(t, dir)
	// The first name of a file is long, and its later names hold it.
	part := strings.Repeat("0", 250)
	first := filepath.Join(part, part, part, part, "first")
	write(t, filepath.Join(dir, first), "x", 0o600)
	for i := range 20 {
		must(t, os.Link(filepath.Join(dir, first), filepath.Join(dir, fmt.Sprintf("later%d", i))))
		must(t, os.Symlink(first, filepath.Join(dir, fmt.Sprintf("to-first%d", i))))
	}
	sparse := filepath.Join(dir, "sparse")
	write(t, sparse, "", 0o600)
	must(t, os.Truncate(sparse, 1<<20+1))

	got, entries := estimate(t, dir)
	size := int64(len(export(t, dir, false)))
	// At most an unneeded extended header for each entry.
	if got < size || got > size+int64(entries)*2*block {
		t.Errorf("estimate %d for %d entries, the archive takes %d", got, entries, size)
	}
}

func TestEntrySizeCoversHeaderBoundaries(t *testing.T) {
	// Bytes that are not ASCII are always put in a record.
	text := func(n int) string { return strings.Repeat("\xff", n) }
	for n := 1; n <= maxPath; n++ {
		// Check the extremes and the lengths with no room to spare in
		// the last block, for a path alone and a path with a link target.
		if n != 1 && n != maxPath && (n+paxOverhead)%block != 0 && (2*n+paxOverhead)%block != 0 {
			continue
		}
		for _, e := range []*entry{
			{kind: kindDir, rel: text(n)},
			{kind: kindFile, rel: text(n), size: math.MaxInt64, head: true},
			{kind: kindSymlink, rel: text(n), target: text(n)},
			{kind: kindLink, rel: text(n), target: text(n)},
		} {
			e.mode, e.uid, e.gid, e.mtime = 0o7777, maxID, maxID, minTime
			checkEntrySize(t, e)
		}
	}
	checkEntrySize(t, &entry{kind: kindDir, rel: ".", mode: 0o7777, uid: maxID, gid: maxID, mtime: minTime})
}

func checkEntrySize(t *testing.T, e *entry) {
	t.Helper()
	var buf bytes.Buffer
	must(t, tar.NewWriter(&buf).WriteHeader(header(e, ownerAbsolute)))
	if got := entrySize(int64(len(e.rel)), int64(len(e.target)), 0); got < int64(buf.Len()) {
		t.Fatalf("%c with a path of %d bytes: %d, its headers take %d", e.kind, len(e.rel), got, buf.Len())
	}
}

func TestEstimateStopsAtTheLargestSize(t *testing.T) {
	const most = math.MaxInt64
	for name, got := range map[string]int64{
		"path":   entrySize(most, 0, 0),
		"target": entrySize(1, most, 0),
		"data":   entrySize(1, 0, most-1),
		"end":    (&Estimate{total: most - 1}).Bytes(),
	} {
		if got != most {
			t.Errorf("%s: %d", name, got)
		}
	}
	if roundBlock(0) != 0 || roundBlock(1) != block || roundBlock(block) != block || roundBlock(block+1) != 2*block {
		t.Error("sizes are not rounded to blocks")
	}

	file := filepath.Join(tempDir(t), "sparse")
	write(t, file, "", 0o600)
	must(t, os.Truncate(file, 1<<30))
	info, err := os.Lstat(file)
	must(t, err)
	e := Estimate{total: most - 1<<29}
	must(t, e.Add("sparse", info))
	must(t, e.Add("again", info))
	if e.Bytes() != most {
		t.Errorf("the sum is %d", e.Bytes())
	}
}
