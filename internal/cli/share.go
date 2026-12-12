package cli

import (
	"fmt"
	"strings"

	"github.com/Sheraff/hive/internal/execute"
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
		return failed(env, err)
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
	if o.dryRun && inputProblem == "" {
		notes = append(notes, "After writing the files, preview the folder and app together with hive apply --share "+app+o.shareAt+" --dry-run on the target.")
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
	if inputProblem != "" {
		fmt.Fprintf(env.Stdout, "REFUSED   %s/%s   No files changed.\n%s\n", plan.Zone, app, inputProblem)
	} else if o.dryRun {
		fmt.Fprintf(env.Stdout, "PREVIEW   %s/%s   No files changed.\n", plan.Zone, app)
		fmt.Fprintln(env.Stdout, "Omit --dry-run to edit the files without deploying.")
	} else {
		fmt.Fprintf(env.Stdout, "UPDATED   %s/%s   No service changed.\n", plan.Zone, app)
	}
	fmt.Fprintf(env.Stdout, "\nIn %s\n", m.Folder)
	// Show only the additions. Existing lines can contain secrets.
	var file string
	for _, e := range plan.Edits {
		if file != e.File {
			fmt.Fprintf(env.Stdout, "\n# %s\n", e.File)
			file = e.File
		}
		fmt.Fprintf(env.Stdout, "  [%s]\n+ %s\n", e.Section, e.Line)
	}
	fmt.Fprintln(env.Stdout)
	for _, note := range notes {
		fmt.Fprintln(env.Stdout, note)
	}
	printSuggestions(env.Stdout, next)
	return code
}
