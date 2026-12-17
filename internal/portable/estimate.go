package portable

import (
	"io/fs"
	"math"
)

const (
	block = 512 // the unit in which an archive grows

	// paxOverhead is room in an entry's extended header for everything but
	// its path and link target: the "./" and "/" around them, the keys and
	// lengths of all its records, and the numbers (owner, size, time). The
	// most Export can write is about 210 bytes.
	paxOverhead = 256

	// archiveEnd is the summary (a header and its records) and the two zero
	// blocks that end an archive.
	archiveEnd = 4 * block
)

// Estimate uses file metadata to bound the size of an archive. Add entries
// in the order Export visits them. Each entry allows for an extended header
// even if Export can omit it. The caller adds a margin for a changing tree.
// The zero value is ready to use. The sum stops at the largest int64.
type Estimate struct {
	total int64
	heads map[[2]uint64]int64 // path length of a file with more names, by device and inode
}

// Add counts an entry by its path relative to the root (".") and its own
// status, without following symbolic links.
//
// A file with several names holds its data once, and each later name holds
// the first one's path. A sparse file counts at its full size, as the
// archive holds it.
func (e *Estimate) Add(rel string, info fs.FileInfo) error {
	st, err := statOf(info)
	if err != nil {
		return err
	}
	var target, data int64
	switch {
	case st.isSymlink():
		target = st.size
	case st.isRegular():
		data = st.size
		if st.nlink > 1 {
			key := [2]uint64{st.dev, st.ino}
			if head, ok := e.heads[key]; ok {
				target, data = head, 0
				break
			}
			if e.heads == nil {
				e.heads = map[[2]uint64]int64{}
			}
			e.heads[key] = int64(len(rel))
		}
	}
	e.total = addSat(e.total, entrySize(int64(len(rel)), target, data))
	return nil
}

// Bytes is the estimate, with the end of the archive.
func (e *Estimate) Bytes() int64 { return addSat(e.total, archiveEnd) }

// Even an empty file needs an extended header for a fractional timestamp.
// Count both headers, the extended records and the padded file data.
func entrySize(path, target, data int64) int64 {
	records := roundBlock(addSat(addSat(path, target), paxOverhead))
	return addSat(addSat(2*block, records), roundBlock(data))
}

// addSat adds two sizes that are not negative, up to the largest one.
func addSat(a, b int64) int64 {
	if b > math.MaxInt64-a {
		return math.MaxInt64
	}
	return a + b
}

// roundBlock rounds a size up to whole blocks, up to the largest size.
func roundBlock(n int64) int64 {
	if n > math.MaxInt64-(block-1) {
		return math.MaxInt64
	}
	return (n + block - 1) / block * block
}
