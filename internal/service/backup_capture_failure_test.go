package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"math"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/look"
)

func wantFailure(t *testing.T, err error, code, phase, zone, app string) {
	t.Helper()
	f, ok := errors.AsType[*backup.Failure](err)
	if !ok || f.Code != code || f.Phase != phase || f.Zone != zone || f.App != app {
		t.Fatalf("got %+v (%v), want %s in %s of %s/%s", f, err, code, phase, zone, app)
	}
}

// interruptions is what a report says of each zone it stopped.
func interruptions(t *testing.T, r backup.CaptureReport) string {
	t.Helper()
	if r.Timings == nil {
		t.Fatal("no timings")
	}
	var out []string
	for _, z := range r.Timings.Zones {
		out = append(out, z.Zone+"("+strings.Join(z.Apps, ",")+") "+z.Stop+"/"+z.Restart)
	}
	return strings.Join(out, "; ")
}

func appIn(z *look.Zone, name string) *look.App {
	return &z.Apps[slices.IndexFunc(z.Apps, func(a look.App) bool { return a.Name == name })]
}

// Every cold zone is checked before the first export, the last one and the
// peers of its stores' apps included.
func TestPreflightRefusesBeforeAnyExport(t *testing.T) {
	for name, tc := range map[string]struct {
		looked          func(z *look.Zone)
		code, app, want string
		looks           int
	}{
		"unhealthy":       {func(z *look.Zone) { appIn(z, "sync").Health = "unhealthy" }, "app_unhealthy", "sync", "sync fails its health check", 1},
		"health starting": {func(z *look.Zone) { appIn(z, "sync").Health = "starting" }, "app_starting", "sync", "sync is still starting", 1},
		"unit starting":   {func(z *look.Zone) { appIn(z, "sync").State = look.Starting }, "app_starting", "sync", "sync is still starting", 1},
		"stopped": {func(z *look.Zone) {
			a := appIn(z, "sync")
			a.State, a.Container = look.Stopped, nil
		}, "app_not_running", "sync", "sync is stopped", 1},
		"other image":              {func(z *look.Zone) { appIn(z, "sync").Container.ImageID = clockImage }, "image_changed", "sync", "planned image", 1},
		"other container":          {func(z *look.Zone) { appIn(z, "sync").Container.ID = hexID(99) }, "container_changed", "sync", "planned container", 1},
		"same container restarted": {func(z *look.Zone) { appIn(z, "sync").Container.StartedAt++ }, "container_changed", "sync", "sync restarted since it was planned", 1},
		"stray":                    {func(z *look.Zone) { z.Strays = []string{"intruder"} }, "unexpected_container", "", "not in the configuration (intruder)", 1},
		"missing app":              {func(z *look.Zone) { z.Apps = z.Apps[:1] }, "plan_changed", "sync", "sync is missing from its status", 1},
		"unknown":                  {func(z *look.Zone) { appIn(z, "sync").State = look.Unknown }, "observation_failed", "sync", "sync cannot be confirmed running and ready", observeTries},
		"no container ID":          {func(z *look.Zone) { appIn(z, "sync").Container.ID = "" }, "observation_failed", "sync", "cannot be confirmed", observeTries},
		// The definite problem wins, and is not looked at again.
		"unknown and unhealthy": {func(z *look.Zone) {
			appIn(z, "ledger").State = look.Unknown
			appIn(z, "sync").Health = "unhealthy"
		}, "app_unhealthy", "sync", "sync fails its health check", 1},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCaptureWorld(t)
			w.looked = func(zone string, _ int, z *look.Zone) error {
				if zone == "notes" {
					tc.looked(z)
				}
				return nil
			}
			report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
			wantFailure(t, err, tc.code, "preflight", "notes", tc.app)
			if !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "Nothing was copied or stopped") {
				t.Fatal(err)
			}
			if len(w.logged()) != 0 || interruptions(t, report) != "" || len(report.Restarted) != 0 {
				t.Fatal(w.logged(), report)
			}
			if w.looks["notes"] != tc.looks {
				t.Fatalf("%d looks, want %d", w.looks["notes"], tc.looks)
			}
		})
	}
}

func TestPreflightChecksTheImagesUnitsStartFrom(t *testing.T) {
	w := newCaptureWorld(t)
	w.movedTag = true
	_, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
	wantFailure(t, err, "image_unresolved", "preflight", "books", "")
	if len(w.logged()) != 0 {
		t.Fatal(w.logged())
	}
	// And again right before the stop.
	w = newCaptureWorld(t)
	w.afterImage = func(string) { w.movedTag = true }
	report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
	wantFailure(t, err, "image_unresolved", "before_stop", "books", "")
	if indexOf(w.logged(), "stop") >= 0 || interruptions(t, report) != "" {
		t.Fatal(w.logged(), report)
	}
}

func TestTransientReadsAreRepeatedBriefly(t *testing.T) {
	secret := errors.New("podman: /home/secret: timed out")
	// One read fails at the preflight, before the stop, after it, after
	// the copy and after the start.
	for nth, stage := range []string{"preflight", "before the stop", "after the stop", "after the copy", "after the start"} {
		t.Run(stage, func(t *testing.T) {
			w := newCaptureWorld(t)
			w.looked = func(zone string, n int, _ *look.Zone) error {
				if zone == "books" && n == nth+1 {
					return secret
				}
				return nil
			}
			report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
			if err != nil {
				t.Fatal(err)
			}
			if got := interruptions(t, report); got != "books(indexer,shelf) confirmed/confirmed; notes(ledger,sync) confirmed/confirmed" {
				t.Fatal(got)
			}
		})
	}
	t.Run("persistent", func(t *testing.T) {
		w := newCaptureWorld(t)
		w.looked = func(string, int, *look.Zone) error { return secret }
		_, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
		wantFailure(t, err, "observation_failed", "preflight", "books", "")
		if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "changed") || w.looks["books"] != observeTries || len(w.logged()) != 0 {
			t.Fatal(err, w.looks, w.logged())
		}
	})
	t.Run("the client leaves meanwhile", func(t *testing.T) {
		w := newCaptureWorld(t)
		ctx, cancel := context.WithCancel(t.Context())
		w.looked = func(string, int, *look.Zone) error { cancel(); return secret }
		c := testCapturer(w, io.Discard)
		c.limits.step = time.Hour
		_, err := c.run(ctx, w.request(true), newCaptureClient(w).sink)
		wantFailure(t, err, "canceled", "preflight", "books", "")
		if !errors.Is(err, context.Canceled) || w.looks["books"] != 1 {
			t.Fatal(err, w.looks)
		}
	})
}

func TestAStopThatCannotBeObservedIsUnconfirmed(t *testing.T) {
	w := newCaptureWorld(t)
	w.looked = func(zone string, n int, _ *look.Zone) error {
		if zone == "books" && n > 2 && n <= 2+observeTries {
			return errors.New("no answer")
		}
		return nil
	}
	report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
	wantFailure(t, err, "observation_failed", "stop", "books", "")
	if got := interruptions(t, report); got != "books(indexer,shelf) unconfirmed/confirmed" || len(report.Restarted) != 2 {
		t.Fatal(got, report.Restarted)
	}
	if indexOf(w.logged(), "save volume books/settings") >= 0 {
		t.Fatal(w.logged())
	}
	checkRestarted(t, w)
}

func TestARefusedStopReportsOnlyWhatRestarted(t *testing.T) {
	w := newCaptureWorld(t)
	w.zones["books"].apps["indexer"].refuseStop = true
	report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
	wantFailure(t, err, "stop_failed", "stop", "books", "")
	if got := interruptions(t, report); got != "books(indexer,shelf) unconfirmed/confirmed" {
		t.Fatal(got)
	}
	// indexer ran all along.
	if len(report.Restarted) != 1 || report.Restarted[0].Name != "shelf" {
		t.Fatal(report.Restarted)
	}
}

func TestAnUncleanStopIsStillAnInterruption(t *testing.T) {
	w := newCaptureWorld(t)
	a := w.zones["books"].apps["shelf"]
	a.stopResult, a.stopExit = "signal", 9
	report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
	wantFailure(t, err, "unclean_stop", "stop", "books", "shelf")
	if got := interruptions(t, report); got != "books(indexer,shelf) confirmed/confirmed" {
		t.Fatal(got)
	}
}

func TestReportKeepsTheEarlierZonesWhenALaterOneFails(t *testing.T) {
	t.Run("restart", func(t *testing.T) {
		w := newCaptureWorld(t)
		w.zones["notes"].apps["sync"].failStart = true
		report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
		wantFailure(t, err, "restart_failed", "restart", "notes", "sync")
		if got := interruptions(t, report); got != "books(indexer,shelf) confirmed/confirmed; notes(ledger,sync) confirmed/failed" {
			t.Fatal(got)
		}
		if len(report.Restarted) != 2 || report.Restarted[0].Zone != "books" {
			t.Fatal(report.Restarted)
		}
	})
	t.Run("before its stop", func(t *testing.T) {
		w := newCaptureWorld(t)
		w.afterVolume = func(zone, name string) {
			if name == "settings" {
				w.app("notes", "ledger").health = "unhealthy"
			}
		}
		report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
		wantFailure(t, err, "app_unhealthy", "before_stop", "notes", "ledger")
		if got := interruptions(t, report); got != "books(indexer,shelf) confirmed/confirmed" || indexOf(w.logged(), "stop notes") >= 0 {
			t.Fatal(got, w.logged())
		}
	})
}

// A restart that failed goes before the copy that failed, and tells both.
func TestRestartFailureGoesBeforeTheCaptureFailure(t *testing.T) {
	for state, tc := range map[string]struct {
		change func(w *captureWorld)
		code   string
		prefix string
	}{
		restartFailed:  {func(w *captureWorld) { w.zones["books"].apps["shelf"].failStart = true }, "restart_failed", "RESTART FAILED: "},
		restartPending: {func(w *captureWorld) { w.startDown = true }, "restart_pending", "RESTART PENDING: "},
		restartUnknown: {func(w *captureWorld) {
			w.looked = func(zone string, n int, _ *look.Zone) error {
				if n > 3 {
					return errors.New("podman: secret")
				}
				return nil
			}
		}, "restart_failed", "RESTART FAILED: "},
	} {
		t.Run(state, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				w := newCaptureWorld(t)
				tc.change(w)
				client := newCaptureClient(w)
				broken := errors.New("broken pipe")
				client.take["books/volume/settings"] = func(func(io.Writer) error) error { return broken }
				report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), client.sink)
				f, _ := errors.AsType[*backup.Failure](err)
				restart, ok := errors.AsType[*captureRestartError](err)
				if !ok || restart.State != state || f == nil || f.Code != tc.code || !errors.Is(err, broken) {
					t.Fatalf("%+v", err)
				}
				wantFailure(t, restart.Cause, "archive_failed", "copy", "books", "")
				if text := err.Error(); !strings.HasPrefix(text, tc.prefix) || !strings.Contains(text, "The capture failed too: zone books: the client did not take") || strings.Contains(text, "secret") {
					t.Fatal(text)
				}
				if got := interruptions(t, report); got != "books(indexer,shelf) confirmed/"+state || len(report.Restarted) != 0 {
					t.Fatal(got, report.Restarted)
				}
				if _, found := w.recorded(); found != (state == restartPending) {
					t.Fatal("recorded", found)
				}
			})
		})
	}
}

// A container that Podman restarted under the same ID did not keep running.
func TestRestartNeedsTheSameInstanceTwice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newCaptureWorld(t)
		w.looked = func(zone string, n int, z *look.Zone) error {
			if n > 4 {
				appIn(z, "shelf").Container.StartedAt += int64(n)
			}
			return nil
		}
		_, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
		wantFailure(t, err, "restart_failed", "health", "books", "shelf")
		if !strings.Contains(err.Error(), "shelf did not keep running") {
			t.Fatal(err)
		}
	})
}

// A fallback belongs only to that save, including a previous image kept
// for rollback. The owner's output mode never affects the choice.
type diskSaves struct{ *captureWorld }

func (d diskSaves) saveImage(ctx context.Context, uid int, id string, dst io.Writer) (string, error) {
	_, err := d.captureWorld.saveImage(ctx, uid, id, dst)
	switch id {
	case journalImage:
		return diskScratchFull, err
	case journalBefore:
		return diskScratchMemory, err
	}
	return "", err
}

func TestCaptureReportsWhichImagesUsedDisk(t *testing.T) {
	for _, stream := range []bool{false, true} {
		w := newCaptureWorld(t)
		c := testCapturer(w, io.Discard)
		c.m = diskSaves{w}
		req := w.request(true)
		if stream {
			req.Available, req.Stream = 0, true
			req.Checkpoint = func(string) error { return nil }
		}
		client := newCaptureClient(w)
		report, err := c.run(t.Context(), req, client.sink)
		if err != nil {
			t.Fatal(err)
		}
		want := []backup.DiskImage{{ImageID: journalImage, Reason: "full"}, {ImageID: journalBefore, Reason: "memory"}}
		if !slices.Equal(report.Timings.DiskImages, want) {
			t.Fatalf("stream %v: got %+v, want %+v", stream, report.Timings.DiskImages, want)
		}
		var total int64
		for id, data := range w.images {
			if client.got[backup.ImageKey(id)] != data {
				t.Fatalf("stream %v: wrong archive for %s", stream, id)
			}
			total += int64(len(data))
		}
		if report.Timings.ImageBytes != total {
			t.Fatalf("stream %v: counted %d bytes, want %d", stream, report.Timings.ImageBytes, total)
		}
		checkRestarted(t, w)
	}
}

func TestCaptureReportsItsTimings(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w := newCaptureWorld(t)
		w.afterImage = func(string) { time.Sleep(4 * time.Millisecond) }
		w.afterVolume = func(string, string) { time.Sleep(30 * time.Millisecond) }
		report, err := testCapturer(w, io.Discard).run(t.Context(), w.request(true), newCaptureClient(w).sink)
		if err != nil {
			t.Fatal(err)
		}
		var images int64
		for _, data := range w.images {
			images += int64(len(data))
		}
		got := report.Timings
		if got.ImageBytes != images || got.FileBytes != int64(len("books media")) || got.ImagesMS != int64(4*len(w.images)) || got.FilesMS != 30 || got.EstimatedBytes != images+40+3<<20 {
			t.Fatalf("%+v", got)
		}
		if len(got.Zones) != 2 {
			t.Fatalf("%+v", got.Zones)
		}
		for _, z := range got.Zones {
			// One volume each, and the moment between the two looks after the
			// start. The fakes stop and start at once.
			if z.StopMS != 0 || z.CopyMS != 30 || z.StartMS != 0 || z.HealthMS != 5 {
				t.Fatalf("%+v", z)
			}
		}

		// What ran before a failure is timed too, and the bytes are counted.
		w = newCaptureWorld(t)
		client := newCaptureClient(w)
		client.take["books/volume/media"] = func(func(io.Writer) error) error { return errors.New("gone") }
		report, err = testCapturer(w, io.Discard).run(t.Context(), w.request(true), client.sink)
		wantFailure(t, err, "archive_failed", "files", "", "")
		if f, _ := errors.AsType[*backup.Failure](err); f.Artifact != "books/volume/media" || report.Timings.ImageBytes != images || report.Timings.FileBytes != 0 || interruptions(t, report) != "" {
			t.Fatalf("%+v %+v", f, report.Timings)
		}
	})
}

type sizedImages struct {
	*captureWorld
	size int64
	err  error
}

func (s sizedImages) imageBytes(context.Context, int, string) (int64, error) { return s.size, s.err }

func TestImagesCountInTheEstimate(t *testing.T) {
	for name, tc := range map[string]struct {
		size       int64
		err        error
		code, want string
	}{
		// Five images, the previous release's included.
		"no space":   {1 << 28, nil, "insufficient_space", "the images and volumes may need"},
		"overflow":   {math.MaxInt64 / 4, nil, "capture_refused", "estimates are too large"},
		"unmeasured": {0, errors.New("secret"), "observation_failed", "cannot measure image"},
	} {
		t.Run(name, func(t *testing.T) {
			w := newCaptureWorld(t)
			var logs bytes.Buffer
			c := testCapturer(w, &logs)
			c.m = sizedImages{w, tc.size, tc.err}
			report, err := c.run(t.Context(), w.request(true), newCaptureClient(w).sink)
			wantFailure(t, err, tc.code, "preflight", "", "")
			if !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") || len(w.logged()) != 0 {
				t.Fatal(err, w.logged())
			}
			if name == "no space" && report.Timings.EstimatedBytes < 5<<28 {
				t.Fatal(report.Timings.EstimatedBytes)
			}
		})
	}
}

type flakyPlans struct {
	*captureWorld
	fail map[int]bool
	n    int
}

func (f *flakyPlans) plan(ctx context.Context, scope backup.Scope) (backup.Plan, error) {
	if f.n++; f.fail[f.n] {
		return backup.Plan{}, errors.New("no answer")
	}
	return f.captureWorld.plan(ctx, scope)
}

func TestAPlanThatCannotBeReadIsBuiltAgain(t *testing.T) {
	w := newCaptureWorld(t)
	c := testCapturer(w, io.Discard)
	c.m = &flakyPlans{captureWorld: w, fail: map[int]bool{1: true, 3: true}}
	if _, err := c.run(t.Context(), w.request(true), newCaptureClient(w).sink); err != nil {
		t.Fatal(err)
	}
	w = newCaptureWorld(t)
	c = testCapturer(w, io.Discard)
	c.m = &flakyPlans{captureWorld: w, fail: map[int]bool{2: true, 3: true, 4: true}}
	report, err := c.run(t.Context(), w.request(true), newCaptureClient(w).sink)
	wantFailure(t, err, "observation_failed", "recheck", "", "")
	if len(report.Restarted) != 4 || len(report.Timings.Zones) != 2 {
		t.Fatal(report)
	}
}

// A query failure can also arrive as a plan with a problem. There is
// still only one capture, no matter which of its observations failed.
func TestCapturePlanReportsReadiness(t *testing.T) {
	for _, tc := range []struct {
		name, code, phase    string
		from, through, reads int
	}{
		{"transient at both ends", "observation_failed", "", 1, 1, 4},
		{"unknown before", "observation_failed", "preflight", 1, 3, 3},
		{"unhealthy before", "app_unhealthy", "preflight", 1, 1, 1},
		{"unknown after", "observation_failed", "recheck", 2, 4, 4},
		{"unhealthy after", "app_unhealthy", "recheck", 2, 2, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newCaptureWorld(t)
			req := w.request(true)
			w.planned = func(n int, p *backup.Plan) {
				if n >= tc.from && n <= tc.through || tc.phase == "" && n == 3 {
					p.Problems = []string{"notes/sync is not ready"}
					p.Failure = &backup.Failure{Code: tc.code, Zone: "notes", App: "sync", Phase: "plan", Cause: errors.New(p.Problems[0])}
				}
			}
			report, err := testCapturer(w, io.Discard).run(t.Context(), req, newCaptureClient(w).sink)
			if tc.phase != "" {
				wantFailure(t, err, tc.code, tc.phase, "notes", "sync")
			} else if err != nil {
				t.Fatal(err)
			}
			if w.plans != tc.reads || tc.phase == "preflight" && len(w.logged()) != 0 ||
				tc.phase != "preflight" && len(report.Timings.Zones) != 2 {
				t.Fatalf("read %d times, interruptions %s, actions %v", w.plans, interruptions(t, report), w.logged())
			}
		})
	}
}

func TestOnlyAnInconclusiveReadGetsExtraTime(t *testing.T) {
	w := newCaptureWorld(t)
	c := testCapturer(w, io.Discard)
	calls := 0
	err := c.observe(t.Context(), func(ctx context.Context) error {
		calls++
		if calls == 1 {
			return &backup.Failure{Code: backup.CodeObservationFailed}
		}
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > backup.ObservationRetry {
			t.Fatal("retry has no short deadline")
		}
		return &backup.Failure{Code: "image_changed"}
	})
	if calls != 2 || err == nil || err.Error() != "image_changed" {
		t.Fatal(calls, err)
	}
}
