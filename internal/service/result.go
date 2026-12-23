package service

import (
	"strings"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

// Keep owner explanations separate from the intentionally terse replies
// consumed by signal receivers. Only a failed check or an automatic
// fallback fails the command. A skipped app is expected.
func automaticResult(app string, res updateResult) look.AppResult {
	r := res.release
	a := look.AppResult{App: app, Outcome: r.Outcome, State: res.seen.State, Health: res.seen.Health, Error: r.Error}
	if res.err != nil {
		a.Outcome, a.Error = recovery.Failed, res.err.Error()
	}
	switch a.Outcome {
	case recovery.Promoted:
		a.Message = "The new image passed startup checks."
	case recovery.Current:
		a.Message = "Already running the latest image."
	case recovery.Held:
		a.Message = "Automatic updates are paused."
	case recovery.Skipped:
		a.Message = "Manual updates only."
	case recovery.Rejected:
		a.Message = "Hive rejected this image in an earlier deployment."
	case "unmanaged":
		a.Message = "No Hive update policy."
	case recovery.Restored:
		a.Message = "Startup failed. Hive restored the verified image."
		a.Next = []look.Suggestion{{Purpose: "Check startup errors and verify data compatibility. Restoring an image cannot undo writes.", Command: "hive logs --app " + app + " -n 50"}}
	case recovery.Failed:
		if r.Pending != "" {
			// A sweep is never permission to resolve an earlier deployment.
			// Send the owner to the saved state before suggesting mutations.
			a.Error = strings.TrimSuffix(strings.TrimSuffix(a.Error, ". "+r.Guidance()), ".") + ". Recovery required."
			a.Next = []look.Suggestion{{Purpose: "Check the interrupted deployment and review recovery options.", Command: "hive release status --app " + app}}
		} else if !strings.Contains(a.Error, "hive diagnose --app "+app) {
			a.Next = []look.Suggestion{{Purpose: "Check the installed files and container health.", Command: "hive diagnose --app " + app}}
		}
	}
	return a
}
