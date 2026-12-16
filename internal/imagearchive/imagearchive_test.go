package imagearchive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"
)

func sum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// layerTar is a real layer: a tar of one folder and one file.
func layerTar(t *testing.T, file, content string) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "etc/", Typeflag: tar.TypeDir, Mode: 0755})
	tw.WriteHeader(&tar.Header{Name: "etc/" + file, Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))})
	tw.Write([]byte(content))
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// image is a small image: its layers, and a config in the shape that
// registries serve and Podman keeps (a busybox-like Docker v2 config).
type image struct {
	layers [][]byte
	config []byte
	id     string
	diffs  []string
}

func newImage(t *testing.T) image { return newImageWith(t, "hello\n") }

func newImageWith(t *testing.T, motd string) image {
	t.Helper()
	img := image{layers: [][]byte{layerTar(t, "hostname", "base\n"), layerTar(t, "motd", motd)}}
	for _, l := range img.layers {
		img.diffs = append(img.diffs, "sha256:"+sum(l))
	}
	diffs, _ := json.Marshal(img.diffs)
	img.config = []byte(`{"architecture":"amd64","config":{"Env":["PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"],"Cmd":["sh"]},"created":"2024-09-26T21:31:42Z","history":[{"created":"2024-09-26T21:31:42Z","created_by":"BusyBox 1.37.0 (glibc), Debian 12"},{"created":"2024-09-26T21:31:43Z","created_by":"COPY motd /etc/motd"}],"os":"linux","rootfs":{"type":"layers","diff_ids":` + string(diffs) + `}}`)
	img.id = sum(img.config)
	return img
}

type entry struct {
	name, link string
	dir        bool
	data       []byte
	typ        byte
}

func archive(t *testing.T, entries []entry, padding []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0444, Size: int64(len(e.data)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}
		switch {
		case e.typ != 0:
			h.Typeflag, h.Linkname, h.Size = e.typ, e.link, 0
		case e.link != "":
			h.Typeflag, h.Linkname, h.Size = tar.TypeSymlink, e.link, 0
		case e.dir:
			h.Typeflag, h.Mode, h.Size = tar.TypeDir, 0755, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write(e.data)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return append(buf.Bytes(), padding...)
}

// dockerArchive lays an image out as containers/image's docker-archive
// writer does for "podman save --format docker-archive ID": the layers as
// "<diffID>.tar" in the copy order, the config as "<ID>.json", one legacy
// folder per layer with VERSION, json and a link layer.tar to the layer,
// then manifest.json and repositories, with no names for an image saved
// by ID.
func dockerArchive(t *testing.T, img image, edit func(*[]entry)) []byte {
	t.Helper()
	var entries []entry
	var layers []string
	for i, l := range img.layers {
		name := strings.TrimPrefix(img.diffs[i], "sha256:") + ".tar"
		layers = append(layers, name)
		entries = append(entries, entry{name: name, data: l})
	}
	entries = append(entries, entry{name: img.id + ".json", data: img.config})
	parent := ""
	for i := range img.layers {
		legacy := sum([]byte(fmt.Sprintf("layer %d of %s", i, img.id)))
		config := `{"id":"` + legacy + `"` + parent + `}`
		entries = append(entries,
			entry{name: legacy + "/layer.tar", link: "../" + layers[i]},
			entry{name: legacy + "/VERSION", data: []byte("1.0")},
			entry{name: legacy + "/json", data: []byte(config)})
		parent = `,"parent":"` + legacy + `"`
	}
	manifest, _ := json.Marshal([]map[string]any{{"Config": img.id + ".json", "RepoTags": []string{}, "Layers": layers}})
	entries = append(entries, entry{name: "manifest.json", data: manifest}, entry{name: "repositories", data: []byte("{}")})
	if edit != nil {
		edit(&entries)
	}
	return archive(t, entries, nil)
}

// ociArchive lays an image out as "podman save --format oci-archive
// --uncompressed ID" does: an OCI layout tarred from its folder, so in the
// folder's order, with its folders, and no reference name for an image
// saved by ID. gzipped compresses the layers instead, as a save without
// --uncompressed would.
func ociArchive(t *testing.T, img image, gzipped bool, edit func(manifest map[string]any, index map[string]any, entries *[]entry)) []byte {
	t.Helper()
	blobs := map[string][]byte{img.id: img.config}
	var layers []map[string]any
	for _, l := range img.layers {
		media := "application/vnd.oci.image.layer.v1.tar"
		if gzipped {
			var z bytes.Buffer
			zw := gzip.NewWriter(&z)
			zw.Write(l)
			zw.Close()
			l, media = z.Bytes(), media+"+gzip"
		}
		blobs[sum(l)] = l
		layers = append(layers, map[string]any{"mediaType": media, "digest": "sha256:" + sum(l), "size": len(l)})
	}
	manifest := map[string]any{
		"schemaVersion": 2, "mediaType": OCIManifest,
		"config":      map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": "sha256:" + img.id, "size": len(img.config)},
		"layers":      layers,
		"annotations": map[string]any{"org.opencontainers.image.base.name": "registry.example/base:1"},
	}
	index := map[string]any{"schemaVersion": 2, "manifests": []any{}}
	var entries []entry
	if edit != nil {
		edit(manifest, index, &entries)
	}
	m, _ := json.Marshal(manifest)
	blobs[sum(m)] = m
	if len(index["manifests"].([]any)) == 0 {
		index["manifests"] = []any{map[string]any{"mediaType": OCIManifest, "digest": "sha256:" + sum(m), "size": len(m)}}
	}
	ix, _ := json.Marshal(index)
	out := []entry{{name: "blobs/", dir: true}, {name: "blobs/sha256/", dir: true}}
	for _, name := range sortedKeys(blobs) {
		out = append(out, entry{name: "blobs/sha256/" + name, data: blobs[name]})
	}
	out = append(out, entry{name: "index.json", data: ix}, entry{name: "oci-layout", data: []byte(`{"imageLayoutVersion": "1.0.0"}`)})
	out = append(out, entries...)
	return archive(t, out, nil)
}

func sortedKeys(m map[string][]byte) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	return keys
}

func TestFormatKeepsTheNativeManifest(t *testing.T) {
	for manifestType, want := range map[string]string{DockerManifest: DockerArchive, OCIManifest: OCIArchive} {
		if got, err := Format(manifestType); err != nil || got != want {
			t.Errorf("Format(%q) = %q, %v", manifestType, got, err)
		}
	}
	for _, refused := range []string{"application/vnd.docker.distribution.manifest.v1+prettyjws",
		"application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.oci.image.index.v1+json", ""} {
		if _, err := Format(refused); err == nil {
			t.Errorf("Format(%q) accepted", refused)
		}
	}
}

func TestCheckAcceptsNativeArchives(t *testing.T) {
	img := newImage(t)
	for name, data := range map[string][]byte{
		"docker-archive":           dockerArchive(t, img, nil),
		"oci-archive uncompressed": ociArchive(t, img, false, nil),
		"oci-archive gzip":         ociArchive(t, img, true, nil),
		"padded to a tar record":   append(dockerArchive(t, img, nil), make([]byte, 10240)...),
	} {
		t.Run(name, func(t *testing.T) {
			got, err := Check(context.Background(), bytes.NewReader(data), img.id)
			if err != nil {
				t.Fatal(err)
			}
			if got.ID != img.id || got.Bytes != int64(len(data)) || strings.Join(got.DiffIDs, ",") != strings.Join(img.diffs, ",") {
				t.Errorf("got %+v", got)
			}
			if want := map[bool]string{true: DockerArchive, false: OCIArchive}[strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "padded")]; got.Format != want {
				t.Errorf("format %q, want %q", got.Format, want)
			}
		})
	}
}

func TestCheckRefuses(t *testing.T) {
	img := newImage(t)
	other := newImageWith(t, "changed\n")
	tamperedLayer := func(es *[]entry) {
		for i, e := range *es {
			if e.name == strings.TrimPrefix(img.diffs[1], "sha256:")+".tar" {
				(*es)[i].data = other.layers[1]
			}
		}
	}
	replace := func(name string, data []byte) func(*[]entry) {
		return func(es *[]entry) {
			for i, e := range *es {
				if e.name == name {
					(*es)[i].data = data
				}
			}
		}
	}
	add := func(e entry) func(*[]entry) { return func(es *[]entry) { *es = append(*es, e) } }
	layer0 := strings.TrimPrefix(img.diffs[0], "sha256:") + ".tar"
	tests := []struct {
		name string
		data []byte
		id   string
		want string
	}{
		{"another image's ID", dockerArchive(t, img, nil), sum([]byte("other")), "the config does not match"},
		{"a layer that is not its DiffID", dockerArchive(t, img, tamperedLayer), img.id, "does not match DiffID"},
		{"a config that is not its ID", dockerArchive(t, img, replace(img.id+".json", append([]byte(" "), img.config...))), img.id, "the config does not match"},
		{"a tag to apply on load", dockerArchive(t, img, replace("manifest.json",
			[]byte(`[{"Config":"`+img.id+`.json","RepoTags":["registry.example/app:1"],"Layers":["`+layer0+`","`+strings.TrimPrefix(img.diffs[1], "sha256:")+`.tar"]}]`))), img.id, "names"},
		{"legacy repositories naming the image", dockerArchive(t, img, replace("repositories", []byte(`{"registry.example/app":{"1":"x"}}`))), img.id, "names"},
		{"two images", dockerArchive(t, img, replace("manifest.json",
			[]byte(`[{"Config":"`+img.id+`.json","RepoTags":[],"Layers":[]},{"Config":"`+img.id+`.json","RepoTags":[],"Layers":[]}]`))), img.id, "exactly one image"},
		{"a missing layer", dockerArchive(t, img, func(es *[]entry) { *es = (*es)[1:] }), img.id, "missing layer"},
		{"an extra file", dockerArchive(t, img, add(entry{name: "notes.txt", data: []byte("x")})), img.id, "unexpected file"},
		{"a link out of the archive", dockerArchive(t, img, add(entry{name: sum([]byte("x")) + "/layer.tar", link: "../../etc/shadow"})), img.id, "leaves the archive"},
		{"an absolute link", dockerArchive(t, img, add(entry{name: sum([]byte("x")) + "/layer.tar", link: "/etc/shadow"})), img.id, "leaves the archive"},
		{"a link that is no legacy layer", dockerArchive(t, img, add(entry{name: "current", link: layer0})), img.id, "unexpected entry"},
		{"a hard link", dockerArchive(t, img, add(entry{name: "again.tar", link: layer0, typ: tar.TypeLink})), img.id, "unsupported type"},
		{"a device", dockerArchive(t, img, add(entry{name: "null", typ: tar.TypeChar})), img.id, "unsupported type"},
		{"a path out of the archive", dockerArchive(t, img, add(entry{name: "../escape", data: []byte("x")})), img.id, "invalid entry name"},
		{"an absolute path", dockerArchive(t, img, add(entry{name: "/escape", data: []byte("x")})), img.id, "invalid entry name"},
		{"a name twice", dockerArchive(t, img, add(entry{name: "repositories", data: []byte("{}")})), img.id, "appears twice"},
		{"data after the archive", append(dockerArchive(t, img, nil), []byte("more")...), img.id, "after the end"},
		{"a truncated archive", dockerArchive(t, img, nil)[:3000], img.id, ""},
		{"no archive", []byte("not a tar at all, nothing like it, and long enough to fill a header block or so"), img.id, ""},
		{"an empty stream", nil, img.id, "truncated"},
		{"an invalid ID", dockerArchive(t, img, nil), "sha256:" + img.id, "invalid image ID"},
		{"an OCI reference name", ociArchive(t, img, false, func(_ map[string]any, index map[string]any, _ *[]entry) {
			index["annotations"] = map[string]any{"org.opencontainers.image.ref.name": "registry.example/app:1"}
		}), img.id, ""},
		{"an OCI manifest for another config", ociArchive(t, other, false, nil), img.id, "the config does not match"},
		{"zstd OCI layers", ociArchive(t, img, false, func(m map[string]any, _ map[string]any, _ *[]entry) {
			for _, l := range m["layers"].([]map[string]any) {
				l["mediaType"] = "application/vnd.oci.image.layer.v1.tar+zstd"
			}
		}), img.id, "unsupported layer type"},
		{"a foreign OCI layer", ociArchive(t, img, false, func(m map[string]any, _ map[string]any, _ *[]entry) {
			m["layers"].([]map[string]any)[0]["urls"] = []string{"https://registry.example/layer"}
		}), img.id, "invalid descriptor"},
		{"an unreferenced OCI blob", ociArchive(t, img, false, func(_ map[string]any, _ map[string]any, es *[]entry) {
			*es = append(*es, entry{name: "blobs/sha256/" + sum([]byte("x")), data: []byte("x")})
		}), img.id, "unexpected file"},
		{"an OCI blob that is not its digest", ociArchive(t, img, false, func(_ map[string]any, _ map[string]any, es *[]entry) {
			*es = append(*es, entry{name: "blobs/sha256/" + sum([]byte("x")), data: []byte("y")})
		}), img.id, "does not match its digest"},
		{"an OCI index of two images", ociArchive(t, img, false, func(_ map[string]any, index map[string]any, _ *[]entry) {
			d := map[string]any{"mediaType": OCIManifest, "digest": "sha256:" + img.id, "size": len(img.config)}
			index["manifests"] = []any{d, d}
		}), img.id, "exactly one image"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Check(context.Background(), bytes.NewReader(tt.data), tt.id)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want an error with %q", err, tt.want)
			}
		})
	}
}

func TestVerifyStopsWithItsContext(t *testing.T) {
	img := newImage(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := Verify(ctx, bytes.NewReader(dockerArchive(t, img, nil)), img.id); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

// The check streams: a large layer passes through without being kept.
func TestCheckStreamsLargeLayers(t *testing.T) {
	big := bytes.Repeat([]byte("0123456789abcdef"), (maxKept+maxMeta)/16+1)
	img := image{layers: [][]byte{layerTar(t, "big", string(big))}}
	img.diffs = []string{"sha256:" + sum(img.layers[0])}
	img.config = []byte(`{"os":"linux","rootfs":{"type":"layers","diff_ids":["` + img.diffs[0] + `"]}}`)
	img.id = sum(img.config)
	if _, err := Check(context.Background(), io.MultiReader(bytes.NewReader(dockerArchive(t, img, nil))), img.id); err != nil {
		t.Fatal(err)
	}
}
