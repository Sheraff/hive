package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func failureOf(t *testing.T, err error) *Failure {
	t.Helper()
	f, ok := errors.AsType[*Failure](err)
	if !ok {
		t.Fatalf("no structured failure in %v", err)
	}
	return f
}

func wantFailure(t *testing.T, err error, code, phase, zone, artifact string) {
	t.Helper()
	f := failureOf(t, err)
	if f.Code != code || f.Phase != phase || f.Zone != zone || f.Artifact != artifact {
		t.Fatalf("got %+v, want %s in %s, zone %q, artifact %q", *f, code, phase, zone, artifact)
	}
}

// reporting is an honest capture that ends with these timings and error.
func (f *fixture) reporting(timings *Timings, end error) {
	inner := f.honest(nil)
	f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
		report, err := inner(ctx, req, sink)
		report.Timings = timings
		return report, errors.Join(err, end)
	}
}

// fullDisk makes the writes of one artifact fail as on a full disk.
func fullDisk(t *testing.T, id string) {
	t.Helper()
	old := createArtifact
	t.Cleanup(func() { createArtifact = old })
	createArtifact = func(root *os.Root, name string) (*os.File, error) {
		if name == artifactPath(id) {
			return os.OpenFile("/dev/full", os.O_WRONLY, 0)
		}
		return old(root, name)
	}
}

func TestTimingsOfASuccess(t *testing.T) {
	f := newFixture(t)
	zones := []ZoneTiming{{Zone: "notes", Apps: []string{"editor"}, Stop: "confirmed", Restart: "confirmed", StopMS: 5}}
	disk := []DiskImage{{ImageID: f.plan.Apps[0].ImageID, Reason: "memory"}}
	f.reporting(&Timings{TotalMS: 1 << 40, PlanMS: 1 << 40, VerifyMS: 1 << 40, RecheckMS: 1 << 40,
		ImagesMS: 1, ImageBytes: 2, DiskImages: disk, FilesMS: 3, FileBytes: 4, EstimatedBytes: 1000, Zones: zones}, nil)
	old := verifyImage
	verifyImage = func(ctx context.Context, r io.Reader, id string) error {
		time.Sleep(5 * time.Millisecond)
		return old(ctx, r, id)
	}
	r, err := Prepare(context.Background(), f.plan, privateDir(t), true, f, func(Plan) error {
		time.Sleep(15 * time.Millisecond)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	need, err := folderNeed(context.Background(), f.vault)
	if err != nil {
		t.Fatal(err)
	}
	got := *r.Timings
	var vaultBytes int64
	for _, a := range r.Artifacts {
		if a.ID == "notes/shared/vault" {
			vaultBytes = a.Size
		}
	}
	if got.ImagesMS != 1 || got.ImageBytes != 2 || !slices.Equal(got.DiskImages, disk) || got.FilesMS != 3 || got.FileBytes != 4 || got.EstimatedBytes != need+1000 ||
		len(got.Zones) != 1 || got.Zones[0].Zone != "notes" || vaultBytes == 0 || got.Zones[0].CopyBytes != vaultBytes {
		t.Fatalf("%+v", got)
	}
	// Four images at 5 ms each. The owner's own times are never the service's.
	if got.VerifyMS < 20 || got.RecheckMS < 15 || got.TotalMS < got.VerifyMS+got.RecheckMS || got.TotalMS >= 1<<40 || got.PlanMS != 0 {
		t.Fatalf("%+v", got)
	}
	manifest, _ := os.ReadFile(filepath.Join(r.Directory, ManifestName))
	if strings.Contains(string(manifest), `"timings"`) || strings.Contains(string(manifest), "verifyMs") || strings.Contains(string(manifest), "diskImages") {
		t.Fatal("timings were saved in the generation")
	}
}

func TestTimingsKeepUnknownStopsApart(t *testing.T) {
	stopped := []ZoneTiming{{Zone: "tunes", Stop: "confirmed", Restart: "failed"}}
	lost := errors.New("connection lost")
	cases := map[string]struct {
		setup func(f *fixture)
		zones string
	}{
		"refused before the capture":  {func(f *fixture) { f.plan.Problems = []string{"x"} }, `[]`},
		"folder missing":              {func(f *fixture) { os.RemoveAll(f.vault) }, `[]`},
		"connection lost":             {func(f *fixture) { f.reporting(nil, lost) }, `null`},
		"no account with a success":   {func(f *fixture) { f.reporting(nil, nil); f.restarted = nil }, `null`},
		"service does not know":       {func(f *fixture) { f.reporting(&Timings{}, lost) }, `null`},
		"service stopped nothing":     {func(f *fixture) { f.reporting(&Timings{Zones: []ZoneTiming{}}, lost) }, `[]`},
		"service failed after a stop": {func(f *fixture) { f.reporting(&Timings{Zones: stopped}, lost) }, `[{"zone":"tunes"`},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			c.setup(f)
			r, err := Prepare(context.Background(), f.plan, privateDir(t), true, f, func(Plan) error { return nil })
			if err == nil || r.Directory != "" || r.Timings == nil {
				t.Fatalf("got %+v, %v", r, err)
			}
			zones, _ := json.Marshal(r.Timings.Zones)
			if !strings.HasPrefix(string(zones), c.zones) {
				t.Fatalf("zones %s, want %s", zones, c.zones)
			}
		})
	}
}

func TestTimingsEstimateDoesNotOverflow(t *testing.T) {
	for service, want := range map[int64]int64{math.MaxInt64: math.MaxInt64, -5: 10, 5: 15} {
		got := Timings{EstimatedBytes: 10}
		got.addCapture(&Timings{EstimatedBytes: service})
		if got.EstimatedBytes != want {
			t.Errorf("10 and %d make %d, want %d", service, got.EstimatedBytes, want)
		}
	}
}

func TestPrepareOnAFullDisk(t *testing.T) {
	for id, want := range map[string][2]string{
		ImageKey(imgB):        {phaseImages, ""},
		"notes/volume/editor": {phaseFiles, "notes"},
		"notes/shared/vault":  {phaseCopy, "notes"},
		"tunes/volume/pg":     {phaseCopy, "tunes"},
	} {
		for _, kind := range []string{"echoed", "only a refusal", "swallowed"} {
			t.Run(id+" "+kind, func(t *testing.T) {
				f := newFixture(t)
				fullDisk(t, id)
				service := &Failure{Code: "copy_failed", Phase: "copy", Cause: errors.New("the client refused an artifact")}
				inner := f.honest(nil)
				f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
					if kind == "swallowed" {
						return inner(ctx, req, func(id string, p func(io.Writer) error) error {
							if p == nil {
								sink(id, nil)
							} else {
								sink(id, func(w io.Writer) error { p(w); return nil })
							}
							return nil
						})
					}
					report, err := inner(ctx, req, sink)
					if kind == "only a refusal" && err != nil {
						err = service
					}
					return report, err
				}
				root := privateDir(t)
				_, err := Prepare(context.Background(), f.plan, root, true, f, func(Plan) error { return nil })
				wantFailure(t, err, "insufficient_space", want[0], want[1], id)
				if !errors.Is(err, syscall.ENOSPC) || kind == "only a refusal" && !errors.Is(err, service) {
					t.Fatalf("a cause was lost: %v", err)
				}
				nothingPublished(t, root)
			})
		}
	}
}

func TestPrepareFailureCodes(t *testing.T) {
	denied := &fs.PathError{Op: "open", Path: "/secret/folder", Err: syscall.EACCES}
	cases := map[string]struct {
		setup                       func(t *testing.T, f *fixture)
		recheck                     error
		code, phase, zone, artifact string
		is                          error
	}{
		"free space unknown": {setup: func(t *testing.T, f *fixture) {
			previous := fileSystem
			t.Cleanup(func() { fileSystem = previous })
			fileSystem = func(string) (uint64, int64, int64, error) { return 0, 0, 0, denied }
		}, code: CodeObservationFailed, phase: PhasePlan, is: denied},
		"folders too large": {setup: func(t *testing.T, f *fixture) {
			big := filepath.Join(f.vault, "big")
			os.WriteFile(big, nil, 0o600)
			if err := os.Truncate(big, available(f.vault)+1<<40); err != nil {
				t.Skipf("no sparse file here: %v", err)
			}
		}, code: "insufficient_space", phase: PhasePlan},
		"cannot write": {setup: func(t *testing.T, f *fixture) {
			old := createArtifact
			t.Cleanup(func() { createArtifact = old })
			createArtifact = func(*os.Root, string) (*os.File, error) { return nil, denied }
		}, code: "write_failed", phase: phaseImages, artifact: ImageKey(imgA), is: syscall.EACCES},
		"cannot read the shared folder": {setup: func(t *testing.T, f *fixture) {
			old := exportFolder
			t.Cleanup(func() { exportFolder = old })
			exportFolder = func(context.Context, string, io.Writer) error { return denied }
		}, code: "read_failed", phase: phaseCopy, zone: "notes", artifact: "notes/shared/vault", is: syscall.EACCES},
		"damaged volume": {setup: func(t *testing.T, f *fixture) {
			inner := f.honest(nil)
			f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
				return inner(ctx, req, func(id string, p func(io.Writer) error) error {
					if id == "tunes/volume/pg" {
						p = func(w io.Writer) error { _, err := w.Write([]byte("junk")); return err }
					}
					return sink(id, p)
				})
			}
		}, code: "verify_failed", phase: phaseVerify, zone: "tunes", artifact: "tunes/volume/pg"},
		"recheck":             {recheck: denied, code: "plan_changed", phase: phaseRecheck, is: denied},
		"recheck with a code": {recheck: fmt.Errorf("x: %w", &Failure{Code: "observation_failed", Phase: "recheck"}), code: "observation_failed", phase: "recheck"},
		"code of the service": {setup: func(_ *testing.T, f *fixture) {
			f.reporting(nil, &Failure{Code: "capture_busy", Phase: "capture", App: "db"})
		}, code: "capture_busy", phase: "capture"},
		"restart not reported": {setup: func(_ *testing.T, f *fixture) { f.restarted = nil }, code: "plan_changed", phase: phaseRecheck},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			if c.setup != nil {
				c.setup(t, f)
			}
			root := privateDir(t)
			r, err := Prepare(context.Background(), f.plan, root, true, f, func(Plan) error { return c.recheck })
			wantFailure(t, err, c.code, c.phase, c.zone, c.artifact)
			if c.is != nil && !errors.Is(err, c.is) {
				t.Fatalf("the cause was lost: %v", err)
			}
			if r.Timings == nil {
				t.Fatal("no timings")
			}
			nothingPublished(t, root)
		})
	}
}

// An app that may be down matters more than why the copy failed.
func TestRestartFailureComesFirst(t *testing.T) {
	for _, code := range []string{"restart_failed", "restart_pending"} {
		f := newFixture(t)
		fullDisk(t, "tunes/volume/pg")
		restart := &Failure{Code: code, Phase: "restart", Zone: "tunes", App: "db", Cause: errors.New("db did not come up")}
		inner := f.honest(nil)
		f.capture = func(ctx context.Context, req CaptureRequest, sink Sink) (CaptureReport, error) {
			report, err := inner(ctx, req, sink)
			report.Timings = &Timings{Zones: []ZoneTiming{{Zone: "tunes", Restart: "failed"}}}
			// As the client joins them: this owner's error, then the service's.
			return report, errors.Join(fmt.Errorf("x: %w", err), fmt.Errorf("y: %w", restart))
		}
		r, err := Prepare(context.Background(), f.plan, privateDir(t), true, f, func(Plan) error { return nil })
		got := failureOf(t, err)
		if got.Code != code || got.Zone != "tunes" || got.App != "db" || got.Phase != "restart" {
			t.Fatalf("%+v", got)
		}
		if !errors.Is(err, syscall.ENOSPC) || !errors.Is(err, restart) || !strings.Contains(err.Error(), "db did not come up") {
			t.Fatalf("a cause was lost: %v", err)
		}
		if restart.Cause.Error() != "db did not come up" || len(r.Timings.Zones) != 1 {
			t.Fatalf("changed the service's failure, or lost its zones: %v, %+v", restart.Cause, r.Timings)
		}
	}
}

func TestInterruptionHasNoCode(t *testing.T) {
	for _, at := range []string{"copy", "verify", "recheck"} {
		f := newFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		ctx = WithProgress(ctx, func(phase, id string) {
			if phase == at {
				cancel()
			}
		})
		root := privateDir(t)
		_, err := Prepare(ctx, f.plan, root, true, f, func(Plan) error { return ctx.Err() })
		if f, ok := errors.AsType[*Failure](err); ok || !errors.Is(err, context.Canceled) {
			t.Errorf("%s: got %+v, %v", at, f, err)
		}
		nothingPublished(t, root)
	}
}

func TestPublishFailureKeepsTheGeneration(t *testing.T) {
	f := newFixture(t)
	old := syncRoot
	t.Cleanup(func() { syncRoot = old })
	// First the sync of the generation fails, then only the one of LATEST.
	for good := range 2 {
		calls := 0
		syncRoot = func(dir string) error {
			if calls++; calls > good {
				return syscall.EIO
			}
			return old(dir)
		}
		r, err := Prepare(context.Background(), f.plan, privateDir(t), true, f, func(Plan) error { return nil })
		wantFailure(t, err, "publish_failed", phasePublish, "", "")
		if r.Directory == "" || r.Timings == nil || !errors.Is(err, syscall.EIO) {
			t.Fatalf("got %+v, %v", r, err)
		}
		if _, err := Verify(context.Background(), r.Directory); err != nil {
			t.Fatal(err)
		}
	}
}

func TestProgress(t *testing.T) {
	f := newFixture(t)
	f.capture = f.honest(nil)
	var got []string
	ctx := WithProgress(context.Background(), func(phase, id string) { got = append(got, phase+" "+id) })
	if _, err := Prepare(ctx, f.plan, privateDir(t), true, f, func(Plan) error { return nil }); err != nil {
		t.Fatal(err)
	}
	want := []string{"capture "}
	for _, id := range []string{imgA, imgB, imgC, imgD} {
		want = append(want, "images "+ImageKey(id))
	}
	want = append(want, "copy notes/shared/vault")
	if len(got) < len(want)+2 || !slices.Equal(got[:len(want)], want) {
		t.Fatalf("got %q", got)
	}
	// The fixture sends its two volumes in either order.
	volumes := slices.Sorted(slices.Values(got[len(want) : len(want)+2]))
	if !slices.Equal(volumes, []string{"copy tunes/volume/pg", "files notes/volume/editor"}) {
		t.Fatalf("got %q", volumes)
	}
	tail := []string{"verify "}
	for _, id := range []string{ImageKey(imgA), ImageKey(imgB), ImageKey(imgC), ImageKey(imgD), "notes/shared/vault", "notes/volume/editor", "tunes/volume/pg"} {
		tail = append(tail, "verify "+id)
	}
	tail = append(tail, "recheck ", "publish ")
	if !slices.Equal(got[len(want)+2:], tail) {
		t.Fatalf("got %q, want %q", got[len(want)+2:], tail)
	}
	if ctx := context.Background(); WithProgress(ctx, nil) != ctx {
		t.Fatal("no callback changed the context")
	}
}
