package portable

import (
	"archive/tar"
	"bufio"
	"context"
	"fmt"
	"io"
	"strconv"
	"time"
)

// Export writes the folder dir to out as an archive, in one pass. It reads
// and writes nothing else, and leaves the checks that need the whole
// archive again to Verify and Import.
//
// For a volume (owner false), Export runs where the volume's files have
// their real owners, inside the zone's Podman user namespace, and keeps
// their numeric owners and groups as it sees them. For an owner's folder
// (owner true), it runs as the owner, never as root or in a user namespace;
// every entry must be the owner's user and group, and is recorded as 0:0,
// "the owner".
//
// Export fails, leaving out incomplete, if anything cannot be read, is of a
// kind the archive cannot hold (a device, pipe, socket, mount point,
// extended attribute or ACL, a hard link to a symbolic link, or a symbolic
// link that is absolute or leaves the folder), or changes while it is read.
// The caller must then discard what was written.
func Export(ctx context.Context, dir string, owner bool, out io.Writer) error {
	if owner {
		if err := requireOwner(); err != nil {
			return err
		}
	}
	bw := bufio.NewWriterSize(out, 64<<10)
	tw := tar.NewWriter(bw)
	owners := ownerMode(owner)
	sum, err := scan(ctx, dir, owner, func(e *entry) (io.Writer, error) {
		if err := tw.WriteHeader(header(e, owners)); err != nil {
			return nil, fmt.Errorf("writing %q: %w", e.rel, err)
		}
		if e.kind == kindFile {
			return tw, nil
		}
		return nil, nil
	})
	if err != nil {
		return fmt.Errorf("exporting %s: %w", dir, err)
	}
	err = tw.WriteHeader(&tar.Header{
		Typeflag: tar.TypeXGlobalHeader,
		Format:   tar.FormatPAX,
		PAXRecords: map[string]string{
			keyEntries: strconv.Itoa(sum.Entries),
			keyBytes:   strconv.FormatInt(sum.Bytes, 10),
			keySHA256:  sum.SHA256,
		},
	})
	if err == nil {
		err = tw.Close()
	}
	if err == nil {
		err = bw.Flush()
	}
	if err != nil {
		return fmt.Errorf("exporting %s: writing the archive: %w", dir, err)
	}
	return nil
}

// header is the tar header of an entry.
func header(e *entry, owners string) *tar.Header {
	hdr := &tar.Header{
		Name:    e.name(),
		Mode:    int64(e.mode),
		Uid:     e.uid,
		Gid:     e.gid,
		ModTime: e.mtime,
		Format:  tar.FormatPAX,
	}
	switch e.kind {
	case kindDir:
		hdr.Typeflag = tar.TypeDir
		if e.isRoot() {
			hdr.PAXRecords = map[string]string{keyVersion: formatVersion, keyOwner: owners}
		}
	case kindFile:
		hdr.Typeflag, hdr.Size = tar.TypeReg, e.size
		if e.head {
			hdr.PAXRecords = map[string]string{keyLink: linkHead}
		}
	case kindSymlink:
		hdr.Typeflag, hdr.Linkname, hdr.Mode = tar.TypeSymlink, e.target, 0o777
	case kindLink:
		// A second name of an earlier file: its status is the file's.
		hdr.Typeflag, hdr.Linkname = tar.TypeLink, "./"+e.target
		hdr.Mode, hdr.Uid, hdr.Gid, hdr.ModTime = 0, 0, 0, time.Unix(0, 0)
	}
	return hdr
}
