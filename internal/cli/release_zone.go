package cli

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

// Check the complete reply before printing any of it. The service refuses
// zones with no installed apps. A missing list cannot confirm an empty zone.
func releaseZoneAnswer(results []recovery.Result, selected string) bool {
	seen := map[string]bool{}
	for _, r := range results {
		if !r.Named() || r.Zone != selected || r.UID != results[0].UID || seen[r.App] || r.AttemptedDigest != "" {
			return false
		}
		seen[r.App] = true
		if r.Outcome == "unmanaged" {
			if !r.OK || r.Source != "" || r.Policy != "" || r.Error != "" || r.InProgress || r.Pinned ||
				r.PinImage != "" || !r.Record.Equal(recovery.Record{Key: r.Key}) {
				return false
			}
			continue
		}
		if !releaseAnswer(r, "recovery", r.App) || r.Source != "" && !r.Valid() || r.Policy != "" && !r.ValidPolicy(r.Policy) {
			return false
		}
		if r.Pinned {
			if r.PinImage == "" || r.Policy != "" {
				return false
			}
		} else if r.OK && r.Policy == "" {
			return false
		}
	}
	return len(results) != 0
}

func reportReleaseZone(env Env, o options, results []recovery.Result) int {
	outcome, code := recovery.Status, exitDone
	apps := make([]releaseReport, 0, len(results))
	next := []suggestion{}
	for _, r := range results {
		d := describeRelease(r, "status", "")
		if r.Outcome == "unmanaged" {
			d.State, d.Changed, d.Message = "unmanaged", new(false), "No Hive update policy is installed."
		}
		if !r.OK {
			outcome, code = recovery.Failed, exitRefused
		}
		if !r.OK || r.Pending != "" {
			next = append(next, inspectRelease(r.App))
		}
		apps = append(apps, d)
	}
	if o.json {
		report := map[string]any{
			"scope": "zone", "zone": o.app.zone, "action": "status", "outcome": outcome,
			"changed": false, "apps": apps, "next": next,
		}
		if code != exitDone {
			report["error"] = "Hive could not read every saved release."
		}
		if document(env, report) != exitDone {
			return exitRefused
		}
		return code
	}
	w := env.Stdout
	if code == exitDone {
		look.Headline(w, "RELEASES", "zone "+o.app.zone, "Saved images only. Hive did not check running containers.")
	} else {
		w = env.Stderr
		look.Headline(w, "FAILED", "zone "+o.app.zone, "Hive could not read every saved release.")
	}
	fmt.Fprintln(w)
	short := func(digest string) string {
		if digest == "" {
			return "-"
		}
		return fmt.Sprintf("%.12s", strings.TrimPrefix(digest, "sha256:"))
	}
	rows := [][]string{{"APP", "STATE", "POLICY", "VERIFIED", "PREVIOUS", "REJECTED"}}
	for _, d := range apps {
		policy := string(d.Policy)
		if policy == "" {
			policy = "-"
		}
		rejected := strconv.Itoa(len(d.Rejected))
		if !d.OK || d.State == "unmanaged" {
			rejected = "-"
		}
		rows = append(rows, []string{d.App, strings.ReplaceAll(d.State, "_", " "), policy,
			short(d.CurrentDigest), short(d.PreviousDigest), rejected})
	}
	if err := look.Columns(w, rows); err != nil {
		return failed(env, err)
	}
	for _, d := range apps {
		switch {
		case !d.OK:
			look.Warn(w, d.App+" — "+d.Error)
		case d.Pending != "":
			look.Warn(w, d.App+" — "+d.Message)
		}
	}
	printSuggestions(w, next)
	return code
}
