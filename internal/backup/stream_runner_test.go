package backup

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/portable"
	"github.com/Sheraff/hive/internal/recovery"
)

// fakeTarget keeps what it is sent, and fails where it is told to. An event
// is the name of a method, with its archive or zone.
type fakeTarget struct {
	t        *testing.T
	fail     func(event string) error
	short    bool // Write drops a byte and does not say so
	onStop   func(*Timings)
	events   []string
	failed   bool
	open     string
	sent     map[string][]byte
	ended    map[string]Artifact
	gen      string
	data     []byte
	checksum []byte
}

func newFakeTarget(t *testing.T) *fakeTarget {
	return &fakeTarget{t: t, sent: map[string][]byte{}, ended: map[string]Artifact{}}
}

func (d *fakeTarget) check(event string) error {
	if d.failed && event != "stop" {
		d.t.Errorf("%s after a failure", event)
	}
	if d.fail == nil {
		return nil
	}
	err := d.fail(event)
	d.failed = d.failed || err != nil
	return err
}

func (d *fakeTarget) event(event string) error {
	d.events = append(d.events, event)
	return d.check(event)
}

func (d *fakeTarget) start(generation string, p Plan) error {
	d.gen = generation
	return d.event("start")
}

func (d *fakeTarget) checkpoint(zone string) error { return d.event("checkpoint " + zone) }

func (d *fakeTarget) begin(id string) error {
	if d.open != "" {
		d.t.Errorf("%s began inside %s", id, d.open)
	}
	d.open = id
	return d.event("begin " + id)
}

func (d *fakeTarget) Write(p []byte) (int, error) {
	if d.open == "" || len(p) == 0 {
		d.t.Errorf("a write of %d bytes into %q", len(p), d.open)
	}
	if err := d.check("write " + d.open); err != nil {
		return 0, err
	}
	if d.short {
		p = p[:len(p)-1]
	}
	d.sent[d.open] = append(d.sent[d.open], p...)
	return len(p), nil
}

func (d *fakeTarget) end(a Artifact) error {
	if a.ID != d.open {
		d.t.Errorf("%s ended inside %q", a.ID, d.open)
	}
	d.open = ""
	d.ended[a.ID] = a
	return d.event("end " + a.ID)
}

func (d *fakeTarget) finish() error { return d.event("finish") }

func (d *fakeTarget) manifest(data, checksum []byte) error {
	d.data, d.checksum = bytes.Clone(data), bytes.Clone(checksum)
	return d.event("manifest")
}

func (d *fakeTarget) stop(t *Timings) {
	d.event("stop")
	if d.onStop != nil {
		d.onStop(t)
	}
}

func (d *fakeTarget) did(event string) bool { return slices.Contains(d.events, event) }

type producer = func(io.Writer) error

// streams has the service capture for a stream: what can be copied while
// apps run, then each zone behind its checkpoint. change replaces producers
// and relay says what the service makes of a failure of the owner, nil to
// ignore it.
func (f *fixture) streams(change func(id string, p producer) producer, relay func(error) error) {
	f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		heard := func(err error) error {
			if err != nil && relay != nil {
				err = relay(err)
			}
			return err
		}
		send := func(id string, p producer) error {
			if change != nil {
				p = change(id, p)
			}
			return heard(sink(id, p))
		}
		volume := func(dir string) producer {
			return func(w io.Writer) error { return portable.Export(ctx, dir, false, w) }
		}
		for _, id := range []string{imgA, imgB, imgC, imgD} {
			if err := send(ImageKey(id), image(id)); err != nil {
				return CaptureReport{}, err
			}
		}
		if err := send("notes/volume/editor", volume(f.editor)); err != nil {
			return CaptureReport{}, err
		}
		if err := heard(req.Checkpoint("notes")); err != nil {
			return CaptureReport{}, err
		}
		if err := send("notes/shared/vault", nil); err != nil {
			return CaptureReport{}, err
		}
		if err := heard(req.Checkpoint("tunes")); err != nil {
			return CaptureReport{}, err
		}
		if err := send("tunes/volume/pg", volume(f.pg)); err != nil {
			return CaptureReport{}, err
		}
		return CaptureReport{Releases: []recovery.Record{f.release}, Restarted: f.restarted}, nil
	}
}

// settled waits for the goroutines of a run to end.
func settled(t *testing.T, before int) {
	t.Helper()
	for range 200 {
		if runtime.NumGoroutine() <= before {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("%d goroutines, %d before the run", runtime.NumGoroutine(), before)
}

// streamTo runs a stream and checks what holds for all of them.
func streamTo(t *testing.T, ctx context.Context, f *fixture, d *fakeTarget, recheck func(Plan) error) (Result, error) {
	t.Helper()
	before := runtime.NumGoroutine()
	r, err := prepareStreamTo(ctx, f.plan, d, true, f, recheck)
	settled(t, before)
	if i := slices.Index(d.events, "stop"); i < 0 || i != len(d.events)-1 {
		t.Errorf("not stopped once, at the end: %q", d.events)
	}
	if r.Timings == nil || r.Directory != "" {
		t.Errorf("timings %v, directory %q", r.Timings, r.Directory)
	}
	if err != nil && (r.Generation != "" || r.ManifestSHA256 != "") {
		t.Errorf("a failed stream has the result %+v", r)
	}
	return r, err
}

func accept(Plan) error { return nil }

func TestStreamMatchesTheDirectory(t *testing.T) {
	f := newFixture(t)
	root := privateDir(t)
	want, err := prepare(t, f, root)
	if err != nil {
		t.Fatal(err)
	}
	f.streams(nil, nil)
	d := newFakeTarget(t)
	calls := 0
	check := f.expectAfter(t, &calls)
	got, err := streamTo(t, context.Background(), f, d, func(p Plan) error {
		d.events = append(d.events, "recheck")
		return check(p)
	})
	if err != nil || calls != 1 {
		t.Fatalf("%d rechecks, %v", calls, err)
	}

	events := []string{"start"}
	archive := func(ids ...string) {
		for _, id := range ids {
			events = append(events, "begin "+id, "end "+id)
		}
	}
	archive(ImageKey(imgA), ImageKey(imgB), ImageKey(imgC), ImageKey(imgD), "notes/volume/editor")
	events = append(events, "checkpoint notes")
	archive("notes/shared/vault")
	events = append(events, "checkpoint tunes")
	archive("tunes/volume/pg")
	events = append(events, "finish", "recheck", "manifest", "stop")
	if !slices.Equal(d.events, events) {
		t.Fatalf("got %q, want %q", d.events, events)
	}
	req := f.lastCapture
	if !req.Stream || !req.AllowStop || req.Available != 0 || req.SharedBytes["notes/shared/vault"] <= 0 || !req.Plan.SameInputs(f.plan) {
		t.Fatalf("capture request %+v", req)
	}

	if !reflect.DeepEqual(got.Artifacts, want.Artifacts) || !slices.Equal(got.External, want.External) ||
		got.Files != want.Files || got.Bytes != want.Bytes || got.ConfigSHA256 != want.ConfigSHA256 || got.Scope != want.Scope {
		t.Fatalf("stream %+v, directory %+v", got, want)
	}
	if got.Generation != d.gen || !generationForm.MatchString(d.gen) || got.ManifestSHA256 != sumOf(d.data) {
		t.Fatalf("result %+v of generation %s", got, d.gen)
	}
	if err := checkChecksum(d.checksum, got.ManifestSHA256, "the test"); err != nil {
		t.Fatal(err)
	}
	for _, a := range want.Artifacts {
		data, err := os.ReadFile(filepath.Join(want.Directory, a.Path))
		if err != nil || !bytes.Equal(data, d.sent[a.ID]) || !reflect.DeepEqual(d.ended[a.ID], a) {
			t.Errorf("%s: sent %d bytes as %+v, the folder has %d, %v", a.ID, len(d.sent[a.ID]), d.ended[a.ID], len(data), err)
		}
	}
	// Apart from its name and time, the manifest is the same.
	data, err := os.ReadFile(filepath.Join(want.Directory, ManifestName))
	if err != nil {
		t.Fatal(err)
	}
	stored, err := decodeManifest(data, "the folder")
	if err != nil {
		t.Fatal(err)
	}
	received, err := decodeManifest(d.data, "the receiver")
	if err != nil {
		t.Fatal(err)
	}
	received.Generation, received.Created = stored.Generation, stored.Created
	if again, err := canonical(received); err != nil || !bytes.Equal(again, data) {
		t.Fatalf("another manifest, %v:\n%s\n%s", err, again, data)
	}

	// What the receiver has is a generation.
	dir := filepath.Join(privateDir(t), d.gen)
	if err := os.MkdirAll(filepath.Join(dir, dataDir), 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{ManifestName: d.data, ChecksumName: d.checksum}
	for id, data := range d.sent {
		files[artifactPath(id)] = data
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o400); err != nil {
			t.Fatal(err)
		}
	}
	if back, err := Verify(context.Background(), dir); err != nil || back.ManifestSHA256 != got.ManifestSHA256 {
		t.Fatalf("got %+v, %v", back, err)
	}
	// And the output root was not used.
	if latest, _ := os.ReadFile(filepath.Join(root, LatestName)); string(latest) != want.Generation+"\n" {
		t.Fatalf("LATEST is %q", latest)
	}
}

func TestStreamTimings(t *testing.T) {
	f := newFixture(t)
	f.streams(nil, nil)
	inner := f.capture
	f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		report, err := inner(ctx, req, sink)
		report.Timings = &Timings{TotalMS: 1 << 40, VerifyMS: 1 << 40, ImagesMS: 1, ImageBytes: 2, FilesMS: 3, FileBytes: 4, EstimatedBytes: 1000,
			Zones: []ZoneTiming{{Zone: "notes", Restart: "confirmed"}, {Zone: "tunes", Restart: "confirmed"}}}
		return report, err
	}
	old := verifyImage
	verifyImage = func(ctx context.Context, r io.Reader, id string) error {
		time.Sleep(10 * time.Millisecond)
		return old(ctx, r, id)
	}
	d := newFakeTarget(t)
	d.onStop = func(t *Timings) {
		time.Sleep(15 * time.Millisecond)
		t.FilesMS += 100 // what a target adds is kept
	}
	r, err := streamTo(t, context.Background(), f, d, accept)
	if err != nil {
		t.Fatal(err)
	}
	need, err := folderNeed(context.Background(), f.vault)
	if err != nil {
		t.Fatal(err)
	}
	got := *r.Timings
	if got.ImagesMS != 1 || got.ImageBytes != 2 || got.FilesMS != 103 || got.FileBytes != 4 || got.EstimatedBytes != need+1000 || len(got.Zones) != 2 ||
		got.Zones[0].CopyBytes != int64(len(d.sent["notes/shared/vault"])) || got.Zones[1].CopyBytes != int64(len(d.sent["tunes/volume/pg"])) {
		t.Fatalf("%+v", got)
	}
	if got.VerifyMS < 20 || got.TotalMS < got.VerifyMS+15 || got.TotalMS >= 1<<40 {
		t.Fatalf("%+v", got)
	}
}

func TestStreamProgress(t *testing.T) {
	f := newFixture(t)
	f.streams(nil, nil)
	var got []string
	ctx := WithProgress(context.Background(), func(phase, id string) { got = append(got, phase+" "+id) })
	if _, err := streamTo(t, ctx, f, newFakeTarget(t), accept); err != nil {
		t.Fatal(err)
	}
	want := []string{"capture ", "images " + ImageKey(imgA), "images " + ImageKey(imgB), "images " + ImageKey(imgC), "images " + ImageKey(imgD),
		"files notes/volume/editor", "copy notes/shared/vault", "copy tunes/volume/pg", "verify ", "recheck ", "publish "}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestStreamWithoutStops(t *testing.T) {
	f := newFixture(t)
	f.plan.Apps, f.plan.Mounts, f.plan.Stores = f.plan.Apps[:1], f.plan.Mounts[:1], f.plan.Stores[:1]
	f.plan.Stops, f.plan.Scope = []Stop{}, Scope{Zone: "logs"}
	f.capture = func(_ context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		return CaptureReport{}, sink(ImageKey(imgC), image(imgC))
	}
	d := newFakeTarget(t)
	r, err := prepareStreamTo(context.Background(), f.plan, d, false, f, accept)
	if err != nil || f.lastCapture.AllowStop || len(r.Artifacts) != 1 || !slices.Equal(r.External, []string{"logs/bind/site/srv/logs"}) {
		t.Fatalf("%+v, %v", r, err)
	}
	if want := []string{"start", "begin " + ImageKey(imgC), "end " + ImageKey(imgC), "finish", "manifest", "stop"}; !slices.Equal(d.events, want) {
		t.Fatalf("got %q", d.events)
	}
}

func TestStreamRefusesBeforeStart(t *testing.T) {
	ended, cancel := context.WithCancel(context.Background())
	cancel()
	cases := map[string]struct {
		ctx     context.Context
		edit    func(f *fixture)
		deny    bool
		remote  func(f *fixture) Remote
		recheck func(Plan) error
		want    string
	}{
		"no consent":     {deny: true, recheck: accept, want: "allow it explicitly"},
		"no recheck":     {want: "check the plan again"},
		"no service":     {recheck: accept, remote: func(*fixture) Remote { return nil }, want: "no Hive service"},
		"problems":       {recheck: accept, edit: func(f *fixture) { f.plan.Problems = []string{"x"} }, want: "problem"},
		"image unknown":  {recheck: accept, edit: func(f *fixture) { f.plan.Apps[0].ImageID = "" }, want: "image"},
		"folder missing": {recheck: accept, edit: func(f *fixture) { os.RemoveAll(f.vault) }, want: "shared folder notes/shared/vault"},
		"cancelled":      {recheck: accept, ctx: ended, want: context.Canceled.Error()},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if c.edit != nil {
				c.edit(f)
			}
			var remote Remote = f
			if c.remote != nil {
				remote = c.remote(f)
			}
			ctx := c.ctx
			if ctx == nil {
				ctx = context.Background()
			}
			d := newFakeTarget(t)
			r, err := prepareStreamTo(ctx, f.plan, d, !c.deny, remote, c.recheck)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if f.captures != 0 || !slices.Equal(d.events, []string{"stop"}) || r.Timings == nil || r.Timings.Zones == nil {
				t.Fatalf("%d captures, events %q, timings %+v", f.captures, d.events, r.Timings)
			}
		})
	}
	f := newFixture(t)
	if r, err := prepareStreamTo(context.Background(), f.plan, nil, true, f, accept); err == nil || r.Timings == nil || f.captures != 0 {
		t.Fatalf("no target: %+v, %v", r, err)
	}
}

// Whatever the service makes of it, the receiver's failure is the reason.
func TestStreamTargetFailures(t *testing.T) {
	type failure struct{ code, phase, zone, artifact string }
	cases := map[string]failure{
		"start":                     {"write_failed", "plan", "", ""},
		"begin " + ImageKey(imgA):   {"write_failed", "images", "", ImageKey(imgA)},
		"write notes/volume/editor": {"write_failed", "files", "notes", "notes/volume/editor"},
		"checkpoint notes":          {"checkpoint_failed", "before_stop", "notes", ""},
		"write notes/shared/vault":  {"write_failed", "copy", "notes", "notes/shared/vault"},
		"end notes/shared/vault":    {"write_failed", "copy", "notes", "notes/shared/vault"},
		"checkpoint tunes":          {"checkpoint_failed", "before_stop", "tunes", ""},
		"write tunes/volume/pg":     {"write_failed", "copy", "tunes", "tunes/volume/pg"},
		"finish":                    {"write_failed", "verify", "", ""},
		"manifest":                  {"publish_failed", "publish", "", ""},
	}
	service := &Failure{Code: "copy_failed", Phase: "copy", Zone: "elsewhere", Cause: errors.New("the client refused an artifact")}
	relays := map[string]func(error) error{
		"echoed":         nil,
		"only a refusal": func(error) error { return service },
		"service first":  func(err error) error { return errors.Join(service, err) },
		"owner first":    func(err error) error { return errors.Join(err, service) },
		"ignored":        func(error) error { return nil },
	}
	broken := errors.New("broken pipe")
	capped := &Failure{Code: "buffer_wait_exceeded", Phase: "copy", Zone: "here", Cause: broken}
	for at, want := range cases {
		for relayed, relay := range relays {
			for _, masked := range []bool{false, true} {
				for _, reason := range []error{broken, capped, fmt.Errorf("wrapped: %w", capped)} {
					t.Run(fmt.Sprintf("%s, %s, masked %t, %v", at, relayed, masked, reason), func(t *testing.T) {
						f := newFixture(t)
						f.streams(func(id string, p producer) producer {
							if !masked || p == nil || at != "write "+id {
								return p
							}
							// It goes on after a failed write, and tells nobody.
							return func(w io.Writer) error {
								p(w)
								w.Write([]byte("more"))
								return nil
							}
						}, relay)
						if masked && at == "write notes/shared/vault" {
							old := exportFolder
							t.Cleanup(func() { exportFolder = old })
							exportFolder = func(ctx context.Context, dir string, w io.Writer) error {
								old(ctx, dir, w)
								return nil
							}
						}
						d := newFakeTarget(t)
						d.fail = func(event string) error {
							if event == at {
								return reason
							}
							return nil
						}
						_, err := streamTo(t, context.Background(), f, d, accept)
						if reason == broken {
							wantFailure(t, err, want.code, want.phase, want.zone, want.artifact)
						} else if failureOf(t, err) != capped {
							t.Fatalf("got %+v, not the target's own failure", failureOf(t, err))
						}
						if !errors.Is(err, broken) {
							t.Fatalf("the cause was lost: %v", err)
						}
						if at != "manifest" && d.did("manifest") || at != "manifest" && at != "finish" && d.did("finish") {
							t.Fatalf("went on: %q", d.events)
						}
					})
				}
			}
		}
	}
}

// The receiver stalls in the middle of a large folder that this owner
// copies itself.
func TestStreamStallsInAnOwnerFolder(t *testing.T) {
	f := newFixture(t)
	writeTree(t, f.vault, map[string]string{"big.bin": strings.Repeat("0123456789abcdef", 1<<16)})
	f.streams(nil, nil)
	inner := f.capture
	f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		report, err := inner(ctx, req, sink)
		report.Timings = &Timings{Zones: []ZoneTiming{{Zone: "notes", Restart: "confirmed"}}}
		return report, err
	}
	d := newFakeTarget(t)
	capped := &Failure{Code: "buffer_wait_exceeded", Phase: "copy", Zone: "notes", Artifact: "notes/shared/vault"}
	d.fail = func(event string) error {
		if len(d.sent["notes/shared/vault"]) >= 200<<10 {
			return capped
		}
		return nil
	}
	r, err := streamTo(t, context.Background(), f, d, accept)
	if failureOf(t, err) != capped || d.did("end notes/shared/vault") || d.did("checkpoint tunes") {
		t.Fatalf("got %v, events %q", err, d.events)
	}
	if n := int64(len(d.sent["notes/shared/vault"])); len(r.Timings.Zones) != 1 || r.Timings.Zones[0].CopyBytes != n {
		t.Fatalf("%d bytes were sent: %+v", n, r.Timings)
	}
}

func TestStreamRestartFailureComesFirst(t *testing.T) {
	capped := &Failure{Code: "buffer_wait_exceeded", Phase: "copy", Zone: "tunes"}
	for _, code := range []string{"restart_failed", "restart_pending"} {
		restart := &Failure{Code: code, Phase: "restart", Zone: "tunes", App: "db", Cause: errors.New("db did not come up")}
		for name, relay := range map[string]func(error) error{
			"alone":         func(error) error { return restart },
			"owner first":   func(err error) error { return errors.Join(fmt.Errorf("x: %w", err), fmt.Errorf("y: %w", restart)) },
			"service first": func(err error) error { return errors.Join(restart, err) },
		} {
			t.Run(code+" "+name, func(t *testing.T) {
				f := newFixture(t)
				f.streams(nil, relay)
				d := newFakeTarget(t)
				d.fail = func(event string) error {
					if event == "write tunes/volume/pg" {
						return capped
					}
					return nil
				}
				_, err := streamTo(t, context.Background(), f, d, accept)
				wantFailure(t, err, code, "restart", "tunes", "")
				if !errors.Is(err, capped) || !errors.Is(err, restart) || failureOf(t, err).App != "db" {
					t.Fatalf("a cause was lost: %v", err)
				}
			})
		}
	}
}

func TestStreamRefusesWrongArchives(t *testing.T) {
	lost := errors.New("the connection was lost")
	// whole has p write into memory first, so that a test can change it.
	whole := func(edit func(data []byte, w io.Writer) error) func(producer) producer {
		return func(p producer) producer {
			return func(w io.Writer) error {
				var data bytes.Buffer
				if err := p(&data); err != nil {
					return err
				}
				return edit(data.Bytes(), w)
			}
		}
	}
	put := func(w io.Writer, data []byte) error { _, err := w.Write(data); return err }
	junk := bytes.Repeat([]byte("not an archive. "), 1<<16)
	cases := map[string]struct {
		id     string
		change func(producer) producer
		phase  string // of a verify_failed; empty for the producer's own error
		want   string
	}{
		"empty": {"notes/volume/editor", whole(func([]byte, io.Writer) error { return nil }), "files", "empty"},
		"empty writes": {"tunes/volume/pg", whole(func(_ []byte, w io.Writer) error {
			return put(w, nil)
		}), "copy", "empty"},
		"junk":      {"tunes/volume/pg", whole(func(_ []byte, w io.Writer) error { return put(w, []byte("junk")) }), "verify", "is not valid"},
		"much junk": {"tunes/volume/pg", whole(func(_ []byte, w io.Writer) error { return put(w, junk) }), "verify", "is not valid"},
		"junk from a producer that hides its failure": {"tunes/volume/pg", whole(func(_ []byte, w io.Writer) error {
			for chunk := range slices.Chunk(junk, 512) {
				w.Write(chunk)
			}
			return nil
		}), "verify", "is not valid"},
		"cut short": {"tunes/volume/pg", whole(func(data []byte, w io.Writer) error { return put(w, data[:len(data)-512]) }), "verify", "cut short"},
		"data after the end": {"tunes/volume/pg", whole(func(data []byte, w io.Writer) error {
			return errors.Join(put(w, data), put(w, []byte("x")))
		}), "verify", "is not valid"},
		"changed file": {"tunes/volume/pg", whole(func(data []byte, w io.Writer) error {
			return put(w, bytes.Replace(data, []byte("xxxx"), []byte("xxyx"), 1))
		}), "verify", "is not valid"},
		"image of another id": {ImageKey(imgB), func(producer) producer { return image(imgC) }, "verify", "is not valid"},
		"producer fails after the last byte": {"tunes/volume/pg", whole(func(data []byte, w io.Writer) error {
			return errors.Join(put(w, data), lost)
		}), "", lost.Error()},
		"producer fails at once": {"notes/volume/editor", func(producer) producer { return func(io.Writer) error { return lost } }, "", lost.Error()},
	}
	for name, c := range cases {
		for _, ignored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ignored %t", name, ignored), func(t *testing.T) {
				f := newFixture(t)
				var relay func(error) error
				if ignored {
					relay = func(error) error { return nil }
				}
				f.streams(func(id string, p producer) producer {
					if id == c.id {
						return c.change(p)
					}
					return p
				}, relay)
				d := newFakeTarget(t)
				_, err := streamTo(t, context.Background(), f, d, accept)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("got %v, want %q", err, c.want)
				}
				if c.phase != "" {
					zone, _, _ := strings.Cut(c.id, "/")
					if zone == "image" {
						zone = ""
					}
					wantFailure(t, err, "verify_failed", c.phase, zone, c.id)
				} else if _, ok := errors.AsType[*Failure](err); ok || !errors.Is(err, lost) {
					t.Fatalf("got %v", err)
				}
				// Nothing follows the archive that failed.
				if want := []string{"begin " + c.id, "stop"}; !slices.Equal(d.events[len(d.events)-2:], want) {
					t.Fatalf("got %q", d.events)
				}
				if len(d.sent[c.id]) >= len(junk) {
					t.Fatal("all the junk was sent")
				}
			})
		}
	}
}

func TestStreamShortWrite(t *testing.T) {
	f := newFixture(t)
	f.streams(nil, nil)
	d := newFakeTarget(t)
	d.short = true
	_, err := streamTo(t, context.Background(), f, d, accept)
	wantFailure(t, err, "write_failed", "images", "", ImageKey(imgA))
	if !errors.Is(err, io.ErrShortWrite) {
		t.Fatal(err)
	}
}

func TestStreamOwnerFolderUnreadable(t *testing.T) {
	f := newFixture(t)
	f.streams(nil, nil)
	old := exportFolder
	t.Cleanup(func() { exportFolder = old })
	exportFolder = func(_ context.Context, _ string, w io.Writer) error {
		w.Write([]byte("some"))
		return syscall.EACCES
	}
	d := newFakeTarget(t)
	_, err := streamTo(t, context.Background(), f, d, accept)
	wantFailure(t, err, "read_failed", "copy", "notes", "notes/shared/vault")
	if !errors.Is(err, syscall.EACCES) || d.did("end notes/shared/vault") || d.did("checkpoint tunes") {
		t.Fatalf("got %v, events %q", err, d.events)
	}
}

// What the plan does not have never reaches the receiver.
func TestStreamRefusesUnplannedArtifacts(t *testing.T) {
	other := ImageKey(strings.Repeat("99", 32))
	first := ImageKey(imgA)
	cases := map[string]struct {
		send func(sink Sink) error
		want string
		sent []string
	}{
		"image":           {func(sink Sink) error { return sink(other, image(imgA)) }, "not an artifact of this plan", nil},
		"external store":  {func(sink Sink) error { return sink("tunes/shared/music", nil) }, "not an artifact of this plan", nil},
		"disposable":      {func(sink Sink) error { return sink("tunes/volume/sock", image(imgA)) }, "not an artifact of this plan", nil},
		"owner's folder":  {func(sink Sink) error { return sink("notes/shared/vault", image(imgA)) }, "copied by its owner", nil},
		"volume, no data": {func(sink Sink) error { return sink("tunes/volume/pg", nil) }, "has no data", nil},
		"twice": {func(sink Sink) error {
			return errors.Join(sink(first, image(imgA)), sink(first, image(imgA)))
		}, "already sent", []string{"begin " + first, "end " + first}},
		"one inside another": {func(sink Sink) error {
			return sink(first, func(io.Writer) error { return sink(ImageKey(imgB), image(imgB)) })
		}, "still being written", []string{"begin " + first}},
	}
	for name, c := range cases {
		for _, ignored := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, ignored %t", name, ignored), func(t *testing.T) {
				f := newFixture(t)
				f.capture = func(_ context.Context, _ CaptureRequest, sink Sink) (CaptureReport, error) {
					err := c.send(sink)
					if ignored {
						// Not even a planned one is sent after that.
						if sink(ImageKey(imgC), image(imgC)) == nil {
							t.Error("the stream went on")
						}
						err = nil
					}
					return CaptureReport{Releases: []recovery.Record{f.release}, Restarted: f.restarted}, err
				}
				d := newFakeTarget(t)
				_, err := streamTo(t, context.Background(), f, d, accept)
				if err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("got %v, want %q", err, c.want)
				}
				if want := slices.Concat([]string{"start"}, c.sent, []string{"stop"}); !slices.Equal(d.events, want) {
					t.Fatalf("got %q, want %q", d.events, want)
				}
			})
		}
	}
}

func TestStreamChecksTheSetBeforeFinish(t *testing.T) {
	cases := map[string]struct {
		edit func(report *CaptureReport)
		skip bool
		want string
	}{
		"missing artifact": {func(*CaptureReport) {}, true, "did not send tunes/volume/pg"},
		"missing release":  {func(r *CaptureReport) { r.Releases = nil }, false, "has no release record"},
		"another rollback image": {func(r *CaptureReport) {
			r.Releases[0].Previous, r.Releases[0].PreviousDigest = imgC, "sha256:"+strings.Repeat("07", 32)
		}, false, "different rollback image"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.streams(nil, nil)
			inner := f.capture
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				report, err := inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if c.skip && id == "tunes/volume/pg" {
						return nil
					}
					return sink(id, p)
				})
				c.edit(&report)
				return report, err
			}
			d := newFakeTarget(t)
			_, err := streamTo(t, context.Background(), f, d, accept)
			if err == nil || !strings.Contains(err.Error(), c.want) || failureOf(t, err).Code != "verify_failed" {
				t.Fatalf("got %v, want %q", err, c.want)
			}
			if d.did("finish") || d.did("manifest") {
				t.Fatalf("went on: %q", d.events)
			}
		})
	}
}

func TestStreamRechecksBeforeTheManifest(t *testing.T) {
	changed := errors.New("the config changed")
	for name, c := range map[string]struct {
		edit    func(f *fixture)
		recheck error
	}{
		"recheck":              {func(*fixture) {}, changed},
		"restart not reported": {func(f *fixture) { f.restarted = nil }, nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c.edit(f)
			f.streams(nil, nil)
			d := newFakeTarget(t)
			_, err := streamTo(t, context.Background(), f, d, func(Plan) error { return c.recheck })
			wantFailure(t, err, "plan_changed", "recheck", "", "")
			if c.recheck != nil && !errors.Is(err, c.recheck) || !d.did("finish") || d.did("manifest") {
				t.Fatalf("got %v, events %q", err, d.events)
			}
		})
	}
}

func TestStreamInterruptionHasNoCode(t *testing.T) {
	for _, at := range []string{"images", "files", "copy", "verify", "recheck"} {
		for _, masked := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, masked %t", at, masked), func(t *testing.T) {
				f := newFixture(t)
				f.streams(func(_ string, p producer) producer {
					if !masked || p == nil {
						return p
					}
					return func(w io.Writer) error { p(w); return nil }
				}, nil)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				ctx = WithProgress(ctx, func(phase, id string) {
					if phase == at {
						cancel()
					}
				})
				d := newFakeTarget(t)
				_, err := streamTo(t, ctx, f, d, func(Plan) error { return ctx.Err() })
				if f, ok := errors.AsType[*Failure](err); ok || !errors.Is(err, context.Canceled) {
					t.Fatalf("got %+v, %v", f, err)
				}
				if d.did("manifest") {
					t.Fatalf("went on: %q", d.events)
				}
			})
		}
	}
}

func TestStreamProducerPanic(t *testing.T) {
	f := newFixture(t)
	f.streams(func(id string, p producer) producer {
		if id != "tunes/volume/pg" {
			return p
		}
		return func(w io.Writer) error {
			w.Write([]byte("some"))
			panic("a bug")
		}
	}, nil)
	d := newFakeTarget(t)
	before := runtime.NumGoroutine()
	func() {
		defer func() {
			if recover() == nil {
				t.Error("no panic")
			}
		}()
		prepareStreamTo(context.Background(), f.plan, d, true, f, accept)
	}()
	settled(t, before)
	if want := []string{"begin tunes/volume/pg", "stop"}; !slices.Equal(d.events[len(d.events)-2:], want) {
		t.Fatalf("got %q", d.events)
	}
}
