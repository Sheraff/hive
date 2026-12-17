package backup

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
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/Sheraff/hive/internal/imagearchive"
	"github.com/Sheraff/hive/internal/portable"
)

type tarEntry struct {
	tar.Header
	body []byte
}

func fileEntry(name string, body []byte) tarEntry {
	return tarEntry{tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o400, Size: int64(len(body))}, body}
}

func dirEntry(name string) tarEntry {
	return tarEntry{tar.Header{Name: name, Typeflag: tar.TypeDir, Mode: 0o700}, nil}
}

// genEntries lists a generation as "tar -cf - ." may, the manifest first.
func genEntries(t *testing.T, gen string) []tarEntry {
	t.Helper()
	read := func(name string) tarEntry {
		data, err := os.ReadFile(filepath.Join(gen, name))
		if err != nil {
			t.Fatal(err)
		}
		return fileEntry("./"+name, data)
	}
	entries := []tarEntry{dirEntry("./"), read(ManifestName), read(ChecksumName), dirEntry("./data/")}
	files, err := os.ReadDir(filepath.Join(gen, dataDir))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		entries = append(entries, read(dataDir+"/"+f.Name()))
	}
	return entries
}

func tarOf(t *testing.T, entries []tarEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		if err := tw.WriteHeader(&e.Header); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write(e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// sameAsVerify checks a stream's result against the folder's own.
func sameAsVerify(t *testing.T, gen string, got Result, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
	want, err := Verify(context.Background(), gen)
	if err != nil {
		t.Fatal(err)
	}
	want.Directory = ""
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("stream %+v\nfolder %+v", got, want)
	}
}

func find(entries []tarEntry, name string) int {
	return slices.IndexFunc(entries, func(e tarEntry) bool { return e.Name == name })
}

func TestVerifyStreamMatchesVerify(t *testing.T) {
	_, r := prepared(t)
	ctx := context.Background()
	entries := genEntries(t, r.Directory)
	data := tarOf(t, entries)
	for name, src := range map[string]io.Reader{
		"whole":       bytes.NewReader(data),
		"one byte":    iotest.OneByteReader(bytes.NewReader(data)),
		"half reads":  iotest.HalfReader(bytes.NewReader(data)),
		"data at EOF": iotest.DataErrReader(bytes.NewReader(data)),
		"padded":      bytes.NewReader(append(slices.Clone(data), make([]byte, maxPadding)...)),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := VerifyStream(ctx, src, nil, r.ManifestSHA256)
			sameAsVerify(t, r.Directory, got, err)
		})
	}
	t.Run("checksum last", func(t *testing.T) {
		e := slices.Clone(entries)
		e = append(slices.Delete(e, 2, 3), entries[2])
		got, err := VerifyStream(ctx, bytes.NewReader(tarOf(t, e)), nil, r.ManifestSHA256)
		sameAsVerify(t, r.Directory, got, err)
	})
	t.Run("data first with a separate manifest", func(t *testing.T) {
		e := slices.Clone(entries)
		slices.Reverse(e)
		stream := tarOf(t, e)
		manifest := entries[1].body
		got, err := VerifyStream(ctx, bytes.NewReader(stream), bytes.NewReader(manifest), r.ManifestSHA256)
		sameAsVerify(t, r.Directory, got, err)
		if _, err := VerifyStream(ctx, bytes.NewReader(stream), nil, r.ManifestSHA256); err == nil || !strings.Contains(err.Error(), "comes before manifest.json") {
			t.Fatalf("without it: %v", err)
		}
	})
	// A file can seek: the reader must not skip what it has to count.
	t.Run("file", func(t *testing.T) {
		name := filepath.Join(t.TempDir(), "gen.tar")
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		got, err := VerifyStream(ctx, f, nil, r.ManifestSHA256)
		sameAsVerify(t, r.Directory, got, err)
	})
}

func TestVerifyStreamReadsSystemTar(t *testing.T) {
	if _, err := exec.LookPath("tar"); err != nil {
		t.Skip(err)
	}
	_, r := prepared(t)
	root, gen := filepath.Split(r.Directory)
	manifest, err := os.ReadFile(filepath.Join(r.Directory, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) []byte {
		t.Helper()
		out, err := exec.Command("tar", args...).Output()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for name, args := range map[string][]string{
		"contents":         {"-C", r.Directory, "-cf", "-", ManifestName, ChecksumName, dataDir},
		"pax":              {"-C", r.Directory, "--format=pax", "-cf", "-", ManifestName, ChecksumName, dataDir},
		"folder":           {"-C", root, "-cf", "-", gen + "/" + ManifestName, gen + "/" + ChecksumName, gen + "/" + dataDir},
		"long names":       {"-C", root, "-cf", "-", "./" + gen + "/" + ManifestName, "./" + gen + "/" + ChecksumName, "./" + gen + "/" + dataDir},
		"posix long names": {"-C", root, "--format=posix", "-cf", "-", "./" + gen + "/" + ManifestName, "./" + gen + "/" + ChecksumName, "./" + gen + "/" + dataDir},
		"ustar":            {"-C", r.Directory, "--format=ustar", "-cf", "-", ManifestName, ChecksumName, dataDir},
		"v7":               {"-C", r.Directory, "--format=v7", "-cf", "-", ManifestName, ChecksumName, dataDir},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := VerifyStream(context.Background(), bytes.NewReader(run(args...)), nil, r.ManifestSHA256)
			sameAsVerify(t, r.Directory, got, err)
		})
	}
	for name, args := range map[string][]string{
		"any order":           {"-C", r.Directory, "-cf", "-", "."},
		"any order in folder": {"-C", root, "-cf", "-", gen},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := VerifyStream(context.Background(), bytes.NewReader(run(args...)), bytes.NewReader(manifest), r.ManifestSHA256)
			sameAsVerify(t, r.Directory, got, err)
		})
	}
	t.Run("sparse", func(t *testing.T) {
		// An artifact with a hole: the form is refused before its content.
		name := artifactFile(r, "tunes/volume/pg")
		if err := os.Truncate(name, 0); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(name, 1<<20); err != nil {
			t.Fatal(err)
		}
		for _, format := range []string{"gnu", "pax"} {
			out := run("-C", r.Directory, "-S", "--format="+format, "-cf", "-", ManifestName, ChecksumName, dataDir)
			_, err := VerifyStream(context.Background(), bytes.NewReader(out), nil, r.ManifestSHA256)
			if err == nil || !(strings.Contains(err.Error(), "sparse file") || strings.Contains(err.Error(), "type 'S'")) {
				t.Errorf("%s: %v", format, err)
			}
		}
	})
}

func TestVerifyStreamRefuses(t *testing.T) {
	_, r := prepared(t)
	base := genEntries(t, r.Directory)
	pg := "./" + artifactPath("tunes/volume/pg")
	img := "./" + artifactPath(ImageKey(imgB))
	add := func(e ...tarEntry) func([]tarEntry) []tarEntry {
		return func(all []tarEntry) []tarEntry { return append(all, e...) }
	}
	drop := func(name string) func([]tarEntry) []tarEntry {
		return func(all []tarEntry) []tarEntry {
			i := find(all, name)
			return slices.Delete(all, i, i+1)
		}
	}
	replace := func(name string, e tarEntry) func([]tarEntry) []tarEntry {
		return func(all []tarEntry) []tarEntry { all[find(all, name)] = e; return all }
	}
	flip := func(name string) func([]tarEntry) []tarEntry {
		return func(all []tarEntry) []tarEntry {
			e := &all[find(all, name)]
			e.body = slices.Clone(e.body)
			e.body[len(e.body)/2] ^= 1
			return all
		}
	}
	manifest := func(edit func(*Manifest)) func([]tarEntry) []tarEntry {
		return func(all []tarEntry) []tarEntry {
			m := readGen(t, r.Directory)
			edit(&m)
			data, err := canonical(m)
			if err != nil {
				t.Fatal(err)
			}
			all[1], all[2] = fileEntry("./"+ManifestName, data), fileEntry("./"+ChecksumName, checksumLine(sumOf(data)))
			return all
		}
	}
	// trusted marks the cases whose edited manifest is the one expected.
	trusted := map[string]bool{"damaged manifest": true, "large manifest": true, "not canonical": true,
		"tree summary differs": true, "recorded sum differs": true, "dropped from manifest": true, "other path": true}
	link := func(name string, typ byte, target string) tarEntry {
		return tarEntry{tar.Header{Name: name, Typeflag: typ, Linkname: target}, nil}
	}
	within := func(top string) func([]tarEntry) []tarEntry {
		return func(all []tarEntry) []tarEntry {
			for i := range all {
				all[i].Name = top + strings.TrimPrefix(all[i].Name, ".")
			}
			return all
		}
	}
	for name, c := range map[string]struct {
		edit func([]tarEntry) []tarEntry
		want string
	}{
		"duplicate artifact":   {func(a []tarEntry) []tarEntry { return append(a, a[find(a, pg)]) }, "appears twice"},
		"duplicate other form": {func(a []tarEntry) []tarEntry { e := a[find(a, pg)]; e.Name = e.Name[2:]; return append(a, e) }, "appears twice"},
		"duplicate manifest":   {func(a []tarEntry) []tarEntry { return append(a, a[1]) }, "appears twice"},
		"duplicate folder":     {add(dirEntry("data")), "appears twice"},
		"missing artifact":     {drop(pg), artifactPath("tunes/volume/pg") + " is missing"},
		"missing manifest":     {func(a []tarEntry) []tarEntry { return []tarEntry{a[0], a[2], a[3]} }, "manifest.json is missing"},
		"missing checksum":     {drop("./" + ChecksumName), "manifest.sha256 is missing"},
		"empty":                {func([]tarEntry) []tarEntry { return nil }, "manifest.json is missing"},
		"extra artifact":       {add(fileEntry("./data/extra.tar", nil)), "not one of its artifacts"},
		"extra top file":       {add(fileEntry("./README", nil)), "not part of a generation"},
		"extra folder":         {add(dirEntry("./data/more/")), "not part of a generation"},
		"artifact as folder":   {replace(pg, dirEntry(pg+"/")), "not part of a generation"},
		"symbolic link":        {replace(pg, link(pg, tar.TypeSymlink, "../manifest.json")), "not part of a generation"},
		"hard link":            {replace(pg, link(pg, tar.TypeLink, img)), "not part of a generation"},
		"folder with a size":   {add(tarEntry{tar.Header{Name: "./data/", Typeflag: tar.TypeDir, Size: 512}, nil}), "not part of a generation"},
		"data is a link":       {replace("./data/", link("./data", tar.TypeSymlink, "/tmp")), "not part of a generation"},
		"pipe":                 {add(link("./pipe", tar.TypeFifo, "")), "not part of a generation"},
		"global header": {func(a []tarEntry) []tarEntry {
			return append([]tarEntry{{tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"path": "x"}}, nil}}, a...)
		}, "type 'g'"},
		"parent name":      {add(fileEntry("./data/../manifest.json", nil)), "invalid entry name"},
		"escaping name":    {add(fileEntry("../x", nil)), "invalid entry name"},
		"absolute name":    {add(fileEntry("/manifest.json", nil)), "invalid entry name"},
		"root as absolute": {add(dirEntry("/")), "invalid entry name"},
		"doubled slash":    {add(fileEntry("data//x", nil)), "invalid entry name"},
		"flipped store":    {flip(pg), "tunes/volume/pg is damaged"},
		"flipped image":    {flip(img), ImageKey(imgB) + " is damaged"},
		"longer artifact": {func(a []tarEntry) []tarEntry {
			i := find(a, pg)
			a[i] = fileEntry(pg, append(slices.Clone(a[i].body), 0))
			return a
		}, "size or checksum differs"},
		"swapped artifacts": {func(a []tarEntry) []tarEntry {
			i, j := find(a, pg), find(a, img)
			a[i].Name, a[j].Name = img, pg
			return a
		}, "is damaged"},
		"flipped manifest": {func(a []tarEntry) []tarEntry {
			a[1].body = bytes.Replace(a[1].body, []byte(`"ctr-web"`), []byte(`"ctr-wob"`), 1)
			return a
		}, "not the expected"},
		"damaged manifest": {func(a []tarEntry) []tarEntry {
			a[1].body = bytes.Replace(a[1].body, []byte(`"ctr-web"`), []byte(`"ctr-wob"`), 1)
			return a
		}, "checksum differs"},
		"another manifest": {manifest(func(m *Manifest) { m.Plan.ConfigRevision = "other" }), "not the expected"},
		"checksum form":    {replace("./"+ChecksumName, fileEntry("./"+ChecksumName, []byte("x\n"))), "is not one line"},
		"large checksum":   {replace("./"+ChecksumName, fileEntry("./"+ChecksumName, make([]byte, maxChecksum+1))), "larger than 256"},
		"large manifest":   {replace("./"+ManifestName, fileEntry("./"+ManifestName, make([]byte, maxManifest+1))), "larger than"},
		"not canonical": {func(a []tarEntry) []tarEntry {
			a[1] = fileEntry(a[1].Name, append([]byte(" "), a[1].body...))
			return a
		}, "canonical"},
		"tree summary differs":  {manifest(func(m *Manifest) { m.Artifacts[6].Tree.UID++ }), "differ from the manifest's summary"},
		"recorded sum differs":  {manifest(func(m *Manifest) { m.Artifacts[6].SHA256 = strings.Repeat("0", 64) }), "size or checksum differs"},
		"dropped from manifest": {manifest(func(m *Manifest) { m.Artifacts = m.Artifacts[1:] }), "no artifact for " + ImageKey(imgA)},
		"other path":            {manifest(func(m *Manifest) { m.Artifacts[0].Path = "data/../manifest.json" }), "not at its path"},
		"renamed generation":    {within("20260101T000000Z-00000000"), "keeps its name"},
		"other folder":          {within("backup"), "not part of a generation"},
		"outside the folder": {func(a []tarEntry) []tarEntry {
			return append(within(r.Generation)(a), fileEntry("data/x", nil))
		}, "is outside the folder"},
	} {
		t.Run(name, func(t *testing.T) {
			entries, sum := c.edit(slices.Clone(base)), r.ManifestSHA256
			if trusted[name] {
				sum = sumOf(entries[1].body)
			}
			_, err := VerifyStream(context.Background(), bytes.NewReader(tarOf(t, entries)), nil, sum)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
		})
	}
}

func TestVerifyStreamSeparateManifest(t *testing.T) {
	_, r := prepared(t)
	entries := genEntries(t, r.Directory)
	good, body := tarOf(t, entries), entries[1].body
	m := readGen(t, r.Directory)
	m.Plan.ConfigRevision = "other"
	other, err := canonical(m)
	if err != nil {
		t.Fatal(err)
	}
	renamed := []tarEntry{dirEntry("20260101T000000Z-00000000/")}
	for name, c := range map[string]struct {
		stream, manifest []byte
		sum, want        string
	}{
		"not the pinned one":    {good, other, r.ManifestSHA256, "separate file has checksum"},
		"not the stream's":      {good, other, sumOf(other), "the stream has checksum"},
		"missing in the stream": {tarOf(t, slices.Delete(slices.Clone(entries), 1, 2)), body, r.ManifestSHA256, "manifest.json is missing"},
		"too large":             {good, make([]byte, maxManifest+1), r.ManifestSHA256, "larger than"},
		"not a manifest":        {good, []byte("{}\n"), sumOf([]byte("{}\n")), "schema 0"},
		"renamed generation":    {tarOf(t, renamed), body, r.ManifestSHA256, "keeps its name"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := VerifyStream(context.Background(), bytes.NewReader(c.stream), bytes.NewReader(c.manifest), c.sum)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if !reflect.DeepEqual(got, Result{}) {
				t.Fatalf("a refusal returned %+v", got)
			}
		})
	}
}

func TestVerifyStreamRefusesABadEnd(t *testing.T) {
	_, r := prepared(t)
	data := tarOf(t, genEntries(t, r.Directory))
	// The last artifact is a tar itself, or ends with the padding of its
	// block: its zeros must not pass for the end of the outer one.
	for n := 0; n < len(data); n += 512 {
		for _, cut := range []int{n, n + 1, n + 511} {
			if _, err := VerifyStream(context.Background(), bytes.NewReader(data[:cut]), nil, r.ManifestSHA256); err == nil {
				t.Fatalf("accepted the first %d of %d bytes", cut, len(data))
			}
		}
	}
	for name, tail := range map[string][]byte{
		"junk":            []byte("x"),
		"late junk":       append(make([]byte, 100<<10), 'x'),
		"another tar":     data,
		"endless padding": make([]byte, maxPadding+1),
	} {
		if _, err := VerifyStream(context.Background(), bytes.NewReader(append(slices.Clone(data), tail...)), nil, r.ManifestSHA256); err == nil || !strings.Contains(err.Error(), "the end of the tar") {
			t.Errorf("%s: %v", name, err)
		}
	}
	broken := errors.New("broken pipe")
	for _, n := range []int{0, 700, len(data) / 2, len(data)} {
		src := io.MultiReader(bytes.NewReader(data[:n]), iotest.ErrReader(broken))
		if _, err := VerifyStream(context.Background(), src, nil, r.ManifestSHA256); !errors.Is(err, broken) {
			t.Errorf("read error after %d bytes: %v", n, err)
		}
	}
	// A reader may return its last bytes and an error in the same call.
	last := iotest.DataErrReader(io.MultiReader(bytes.NewReader(data), iotest.ErrReader(broken)))
	if _, err := VerifyStream(context.Background(), last, nil, r.ManifestSHA256); !errors.Is(err, broken) {
		t.Errorf("lost read error on final block: %v", err)
	}
}

func TestVerifyStreamNeedsATrustedChecksum(t *testing.T) {
	sum := strings.Repeat("ab", 32)
	for _, bad := range []string{"", sum[1:], sum + "0", strings.ToUpper(sum), sum + "\n", " " + sum[1:], "sha256:" + sum, strings.Repeat("g", 64)} {
		unread := iotest.ErrReader(errors.New("it was read"))
		if _, err := VerifyStream(context.Background(), unread, unread, bad); err == nil || !strings.Contains(err.Error(), "lower-case hexadecimal") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

// Nothing is read past a manifest that is not the trusted one: not one
// artifact, nor src at all when the separate manifest is wrong.
func TestVerifyStreamAuthenticatesFirst(t *testing.T) {
	_, r := prepared(t)
	entries := genEntries(t, r.Directory)
	late := iotest.ErrReader(errors.New("it was read"))
	head := tarOf(t, entries[:2])
	head = head[:len(head)-2*tarBlock]
	if _, err := VerifyStream(context.Background(), io.MultiReader(bytes.NewReader(head), late), nil, imgA); err == nil || !strings.Contains(err.Error(), "not the expected") {
		t.Errorf("in the stream: %v", err)
	}
	if _, err := VerifyStream(context.Background(), late, bytes.NewReader(entries[1].body), imgA); err == nil || !strings.Contains(err.Error(), "not the expected") {
		t.Errorf("separate: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := VerifyStream(ctx, late, bytes.NewReader(entries[1].body), r.ManifestSHA256); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled before the separate manifest: %v", err)
	}
}

// rawHeader is one tar block pair that the tar writer refuses to write
// itself: an extended header of type typ with this content.
func rawHeader(typ byte, content string) []byte {
	b := make([]byte, tarBlock, 3*tarBlock)
	copy(b, "extended")
	copy(b[100:], "0000644\x000000000\x000000000\x00")
	copy(b[124:], fmt.Sprintf("%011o\x0000000000000\x00        ", len(content)))
	b[156] = typ
	if copy(b[257:], "ustar\x0000"); typ == 'L' {
		copy(b[257:], "ustar  \x00")
	}
	sum := 0
	for _, c := range b {
		sum += int(c)
	}
	copy(b[148:], fmt.Sprintf("%06o\x00 ", sum))
	b = append(b, content...)
	return append(b, make([]byte, roundBlock(int64(len(b)))-int64(len(b)))...)
}

func TestVerifyStreamRefusesExtendedHeaders(t *testing.T) {
	_, r := prepared(t)
	entries := genEntries(t, r.Directory)
	good := tarOf(t, entries)
	tail := make([]byte, 2*tarBlock)
	body := good[:len(good)-len(tail)]
	last := tarOf(t, entries[len(entries)-1:])
	last = last[:len(last)-len(tail)]
	before := body[:len(body)-len(last)]
	// with puts raw headers before the last entry.
	with := func(h ...[]byte) []byte {
		return slices.Concat(before, slices.Concat(h...), last, tail)
	}
	verify := func(src io.Reader) (Result, error) {
		return VerifyStream(context.Background(), src, nil, r.ManifestSHA256)
	}
	name := entries[len(entries)-1].Name
	path := func(name string) string {
		n := len(name) + len("100 path=\n")
		if n < 100 {
			n--
		}
		return fmt.Sprintf("%d path=%s\n", n, name)
	}
	got, err := verify(bytes.NewReader(with(rawHeader('x', path(name)))))
	sameAsVerify(t, r.Directory, got, err)
	got, err = verify(iotest.OneByteReader(bytes.NewReader(with(rawHeader('L', name+"\x00")))))
	sameAsVerify(t, r.Directory, got, err)

	comment := "13 comment=a\n"
	for label, c := range map[string]struct {
		data []byte
		want string
	}{
		"two headers":            {with(rawHeader('x', comment), rawHeader('x', comment)), "repeated or malformed"},
		"overridden name":        {with(rawHeader('x', path("other")), rawHeader('x', path(name))), "repeated or malformed"},
		"repeated record":        {with(rawHeader('x', path("other")+path(name))), "repeated or malformed"},
		"empty header":           {with(rawHeader('x', "")), "repeated or malformed"},
		"two long names":         {with(rawHeader('L', "other\x00"), rawHeader('L', name+"\x00")), "repeated or malformed"},
		"text after a long name": {with(rawHeader('L', name+"\x00other")), "repeated or malformed"},
		"long link name":         {with(rawHeader('K', "other\x00")), "repeated or malformed"},
		"bad record length":      {with(rawHeader('x', "99 comment=a\n")), "unreadable tar"},
		"record without value":   {with(rawHeader('x', "11 comment\n")), "unreadable tar"},
		"renamed by a record":    {with(rawHeader('x', path("data/extra"))), "not one of its artifacts"},
		"negative size":          {with(rawHeader('x', "11 size=-1\n")), "unreadable tar"},
		"bad header checksum":    {slices.Concat(before, bytes.Repeat([]byte("x"), tarBlock), tail), "unreadable tar"},
		// Without its zeros checked, this has the length of a whole tar.
		"header then one zero block": {slices.Concat(body, rawHeader('x', ""), tail[:tarBlock]), "cut short"},
		"headers then nothing":       {slices.Concat(body, rawHeader('x', ""), rawHeader('x', "")), "cut short"},
		"header then the end":        {slices.Concat(body, rawHeader('x', comment), tail), "cut short"},
	} {
		if _, err := verify(bytes.NewReader(c.data)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: got %v, want %q", label, err, c.want)
		}
	}
	// A stream of nothing but headers would otherwise never end.
	if _, err := verify(&endless{block: rawHeader('x', comment)}); err == nil || !strings.Contains(err.Error(), "bytes of headers") {
		t.Errorf("endless headers: %v", err)
	}
}

// endless repeats block forever.
type endless struct {
	block []byte
	at    int
}

func (e *endless) Read(p []byte) (int, error) {
	n := copy(p, e.block[e.at:])
	e.at = (e.at + n) % len(e.block)
	return n, nil
}

// cancelAt cancels once n bytes were read.
type cancelAt struct {
	r      io.Reader
	n      int
	cancel func()
}

func (c *cancelAt) Read(p []byte) (int, error) {
	n, err := c.r.Read(p[:min(len(p), 512)])
	if c.n -= n; c.n <= 0 {
		c.cancel()
	}
	return n, err
}

func TestVerifyStreamStopsWhenCancelled(t *testing.T) {
	_, r := prepared(t)
	data := tarOf(t, genEntries(t, r.Directory))
	for _, n := range []int{0, 600, len(data) / 2, len(data) - 1024, len(data)} {
		ctx, cancel := context.WithCancel(context.Background())
		_, err := VerifyStream(ctx, &cancelAt{bytes.NewReader(data), n, cancel}, nil, r.ManifestSHA256)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("cancelled after %d bytes: %v", n, err)
		}
	}
}

// syntheticImage is a docker-archive of one small layer, with its ID.
func syntheticImage(t *testing.T) (string, []byte) {
	t.Helper()
	layer := tarOf(t, []tarEntry{fileEntry("etc/motd", []byte("hello\n"))})
	config := []byte(`{"os":"linux","rootfs":{"type":"layers","diff_ids":["sha256:` + sumOf(layer) + `"]}}`)
	id := sumOf(config)
	index, err := json.Marshal([]map[string]any{{"Config": id + ".json", "RepoTags": nil, "Layers": []string{sumOf(layer) + ".tar"}}})
	if err != nil {
		t.Fatal(err)
	}
	return id, tarOf(t, []tarEntry{fileEntry(sumOf(layer)+".tar", layer), fileEntry(id+".json", config), fileEntry("manifest.json", index)})
}

// The other tests stand in for images. This one has the real check, and
// an archive whose size and checksum are right but which is another image.
func TestVerifyStreamChecksImages(t *testing.T) {
	f := newFixture(t)
	verifyImage = imagearchive.Verify // newFixture restores it
	id, archive := syntheticImage(t)
	f.plan.Apps, f.plan.Mounts, f.plan.Stores = f.plan.Apps[:1], f.plan.Mounts[:1], f.plan.Stores[:1]
	f.plan.Stops = []Stop{}
	f.plan.Apps[0].ImageID = id
	f.capture = func(_ context.Context, _ CaptureRequest, sink Sink) (CaptureReport, error) {
		return CaptureReport{}, sink(ImageKey(id), func(w io.Writer) error { _, err := w.Write(archive); return err })
	}
	r, err := Prepare(context.Background(), f.plan, privateDir(t), false, f, func(Plan) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	entries := genEntries(t, r.Directory)
	got, err := VerifyStream(context.Background(), bytes.NewReader(tarOf(t, entries)), nil, r.ManifestSHA256)
	sameAsVerify(t, r.Directory, got, err)

	m := readGen(t, r.Directory)
	m.Plan.Apps[0].ImageID = imgC
	m.Artifacts[0].ID, m.Artifacts[0].Path = ImageKey(imgC), artifactPath(ImageKey(imgC))
	data, err := canonical(m)
	if err != nil {
		t.Fatal(err)
	}
	_, err = VerifyStream(context.Background(), bytes.NewReader(tarOf(t, []tarEntry{fileEntry(ManifestName, data),
		fileEntry(ChecksumName, checksumLine(sumOf(data))), fileEntry(m.Artifacts[0].Path, archive)})), nil, sumOf(data))
	if err == nil || !strings.Contains(err.Error(), "does not match the image ID") {
		t.Fatal(err)
	}
}

// Memory must not grow with the artifacts. The volume is one sparse file
// and its archive only ever passes through a pipe.
func TestVerifyStreamMemoryIsBounded(t *testing.T) {
	const size = 48 << 20
	_, r := prepared(t)
	volume := t.TempDir()
	if err := os.WriteFile(filepath.Join(volume, "big"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(filepath.Join(volume, "big"), size); err != nil {
		t.Fatal(err)
	}
	export := func(w io.Writer) error { return portable.Export(context.Background(), volume, false, w) }
	pr, pw := io.Pipe()
	go func() { pw.CloseWithError(export(pw)) }()
	m := readGen(t, r.Directory)
	big := &m.Artifacts[6]
	h := &counter{r: pr, h: sha256.New()}
	tree, err := portable.Verify(context.Background(), h)
	if err != nil {
		t.Fatal(err)
	}
	big.Tree, big.Size, big.SHA256 = &tree, h.n, hex.EncodeToString(h.h.Sum(nil))
	data, err := canonical(m)
	if err != nil {
		t.Fatal(err)
	}
	entries := genEntries(t, r.Directory)
	entries[1], entries[2] = fileEntry(ManifestName, data), fileEntry(ChecksumName, checksumLine(sumOf(data)))
	i := find(entries, "./"+big.Path)
	entries = slices.Delete(entries, i, i+1)
	head := tarOf(t, entries)
	head = head[:len(head)-1024]

	pr, pw = io.Pipe()
	go func() {
		pw.CloseWithError(func() error {
			if _, err := pw.Write(head); err != nil {
				return err
			}
			tw := tar.NewWriter(pw)
			if err := tw.WriteHeader(&tar.Header{Name: big.Path, Typeflag: tar.TypeReg, Size: big.Size}); err != nil {
				return err
			}
			if err := export(tw); err != nil {
				return err
			}
			return tw.Close()
		}())
	}()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := VerifyStream(context.Background(), pr, nil, sumOf(data)); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)
	if n := after.TotalAlloc - before.TotalAlloc; n > size/8 {
		t.Fatalf("allocated %d bytes in all to verify a %d byte artifact", n, big.Size)
	}
}
