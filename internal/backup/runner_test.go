package backup

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/recovery"
)

var (
	imgA = strings.Repeat("a1", 32) // tunes/db and notes/editor
	imgB = strings.Repeat("b2", 32) // tunes/web
	imgC = strings.Repeat("c3", 32) // logs/site
	imgD = strings.Repeat("d4", 32) // tunes/web's previous release
)

// fixture is a synthetic host: a plan over three zones, the data of its
// stores on disk, and a service that streams them.
type fixture struct {
	plan               Plan
	vault, music, logs string // original host folders
	pg, editor         string // what the service exports for two volumes
	release            recovery.Record
	restarted          []App
	capture            func(context.Context, CaptureRequest, Sink) (CaptureReport, error)
	restore            func(context.Context, RestoreRequest, Source) (RecoveryResult, error)
	captures, restores int
	lastCapture        CaptureRequest
	lastRestore        RestoreRequest
	imports            map[string][]byte // what the fake service imported
	cleanup            func()
	lastRestoreDir     string
}

func (f *fixture) Capture(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
	f.captures++
	f.lastCapture = req
	return f.capture(ctx, req, sink)
}

func (f *fixture) Restore(ctx context.Context, req RestoreRequest, src Source) (RecoveryResult, error) {
	f.restores++
	f.lastRestore = req
	return f.restore(ctx, req, src)
}

func (f *fixture) ReleaseRecovery(context.Context, bool) (RecoveryResult, error) {
	return RecoveryResult{}, errors.New("not in these tests")
}

func writeTree(t *testing.T, dir string, files map[string]string) {
	t.Helper()
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
}

func privateDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return dir
}

// The runner fixtures use a small stand-in for an image. The image
// formats and their digests have separate tests in imagearchive.
func fakeImage(id string) []byte { return []byte("image archive of " + id + "\n") }

func stubImages(t *testing.T) {
	t.Helper()
	old := verifyImage
	verifyImage = func(_ context.Context, r io.Reader, id string) error {
		data, err := io.ReadAll(r)
		if err != nil {
			return err
		}
		if !bytes.Equal(data, fakeImage(id)) {
			return errors.New("not the archive of " + id)
		}
		return nil
	}
	t.Cleanup(func() { verifyImage = old })
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	stubImages(t)
	base := t.TempDir()
	f := &fixture{
		vault:  filepath.Join(base, "home", "Vault"),
		music:  filepath.Join(base, "home", "Music"),
		logs:   filepath.Join(base, "srv", "logs"),
		pg:     filepath.Join(base, "volumes", "pg"),
		editor: filepath.Join(base, "volumes", "editor"),
	}
	writeTree(t, f.vault, map[string]string{"daily/2026-12-15.md": "# notes\n", "index.md": "hello\n"})
	writeTree(t, f.music, map[string]string{"album/track.flac": "music"})
	writeTree(t, f.logs, map[string]string{"site.log": "log"})
	writeTree(t, f.pg, map[string]string{"PG_VERSION": "17\n", "base/1/1259": strings.Repeat("x", 8192)})
	writeTree(t, f.editor, map[string]string{"_dbs.editor": "editor"})
	running := func(zone, name, image, ctr string) App {
		return App{Zone: zone, Name: name, ZoneUID: 2001, ImageID: image, ContainerID: ctr, StartedAt: 100, State: "running"}
	}
	f.plan = Plan{
		ConfigSHA256: strings.Repeat("ab", 32),
		Apps: []App{
			running("logs", "site", imgC, "ctr-site"),
			running("notes", "editor", imgA, "ctr-editor"),
			running("tunes", "db", imgA, "ctr-db"),
			running("tunes", "web", imgB, "ctr-web"),
		},
		Mounts: []Mount{
			{Zone: "logs", App: "site", Kind: "bind", Path: f.logs, Target: "/srv/logs", Access: "rw", Policy: PolicyFiles, Store: "logs/bind/site/srv/logs"},
			{Zone: "notes", App: "editor", Kind: "volume", Name: "editor", Target: "/var/attachments", Access: "rw", Policy: PolicyFiles, Store: "notes/volume/editor"},
			{Zone: "notes", App: "editor", Kind: "shared", Name: "vault", Path: f.vault, Target: "/vault", Access: "rw", Policy: PolicyCold, Store: "notes/shared/vault"},
			{Zone: "tunes", App: "db", Kind: "volume", Name: "pg", Target: "/var/lib/postgresql", Access: "rw", Policy: PolicyCold, Store: "tunes/volume/pg"},
			{Zone: "tunes", App: "db", Kind: "volume", Name: "sock", Target: "/run/postgresql", Access: "rw", Policy: PolicyDisposable, Store: "tunes/volume/sock"},
			{Zone: "tunes", App: "web", Kind: "shared", Name: "music", Path: f.music, Target: "/music", Access: "ro", Policy: PolicyFiles, Store: "tunes/shared/music"},
		},
		Stores: []Store{
			{ID: "logs/bind/site/srv/logs", Zone: "logs", Kind: StoreBind, Name: "site/srv/logs", Path: f.logs, Policy: PolicyFiles, External: true},
			{ID: "notes/shared/vault", Zone: "notes", Kind: StoreShared, Name: "vault", Path: f.vault, Policy: PolicyCold},
			{ID: "notes/volume/editor", Zone: "notes", Kind: StoreVolume, Name: "editor", Policy: PolicyFiles},
			{ID: "tunes/shared/music", Zone: "tunes", Kind: StoreShared, Name: "music", Path: f.music, Policy: PolicyFiles, External: true},
			{ID: "tunes/volume/pg", Zone: "tunes", Kind: StoreVolume, Name: "pg", Policy: PolicyCold},
			{ID: "tunes/volume/sock", Zone: "tunes", Kind: StoreVolume, Name: "sock", Policy: PolicyDisposable},
		},
		Stops:    []Stop{{Zone: "notes", Apps: []string{"editor"}}, {Zone: "tunes", Apps: []string{"db", "web"}}},
		Problems: []string{},
	}
	if err := ValidateStores(f.plan); err != nil {
		t.Fatalf("the fixture plan is not valid: %v", err)
	}
	f.release = recovery.Record{
		Key:     recovery.Key{Zone: "tunes", App: "web", UID: 2001, Source: "registry.example/tunes/web:stable"},
		Version: 1, Current: imgB, CurrentDigest: "sha256:" + strings.Repeat("e5", 32),
		Previous: imgD, PreviousDigest: "sha256:" + strings.Repeat("f6", 32),
	}
	web := &f.plan.Apps[3]
	web.Image, web.ReleaseDigest, web.PreviousImageID = f.release.Source, f.release.CurrentDigest, f.release.Previous
	for _, a := range f.plan.Apps {
		if a.Zone != "logs" {
			a.ContainerID += "-new"
			a.StartedAt = 200
			f.restarted = append(f.restarted, a)
		}
	}
	f.capture = f.honest(nil)
	f.restore = f.honestRestore
	return f
}

// honest captures like a correct service: images first, then each zone's
// stores while it is stopped, then the restarts. skip leaves artifacts out.
func (f *fixture) honest(edit func(ctx context.Context, sink Sink) error) func(context.Context, CaptureRequest, Sink) (CaptureReport, error) {
	return func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		for _, id := range []string{imgA, imgB, imgC, imgD} {
			if err := sink(ImageKey(id), func(w io.Writer) error { _, err := w.Write(fakeImage(id)); return err }); err != nil {
				return CaptureReport{}, err
			}
		}
		if err := sink("notes/shared/vault", nil); err != nil {
			return CaptureReport{}, err
		}
		for id, dir := range map[string]string{"notes/volume/editor": f.editor, "tunes/volume/pg": f.pg} {
			if err := sink(id, func(w io.Writer) error { return portable.Export(ctx, dir, false, w) }); err != nil {
				return CaptureReport{}, err
			}
		}
		if edit != nil {
			if err := edit(ctx, sink); err != nil {
				return CaptureReport{}, err
			}
		}
		return CaptureReport{Releases: []recovery.Record{f.release}, Restarted: f.restarted}, nil
	}
}

// expectAfter is the recheck of a correct CLI: the plan after capture has
// exactly the observed new containers.
func (f *fixture) expectAfter(t *testing.T, calls *int) func(Plan) error {
	return func(after Plan) error {
		*calls++
		for _, a := range after.Apps {
			want := "ctr-" + a.Name + "-new"
			if a.Zone == "logs" {
				want = "ctr-site"
			}
			if a.ContainerID != want {
				t.Errorf("recheck got %s/%s container %s, want %s", a.Zone, a.Name, a.ContainerID, want)
			}
		}
		return nil
	}
}

func prepare(t *testing.T, f *fixture, root string) (Result, error) {
	t.Helper()
	calls := 0
	r, err := Prepare(context.Background(), f.plan, root, true, f, f.expectAfter(t, &calls))
	if err == nil && calls != 1 {
		t.Errorf("recheck ran %d times", calls)
	}
	return r, err
}

// nothingPublished checks that a failed run left the root as it was: no
// generation, no staging folder, no LATEST.
func nothingPublished(t *testing.T, root string, before ...string) {
	t.Helper()
	entries, _ := os.ReadDir(root)
	allowed := map[string]bool{rootMarker: true, lockName: true}
	for _, b := range before {
		allowed[b] = true
	}
	for _, e := range entries {
		if !allowed[e.Name()] {
			t.Errorf("a failed run left %s", e.Name())
		}
	}
}

func TestPrepareWritesAVerifiedGeneration(t *testing.T) {
	f := newFixture(t)
	root := filepath.Join(privateDir(t), "out")
	r, err := prepare(t, f, root)
	if err != nil {
		t.Fatal(err)
	}
	if f.captures != 1 || !f.lastCapture.AllowStop || f.lastCapture.Available <= 0 || !f.lastCapture.Plan.SameInputs(f.plan) {
		t.Fatalf("capture request %+v", f.lastCapture)
	}
	if filepath.Dir(r.Directory) != root || filepath.Base(r.Directory) != r.Generation || !generationForm.MatchString(r.Generation) {
		t.Fatalf("result %+v", r)
	}
	wantIDs := []string{ImageKey(imgA), ImageKey(imgB), ImageKey(imgC), ImageKey(imgD), "notes/shared/vault", "notes/volume/editor", "tunes/volume/pg"}
	var ids []string
	for _, a := range r.Artifacts {
		ids = append(ids, a.ID)
	}
	if !slices.Equal(ids, wantIDs) || r.Files != 7 || r.Bytes <= 0 {
		t.Fatalf("artifacts %v, %d files, %d bytes", ids, r.Files, r.Bytes)
	}
	if !slices.Equal(r.External, []string{"logs/bind/site/srv/logs", "tunes/shared/music"}) {
		t.Fatalf("external %v", r.External)
	}
	for _, a := range r.Artifacts {
		if _, image := imageOf(a.ID); image == (a.Tree != nil) {
			t.Errorf("%s has tree %v", a.ID, a.Tree)
		}
		info, err := os.Lstat(filepath.Join(r.Directory, a.Path))
		if err != nil || info.Mode().Perm() != 0o400 || info.Size() != a.Size {
			t.Errorf("%s: %v %v", a.Path, info.Mode(), err)
		}
	}
	latest, _ := os.ReadFile(filepath.Join(root, LatestName))
	if string(latest) != r.Generation+"\n" {
		t.Fatalf("LATEST is %q", latest)
	}
	data, _ := os.ReadFile(filepath.Join(r.Directory, ManifestName))
	var m Manifest
	if err := decodeStrict(data, &m); err != nil {
		t.Fatal(err)
	}
	sum, _ := ManifestSum(m)
	if sum != r.ManifestSHA256 || sumOf(data) != sum || len(m.Releases) != 1 || m.Plan.Apps[1].ContainerID != "ctr-editor" {
		t.Fatalf("manifest sum %s, result %s, releases %v", sum, r.ManifestSHA256, m.Releases)
	}
	again, err := Verify(context.Background(), root)
	if err != nil {
		t.Fatal(err)
	}
	if again.Directory != r.Directory || again.ManifestSHA256 != r.ManifestSHA256 || !slices.Equal(again.External, r.External) || len(again.Artifacts) != 7 {
		t.Fatalf("verify %+v, prepare %+v", again, r)
	}
	// A second generation goes next to the first and moves LATEST.
	second, err := prepare(t, f, root)
	if err != nil {
		t.Fatal(err)
	}
	if second.Directory == r.Directory {
		t.Fatal("same generation twice")
	}
	if _, err := Verify(context.Background(), r.Directory); err != nil {
		t.Fatalf("the first generation was changed: %v", err)
	}
}

func TestPrepareWithoutStops(t *testing.T) {
	f := newFixture(t)
	// Only logs: one external bind mount and its image.
	f.plan.Apps = f.plan.Apps[:1]
	f.plan.Mounts = f.plan.Mounts[:1]
	f.plan.Stores = f.plan.Stores[:1]
	f.plan.Stops = []Stop{}
	f.plan.Scope = Scope{Zone: "logs"}
	f.capture = func(_ context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		return CaptureReport{}, sink(ImageKey(imgC), func(w io.Writer) error { _, err := w.Write(fakeImage(imgC)); return err })
	}
	root := privateDir(t)
	r, err := Prepare(context.Background(), f.plan, root, false, f, func(p Plan) error {
		if !p.SameInputs(f.plan) {
			return errors.New("changed")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if f.lastCapture.AllowStop || len(r.Artifacts) != 1 || !slices.Equal(r.External, []string{"logs/bind/site/srv/logs"}) {
		t.Fatalf("%+v", r)
	}
	if _, err := Restore(context.Background(), r.Directory, "", true, Local{}, f); err == nil || !strings.Contains(err.Error(), "whole host") || f.restores != 0 {
		t.Fatalf("scoped restore reached the service: %v", err)
	}
}

func TestPrepareRefusesBeforeCapture(t *testing.T) {
	cases := map[string]struct {
		edit  func(f *fixture)
		allow bool
		nilRe bool
		want  string
	}{
		"no consent":       {allow: false, want: "allow it explicitly"},
		"problems":         {allow: true, edit: func(f *fixture) { f.plan.Problems = []string{"x"} }, want: "problem"},
		"no digest":        {allow: true, edit: func(f *fixture) { f.plan.ConfigSHA256 = "" }, want: "configuration digest"},
		"no recheck":       {allow: true, nilRe: true, want: "check the plan again"},
		"unsorted stores":  {allow: true, edit: func(f *fixture) { slices.Reverse(f.plan.Stores) }, want: "not valid"},
		"stop of stranger": {allow: true, edit: func(f *fixture) { f.plan.Stops[0].Apps = []string{"editor", "ghost"} }, want: "not valid"},
		"image unknown":    {allow: true, edit: func(f *fixture) { f.plan.Apps[0].ImageID = "" }, want: "image"},
		"folder missing": {allow: true, edit: func(f *fixture) {
			os.RemoveAll(f.vault)
		}, want: "shared folder notes/shared/vault"},
		"folder is a link": {allow: true, edit: func(f *fixture) {
			os.RemoveAll(f.vault)
			os.Symlink(f.music, f.vault)
		}, want: "not a folder"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if c.edit != nil {
				c.edit(f)
			}
			root := privateDir(t)
			recheck := func(Plan) error { return nil }
			if c.nilRe {
				recheck = nil
			}
			_, err := Prepare(context.Background(), f.plan, root, c.allow, f, recheck)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if f.captures != 0 {
				t.Fatal("the service was asked to capture")
			}
			if entries, _ := os.ReadDir(root); len(entries) != 0 {
				t.Fatalf("the root was touched: %v", entries)
			}
		})
	}
	f := newFixture(t)
	if _, err := Prepare(context.Background(), f.plan, privateDir(t), true, nil, func(Plan) error { return nil }); err == nil {
		t.Fatal("no remote accepted")
	}
}

func image(id string) func(io.Writer) error {
	return func(w io.Writer) error { _, err := w.Write(fakeImage(id)); return err }
}

func TestPrepareRefusesWrongCaptures(t *testing.T) {
	errKilled := errors.New("connection to the service was lost")
	cases := map[string]struct {
		edit func(f *fixture)
		want string
	}{
		"interrupted": {func(f *fixture) {
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				sink(ImageKey(imgA), image(imgA))
				sink("tunes/volume/pg", func(w io.Writer) error { w.Write([]byte("partial")); return errKilled })
				return CaptureReport{}, errKilled
			}
		}, "connection to the service was lost"},
		"sink error swallowed": {func(f *fixture) {
			f.capture = f.honest(func(ctx context.Context, sink Sink) error {
				sink(ImageKey(imgA), image(imgA)) // a second time: refused, then ignored by the service
				return nil
			})
		}, "already sent"},
		"missing store": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == "tunes/volume/pg" {
						return nil
					}
					return sink(id, p)
				})
			}
		}, "did not send tunes/volume/pg"},
		"missing previous image": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == ImageKey(imgD) {
						return nil
					}
					return sink(id, p)
				})
			}
		}, "did not send " + ImageKey(imgD)},
		"extra image": {func(f *fixture) {
			other := strings.Repeat("99", 32)
			f.capture = f.honest(func(_ context.Context, sink Sink) error { return sink(ImageKey(other), image(other)) })
		}, "do not require"},
		"external store sent": {func(f *fixture) {
			f.capture = f.honest(func(_ context.Context, sink Sink) error {
				return sink("tunes/shared/music", nil)
			})
		}, "not an artifact of this plan"},
		"disposable store sent": {func(f *fixture) {
			f.capture = f.honest(func(_ context.Context, sink Sink) error {
				return sink("tunes/volume/sock", image(imgA))
			})
		}, "not an artifact of this plan"},
		"path as id": {func(f *fixture) {
			f.capture = f.honest(func(_ context.Context, sink Sink) error { return sink("../../etc/passwd", image(imgA)) })
		}, "not an artifact of this plan"},
		"service sends owner folder": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == "notes/shared/vault" {
						p = image(imgA)
					}
					return sink(id, p)
				})
			}
		}, "copied by its owner"},
		"service asks owner to copy a volume": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == "tunes/volume/pg" {
						p = nil
					}
					return sink(id, p)
				})
			}
		}, "has no data"},
		"empty artifact": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == "notes/volume/editor" {
						p = func(io.Writer) error { return nil }
					}
					return sink(id, p)
				})
			}
		}, "empty"},
		"malformed volume archive": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == "notes/volume/editor" {
						p = func(w io.Writer) error { _, err := w.Write([]byte("not an archive")); return err }
					}
					return sink(id, p)
				})
			}
		}, "notes/volume/editor is not valid"},
		"image of another id": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == ImageKey(imgB) {
						p = image(imgC)
					}
					return sink(id, p)
				})
			}
		}, ImageKey(imgB) + " is not valid"},
		"pending release": {func(f *fixture) {
			f.release.Held, f.release.Pending, f.release.Attempt = true, imgB, strings.Repeat("0", 32)
		}, "changing"},
		"release of another app": {func(f *fixture) {
			f.release.Key.App = "ghost"
		}, "not one of the planned apps"},
		"release of another zone user": {func(f *fixture) {
			f.release.Key.UID = 2002
		}, "another zone user"},
		"release of an unmanaged app": {func(f *fixture) {
			f.release.Key.App = "db"
			f.release.Current = imgA
		}, "does not manage it"},
		"missing managed release": {func(f *fixture) {
			f.capture = f.honest(nil)
			inner := f.capture
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				report, err := inner(ctx, req, sink)
				report.Releases = nil
				return report, err
			}
		}, "has no release record"},
		"duplicate release": {func(f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				report, err := inner(ctx, req, sink)
				report.Releases = append(report.Releases, f.release)
				return report, err
			}
		}, "more than one release record"},
		"release of another source": {func(f *fixture) {
			f.release.Key.Source = "registry.example/tunes/web:beta"
		}, "another source"},
		"release of another image": {func(f *fixture) {
			f.release.Current, f.release.Previous = imgD, imgB
		}, "not the running release"},
		"release of another digest": {func(f *fixture) {
			f.release.CurrentDigest = "sha256:" + strings.Repeat("07", 32)
		}, "not the running release"},
		"invalid release": {func(f *fixture) {
			f.release.Previous = imgB
		}, "not valid"},
		"unexpected restart": {func(f *fixture) {
			site := f.plan.Apps[0]
			site.ContainerID, site.StartedAt = "ctr-site-new", 300
			f.restarted = append(f.restarted, site)
		}, "unexpected or incomplete restart of logs/site"},
		"restart not reported": {func(f *fixture) {
			f.restarted = f.restarted[1:]
		}, "missing verified replacement"},
		"restart not running": {func(f *fixture) {
			f.restarted[0].State = "failed"
		}, "unexpected or incomplete restart"},
		"owner folder export fails": {func(f *fixture) {
			old := exportFolder
			exportFolder = func(context.Context, string, io.Writer) error { return errors.New("permission denied") }
			f.cleanup = func() { exportFolder = old }
		}, "permission denied"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c.edit(f)
			if f.cleanup != nil {
				t.Cleanup(f.cleanup)
			}
			root := privateDir(t)
			_, err := Prepare(context.Background(), f.plan, root, true, f, func(Plan) error { return nil })
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			nothingPublished(t, root)
		})
	}
}

func TestPrepareRechecksLast(t *testing.T) {
	f := newFixture(t)
	root := privateDir(t)
	var saw []string
	_, err := Prepare(context.Background(), f.plan, root, true, f, func(Plan) error {
		// Everything is written and verified by now, but not published.
		entries, _ := os.ReadDir(root)
		for _, e := range entries {
			saw = append(saw, e.Name())
		}
		return errors.New("the config changed")
	})
	if err == nil || !strings.Contains(err.Error(), "the config changed") || !strings.Contains(err.Error(), "nothing was published") {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(saw, func(n string) bool { return strings.HasPrefix(n, ".staging-") }) {
		t.Fatalf("recheck ran before staging: %v", saw)
	}
	nothingPublished(t, root)
}

func TestPrepareCancelled(t *testing.T) {
	f := newFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.capture = func(_ context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		err := sink("tunes/volume/pg", func(w io.Writer) error {
			w.Write([]byte("some"))
			cancel()
			_, err := w.Write([]byte("more"))
			return err
		})
		return CaptureReport{}, err
	}
	root := privateDir(t)
	if _, err := Prepare(ctx, f.plan, root, true, f, func(Plan) error { return nil }); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v", err)
	}
	nothingPublished(t, root)
}

func TestPrepareDiskFull(t *testing.T) {
	f := newFixture(t)
	f.capture = f.honest(nil)
	inner := f.capture
	f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		return inner(ctx, req, func(id string, p func(io.Writer) error) error {
			if id == "tunes/volume/pg" {
				p = func(w io.Writer) error {
					if _, err := w.Write([]byte("x")); err != nil {
						return err
					}
					return errors.New("no space left on device")
				}
			}
			return sink(id, p)
		})
	}
	root := privateDir(t)
	if _, err := Prepare(context.Background(), f.plan, root, true, f, func(Plan) error { return nil }); err == nil || !strings.Contains(err.Error(), "no space left") {
		t.Fatalf("got %v", err)
	}
	nothingPublished(t, root)
}

func TestPrepareSyncFailureKeepsLatest(t *testing.T) {
	f := newFixture(t)
	root := privateDir(t)
	first, err := prepare(t, f, root)
	if err != nil {
		t.Fatal(err)
	}
	old := syncRoot
	syncRoot = func(string) error { return errors.New("I/O error") }
	t.Cleanup(func() { syncRoot = old })
	r, err := prepare(t, f, root)
	if err == nil || r.Directory == "" || !strings.Contains(err.Error(), "is complete") {
		t.Fatalf("got %+v, %v", r, err)
	}
	latest, _ := os.ReadFile(filepath.Join(root, LatestName))
	if string(latest) != first.Generation+"\n" {
		t.Fatalf("LATEST moved to %q", latest)
	}
}

func TestOutputRoot(t *testing.T) {
	f := newFixture(t)
	foreign := privateDir(t)
	os.WriteFile(filepath.Join(foreign, "notes.txt"), nil, 0o600)
	if _, err := prepare(t, f, foreign); err == nil || !strings.Contains(err.Error(), "already holds other files") {
		t.Fatalf("got %v", err)
	}
	open := t.TempDir()
	os.Chmod(open, 0o770)
	if _, err := prepare(t, f, open); err == nil || !strings.Contains(err.Error(), "writable only by you") {
		t.Fatalf("got %v", err)
	}
	root := privateDir(t)
	_, unlock, err := openOutput(root)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if _, err := prepare(t, f, root); err == nil || !strings.Contains(err.Error(), "another backup") {
		t.Fatalf("got %v", err)
	}
	if f.captures != 0 {
		t.Fatal("captured without an output root")
	}
}
