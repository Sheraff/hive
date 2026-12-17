package service

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/portable"
)

// folderVolume is a captureWorld whose volume books/settings is the folder
// dir, sized and archived as the volume helper does.
type folderVolume struct {
	*captureWorld
	dir string
}

func (w folderVolume) volumeBytes(ctx context.Context, uid int, name string) (int64, error) {
	if name != "settings" {
		return w.captureWorld.volumeBytes(ctx, uid, name)
	}
	var e portable.Estimate
	err := filepath.WalkDir(w.dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(w.dir, path)
		if err != nil {
			return err
		}
		return e.Add(rel, info)
	})
	return e.Bytes(), err
}

func (w folderVolume) saveVolume(ctx context.Context, uid int, name string, cold bool, dst io.Writer) error {
	if name != "settings" {
		return w.captureWorld.saveVolume(ctx, uid, name, cold, dst)
	}
	return portable.Export(ctx, w.dir, false, dst)
}

// The headers of many empty files with precise times are most of their
// archive. A disk that cannot hold them is refused before anything stops,
// and one that holds the estimate is enough.
func TestCaptureOfManySmallFilesIsRefusedBeforeTheStop(t *testing.T) {
	dir := t.TempDir()
	when := time.Unix(1_700_000_000, 123_456_789)
	for i := range 10_000 {
		path := filepath.Join(dir, fmt.Sprintf("f%05d", i))
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, when, when); err != nil {
			t.Fatal(err)
		}
	}
	capturer := func(w *captureWorld) *capturer {
		c := testCapturer(w, io.Discard)
		c.m = folderVolume{w, dir}
		// The export is real, and may be slow.
		c.limits.stall, c.limits.windowBase, c.limits.windowMost = time.Minute, time.Minute, time.Minute
		return c
	}

	const short = 15_000_000 // less than the archive of dir
	w := newCaptureWorld(t)
	c := capturer(w)
	req := w.request(true)
	req.Available = c.limits.reserve + short
	report, err := c.run(t.Context(), req, newCaptureClient(w).sink)
	wantFailure(t, err, "insufficient_space", "preflight", "", "")
	if events := w.logged(); len(events) != 0 {
		t.Fatal("acted on a refused capture", events)
	}
	checkRestarted(t, w)

	w = newCaptureWorld(t)
	c = capturer(w)
	req = w.request(true)
	req.Available = c.limits.reserve + report.Timings.EstimatedBytes
	client := newCaptureClient(w)
	if _, err := c.run(t.Context(), req, client.sink); err != nil {
		t.Fatal(err)
	}
	if n := len(client.got["books/volume/settings"]); n <= short {
		t.Fatalf("the archive takes %d bytes: the refusal above proves nothing", n)
	}
	if indexOf(w.logged(), "stop books") < 0 {
		t.Fatal(w.logged())
	}
	checkRestarted(t, w)
}
