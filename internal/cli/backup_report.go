package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/look"
)

// Each message marks a change of phase, not each file or byte. A blocked
// terminal must never hold up a stopped zone. Wait for output only after
// Prepare returns and the service has finished the capture.
func prepareProgress(ctx context.Context, w io.Writer) (context.Context, func()) {
	lines := make(chan string, 8)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for line := range lines {
			fmt.Fprintln(w, look.Muted(w, line))
		}
	}()
	last := ""
	ctx = backup.WithProgress(ctx, func(phase, id string) {
		var line string
		switch phase {
		case "capture":
			line = "Checking the apps and available space."
		case "images":
			line = "Archiving images."
		case "files":
			line = "Copying volumes while their apps run."
		case "copy":
			zone, _, _ := strings.Cut(id, "/")
			line = "Copying cold data in zone " + zone + "."
		case "verify":
			line = "Reading back and verifying the archives."
		case "recheck":
			line = "Checking the configuration and running apps again."
		case "publish":
			line = "Publishing the generation."
		}
		if line != "" && line != last {
			select {
			case lines <- line:
				last = line
			default:
			}
		}
	})
	return ctx, func() {
		close(lines)
		<-done
	}
}

func writeBackupTimings(w io.Writer, t *backup.Timings) {
	if t == nil {
		return
	}
	elapsed := func(ms int64) time.Duration { return time.Duration(ms) * time.Millisecond }
	fmt.Fprintf(w, "\nTime taken  %s total, %s planning\n", elapsed(t.TotalMS), elapsed(t.PlanMS))
	if t.EstimatedBytes > 0 {
		fmt.Fprintf(w, "  Estimated space  %d bytes\n", t.EstimatedBytes)
	}
	if t.Zones == nil {
		fmt.Fprintln(w, "  The service did not confirm which apps stopped or started again.")
	} else {
		if t.ImageBytes > 0 || t.ImagesMS > 0 {
			fmt.Fprintf(w, "  Images  %s, %d bytes\n", elapsed(t.ImagesMS), t.ImageBytes)
		}
		if t.FileBytes > 0 || t.FilesMS > 0 {
			fmt.Fprintf(w, "  Live volumes  %s, %d bytes\n", elapsed(t.FilesMS), t.FileBytes)
		}
		for _, z := range t.Zones {
			fmt.Fprintf(w, "  %s (%s)  stop %s in %s, copy %s (%d bytes), restart %s (start %s, health %s)\n",
				z.Zone, strings.Join(z.Apps, ", "), z.Stop, elapsed(z.StopMS), elapsed(z.CopyMS), z.CopyBytes,
				z.Restart, elapsed(z.StartMS), elapsed(z.HealthMS))
		}
	}
	if t.VerifyMS > 0 || t.RecheckMS > 0 {
		fmt.Fprintf(w, "  Verification  %s, final check %s\n", elapsed(t.VerifyMS), elapsed(t.RecheckMS))
	}
}
