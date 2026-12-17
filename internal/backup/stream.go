package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"slices"
	"strconv"
	"strings"
)

const (
	maxChecksum = 256     // manifest.sha256, as readManifest bounds it
	maxPadding  = 1 << 20 // zeros after the end of the tar: its last record
	maxHeaders  = 2 << 20 // before one entry; a tar reader takes 1 MiB of records
	// streamed names the stream where Verify's errors name a folder.
	streamed = "the stream"
)

// VerifyStream is Verify for a generation that arrives in src as one plain
// tar, read once to its end. It writes nothing and keeps only manifests and
// other small metadata in memory. The tar holds exactly the generation's
// contents, either at its top or all in one folder named after the
// generation.
//
// The caller obtains expectedSHA256 from a trusted copy of the handoff.
// Check it before decoding the manifest or reading any artifact.
//
// With a nil manifest, the stream's own manifest.json must come before
// every file of the data folder, as in
//
//	tar -C GENERATION -cf - manifest.json manifest.sha256 data
//
// because an image is checked against its ID, which only the manifest
// holds: the artifact's path is a hash of it. For a tool that sends the
// data first, such as restic dump, manifest is a copy of manifest.json. It
// is read before src, the entries can then come in any order, and the
// stream must still hold the same manifest.
//
// The Result is Verify's, with no Directory. A stream that does not name
// its generation cannot be checked for having been renamed. A read that
// blocks is not interrupted when ctx ends; the next one is refused.
func VerifyStream(ctx context.Context, src io.Reader, manifest io.Reader, expectedSHA256 string) (Result, error) {
	if !hashForm.MatchString(expectedSHA256) {
		return Result{}, errors.New("the expected manifest checksum is not 64 lower-case hexadecimal digits")
	}
	s := &stream{sum: expectedSHA256, seen: map[string]bool{}}
	if manifest != nil {
		data, err := io.ReadAll(io.LimitReader(ctxReader{ctx, manifest}, maxManifest+1))
		switch {
		case err != nil:
			return Result{}, fmt.Errorf("cannot read the separate manifest: %w", err)
		case len(data) > maxManifest:
			return Result{}, fmt.Errorf("the separate manifest is larger than %d bytes", maxManifest)
		}
		if err := s.use(data, "the separate file"); err != nil {
			return Result{}, err
		}
	}
	if err := s.read(ctx, src); err != nil {
		return Result{}, fmt.Errorf("backup stream: %w", err)
	}
	return result("", s.manifest, s.sum), nil
}

type stream struct {
	started  bool
	top      string // the folder that holds everything, if there is one
	sum      string // of the manifest, as the caller trusts it
	seen     map[string]bool
	manifest Manifest
	line     []byte              // the content of manifest.sha256
	data     bool                // there is a data folder
	want     map[string]Artifact // by path, those not read yet; nil without a manifest
}

func (s *stream) read(ctx context.Context, r io.Reader) error {
	// Never hand r itself to the tar reader: it would seek in a file, and
	// so skip content and miscount.
	in := &position{r: ctxReader{ctx, r}}
	tr := tar.NewReader(in)
	for {
		// Every entry was read to its end, so the next header starts at
		// the next block.
		next := roundBlock(in.n)
		in.start, in.limit = next, next+maxHeaders
		h, err := tr.Next()
		in.limit = 0
		if errors.Is(err, io.EOF) {
			// Next also accepts a short ending or a dangling extended
			// header. Insist on two blocks starting with a zero block.
			// After that first block, Next checks the second is zero.
			if in.n != next+2*tarBlock || in.first != [tarBlock]byte{} {
				return errors.New("it is cut short: the tar has no end")
			}
			break
		}
		if err != nil {
			return fmt.Errorf("unreadable tar: %w", err)
		}
		if err := s.entry(ctx, h, in.n-next, &in.first, tr); err != nil {
			return err
		}
	}
	if err := padding(in); err != nil {
		return err
	}
	return s.finish()
}

// entry checks one entry, whose headers took size bytes and began with the
// block first, and reads all of its content.
func (s *stream) entry(ctx context.Context, h *tar.Header, size int64, first *[tarBlock]byte, r io.Reader) error {
	name, err := s.place(h)
	if err != nil {
		return err
	}
	if err := s.named(); err != nil {
		return err
	}
	file := h.Typeflag == tar.TypeReg
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return fmt.Errorf("%q is stored as a sparse file, not a plain one", h.Name)
		}
	}
	inData := strings.HasPrefix(name, dataDir+"/")
	var a Artifact
	switch {
	case h.Typeflag == tar.TypeDir && h.Size == 0 && (name == "." || name == dataDir):
	case file && (name == ManifestName || name == ChecksumName):
	case file && inData && s.want == nil:
		return fmt.Errorf("%q comes before %s, which is needed to check it: put it first, or supply it separately", h.Name, ManifestName)
	case file && inData:
		var ok bool
		if a, ok = s.want[name]; !ok && !s.seen[name] {
			return fmt.Errorf("%q is not one of its artifacts", h.Name)
		}
	default:
		return fmt.Errorf("it holds %q (type %q), which is not part of a generation", h.Name, h.Typeflag)
	}
	if !plainHeaders(h, size, first) {
		return fmt.Errorf("%q has repeated or malformed extended headers", h.Name)
	}
	// Only names of a generation get here, which bounds seen.
	if s.seen[name] {
		return fmt.Errorf("%q appears twice", h.Name)
	}
	s.seen[name] = true

	switch {
	case name == dataDir:
		s.data = true
	case name == ManifestName:
		return s.readManifest(h, r)
	case name == ChecksumName:
		s.line, err = small(h, r, maxChecksum)
		return err
	case inData:
		s.data = true
		delete(s.want, name)
		if h.Size != a.Size {
			err = errors.New("its size or checksum differs from the manifest's")
		}
		var got Artifact
		if err == nil {
			got, err = inspectReader(ctx, r, h.Size, a.ID, a.Path)
		}
		if err == nil {
			err = matchArtifact(got, a)
		}
		if err != nil {
			return fmt.Errorf("artifact %s is damaged: %w", a.ID, err)
		}
	}
	return nil
}

// place returns an entry's clean name inside the generation, "." for the
// generation itself. The first entry decides whether a folder named after
// the generation holds everything.
func (s *stream) place(h *tar.Header) (string, error) {
	name := h.Name
	if h.Typeflag == tar.TypeDir {
		name = strings.TrimSuffix(name, "/")
	}
	name = strings.TrimPrefix(name, "./")
	if !fs.ValidPath(name) {
		return "", fmt.Errorf("invalid entry name %q", h.Name)
	}
	top, rest, below := strings.Cut(name, "/")
	if !s.started {
		s.started = true
		if generationForm.MatchString(top) {
			s.top = top
		}
	}
	switch {
	case s.top == "":
		return name, nil
	case top != s.top:
		return "", fmt.Errorf("%q is outside the folder %s", h.Name, s.top)
	case !below:
		return ".", nil
	}
	return rest, nil
}

// readManifest reads the stream's manifest. With a separate one already
// in use, it must be the same.
func (s *stream) readManifest(h *tar.Header, r io.Reader) error {
	data, err := small(h, r, maxManifest)
	if err != nil {
		return err
	}
	if s.want != nil {
		return s.trusted(data, streamed)
	}
	if err := s.use(data, streamed); err != nil {
		return err
	}
	return s.named()
}

// trusted checks that a manifest is the one the caller expects.
func (s *stream) trusted(data []byte, from string) error {
	if sum := sumOf(data); sum != s.sum {
		return fmt.Errorf("the manifest of %s has checksum %s, not the expected %s", from, sum, s.sum)
	}
	return nil
}

// use checks a manifest, first that it is the trusted one and then on its
// own, and expects its artifacts.
func (s *stream) use(data []byte, from string) error {
	if err := s.trusted(data, from); err != nil {
		return err
	}
	m, err := decodeManifest(data, from)
	if err != nil {
		return err
	}
	s.manifest = m
	s.want = make(map[string]Artifact, len(m.Artifacts))
	for _, a := range m.Artifacts {
		s.want[a.Path] = a
	}
	return nil
}

// named checks the folder's name, once it and the manifest are known.
func (s *stream) named() error {
	if s.top != "" && s.want != nil && s.manifest.Generation != s.top {
		return fmt.Errorf("folder %s holds generation %s: a generation keeps its name", s.top, s.manifest.Generation)
	}
	return nil
}

// finish checks, at the end of the stream, that nothing is missing.
func (s *stream) finish() error {
	switch {
	case !s.seen[ManifestName]:
		return fmt.Errorf("%s is missing", ManifestName)
	case !s.seen[ChecksumName]:
		return fmt.Errorf("%s is missing", ChecksumName)
	case !s.data:
		return fmt.Errorf("it has no %s folder", dataDir)
	}
	if err := checkChecksum(s.line, s.sum, streamed); err != nil {
		return err
	}
	if missing := slices.Sorted(maps.Keys(s.want)); len(missing) > 0 {
		return fmt.Errorf("%s is missing", missing[0])
	}
	return nil
}

// plainHeaders says whether the size bytes before an entry's content, which
// begin with the block first, are its header and at most one extended
// header, with each record once. The tar reader silently keeps the last of
// several, where another tool may keep the first and see another entry.
func plainHeaders(h *tar.Header, size int64, first *[tarBlock]byte) bool {
	if size == tarBlock {
		return true
	}
	// An extended header is a block that declares its content's length.
	length, err := strconv.ParseInt(strings.Trim(string(first[124:136]), " \x00"), 8, 64)
	if err != nil || length <= 0 || size != 2*tarBlock+roundBlock(length) {
		return false
	}
	if first[156] == tar.TypeGNULongName {
		return length == int64(len(h.Name)) || length == int64(len(h.Name))+1 // with a NUL
	}
	var records int64
	for k, v := range h.PAXRecords {
		// "LENGTH KEY=VALUE\n", where LENGTH counts its own digits.
		rest := len(k) + len(v) + 3
		n := rest + len(strconv.Itoa(rest))
		n = rest + len(strconv.Itoa(n))
		records += int64(n)
	}
	return length == records
}

// small reads a file to keep in memory, of at most limit bytes.
func small(h *tar.Header, r io.Reader, limit int64) ([]byte, error) {
	if h.Size > limit {
		return nil, fmt.Errorf("%q is larger than %d bytes", h.Name, limit)
	}
	data, err := io.ReadAll(r)
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", h.Name, err)
	}
	return data, nil
}

// padding reads what follows the end of the tar: only the zeros that fill
// its last record, up to maxPadding.
func padding(r io.Reader) error {
	buf := make([]byte, 32<<10)
	for total := 0; ; {
		n, err := r.Read(buf)
		total += n
		for _, b := range buf[:n] {
			if b != 0 {
				return errors.New("data follows the end of the tar")
			}
		}
		switch {
		case total > maxPadding:
			return fmt.Errorf("more than %d bytes follow the end of the tar", maxPadding)
		case err == io.EOF:
			return nil
		case err != nil:
			return fmt.Errorf("after the end of the tar: %w", err)
		}
	}
}

// position counts bytes and hides Seek. Only during Next, bound the
// headers and save the first block after the preceding file's padding.
type position struct {
	r            io.Reader
	n            int64
	start, limit int64
	first        [tarBlock]byte
}

func (p *position) Read(b []byte) (int, error) {
	if p.limit != 0 {
		if p.n >= p.limit {
			return 0, fmt.Errorf("more than %d bytes of headers before an entry", maxHeaders)
		}
		b = b[:min(int64(len(b)), p.limit-p.n)]
	}
	n, err := p.r.Read(b)
	// ReadFull discards an error delivered with the last bytes of
	// a block. A failed transfer must never count as a verified copy.
	if err != nil && err != io.EOF {
		return 0, err
	}
	if p.limit != 0 && p.n < p.start+tarBlock && p.n+int64(n) > p.start {
		copy(p.first[max(0, p.n-p.start):], b[max(0, p.start-p.n):n])
	}
	p.n += int64(n)
	return n, err
}
