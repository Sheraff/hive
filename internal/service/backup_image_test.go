package service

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
	"log"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/imagearchive"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/recovery"
)

func hexSum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// archivedImage is a small real image and its archive, as "podman image
// save" writes it in the image's own format.
type archivedImage struct {
	id, manifestType string
	diffIDs          []string
	archive          []byte
}

func makeImage(t *testing.T, content string, oci bool) archivedImage {
	t.Helper()
	var layer bytes.Buffer
	lw := tar.NewWriter(&layer)
	lw.WriteHeader(&tar.Header{Name: "app/version", Typeflag: tar.TypeReg, Mode: 0644, Size: int64(len(content))})
	lw.Write([]byte(content))
	lw.Close()
	diff := hexSum(layer.Bytes())
	config := []byte(`{"architecture":"amd64","os":"linux","config":{"Cmd":["/app/run"]},"rootfs":{"type":"layers","diff_ids":["sha256:` + diff + `"]}}`)
	img := archivedImage{id: hexSum(config), diffIDs: []string{"sha256:" + diff}, manifestType: imagearchive.DockerManifest}
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	put := func(name string, data []byte) {
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0444, Size: int64(len(data))})
		tw.Write(data)
	}
	if oci {
		img.manifestType = imagearchive.OCIManifest
		manifest := []byte(`{"schemaVersion":2,"mediaType":"application/vnd.oci.image.manifest.v1+json","config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` +
			img.id + `","size":` + fmt.Sprint(len(config)) + `},"layers":[{"mediaType":"application/vnd.oci.image.layer.v1.tar","digest":"sha256:` + diff + `","size":` + fmt.Sprint(layer.Len()) + `}]}`)
		tw.WriteHeader(&tar.Header{Name: "blobs/", Typeflag: tar.TypeDir, Mode: 0755})
		tw.WriteHeader(&tar.Header{Name: "blobs/sha256/", Typeflag: tar.TypeDir, Mode: 0755})
		blobs := map[string][]byte{img.id: config, diff: layer.Bytes(), hexSum(manifest): manifest}
		for _, name := range []string{img.id, diff, hexSum(manifest)} {
			put("blobs/sha256/"+name, blobs[name])
		}
		put("index.json", []byte(`{"schemaVersion":2,"manifests":[{"mediaType":"application/vnd.oci.image.manifest.v1+json","digest":"sha256:`+hexSum(manifest)+`","size":`+fmt.Sprint(len(manifest))+`}]}`))
		put("oci-layout", []byte(`{"imageLayoutVersion": "1.0.0"}`))
	} else {
		put(diff+".tar", layer.Bytes())
		put(img.id+".json", config)
		put("manifest.json", []byte(`[{"Config":"`+img.id+`.json","RepoTags":[],"Layers":["`+diff+`.tar"]}]`))
		put("repositories", []byte("{}"))
	}
	tw.Close()
	img.archive = buf.Bytes()
	return img
}

// podmanZones is the image stores of some zones, answering the Podman
// commands that backup_image.go and package recovery run. Like Podman, a
// loaded image has no registry digest, and a digest finds an image only
// through a name: a manifest list of that exact name.
type podmanZones struct {
	t  *testing.T
	mu sync.Mutex
	// images by zone UID, then ID; names (tags and lists) by zone UID.
	images map[int]map[string]archivedImage
	tags   map[int]map[string]string
	lists  map[int]map[string]string
	ran    []string
	// save writes another archive than the image's; load imports layers
	// that differ; imported counts the loads that reached Podman's import.
	save     func(img archivedImage) []byte
	loadDiff bool
	imported int
}

func newPodmanZones(t *testing.T) *podmanZones {
	return &podmanZones{t: t, images: map[int]map[string]archivedImage{}, tags: map[int]map[string]string{}, lists: map[int]map[string]string{}}
}

func (p *podmanZones) add(uid int, img archivedImage) {
	if p.images[uid] == nil {
		p.images[uid], p.tags[uid], p.lists[uid] = map[string]archivedImage{}, map[string]string{}, map[string]string{}
	}
	p.images[uid][img.id] = img
}

// resolve finds what "podman run REF" would start, locally.
func (p *podmanZones) resolve(uid int, ref string) (archivedImage, bool) {
	if img, ok := p.images[uid][ref]; ok {
		return img, true
	}
	if name, digest, ok := strings.Cut(ref, "@"); ok {
		if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
			name = name[:i] // tag@digest: the digest decides
		}
		img, ok := p.images[uid][p.lists[uid][name+"@"+digest]]
		return img, ok
	}
	if host, _, ok := strings.Cut(ref, "/"); !ok || (!strings.ContainsAny(host, ".:") && host != "localhost") {
		ref = "docker.io/library/" + ref // a short name, as registries.conf searches it
	}
	if !strings.Contains(ref[strings.LastIndex(ref, "/"):], ":") {
		ref += ":latest"
	}
	img, ok := p.images[uid][p.tags[uid][ref]]
	return img, ok
}

func (p *podmanZones) InZone(ctx context.Context, uid int, r Run) (int, error) {
	p.mu.Lock()
	c := r.Command
	p.ran = append(p.ran, fmt.Sprintf("%d: %s", uid, strings.Join(c, " ")))
	p.mu.Unlock()
	out := func(s string) {
		if r.Stdout != nil {
			io.WriteString(r.Stdout, s)
		}
	}
	words := strings.Join(c, " ")
	if r.ImageScratch && !strings.HasPrefix(words, "podman image save ") {
		p.t.Errorf("%q asked for the image scratch", words)
	}
	switch {
	case c[0] == "sh" && c[1] == "-ec":
		return 0, nil
	case strings.HasPrefix(words, "podman image inspect --format "):
		p.mu.Lock()
		img, ok := p.resolve(uid, c[len(c)-1])
		p.mu.Unlock()
		if !ok {
			return 125, nil
		}
		switch c[4] {
		case "{{.Id}} {{.Size}}":
			fmt.Fprintf(r.Stdout, "%s %d\n", img.id, len(img.archive))
		case "{{.Id}}":
			out(img.id + "\n")
		case "{{.Id}} {{.ManifestType}}":
			out(img.id + " " + img.manifestType + "\n")
		case "{{.Id}} {{.Digest}}":
			out(img.id + " sha256:" + hexSum([]byte("local manifest of "+img.id)) + "\n")
		case "{{.Id}} {{json .RootFS.Layers}}":
			layers, _ := json.Marshal(img.diffIDs)
			out(img.id + " " + string(layers) + "\n")
		default:
			p.t.Fatalf("unexpected inspection %q", words)
		}
	case strings.HasPrefix(words, "podman image save --quiet --format "):
		img, ok := p.images[uid][c[len(c)-1]]
		format, _ := imagearchive.Format(img.manifestType)
		uncompressed := slices.Contains(c, "--uncompressed")
		if !ok || c[5] != format || uncompressed != (format == imagearchive.OCIArchive) {
			return 125, nil
		}
		data := img.archive
		if p.save != nil {
			data = p.save(img)
		}
		if _, err := r.Stdout.Write(data); err != nil {
			return 125, nil // a broken pipe
		}
	case words == "podman image load --quiet":
		read := make(chan []byte, 1)
		go func() {
			data, err := io.ReadAll(r.Stdin)
			if err != nil {
				data = nil
			}
			read <- data
		}()
		var data []byte
		select {
		case <-ctx.Done():
			return -1, ctx.Err() // Podman stopped before its input ended
		case data = <-read:
		}
		if data == nil {
			return 125, nil
		}
		img, err := imagearchive.Check(context.Background(), bytes.NewReader(data), hexSum(configOf(data)))
		if err != nil {
			return 125, nil
		}
		loaded := archivedImage{id: img.ID, diffIDs: img.DiffIDs, archive: data}
		if p.loadDiff {
			loaded.diffIDs = []string{"sha256:" + hexSum([]byte("other"))}
		}
		p.mu.Lock()
		p.add(uid, loaded)
		p.imported++
		p.mu.Unlock()
	case c[0] == "podman" && (c[1] == "tag" || (c[1] == "image" && c[2] == "tag")):
		image, name := c[len(c)-2], c[len(c)-1]
		if _, ok := p.images[uid][image]; !ok {
			return 125, nil
		}
		p.tags[uid][name] = image
	case c[0] == "podman" && c[1] == "manifest" && c[2] == "create" && len(c) == 5:
		image, ok := strings.CutPrefix(c[4], "containers-storage:@")
		if _, exists := p.lists[uid][c[3]]; !ok || exists || p.images[uid][image].id == "" {
			return 125, nil
		}
		p.lists[uid][c[3]] = image
	default:
		p.t.Fatalf("unexpected zone command %q", words)
	}
	return 0, nil
}

// configOf finds the config's name in a docker-archive, or the config
// blob in an OCI archive, as Podman's own reading of it would.
func configOf(data []byte) []byte {
	tr := tar.NewReader(bytes.NewReader(data))
	files := map[string][]byte{}
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		b, _ := io.ReadAll(tr)
		files[h.Name] = b
	}
	var items []struct{ Config string }
	if json.Unmarshal(files["manifest.json"], &items) == nil && len(items) == 1 {
		return files[items[0].Config]
	}
	for name, b := range files {
		if strings.HasPrefix(name, "blobs/") && bytes.Contains(b, []byte(`"rootfs"`)) {
			return b
		}
	}
	return nil
}

func (p *podmanZones) commands() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.ran)
}

func imageServer(p *podmanZones) *Server {
	return &Server{Machine: machineFunc{nil, p.InZone}, Releases: &memoryReleases{saved: map[string]recovery.Record{}}, Log: log.New(io.Discard, "", 0)}
}

// memoryReleases is a release store that checks what it is given.
type memoryReleases struct {
	mu    sync.Mutex
	saved map[string]recovery.Record
}

func (m *memoryReleases) Read(k recovery.Key) (recovery.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.saved[k.Zone+"/"+k.App]
	if r.Version != 0 && r.UID != k.UID {
		return recovery.Record{}, errors.New("another zone's record")
	}
	return r, nil
}

func (m *memoryReleases) Save(r recovery.Record) error {
	if err := r.Check(r.Key); err != nil || r.Pending != "" {
		return fmt.Errorf("invalid record: %v", err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.saved[r.Zone+"/"+r.App] = r
	return nil
}

func (m *memoryReleases) Begin(recovery.Record) (io.Closer, error) {
	return nil, errors.New("no trial")
}
func (m *memoryReleases) Retire(recovery.Record) error { return errors.New("no retirement") }

func TestCaptureSizesImagesByFullID(t *testing.T) {
	p := newPodmanZones(t)
	img := makeImage(t, "a", true)
	p.add(2001, img)
	live := liveCapture{imageServer(p)}
	if got, err := live.imageBytes(t.Context(), 2001, img.id); err != nil || got <= int64(len(img.archive)) {
		t.Fatal(got, err)
	}
	if _, err := live.imageBytes(t.Context(), 2001, imageA); err == nil {
		t.Fatal("measured a missing image")
	}
	for _, out := range []string{"", img.id, imageA + " 1", img.id + " -1", img.id + " 9223372036854775807", img.id + " 12 other"} {
		live.s.Machine = machineFunc{nil, func(ctx context.Context, uid int, r Run) (int, error) {
			io.WriteString(r.Stdout, out)
			return 0, nil
		}}
		if _, err := live.imageBytes(t.Context(), 2001, img.id); err == nil {
			t.Errorf("accepted inspection %q", out)
		}
	}
}

func TestSaveImageWritesTheNativeArchive(t *testing.T) {
	for _, oci := range []bool{false, true} {
		p := newPodmanZones(t)
		img := makeImage(t, "1.0", oci)
		p.add(2001, img)
		var out bytes.Buffer
		if reason, err := imageServer(p).saveImage(context.Background(), 2001, img.id, &out); err != nil || reason != "" {
			t.Fatal(reason, err)
		}
		if !bytes.Equal(out.Bytes(), img.archive) {
			t.Error("the archive was changed on its way")
		}
		want := "2001: podman image save --quiet --format docker-archive " + img.id
		if oci {
			want = "2001: podman image save --quiet --format oci-archive --uncompressed " + img.id
		}
		if !slices.Contains(p.commands(), want) {
			t.Errorf("ran %q, want %q", p.commands(), want)
		}
	}
}

func TestSaveImageRefuses(t *testing.T) {
	img, other := makeImage(t, "1.0", false), makeImage(t, "2.0", false)
	for _, tt := range []struct {
		name string
		edit func(*podmanZones)
		id   string
		want string
	}{
		{"an image the zone lacks", func(p *podmanZones) {}, other.id, "not in the zone's store"},
		{"another image's archive", func(p *podmanZones) { p.save = func(archivedImage) []byte { return other.archive } }, img.id, "not image"},
		{"a truncated archive", func(p *podmanZones) { p.save = func(i archivedImage) []byte { return i.archive[:len(i.archive)/2] } }, img.id, "not image"},
		{"a schema 1 image", func(p *podmanZones) {
			i := p.images[2001][img.id]
			i.manifestType = "application/vnd.docker.distribution.manifest.v1+prettyjws"
			p.images[2001][img.id] = i
		}, img.id, "unsupported image manifest type"},
		{"a partial ID", func(p *podmanZones) {}, img.id[:12], "invalid"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPodmanZones(t)
			p.add(2001, img)
			tt.edit(p)
			_, err := imageServer(p).saveImage(context.Background(), 2001, tt.id, io.Discard)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}

// failingAtEnd is a source whose own check fails at its end, as the
// restore's checksum of an artifact does.
type failingAtEnd struct{ r io.Reader }

func (f failingAtEnd) Read(p []byte) (int, error) {
	n, err := f.r.Read(p)
	if errors.Is(err, io.EOF) {
		return n, errors.New("the archive's checksum is not the one the manifest records")
	}
	return n, err
}

func TestLoadImage(t *testing.T) {
	for _, oci := range []bool{false, true} {
		img := makeImage(t, "1.0", oci)
		p := newPodmanZones(t)
		if err := imageServer(p).loadImage(context.Background(), 2002, img.id, bytes.NewReader(img.archive)); err != nil {
			t.Fatal(err)
		}
		if _, ok := p.images[2002][img.id]; !ok || p.imported != 1 {
			t.Fatal("not loaded")
		}
		// Loaded by ID: no name came with it.
		if len(p.tags[2002]) != 0 {
			t.Errorf("names: %v", p.tags[2002])
		}
	}
}

// Podman imports nothing that is not entirely checked: neither another
// image, nor a tampered or short archive, nor one whose source fails its
// own check at the very end.
func TestLoadImageImportsNothingUnchecked(t *testing.T) {
	img, other := makeImage(t, "1.0", false), makeImage(t, "2.0", false)
	tampered := bytes.Replace(img.archive, []byte("1.0"), []byte("6.6"), 1)
	for _, tt := range []struct {
		name string
		src  io.Reader
		want string
	}{
		{"another image", bytes.NewReader(other.archive), "config does not match"},
		{"a changed layer", bytes.NewReader(tampered), "does not match DiffID"},
		{"an archive cut between two entries", bytes.NewReader(img.archive[:len(img.archive)-2048]), "truncated"},
		{"an archive cut in a layer", bytes.NewReader(img.archive[:1000]), "not loaded"},
		{"a source that fails its checksum", failingAtEnd{bytes.NewReader(img.archive)}, "checksum"},
		{"data after the archive", io.MultiReader(bytes.NewReader(img.archive), strings.NewReader("more")), "after the end"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			p := newPodmanZones(t)
			err := imageServer(p).loadImage(context.Background(), 2002, img.id, tt.src)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
			if p.imported != 0 {
				t.Error("Podman imported an unchecked archive")
			}
		})
	}
}

func TestLoadImageChecksTheStore(t *testing.T) {
	img := makeImage(t, "1.0", false)
	p := newPodmanZones(t)
	p.loadDiff = true
	err := imageServer(p).loadImage(context.Background(), 2002, img.id, bytes.NewReader(img.archive))
	if err == nil || !strings.Contains(err.Error(), "with its layers") {
		t.Fatalf("got %v", err)
	}
}

// A recovered zone with every way an app names its image.
type recoveredZone struct {
	desired  *plan.Desired
	manifest backup.Manifest
	images   map[string]archivedImage
}

const (
	recoveredUID = 2003
	digestPin    = "registry.example/clock:1.2@sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

func recovered(t *testing.T) recoveredZone {
	z := recoveredZone{images: map[string]archivedImage{}}
	for _, name := range []string{"managed", "previous", "local", "localPrevious", "digest", "id", "tag", "short", "pinned"} {
		z.images[name] = makeImage(t, name, name == "local")
	}
	unit := func(image string, extra ...string) plan.File {
		return plan.File{Content: []byte("[Container]\nImage=" + image + "\nContainerName=x\n" + strings.Join(extra, "\n") + "\n[Service]\nRestart=always\n")}
	}
	apps := []plan.App{
		{Name: "notes", ReleaseSource: "registry.example/notes:2", Policy: recovery.Automatic, Container: unit(recovery.Key{App: "notes"}.Tag("boot"), "Pull=never")},
		{Name: "builder", ReleaseSource: "localhost/builder:dev", Policy: recovery.Manual, Container: unit(recovery.Key{App: "builder"}.Tag("boot"), "Pull=never")},
		{Name: "clock", Container: unit(digestPin)},
		{Name: "pinned", Container: unit(z.images["id"].id, "Pull=never")},
		{Name: "web", Container: unit("registry.example/web:3", "Pull=missing")},
		{Name: "proxy", Container: unit("nginx:1.27")},
		{Name: "former", RecoveryPin: "registry.example/former@sha256:" + strings.Repeat("2", 64), Container: unit("registry.example/former@sha256:" + strings.Repeat("2", 64))},
	}
	z.desired = &plan.Desired{Zones: []plan.Zone{{Name: "tools", UID: recoveredUID, Apps: apps}}}
	ran := map[string]string{"notes": "managed", "builder": "local", "clock": "digest", "pinned": "id", "web": "tag", "proxy": "short", "former": "pinned"}
	running := map[string]string{"notes": recovery.Key{App: "notes"}.Tag("boot"), "web": "registry.example/web:3", "proxy": "docker.io/library/nginx:1.27", "clock": "registry.example/clock@sha256:" + strings.Repeat("1", 64)}
	for _, a := range apps {
		z.manifest.Plan.Apps = append(z.manifest.Plan.Apps, backup.App{Zone: "tools", Name: a.Name, ImageID: z.images[ran[a.Name]].id, RunningImage: running[a.Name]})
	}
	other := func(app, source string, current, previous archivedImage, held bool) recovery.Record {
		r := recovery.Record{Key: recovery.Key{Zone: "tools", App: app, UID: 2999, Source: source}, Version: 1,
			Current: current.id, CurrentDigest: "sha256:" + hexSum([]byte("registry "+current.id)), Held: held,
			Rejected: []recovery.Image{{ID: hexSum([]byte("bad " + app)), Digest: "sha256:" + hexSum([]byte("bad digest "+app))}}}
		if previous.id != "" {
			r.Previous, r.PreviousDigest = previous.id, "sha256:"+hexSum([]byte("registry "+previous.id))
		}
		return r
	}
	former := other("former", "registry.example/former:1", z.images["pinned"], archivedImage{}, false)
	former.CurrentDigest = "sha256:" + strings.Repeat("2", 64)
	z.manifest.Releases = []recovery.Record{
		other("notes", "registry.example/notes:2", z.images["managed"], z.images["previous"], true),
		other("builder", "localhost/builder:dev", z.images["local"], z.images["localPrevious"], false),
		former,
	}
	return z
}

func (z recoveredZone) loaded(t *testing.T) *podmanZones {
	p := newPodmanZones(t)
	for _, img := range z.images {
		p.add(recoveredUID, img)
	}
	return p
}

func TestRestoreImagesStartsEveryAppOffline(t *testing.T) {
	z := recovered(t)
	p := z.loaded(t)
	s := imageServer(p)
	if err := s.restoreImages(context.Background(), z.desired, z.manifest); err != nil {
		t.Fatal(err)
	}
	for _, c := range p.commands() {
		if strings.Contains(c, "pull") || strings.Contains(c, "systemctl") || strings.Contains(c, "load") {
			t.Errorf("a restore of names ran %q", c)
		}
	}
	// What each installed unit starts resolves to exactly what it ran.
	for ref, want := range map[string]string{
		recovery.Key{App: "notes"}.Tag("verified"):   "managed",
		recovery.Key{App: "notes"}.Tag("previous"):   "previous",
		recovery.Key{App: "builder"}.Tag("verified"): "local",
		recovery.Key{App: "builder"}.Tag("previous"): "localPrevious",
		digestPin: "digest",
		"registry.example/clock@sha256:" + strings.Repeat("1", 64): "digest",
		z.images["id"].id:        "id",
		"registry.example/web:3": "tag",
		"nginx:1.27":             "short",
		"registry.example/former@sha256:" + strings.Repeat("2", 64): "pinned",
		recovery.Key{App: "clock"}.Tag(keepSlot):                    "digest",
		recovery.Key{App: "pinned"}.Tag(keepSlot):                   "id",
	} {
		if got, ok := p.resolve(recoveredUID, ref); !ok || got.id != z.images[want].id {
			t.Errorf("%s resolves to %.12s, want %s", ref, got.id, want)
		}
	}
	// A tag is never added for a short name: only the full name it ran as.
	if _, ok := p.tags[recoveredUID]["localhost/nginx:1.27"]; ok {
		t.Error("a short name was given a local name")
	}
	if p.lists[recoveredUID]["registry.example/clock@sha256:"+strings.Repeat("1", 64)] != z.images["digest"].id {
		t.Errorf("digest alias: %v", p.lists[recoveredUID])
	}
	// The records keep every choice in the new zone. A registry digest is
	// kept, a local build takes the zone's own digests.
	saved := s.Releases.(*memoryReleases).saved
	notes, builder, former := saved["tools/notes"], saved["tools/builder"], saved["tools/former"]
	want := z.manifest.Releases[0]
	want.UID = recoveredUID
	if !notes.Equal(want) {
		t.Errorf("notes: %+v, want %+v", notes, want)
	}
	if builder.UID != recoveredUID || builder.Current != z.images["local"].id ||
		builder.CurrentDigest != "sha256:"+hexSum([]byte("local manifest of "+z.images["local"].id)) ||
		builder.PreviousDigest != "sha256:"+hexSum([]byte("local manifest of "+z.images["localPrevious"].id)) ||
		len(builder.Rejected) != 1 || builder.Rejected[0] != z.manifest.Releases[1].Rejected[0] {
		t.Errorf("builder: %+v", builder)
	}
	if former.UID != recoveredUID || former.Pin() != "registry.example/former@sha256:"+strings.Repeat("2", 64) {
		t.Errorf("former: %+v", former)
	}

	// Again: nothing changes and nothing fails.
	if err := s.restoreImages(context.Background(), z.desired, z.manifest); err != nil {
		t.Fatalf("again: %v", err)
	}
}

func TestRestoreUsesOnlyDeclaredTagsAndRechecksThemBeforeStart(t *testing.T) {
	z := recovered(t)
	p := z.loaded(t)
	s := imageServer(p)
	const alias, ref = "registry.example/another:3", "registry.example/web:3"
	z.manifest.Plan.Apps[4].RunningImage = alias
	p.tags[recoveredUID][alias] = z.images["short"].id
	if err := s.restoreImages(t.Context(), z.desired, z.manifest); err != nil {
		t.Fatal(err)
	}
	if p.tags[recoveredUID][alias] != z.images["short"].id {
		t.Fatal("an unrelated tag was moved")
	}
	for _, moved := range []string{z.images["short"].id, ""} {
		p.tags[recoveredUID][ref] = moved
		err := s.checkStarts(t.Context(), &z.desired.Zones[0], z.manifest.Plan.Apps)
		if err == nil || !strings.Contains(err.Error(), ref+" does not resolve") {
			t.Fatalf("moved or missing tag %q: %v", moved, err)
		}
		code := "image_changed"
		if moved == "" {
			code = backup.CodeObservationFailed
		}
		wantFailure(t, err, code, "", "tools", "web")
	}
}

func TestRestoreImagesRefuses(t *testing.T) {
	for _, tt := range []struct {
		name string
		edit func(*recoveredZone)
		want string
	}{
		{"an app that pulls at each start", func(z *recoveredZone) {
			z.desired.Zones[0].Apps[4].Container.Content = []byte("[Container]\nImage=registry.example/web:3\nPull=always\n")
		}, "Pull=always"},
		{"a tag that can move during a restart", func(z *recoveredZone) {
			z.desired.Zones[0].Apps[4].Container.Content = []byte("[Container]\nImage=registry.example/web:3\nPull=newer\n")
		}, "Pull=newer"},
		{"a second pull policy via PodmanArgs", func(z *recoveredZone) {
			z.desired.Zones[0].Apps[4].Container.Content = []byte("[Container]\nImage=registry.example/web:3\nPodmanArgs=--pull=always\nPull=never\n")
		}, "PodmanArgs"},
		{"an app the generation lacks", func(z *recoveredZone) { z.manifest.Plan.Apps = z.manifest.Plan.Apps[1:] }, "tools/notes: the generation has no image"},
		{"a managed app without its record", func(z *recoveredZone) { z.manifest.Releases = z.manifest.Releases[1:] }, "without its release record"},
		{"a record of an unmanaged app", func(z *recoveredZone) {
			r := z.manifest.Releases[0]
			r.App = "web"
			z.manifest.Releases = append(z.manifest.Releases, r)
		}, "no update policy"},
		{"a record of an app that is gone", func(z *recoveredZone) {
			r := z.manifest.Releases[0]
			r.App = "gone"
			z.manifest.Releases = append(z.manifest.Releases, r)
		}, "does not have"},
		{"an app that ran another image than its release", func(z *recoveredZone) { z.manifest.Plan.Apps[0].ImageID = z.images["tag"].id }, "not its verified release"},
		{"a short name with no full name", func(z *recoveredZone) { z.manifest.Plan.Apps[5].RunningImage = "" }, "short name"},
		{"an image ID pin that ran another image", func(z *recoveredZone) { z.manifest.Plan.Apps[3].ImageID = z.images["tag"].id }, "pins image"},
		{"one tag for two images", func(z *recoveredZone) {
			z.desired.Zones[0].Apps[5].Container.Content = []byte("[Container]\nImage=registry.example/web:3\n")
		}, "would name both"},
		{"an unqualified digest", func(z *recoveredZone) {
			z.desired.Zones[0].Apps[2].Container.Content = []byte("[Container]\nImage=clock@sha256:" + strings.Repeat("1", 64) + "\n")
		}, "not a fully qualified"},
		{"a pending release", func(z *recoveredZone) {
			z.manifest.Releases[0].Pending, z.manifest.Releases[0].Attempt = z.images["managed"].id, strings.Repeat("a", 32)
		}, "not settled"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			z := recovered(t)
			tt.edit(&z)
			p := z.loaded(t)
			s := imageServer(p)
			err := s.restoreImages(context.Background(), z.desired, z.manifest)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("got %v, want %q", err, tt.want)
			}
		})
	}
}

// An image the zone lacks is never fetched to make up for it.
func TestRestoreImagesNeedsEveryImageLoaded(t *testing.T) {
	z := recovered(t)
	p := z.loaded(t)
	delete(p.images[recoveredUID], z.images["previous"].id)
	err := imageServer(p).restoreImages(context.Background(), z.desired, z.manifest)
	if err == nil || !strings.Contains(err.Error(), "previous release image") {
		t.Fatalf("got %v", err)
	}
	p = z.loaded(t)
	delete(p.images[recoveredUID], z.images["digest"].id)
	err = imageServer(p).restoreImages(context.Background(), z.desired, z.manifest)
	if err == nil || !strings.Contains(err.Error(), "is not in zone") {
		t.Fatalf("got %v", err)
	}
}

// A digest name that already leads to another image is not moved.
func TestRestoreImagesKeepsAnotherDigestBinding(t *testing.T) {
	z := recovered(t)
	p := z.loaded(t)
	p.lists[recoveredUID]["registry.example/clock@sha256:"+strings.Repeat("1", 64)] = z.images["tag"].id
	err := imageServer(p).restoreImages(context.Background(), z.desired, z.manifest)
	if err == nil || !strings.Contains(err.Error(), "already names image") {
		t.Fatalf("got %v", err)
	}
}
