// Package imagearchive checks a container image archive as "podman save"
// writes it in the image's native format, without unpacking or loading it.
//
// An image ID is the SHA-256 of the image's config. Each layer's DiffID, in
// that config, is the SHA-256 of its uncompressed tar. Both survive a save
// and a load unchanged as long as the config itself is not rewritten, which
// is why every image is saved in its own format: a Docker v2 image as a
// docker-archive and an OCI image as an oci-archive. Converting a Docker v2
// image to OCI rewrites its config and so changes its ID. A registry
// manifest digest never survives: Podman keeps no compressed layers, so a
// loaded image always has a new local manifest. Check the ID, never the
// manifest digest.
//
// The check reads the stream once. It keeps only small metadata files in
// memory and hashes everything else as it passes. It refuses names that
// "podman load" would turn into tags, links other than the legacy layer
// links of a docker-archive, unreferenced files, foreign or compressed
// layers that it cannot hash, and anything after the end of the archive
// other than zero padding.
package imagearchive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"path"
	"regexp"
	"slices"
	"strings"
)

// The formats of "podman save --format".
const (
	DockerArchive = "docker-archive"
	OCIArchive    = "oci-archive"
)

// The manifest types that "podman image inspect --format {{.ManifestType}}"
// reports for an image that can be saved without conversion.
const (
	DockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	OCIManifest    = "application/vnd.oci.image.manifest.v1+json"
)

const (
	ociIndex      = "application/vnd.oci.image.index.v1+json"
	ociConfig     = "application/vnd.oci.image.config.v1+json"
	ociLayer      = "application/vnd.oci.image.layer.v1.tar"
	ociLayerGzip  = "application/vnd.oci.image.layer.v1.tar+gzip"
	ociLayoutText = "1.0.0"
)

// Bounds on what an archive may hold. Layers may be of any size; they are
// hashed, never kept.
const (
	maxEntries  = 20_000
	maxLayers   = 1_000
	maxName     = 256
	maxMeta     = 8 << 20  // one metadata file kept in memory
	maxKept     = 32 << 20 // all of them together
	maxTrailing = 1 << 20  // zero padding after the end of the archive
)

var (
	hexForm    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	digestForm = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// Format names the "podman save" format that keeps an image of this
// manifest type exactly, config and ID included. Any other type, a schema
// 1 manifest or a list, is refused: Hive cannot save it without changes.
func Format(manifestType string) (string, error) {
	switch manifestType {
	case DockerManifest:
		return DockerArchive, nil
	case OCIManifest:
		return OCIArchive, nil
	}
	return "", fmt.Errorf("unsupported image manifest type %q. Hive saves only Docker v2 and OCI images", manifestType)
}

// Image is what a verified archive holds.
type Image struct {
	Format string
	ID     string
	// DiffIDs are the uncompressed layer digests, base layer first, as
	// "podman image inspect --format {{json .RootFS.Layers}}" lists them.
	DiffIDs []string
	// Bytes counts the whole stream, the padding after the archive included.
	Bytes int64
}

// Verify checks that src is a complete archive of the image with this full
// ID and nothing else. It reads src to its end.
func Verify(ctx context.Context, src io.Reader, id string) error {
	_, err := Check(ctx, src, id)
	return err
}

// Check is Verify, and reports what the archive holds.
func Check(ctx context.Context, src io.Reader, id string) (Image, error) {
	if !hexForm.MatchString(id) {
		return Image{}, errors.New("invalid image ID")
	}
	c := &checker{counter: counter{r: src, ctx: ctx}, files: map[string]*file{}, links: map[string]string{}}
	img, err := c.run(id)
	if err != nil {
		return Image{}, fmt.Errorf("image archive %.12s: %w", id, err)
	}
	return img, nil
}

type counter struct {
	r   io.Reader
	ctx context.Context
	n   int64
	// zeros counts the zero bytes that end what was read so far: the
	// end-of-archive marker is two zero blocks.
	zeros int64
}

func (c *counter) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	n, err := c.r.Read(p)
	c.n += int64(n)
	end := len(bytes.TrimRight(p[:n], "\x00"))
	if end == 0 {
		c.zeros += int64(n)
	} else {
		c.zeros = int64(n - end)
	}
	return n, err
}

// file is one regular file of the archive: its SHA-256, the SHA-256 of
// its gzip content when it is gzip, and its bytes when it is metadata.
type file struct {
	size   int64
	sum    string
	gunzip string
	data   []byte
	used   bool
}

type checker struct {
	counter
	files map[string]*file
	links map[string]string // symbolic link -> its target, resolved
	kept  int
	dirs  int
}

func (c *checker) run(id string) (Image, error) {
	tr := tar.NewReader(&c.counter)
	entries := 0
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			// A stream that stops between two entries reads as an end
			// too: require the marker, or a cut archive could pass.
			if c.zeros < 2*512 {
				return Image{}, errors.New("the archive has no end: it is truncated")
			}
			break
		}
		if err != nil {
			return Image{}, fmt.Errorf("unreadable tar stream: %w", err)
		}
		if entries++; entries > maxEntries {
			return Image{}, errors.New("too many entries")
		}
		name, err := clean(h.Name)
		if err != nil {
			return Image{}, err
		}
		if c.seen(name) {
			return Image{}, fmt.Errorf("%q appears twice", name)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			c.links[name+"/"] = "" // a directory: present, no content
			c.dirs++
		case tar.TypeSymlink:
			target := path.Clean(path.Join(path.Dir(name), h.Linkname))
			if h.Linkname == "" || path.IsAbs(h.Linkname) || target == ".." || strings.HasPrefix(target, "../") {
				return Image{}, fmt.Errorf("link %q leaves the archive", name)
			}
			c.links[name] = target
		case tar.TypeReg:
			f, err := c.read(name, h.Size, tr)
			if err != nil {
				return Image{}, err
			}
			c.files[name] = f
		default:
			return Image{}, fmt.Errorf("%q has unsupported type %q", name, h.Typeflag)
		}
	}
	if err := c.trailing(); err != nil {
		return Image{}, err
	}
	var img Image
	var err error
	switch {
	case c.files["manifest.json"] != nil && c.files["index.json"] == nil:
		img, err = c.docker(id)
	case c.files["index.json"] != nil && c.files["manifest.json"] == nil:
		img, err = c.oci(id)
	default:
		return Image{}, errors.New("neither a docker-archive nor an oci-archive")
	}
	if err != nil {
		return Image{}, err
	}
	for name, f := range c.files {
		if !f.used {
			return Image{}, fmt.Errorf("unexpected file %q", name)
		}
	}
	img.ID, img.Bytes = id, c.n
	return img, nil
}

func (c *checker) seen(name string) bool {
	_, file := c.files[name]
	_, link := c.links[name]
	_, dir := c.links[name+"/"]
	return file || link || dir
}

// clean accepts a relative name inside the archive, as "./name" too.
func clean(name string) (string, error) {
	trimmed := strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	if trimmed == "" || trimmed == "." || len(name) > maxName || path.IsAbs(name) || path.Clean(trimmed) != trimmed ||
		trimmed == ".." || strings.HasPrefix(trimmed, "../") || strings.ContainsAny(trimmed, "\x00\\") {
		return "", fmt.Errorf("invalid entry name %q", name)
	}
	return trimmed, nil
}

// metadata says which files may describe the image, and so are kept.
func metadata(name string) bool {
	switch name {
	case "manifest.json", "repositories", "index.json", "oci-layout":
		return true
	}
	if base, ok := strings.CutSuffix(name, ".json"); ok && hexForm.MatchString(base) {
		return true // a docker-archive config
	}
	blob, ok := strings.CutPrefix(name, "blobs/sha256/")
	return ok && hexForm.MatchString(blob) // a manifest or config, if small and JSON
}

func (c *checker) read(name string, size int64, r io.Reader) (*file, error) {
	f := &file{size: size}
	h := sha256.New()
	br := bufio.NewReaderSize(r, 64<<10)
	head, _ := br.Peek(64)
	start := bytes.TrimLeft(head, " \t\r\n")
	keep := metadata(name) && size <= maxMeta && len(start) > 0 && (start[0] == '{' || start[0] == '[')
	var buf bytes.Buffer
	var w io.Writer = h
	if keep {
		if c.kept += int(size); c.kept > maxKept {
			return nil, errors.New("too much metadata")
		}
		w = io.MultiWriter(h, &buf)
	}
	var unzip chan string
	var pw *io.PipeWriter
	if len(head) >= 2 && head[0] == 0x1f && head[1] == 0x8b {
		var pr *io.PipeReader
		pr, pw = io.Pipe()
		unzip = make(chan string, 1)
		go func() {
			d := sha256.New()
			zr, err := gzip.NewReader(pr)
			if err == nil {
				_, err = io.Copy(d, zr)
			}
			io.Copy(io.Discard, pr) // never leave the writer blocked
			if err == nil {
				unzip <- "sha256:" + hex.EncodeToString(d.Sum(nil))
			} else {
				unzip <- "" // not gzip after all: it cannot be a gzip layer
			}
		}()
		w = io.MultiWriter(w, pw)
	}
	n, err := io.Copy(w, br)
	if pw != nil {
		pw.Close()
		f.gunzip = <-unzip
	}
	if err != nil {
		return nil, fmt.Errorf("reading %q: %w", name, err)
	}
	if n != size {
		return nil, fmt.Errorf("%q is truncated", name)
	}
	f.sum = "sha256:" + hex.EncodeToString(h.Sum(nil))
	if keep {
		f.data = buf.Bytes()
	}
	return f, nil
}

// trailing accepts only zero padding after the end of the archive.
func (c *checker) trailing() error {
	rest, err := io.ReadAll(io.LimitReader(&c.counter, maxTrailing+1))
	if err != nil {
		return err
	}
	if len(rest) > maxTrailing || bytes.Count(rest, []byte{0}) != len(rest) {
		return errors.New("unexpected data after the end of the archive")
	}
	return nil
}

func (c *checker) meta(name string) ([]byte, error) {
	f := c.files[name]
	if f == nil {
		return nil, fmt.Errorf("missing %q", name)
	}
	if f.data == nil {
		return nil, fmt.Errorf("%q is not small JSON", name)
	}
	f.used = true
	return f.data, nil
}

func strict(data []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("trailing data")
	}
	return nil
}

// config checks that the config hashes to the ID and returns its layers.
func (c *checker) config(name, id string) ([]string, error) {
	data, err := c.meta(name)
	if err != nil {
		return nil, err
	}
	if c.files[name].sum != "sha256:"+id {
		return nil, errors.New("the config does not match the image ID")
	}
	var config struct {
		RootFS *struct {
			Type    string   `json:"type"`
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(data, &config); err != nil || config.RootFS == nil || config.RootFS.Type != "layers" {
		return nil, errors.New("unreadable image config")
	}
	ids := config.RootFS.DiffIDs
	if len(ids) > maxLayers || slices.ContainsFunc(ids, func(d string) bool { return !digestForm.MatchString(d) }) {
		return nil, errors.New("invalid layer list in the image config")
	}
	return ids, nil
}

// layer resolves name, through at most one legacy link, to a layer file
// whose uncompressed content has this DiffID.
func (c *checker) layer(name, diffID string, gzipped bool) error {
	if target, ok := c.links[name]; ok && target != "" {
		name = target
	}
	f := c.files[name]
	if f == nil {
		return fmt.Errorf("missing layer %q", name)
	}
	f.used = true
	got := f.sum
	if gzipped {
		got = f.gunzip
	}
	if got != diffID {
		return fmt.Errorf("layer %q does not match DiffID %s", name, diffID)
	}
	return nil
}

func (c *checker) docker(id string) (Image, error) {
	data, err := c.meta("manifest.json")
	if err != nil {
		return Image{}, err
	}
	var items []struct {
		Config       string
		RepoTags     []string
		Layers       []string
		Parent       string
		LayerSources map[string]json.RawMessage `json:",omitempty"`
	}
	if err := strict(data, &items); err != nil || len(items) != 1 {
		return Image{}, errors.New("manifest.json must describe exactly one image")
	}
	item := items[0]
	// "podman load" would tag the image with these names.
	if len(item.RepoTags) != 0 || item.Parent != "" || len(item.LayerSources) != 0 {
		return Image{}, errors.New("the archive names, parents or foreign layers are not allowed")
	}
	if item.Config != id+".json" {
		return Image{}, errors.New("the config does not match the image ID")
	}
	diffIDs, err := c.config(item.Config, id)
	if err != nil {
		return Image{}, err
	}
	if len(item.Layers) != len(diffIDs) {
		return Image{}, errors.New("the layers do not match the image config")
	}
	for i, l := range item.Layers {
		if name, err := clean(l); err != nil || name != l || strings.Contains(l, "/") {
			return Image{}, fmt.Errorf("invalid layer path %q", l)
		}
		if err := c.layer(l, diffIDs[i], false); err != nil {
			return Image{}, err
		}
	}
	if f := c.files["repositories"]; f != nil {
		data, err := c.meta("repositories")
		var repos map[string]json.RawMessage
		if err != nil || json.Unmarshal(data, &repos) != nil || len(repos) != 0 {
			return Image{}, errors.New("the archive names are not allowed")
		}
	}
	// The legacy layer folders: "<id>/VERSION", "<id>/json" and the link
	// "<id>/layer.tar" to a layer in the archive's root. Load ignores them.
	for name, target := range c.links {
		dir, base := path.Split(name)
		if strings.HasSuffix(name, "/") || base != "layer.tar" || !hexForm.MatchString(strings.TrimSuffix(dir, "/")) {
			if target != "" || !hexForm.MatchString(strings.TrimSuffix(name, "/")) {
				return Image{}, fmt.Errorf("unexpected entry %q", name)
			}
			continue
		}
		if f := c.files[target]; f == nil || !f.used || strings.Contains(target, "/") {
			return Image{}, fmt.Errorf("link %q does not name a layer", name)
		}
	}
	for name, f := range c.files {
		dir, base := path.Split(name)
		if (base == "VERSION" || base == "json") && hexForm.MatchString(strings.TrimSuffix(dir, "/")) && f.size <= maxMeta {
			f.used = true
		}
	}
	return Image{Format: DockerArchive, DiffIDs: diffIDs}, nil
}

type descriptor struct {
	MediaType    string            `json:"mediaType"`
	Digest       string            `json:"digest"`
	Size         int64             `json:"size"`
	Annotations  map[string]string `json:"annotations,omitempty"`
	Platform     json.RawMessage   `json:"platform,omitempty"`
	URLs         []string          `json:"urls,omitempty"`
	ArtifactType string            `json:"artifactType,omitempty"`
	Data         []byte            `json:"data,omitempty"`
}

// blob returns the file of a descriptor, checked against its digest and
// size. Every blob file was already checked against its own name.
func (c *checker) blob(d descriptor) (string, error) {
	if !digestForm.MatchString(d.Digest) || len(d.URLs) != 0 || d.Data != nil {
		return "", errors.New("invalid descriptor")
	}
	name := "blobs/sha256/" + strings.TrimPrefix(d.Digest, "sha256:")
	f := c.files[name]
	if f == nil || f.size != d.Size {
		return "", fmt.Errorf("missing or resized blob %s", d.Digest)
	}
	f.used = true
	return name, nil
}

func (c *checker) oci(id string) (Image, error) {
	layout, err := c.meta("oci-layout")
	var version struct {
		ImageLayoutVersion string `json:"imageLayoutVersion"`
	}
	if err != nil || strict(layout, &version) != nil || version.ImageLayoutVersion != ociLayoutText {
		return Image{}, errors.New("unsupported OCI layout")
	}
	for name, f := range c.files {
		if blob, ok := strings.CutPrefix(name, "blobs/sha256/"); ok {
			if !hexForm.MatchString(blob) || f.sum != "sha256:"+blob {
				return Image{}, fmt.Errorf("blob %q does not match its digest", name)
			}
		}
	}
	for name, target := range c.links {
		if target != "" || (name != "blobs/" && name != "blobs/sha256/") {
			return Image{}, fmt.Errorf("unexpected entry %q", name)
		}
	}
	data, err := c.meta("index.json")
	if err != nil {
		return Image{}, err
	}
	var index struct {
		SchemaVersion int               `json:"schemaVersion"`
		MediaType     string            `json:"mediaType,omitempty"`
		Manifests     []descriptor      `json:"manifests"`
		Annotations   map[string]string `json:"annotations,omitempty"`
	}
	if err := strict(data, &index); err != nil || index.SchemaVersion != 2 || (index.MediaType != "" && index.MediaType != ociIndex) ||
		len(index.Manifests) != 1 {
		return Image{}, errors.New("index.json must describe exactly one image")
	}
	m := index.Manifests[0]
	// "podman load" would tag the image with a reference name.
	if len(m.Annotations) != 0 || len(index.Annotations) != 0 {
		return Image{}, errors.New("the archive names are not allowed")
	}
	if m.MediaType != OCIManifest {
		return Image{}, fmt.Errorf("unsupported manifest type %q", m.MediaType)
	}
	name, err := c.blob(m)
	if err != nil {
		return Image{}, err
	}
	data, err = c.meta(name)
	if err != nil {
		return Image{}, err
	}
	var manifest struct {
		SchemaVersion int               `json:"schemaVersion"`
		MediaType     string            `json:"mediaType,omitempty"`
		ArtifactType  string            `json:"artifactType,omitempty"`
		Config        descriptor        `json:"config"`
		Layers        []descriptor      `json:"layers"`
		Subject       *descriptor       `json:"subject,omitempty"`
		Annotations   map[string]string `json:"annotations,omitempty"`
	}
	if err := strict(data, &manifest); err != nil || manifest.SchemaVersion != 2 ||
		(manifest.MediaType != "" && manifest.MediaType != OCIManifest) || manifest.ArtifactType != "" || manifest.Subject != nil {
		return Image{}, errors.New("unreadable image manifest")
	}
	if manifest.Config.MediaType != ociConfig || manifest.Config.Digest != "sha256:"+id {
		return Image{}, errors.New("the config does not match the image ID")
	}
	config, err := c.blob(manifest.Config)
	if err != nil {
		return Image{}, err
	}
	diffIDs, err := c.config(config, id)
	if err != nil {
		return Image{}, err
	}
	if len(manifest.Layers) != len(diffIDs) {
		return Image{}, errors.New("the layers do not match the image config")
	}
	for i, l := range manifest.Layers {
		var gzipped bool
		switch l.MediaType {
		case ociLayer:
		case ociLayerGzip:
			gzipped = true
		default:
			return Image{}, fmt.Errorf("unsupported layer type %q", l.MediaType)
		}
		name, err := c.blob(l)
		if err != nil {
			return Image{}, err
		}
		if err := c.layer(name, diffIDs[i], gzipped); err != nil {
			return Image{}, err
		}
	}
	return Image{Format: OCIArchive, DiffIDs: diffIDs}, nil
}
