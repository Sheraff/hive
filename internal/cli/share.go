package cli

import (
	"fmt"
	"strings"

	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/reconcile"
)

// This command only edits the config. The source path is a string
// until the owner previews the rollout on the target.
func shareCommand(env Env, o options, rest []string) int {
	if len(rest) != 2 || o.shareAt == "" {
		return usage(env, "hive share --app APP SOURCE --at /NAME [--writable] [--config DIR] [--dry-run] [--json]")
	}
	app, source := rest[0], rest[1]
	if !named(env, "an app", app) {
		return exitUsage
	}
	folder := o.config
	if folder == "" {
		set := o.settings(env)
		if set.Broken(env.local()) {
			return exitRefused
		}
		folder = set.Config
	}
	if !o.dryRun {
		lock, err := execute.LockApps(folder)
		if err != nil {
			return failed(env, err)
		}
		defer lock.Close()
	}
	m, ok := reconcile.InspectDraft(env.local(), folder, "")
	if !ok {
		return exitRefused
	}
	plan, err := m.Config.PreviewShare(m.Folder, app, source, o.shareAt, o.writable)
	if err != nil {
		message := err.Error()
		// The source can include spaces. Keep it intact in path diagnostics.
		if !strings.Contains(source, " ") || !strings.Contains(message, source) {
			message = look.Prose(env.Stderr, message, 0)
		}
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, message))
		return exitRefused
	}
	outcome, inputProblem, code := "preview", "", exitDone
	if o.dryRun {
		if err := execute.CheckShareInputs(m.Folder, plan); err != nil {
			outcome, inputProblem, code = "refused", err.Error(), exitRefused
		}
	} else {
		if err := execute.WriteShare(m.Folder, plan); err != nil {
			return writeFailed(env, o, plan.Zone, app, m.Folder, err)
		}
		outcome = "written"
	}
	notes := []string{"The source directory was not checked or mounted. Verify its owner, contents and the image’s mount points before applying."}
	apps := strings.Join(plan.ZoneApps, ", ")
	preview := suggestion{"For an installed zone, preview the folder and app together. Keep the same --share when applying. For a new zone, see hive help rollout.", "hive apply --share " + app + o.shareAt + " --dry-run"}
	if o.writable {
		notes = append(notes,
			fmt.Sprintf("After deployment, %s can change or delete the owner's files in %s. New files belong to the owner.", app, source),
			fmt.Sprintf("Proceed only if you trust every app in zone %s with write access. Declared apps are %s.", plan.Zone, apps))
		preview = suggestion{"Review all changes in this zone on the target. Keep the same --zone when applying.", "hive apply --zone " + plan.Zone + " --dry-run"}
	} else {
		notes = append(notes,
			fmt.Sprintf("The whole zone %s may read this view. Declared apps are %s.", plan.Zone, apps),
			"With --share, add any new proxy route separately after startup. If storage must be fresh, keep --require-new-volume NAME on both preview and apply.")
	}
	next := []suggestion{}
	if o.dryRun && inputProblem == "" {
		preview.Purpose = "Write the files first. " + preview.Purpose
		next = append(next, preview)
	} else if !o.dryRun {
		next = []suggestion{
			{"Check the edited files.", "hive validate" + o.fileFlags()},
			{"Review the declared folder and existing storage.", "hive storage --app " + app + o.fileFlags()},
			preview,
		}
		if o.config != "" {
			notes = append(notes, "Preview deployment only after putting the reviewed files in the target’s configured directory.")
		}
	}
	if o.json {
		result := map[string]any{
			"outcome": outcome, "config": m.Folder, "offline": o.offline,
			"changed": !o.dryRun, "sourceChecked": false, "next": next,
			"app": app, "zone": plan.Zone, "zoneApps": plan.ZoneApps,
			"access": plan.Access, "edits": plan.Edits, "notes": notes,
			"inputProblem": inputProblem,
		}
		if inputProblem != "" {
			result["code"], result["error"] = "write_blocked", inputProblem
		}
		if document(env, result) != exitDone {
			return exitRefused
		}
		return code
	}
	target := plan.Zone + "/" + app
	if inputProblem != "" {
		look.Headline(env.Stdout, "REFUSED", target, "No files changed.")
		fmt.Fprintln(env.Stdout, look.Bad(env.Stdout, inputProblem))
	} else if o.dryRun {
		look.Headline(env.Stdout, "PREVIEW", target, "No files changed.")
		printEditHint(env.Stdout)
	} else {
		look.Headline(env.Stdout, "UPDATED", target, "No service changed.")
	}
	printEditFolder(env.Stdout, m.Folder)
	printAdditions(env.Stdout, plan.Conf.File, plan.Conf.Before, plan.Conf.After)
	printAdditions(env.Stdout, plan.Container.File, plan.Container.Before, plan.Container.After)
	if _, interactive := env.Stdout.(look.Terminal); interactive {
		reconcile.PrintNotes(env.Stdout, notes)
	} else {
		fmt.Fprintln(env.Stdout)
		for _, note := range notes {
			fmt.Fprintln(env.Stdout, note)
		}
	}
	printSuggestions(env.Stdout, next)
	return code
}
