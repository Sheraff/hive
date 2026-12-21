package service

import (
	"fmt"
	"io"
	"strings"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

// A receiver gets only the named app and its outcome. Zone summaries
// are restricted to the owner.
type operationResult struct {
	OK      bool              `json:"ok"`
	Outcome string            `json:"outcome"`
	Action  string            `json:"action,omitempty"`
	Scope   string            `json:"scope,omitempty"`
	Intent  string            `json:"intent,omitempty"`
	App     string            `json:"app,omitempty"`
	Zone    string            `json:"zone,omitempty"`
	State   string            `json:"state,omitempty"`
	Health  string            `json:"health,omitempty"`
	Error   string            `json:"error,omitempty"`
	Next    []look.Suggestion `json:"next,omitempty"`
	Apps    []appResult       `json:"apps,omitempty"`
	Zones   []zoneResult      `json:"zones,omitzero"`
}

type zoneResult struct {
	Zone    string            `json:"zone"`
	Outcome string            `json:"outcome"`
	Reason  string            `json:"reason,omitempty"`
	Error   string            `json:"error,omitempty"`
	Apps    []appResult       `json:"apps"`
	Next    []look.Suggestion `json:"next,omitempty"`
}

type appResult struct {
	App     string            `json:"app"`
	Outcome string            `json:"outcome"`
	Message string            `json:"message,omitempty"`
	Error   string            `json:"error,omitempty"`
	State   string            `json:"state,omitempty"`
	Health  string            `json:"health,omitempty"`
	Next    []look.Suggestion `json:"next,omitempty"`
}

// Keep owner explanations separate from the intentionally terse replies
// consumed by signal receivers. Only a failed check or an automatic
// fallback fails the command. A skipped app is expected.
func automaticResult(app string, res updateResult) appResult {
	r := res.release
	a := appResult{App: app, Outcome: r.Outcome, State: res.seen.State, Health: res.seen.Health, Error: r.Error}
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

func (r operationResult) printUpdates(stdout, stderr io.Writer, label string) {
	if len(r.Zones) == 0 {
		look.HeadlineAs(stdout, "COMPLETED", "HOST", "No zones declared.", "SKIPPED")
		return
	}
	var updated, current, skipped, restored, failed, zonesSkipped, cleanupFailed int
	for _, z := range r.Zones {
		for _, a := range z.Apps {
			writer, headline, detail := stdout, "SKIPPED", a.Message
			switch a.Outcome {
			case recovery.Promoted:
				updated++
				headline = "UPDATED"
			case recovery.Current:
				current++
				headline = "CURRENT"
			case recovery.Restored:
				restored++
				writer, headline = stderr, "RESTORED"
			case recovery.Failed:
				failed++
				writer, headline, detail = stderr, "FAILED", a.Error
				if len(detail) > 0 && detail[0] >= 'a' && detail[0] <= 'z' {
					detail = strings.ToUpper(detail[:1]) + detail[1:]
				}
			default:
				skipped++
			}
			meaning := headline
			if a.Outcome == recovery.Restored {
				// Restoring the previous image means this update failed.
				meaning = "FAILED"
			}
			look.HeadlineAs(writer, headline, z.Zone+"/"+a.App, detail, meaning)
			look.PrintSuggestions(writer, a.Next)
		}
		switch {
		case z.Outcome == "skipped":
			zonesSkipped++
			look.Headline(stdout, "SKIPPED", "Zone "+z.Zone, z.Reason)
			look.PrintSuggestions(stdout, z.Next)
		case z.Error != "":
			cleanupFailed++
			look.Headline(stderr, "FAILED", "Zone "+z.Zone, "Image cleanup failed. Hive "+z.Error+".")
			look.PrintSuggestions(stderr, z.Next)
		}
	}
	text := fmt.Sprintf("Apps   %d updated, %d current, %d skipped", updated, current, skipped)
	if restored+failed != 0 {
		text += fmt.Sprintf(", %d restored, %d failed", restored, failed)
	}
	if zonesSkipped != 0 {
		text += fmt.Sprintf(". Zones skipped   %d", zonesSkipped)
	}
	if cleanupFailed != 0 {
		text += fmt.Sprintf(". Image cleanup failures   %d", cleanupFailed)
	}
	if r.Outcome == "failed" {
		look.Headline(stderr, "FAILED", label, text+".")
	} else if updated+current == 0 {
		look.HeadlineAs(stdout, "COMPLETED", label, text+".", "SKIPPED")
	} else {
		look.Headline(stdout, "COMPLETED", label, text+".")
	}
}
