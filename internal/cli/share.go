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
		return usage(env, "hive share --app APP SOURCE --at /NAME [--config DIR] [--dry-run] [--json]")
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
	plan, err := m.Config.PreviewShare(m.Folder, app, source, o.shareAt)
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
	notes := []string{
		"The source directory was not checked or mounted. Verify its owner, contents and the image’s mount points before applying.",
		fmt.Sprintf("The whole zone %s may read this view. Declared apps are %s.", plan.Zone, strings.Join(plan.ZoneApps, ", ")),
		"Add any new proxy route separately after startup. If storage must be fresh, keep --require-new-volume NAME on both preview and apply.",
	}
	next := []suggestion{}
	_, interactive := env.Stdout.(look.Terminal)
	if o.dryRun && inputProblem == "" {
		preview := "hive apply --share " + app + o.shareAt + " --dry-run"
		if interactive {
			next = append(next, suggestion{"After writing the files, preview the folder and app together on the target.", preview})
		} else {
			notes = append(notes, "After writing the files, preview the folder and app together with "+preview+" on the target.")
		}
	} else if !o.dryRun {
		next = []suggestion{
			{"Check the edited files.", "hive validate" + o.fileFlags()},
			{"Review the declared folder and existing storage.", "hive storage --app " + app + o.fileFlags()},
			{"On the target, preview the system mount and the app together. Keep the same --share when applying.", "hive apply --share " + app + o.shareAt + " --dry-run"},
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
			"access": "ro", "edits": plan.Edits, "notes": notes,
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
	if interactive {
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
