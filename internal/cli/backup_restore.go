package cli

import (
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/reconcile"
)

// restoreDocument reports a checked or completed restore. Stores are the
// original stores of the installed configuration, which the restore
// matched against the generation; Result is the service's answer.
type restoreDocument struct {
	Outcome string                `json:"outcome"`
	DryRun  bool                  `json:"dryRun"`
	Input   string                `json:"input"`
	Receipt string                `json:"receipt"`
	Config  string                `json:"config"`
	Stores  []backup.Store        `json:"stores"`
	Result  backup.RecoveryResult `json:"result"`
	Next    []suggestion          `json:"next"`
}

// backupRestore imports one pinned generation into a fresh target that
// the recovery hold keeps from starting its apps. The generation and the
// receipt are verified locally before the service is asked; the service
// checks them again against its installed configuration.
func backupRestore(env Env, o options, _ []string) int {
	if o.input == "" || o.receipt == "" {
		return usage(env, "hive backup restore needs --input GENERATION, the generation folder your recovery pinned, and --receipt FILE, its receipt.")
	}
	if o.input == streamInput {
		return usage(env, "hive backup restore cannot read a generation from standard input. Extract it, then name its folder with --input GENERATION.")
	}
	f := env.backup.withDefaults()
	r := backupRefusal{Input: o.input, Receipt: o.receipt}
	fail := func(err error, next ...suggestion) int {
		r.Error, r.Next = err.Error(), next
		return refuse(env, o, r)
	}
	input, err := filepath.Abs(o.input)
	if err != nil {
		return fail(err)
	}
	receipt, err := filepath.Abs(o.receipt)
	if err != nil {
		return fail(err)
	}
	r.Input, r.Receipt = input, receipt
	id, err := ownerProcess(env, f, "backup restore")
	if err != nil {
		return fail(err)
	}
	c := env.service()
	if c == nil {
		if !o.json {
			asked(env, "backup restore")
			return exitRefused
		}
		return fail(errors.New("Hive's service is not reachable. Set Hive up with sudo hive setup --recovery before a restore."),
			suggestion{"Review recovery setup.", "hive setup --help"})
	}
	in, err := readInstalled(env)
	if err != nil {
		return fail(err, suggestion{"Check the restored configuration.", "hive validate"})
	}
	if err := isOwner(id, in.owner, "backup restore"); err != nil {
		return fail(err)
	}
	stores, err := f.stores(in.model.Config, in.declared)
	if err != nil {
		return fail(fmt.Errorf("Cannot list the stores of the installed configuration: %w", err), suggestion{"Check the restored configuration.", "hive validate"})
	}
	stores = nonNil(stores)
	ctx, stop := f.signalContext()
	defer stop()
	dry := "hive backup restore --input " + backupPathArg(input) + " --receipt " + backupPathArg(receipt) + " --dry-run"
	result, err := f.restore(ctx, input, receipt, o.dryRun, backup.Local{Stores: stores}, f.remote(c))
	if err != nil {
		r.Outcome = "failed"
		if ctx.Err() != nil {
			r.Outcome = "interrupted"
		}
		msg := sentence(err.Error())
		if o.dryRun {
			msg += " Nothing was changed."
			return fail(errors.New(msg), suggestion{"Check the recovery state.", "hive status"})
		}
		return fail(errors.New(msg), suggestion{"Check the recovery phase before taking further action.", "hive status"})
	}
	result.Stores, result.Apps = nonNil(result.Stores), nonNil(result.Apps)
	d := restoreDocument{Outcome: "restored", DryRun: o.dryRun, Input: input, Receipt: receipt, Config: in.model.Folder, Stores: stores, Result: result,
		Next: []suggestion{{"Preview the mounts and apps before starting anything. Keep the machine isolated.", "hive recovery release --dry-run"}}}
	if o.dryRun {
		d.Outcome = "checked"
		d.Next = []suggestion{{"Import every store. Apps stay stopped until the release.", strings.TrimSuffix(dry, " --dry-run")}}
	}
	if o.json {
		return document(env, d)
	}
	writeRestore(env.Stdout, d)
	return exitDone
}

func writeRestore(w io.Writer, d restoreDocument) {
	if d.DryRun {
		look.Headline(w, "CHECKED", d.Input, "The service accepts this generation and receipt. Nothing was changed.")
	} else {
		look.Headline(w, "RESTORED", d.Input, "Every store was imported. The recovery hold keeps every app stopped.")
	}
	look.Fields(w, [][2]string{{"generation", orUnknown(d.Result.Generation)}, {"manifest sha256", orUnknown(d.Result.ManifestSHA256)},
		{"recovery", orUnknown(d.Result.Phase)}, {"receipt", d.Receipt}, {"config", d.Config}})
	if len(d.Stores) > 0 {
		look.Section(w, "Data", "policy  what the restore does")
		writeStores(w, d.Stores, restoreRole)
	}
	if len(d.Result.Apps) > 0 {
		look.Section(w, "Apps", "start only after hive recovery release")
		look.Fields(w, [][2]string{{"held", strings.Join(d.Result.Apps, ", ")}})
	}
	if d.DryRun {
		fmt.Fprintln(w, look.Muted(w, look.Prose(w, "The restore imports into fresh, empty storage only, and keeps the recovery hold until you release it.", 0)))
	} else {
		fmt.Fprintln(w, look.Muted(w, look.Prose(w, "Check the restored data and host before the release. Keep the machine isolated until the apps pass their checks.", 0)))
	}
	printSuggestions(w, d.Next)
}

// releaseDocument reports the end of a recovery hold.
type releaseDocument struct {
	Outcome string                `json:"outcome"`
	DryRun  bool                  `json:"dryRun"`
	Result  backup.RecoveryResult `json:"result"`
	Next    []suggestion          `json:"next"`
}

// recoveryRelease ends the recovery hold of a restored target: the
// service applies the configuration and the apps start as usual.
func recoveryRelease(env Env, o options, _ []string) int {
	f := env.backup.withDefaults()
	fail := func(outcome string, err error, next ...suggestion) int {
		return refuse(env, o, backupRefusal{Outcome: outcome, Error: err.Error(), Next: next})
	}
	id, err := ownerProcess(env, f, "recovery release")
	if err != nil {
		return fail("refused", err)
	}
	c := env.service()
	if c == nil {
		if !o.json {
			asked(env, "recovery release")
			return exitRefused
		}
		return fail("refused", errors.New("Hive's service is not reachable."), suggestion{"Review recovery setup.", "hive setup --help"})
	}
	var diag strings.Builder
	local := env.local()
	local.Stdout, local.Stderr = io.Discard, &diag
	set := reconcile.ReadSettings(local)
	if set.Err != nil {
		return fail("refused", fmt.Errorf("Cannot read %s: %w", env.SettingsPath, set.Err))
	}
	if set.Broken(local) {
		return fail("refused", errors.New(firstLine(diag.String(), "The settings file is invalid. See hive validate.")))
	}
	if err := isOwner(id, set.Owner, "recovery release"); err != nil {
		return fail("refused", err)
	}
	ctx, stop := f.signalContext()
	defer stop()
	result, err := f.remote(c).ReleaseRecovery(ctx, o.dryRun)
	if err != nil {
		outcome := "failed"
		if o.dryRun {
			outcome = "refused"
		}
		if ctx.Err() != nil {
			outcome = "interrupted"
		}
		msg := sentence(err.Error())
		if result.Phase == "releasing" {
			msg += " Some apps may already be running. Keep the host isolated."
		}
		return refuse(env, o, backupRefusal{Outcome: outcome, RecoveryPhase: result.Phase, Error: msg + " Check the recovery state before trying again.",
			Next: []suggestion{{"See what runs now.", "hive status"}}})
	}
	result.Stores, result.Apps = nonNil(result.Stores), nonNil(result.Apps)
	d := releaseDocument{Outcome: "released", DryRun: o.dryRun, Result: result,
		Next: []suggestion{{"Inspect the running apps.", "hive status"}, {"Test the host once they run.", "hive check"}}}
	if o.dryRun {
		d.Outcome = "checked"
		d.Next = []suggestion{{"Release the apps after checking the data and keeping the host isolated.", "hive recovery release"}}
	}
	if o.json {
		return document(env, d)
	}
	w := env.Stdout
	title, summary := "RELEASED", "Hive confirmed the running images and app health. The recovery hold is over."
	if o.dryRun {
		title, summary = "CHECKED", "Nothing was changed. The restored apps remain held."
		if result.Phase == "releasing" {
			summary = "Nothing was changed. A previous release began and some apps may already be running."
		}
	}
	look.Headline(w, title, orUnknown(result.Generation), summary)
	fields := [][2]string{{"manifest sha256", orUnknown(result.ManifestSHA256)}, {"recovery", orUnknown(result.Phase)}}
	if len(result.Mounts) > 0 {
		label := "mounted"
		if o.dryRun {
			label = "would mount"
		}
		fields = append(fields, [2]string{label, strings.Join(result.Mounts, ", ")})
	}
	if len(result.Apps) > 0 {
		fields = append(fields, [2]string{"apps", strings.Join(result.Apps, ", ")})
	}
	look.Fields(w, fields)
	fmt.Fprintln(w, look.Muted(w, look.Prose(w, "Keep the machine isolated until every app passes its checks, then admit traffic.", 0)))
	printSuggestions(w, d.Next)
	return exitDone
}
