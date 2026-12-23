package look

import (
	"fmt"
	"io"
	"strings"

	"github.com/Sheraff/hive/internal/recovery"
)

// OperationResult is the service's reply to a restart or automatic update.
// A signal receiver gets only App, OK and Outcome. OK must be present
// even on failure, so an incomplete reply is distinguishable from false.
type OperationResult struct {
	OK      *bool        `json:"ok"`
	Outcome string       `json:"outcome"`
	Action  string       `json:"action,omitempty"`
	Scope   string       `json:"scope,omitempty"`
	Intent  string       `json:"intent,omitempty"`
	App     string       `json:"app,omitempty"`
	Zone    string       `json:"zone,omitempty"`
	State   string       `json:"state,omitempty"`
	Health  string       `json:"health,omitempty"`
	Error   string       `json:"error,omitempty"`
	Next    []Suggestion `json:"next,omitempty"`
	Apps    []AppResult  `json:"apps,omitempty"`
	Zones   []ZoneResult `json:"zones,omitzero"`
}

type ZoneResult struct {
	Zone    string       `json:"zone"`
	Outcome string       `json:"outcome"`
	Reason  string       `json:"reason,omitempty"`
	Error   string       `json:"error,omitempty"`
	Apps    []AppResult  `json:"apps"`
	Next    []Suggestion `json:"next,omitempty"`
}

type AppResult struct {
	App     string       `json:"app"`
	Outcome string       `json:"outcome"`
	Message string       `json:"message,omitempty"`
	Error   string       `json:"error,omitempty"`
	State   string       `json:"state,omitempty"`
	Health  string       `json:"health,omitempty"`
	Next    []Suggestion `json:"next,omitempty"`
}

// UpdateOutcome computes the zone summary for both the sender and reader.
// A successful fallback still means that the requested update failed.
func (z ZoneResult) UpdateOutcome() string {
	outcome := "completed"
	if len(z.Apps) == 0 {
		outcome = "skipped"
	}
	if z.Error != "" {
		outcome = "failed"
	}
	for _, app := range z.Apps {
		switch app.Outcome {
		case recovery.Failed, recovery.Restored:
			outcome = "failed"
		case recovery.Promoted, recovery.Current, recovery.Held, recovery.Rejected, recovery.Skipped, "unmanaged":
		default:
			return ""
		}
	}
	return outcome
}

// UpdateOutcome summarizes the reported zones, including an empty host.
func (r OperationResult) UpdateOutcome() string {
	for _, z := range r.Zones {
		if z.Outcome != "completed" && z.Outcome != "skipped" {
			return "failed"
		}
	}
	return "completed"
}

func (r OperationResult) PrintUpdates(stdout, stderr io.Writer, label string) {
	if len(r.Zones) == 0 {
		HeadlineAs(stdout, "COMPLETED", "HOST", "No zones declared.", "SKIPPED")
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
			HeadlineAs(writer, headline, z.Zone+"/"+a.App, detail, meaning)
			PrintSuggestions(writer, a.Next)
		}
		switch {
		case z.Outcome == "skipped":
			zonesSkipped++
			Headline(stdout, "SKIPPED", "Zone "+z.Zone, z.Reason)
			PrintSuggestions(stdout, z.Next)
		case z.Error != "":
			cleanupFailed++
			Headline(stderr, "FAILED", "Zone "+z.Zone, "Image cleanup failed. Hive "+z.Error+".")
			PrintSuggestions(stderr, z.Next)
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
		Headline(stderr, "FAILED", label, text+".")
	} else if updated+current == 0 {
		HeadlineAs(stdout, "COMPLETED", label, text+".", "SKIPPED")
	} else {
		Headline(stdout, "COMPLETED", label, text+".")
	}
}
