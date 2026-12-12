package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/recovery"
)

// The operation's outcome and the saved record's state are independent.
// In particular, reading an interrupted release is a successful request.
type releaseReport struct {
	recovery.Result
	Action          string       `json:"action"`
	Scope           string       `json:"scope"`
	Intent          string       `json:"intent,omitempty"`
	State           string       `json:"state"`
	RequestedDigest string       `json:"requestedReleaseDigest,omitempty"`
	PendingDigest   string       `json:"pendingDigest,omitempty"`
	RestoreDigest   string       `json:"restoreDigest,omitempty"`
	Refused         bool         `json:"refused,omitempty"`
	Changed         *bool        `json:"changed,omitempty"`
	Message         string       `json:"message"`
	Next            []suggestion `json:"next,omitempty"`
	headline        string
	detail          string
}

func inspectRelease(app string) suggestion {
	return suggestion{"Review saved images, update rules and any pending deployment.", "hive release status --app " + app}
}

func inspectApp(app string) suggestion {
	return suggestion{"Check whether the app is running and which image it uses.", "hive status --app " + app}
}

func inspectLogs(app string) suggestion {
	return suggestion{"Read the last 50 log lines for errors.", "hive logs --app " + app + " -n 50"}
}

func releaseState(r recovery.Result) string {
	switch {
	case r.Outcome == recovery.Retired:
		return "retired"
	case r.InProgress:
		return "in_progress"
	case r.Pending != "":
		return "pending"
	case r.Version == 0 && !r.OK:
		return "unknown"
	case r.Version == 0:
		return "unverified"
	case r.Pinned:
		return "pinned"
	case r.Held:
		return "held"
	default:
		return "settled"
	}
}

func updatePolicy(policy recovery.Policy, held bool) string {
	switch {
	case policy == recovery.Manual && held:
		return "Manual updates only. A hold will still apply if you switch to automatic updates."
	case policy == recovery.Manual:
		return "Manual updates only."
	case held:
		return "Automatic updates are paused."
	case policy == recovery.Automatic:
		return "Automatic updates are enabled."
	default:
		return "The update policy is unknown."
	}
}

func describeRelease(r recovery.Result, action, requested string) releaseReport {
	d := releaseReport{Result: r, Action: action, Scope: "app", RequestedDigest: requested, State: releaseState(r)}
	if action == "update" {
		d.Intent = "owner_trial"
	}
	if r.Pending != "" {
		d.RestoreDigest = r.RestoreTarget().Digest
		if r.Pending == r.RestoreTarget().ID {
			d.PendingDigest = d.RestoreDigest
		} else {
			for _, img := range r.Rejected {
				if r.Pending == img.ID {
					d.PendingDigest = img.Digest
				}
			}
		}
	}
	policy := updatePolicy(r.Policy, r.Held && !recovery.ValidLocalSource(r.Source))
	switch r.Outcome {
	case recovery.Status:
		d.Changed = new(false)
		d.status(policy)
	case recovery.Failed:
		d.failure(policy)
	case recovery.Rejected:
		d.headline, d.Message = "SKIPPED", "Hive already rejected this image. No trial started."
		d.detail = policy
		if r.Pending != "" {
			d.detail += " Recovery required for the earlier deployment."
		}
		d.Next = []suggestion{inspectRelease(r.App)}
	case recovery.Held:
		d.headline, d.Message = "HELD", policy
		d.detail = "The app can still start. An explicit owner update can still deploy an image."
		d.Next = []suggestion{{"Review how to allow automatic updates again.", "hive release resume --help"}}
	case recovery.Resumed:
		d.headline, d.Message = "RESUMED", policy
		d.detail = "Hive verified the running release. No image was installed. Rejected images stay blocked."
		if len(r.Rejected) > 0 {
			d.Next = []suggestion{inspectRelease(r.App)}
		}
	case recovery.Retired:
		d.headline, d.Message = "RETIRED", "Hive archived the release record."
		d.detail = "The installed image stays pinned. Local image tags and volumes remain."
		d.Next = []suggestion{inspectApp(r.App)}
	case recovery.Current:
		d.headline, d.Message = "CURRENT", "The published image matches the verified release. No restart."
		if recovery.ValidLocalSource(r.Source) {
			d.Message = "The owner's local build matches the verified release. No restart."
		}
		if action == "rollback" {
			d.Message = "Hive verified the requested image again. No restart."
		}
		d.detail = policy
	case recovery.Reverted, recovery.Recovered, recovery.Promoted:
		d.headline, d.Message = "UPDATED", "The new image passed the owner trial and is running."
		d.detail = policy
		switch action {
		case "rollback":
			d.headline, d.Message = "RESTORED", "The previous verified image is running."
			if r.Policy == recovery.Manual {
				d.detail += " Hive will skip the image you left unless you retry it."
			} else {
				d.detail += " Hive will skip the image you left, even after updates resume."
			}
		case "restore":
			d.headline, d.Message = "RESTORED", "The saved recovery image is running."
		case "replace":
			d.Message = "The replacement image is running. The interruption is resolved."
		case "retry":
			d.Message = "The retried image is verified and running."
		}
		if r.Outcome != recovery.Promoted {
			d.detail += "\nThe image change did not undo writes or database migrations. Check the app and its data."
		}
		d.Next = []suggestion{{"Verify the running release and its health check.", "hive wait --app " + r.App + " --release-digest " + r.CurrentDigest}}
		if r.Held && r.Policy == recovery.Automatic {
			d.Next = append(d.Next, suggestion{"Review what resuming automatic updates will do.", "hive release resume --help"})
		}
	}
	return d
}

func (d *releaseReport) status(policy string) {
	app := d.App
	switch d.State {
	case "in_progress":
		d.headline, d.Message = "IN PROGRESS", "A deployment is active. Wait for it to finish."
		d.detail = "The pending image is unconfirmed. The hold can change when the operation ends."
		d.Next = []suggestion{{"Check the saved result after the deployment ends.", "hive release status --app " + app}}
	case "pending":
		d.headline, d.Message = "PENDING", "Recovery required. Hive could not confirm how the deployment ended."
		d.detail = policy + " Further starts are blocked.\nThe app may still serve requests. Check the logs and data before choosing one action."
		d.Next = []suggestion{inspectApp(app), inspectLogs(app)}
		if d.RestoreDigest != "" {
			d.Next = append(d.Next, suggestion{"Start the saved recovery image only if it can read the current data.", "hive release restore --app " + app})
		} else {
			d.detail += "\nThis first installation has no verified image to restore."
		}
		d.Next = append(d.Next, suggestion{"Try a corrected image from the configured tag.", "hive release replace --app " + app})
		if !d.RollingBack && d.Pending != d.Current && d.PendingDigest != "" {
			d.Next = append(d.Next, suggestion{"Retry only the interrupted candidate, without starting older code.", "hive release retry --app " + app + " --release-digest " + d.PendingDigest})
		}
	case "unverified":
		d.headline, d.Message = "UNVERIFIED", "No verified release is saved yet."
		d.Next = []suggestion{{"Preview installation and check for unrelated changes.", "hive apply --app " + app + " --refresh --dry-run"}}
	case "pinned":
		d.headline, d.Message = "PINNED", "The installed image is pinned. The saved update policy is inactive."
		d.Next = []suggestion{{"Review how to archive the saved record.", "hive release retire --help"}}
	default:
		d.headline, d.Message = strings.ToUpper(d.State), policy
		d.detail = "These are saved images. Hive did not check the running container."
		d.Next = []suggestion{inspectApp(app)}
		if d.PreviousDigest != "" && !d.Rejects(recovery.Image{ID: d.Previous, Digest: d.PreviousDigest}) {
			d.Next = append(d.Next, suggestion{"Review data compatibility and the effect of rolling back.", "hive release rollback --help"})
		}
		if digest := d.LastRejectedDigest(); digest != "" {
			d.Next = append(d.Next, suggestion{"After checking data compatibility, retry the most recently rejected image once.", "hive release retry --app " + app + " --release-digest " + digest})
		}
	}
}

func (d *releaseReport) failure(policy string) {
	d.headline, d.Message = "FAILED", "Hive could not complete the "+d.Action+" request."
	d.detail = d.Error
	if d.Action == "status" {
		d.Changed = new(false)
		d.Next = []suggestion{inspectApp(d.App)}
		return
	}
	if d.Pending != "" {
		// These actions cannot proceed with a pending record. Other actions
		// may already have pulled, started or even committed a new image.
		switch d.Action {
		case "hold", "resume", "update", "rollback", "retire":
			if d.AttemptedDigest == "" {
				d.Refused, d.Changed = true, new(false)
				d.headline, d.Message = "REFUSED", "Hive declined the "+d.Action+" request. "+policy
				if d.Action == "resume" && d.Policy == recovery.Automatic {
					d.Message = "Automatic updates are still paused."
				}
			}
		}
		reason := strings.TrimSuffix(d.Error, ". "+d.Guidance())
		d.detail = strings.TrimSuffix(reason, ".") + ".\nRecovery required. The deployment may have changed data."
		if d.Refused {
			d.detail = "The earlier deployment has no confirmed outcome. Recovery required.\nThis request made no changes."
			if d.Action == "retire" || d.Policy == recovery.Manual {
				d.detail += "\n" + reason
			}
		} else {
			d.detail += " " + policy
		}
	}
	if !strings.Contains(d.detail, "hive release status --app "+d.App) {
		d.Next = append(d.Next, inspectRelease(d.App))
	}
	d.Next = append(d.Next, inspectApp(d.App))
}

func (d releaseReport) print(w io.Writer) {
	target := d.App
	if d.Zone != "" {
		target = d.Zone + "/" + target
	}
	look.Headline(w, d.headline, target, d.Message)
	if d.detail != "" {
		detail := look.Prose(w, d.detail, 0)
		switch {
		case d.Outcome == recovery.Failed:
			detail = look.Bad(w, detail)
		case d.Pending != "", d.Outcome == recovery.Reverted, d.Outcome == recovery.Recovered:
			detail = look.Warning(w, detail)
		}
		fmt.Fprintf(w, "\n%s\n", detail)
	}
	d.images(w)
	printSuggestions(w, d.Next)
}

func (d releaseReport) images(w io.Writer) {
	if d.Outcome == recovery.Rejected && d.AttemptedDigest != "" {
		imageFields(w, 10, [][2]string{{"Skipped", look.Warning(w, d.AttemptedDigest)}})
	}
	if d.Outcome != recovery.Status {
		return
	}
	var fields [][2]string
	if _, ok := w.(look.Terminal); ok {
		look.Section(w, "Saved images", "")
		if !d.Pinned {
			fields = append(fields, [2]string{"Source tag", d.Source})
		}
	} else {
		fmt.Fprintln(w)
		if !d.Pinned {
			fmt.Fprintln(w, "Source tag", d.Source)
		}
	}
	local := recovery.ValidLocalSource(d.Source)
	if local {
		fmt.Fprintln(w, look.Muted(w, look.Prose(w, "Digests below identify releases in the zone's image store.", 0)))
	}
	if d.CurrentDigest != "" {
		fields = append(fields, [2]string{"Verified", d.CurrentDigest})
	}
	if d.PreviousDigest != "" {
		fields = append(fields, [2]string{"Previous", d.PreviousDigest})
	}
	if d.PendingDigest != "" {
		fields = append(fields, [2]string{"Pending", look.Warning(w, d.PendingDigest)})
	}
	if d.State == "pending" && d.RestoreDigest != "" {
		fields = append(fields, [2]string{"Restore", d.RestoreDigest})
	}
	for _, img := range d.Rejected {
		if img.ID != d.Pending {
			fields = append(fields, [2]string{"Rejected", look.Warning(w, img.Digest)})
		}
	}
	pin := d.PinImage != "" && d.Pending == ""
	if pin {
		fields = append(fields, [2]string{"Pin value", d.PinImage})
	}
	imageFields(w, 10, fields)
	if local && pin {
		fmt.Fprintln(w, look.Prose(w, "The pin is the image ID shared by the owner and zone at import. Use Pull=never.", 0))
	}
}

// Wait and release status historically use different fixed label widths.
// The terminal instead fits each group to its labels and the available space.
func imageFields(w io.Writer, plainWidth int, fields [][2]string) {
	if _, ok := w.(look.Terminal); ok {
		look.Fields(w, fields)
		return
	}
	for _, field := range fields {
		fmt.Fprintf(w, "%-*s %s\n", plainWidth, field[0], field[1])
	}
}
