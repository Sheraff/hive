package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/signal"
	"os/user"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/wire"
)

// The backup commands work out a plan on the owner's side, from the local
// config and read-only answers of the service. The service never receives
// an output path and never runs an export script.

// backupFuncs are the planner and runner. Tests replace them. Nil fields
// are the real ones.
type backupFuncs struct {
	build    func(*config.Config, look.Storage, look.LiveStorage, look.Status, backup.Scope) backup.Plan
	prepare  func(context.Context, backup.Plan, string, func() error) (backup.Result, error)
	verify   func(context.Context, string) (backup.Result, error)
	identity func() (identity, error)
	ctx      context.Context // the parent of the command's context
}

// identity is who runs this process, as the kernel says, never as the
// environment says.
type identity struct {
	UID, EUID int
	Name      string
}

func osIdentity() (identity, error) {
	id := identity{UID: os.Getuid(), EUID: os.Geteuid()}
	u, err := user.LookupId(strconv.Itoa(id.UID))
	if err != nil {
		return id, fmt.Errorf("Cannot name the user with UID %d: %w", id.UID, err)
	}
	id.Name = u.Username
	return id, nil
}

func (f backupFuncs) withDefaults() backupFuncs {
	if f.build == nil {
		f.build = backup.Build
	}
	if f.prepare == nil {
		f.prepare = backup.Prepare
	}
	if f.verify == nil {
		f.verify = backup.Verify
	}
	if f.identity == nil {
		f.identity = osIdentity
	}
	if f.ctx == nil {
		f.ctx = context.Background()
	}
	return f
}

// signalContext stops a long command on Ctrl-C, on systemd's or a
// scheduler's SIGTERM, and when its terminal goes away (SIGHUP).
func (f backupFuncs) signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(f.ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// backupScope reads the selector. Plan defaults to the whole host;
// prepare needs it said.
func backupScope(env Env, o options, required bool) (backup.Scope, bool) {
	if !oneSelector(o.all, o.appName, o.app.zone) {
		if required || o.all || o.appName != "" && o.app.zone != "" {
			msg := "Choose one target: --app APP, --zone ZONE, or --all for the whole host."
			if required {
				msg = "hive " + env.command + " needs exactly one target: --app APP, --zone ZONE, or --all for the whole host."
			}
			usage(env, msg)
			return backup.Scope{}, false
		}
	}
	return backup.Scope{App: o.appName, Zone: o.app.zone}, true
}

func scopeFlags(s backup.Scope) string {
	switch {
	case s.App != "":
		return "--app " + s.App
	case s.Zone != "":
		return "--zone " + s.Zone
	}
	return "--all"
}

func scopeName(s backup.Scope) string {
	switch {
	case s.App != "":
		return "app " + s.App
	case s.Zone != "":
		return "zone " + s.Zone
	}
	return "whole host"
}

// gathered is one complete reading of the plan's inputs.
type gathered struct {
	plan   backup.Plan
	folder string
	owner  string
	// storage is every source and view of the whole host, in or out of
	// the plan's scope, with a label: no output may overlap one.
	storage [][2]string
}

// gatherPlan reads the installed config locally and the live inventory
// and status from the service, all of it read-only, and plans. Any
// missing or inconsistent input is an error: a backup plan never falls
// back to a partial picture.
func gatherPlan(ctx context.Context, env Env, f backupFuncs, scope backup.Scope) (gathered, error) {
	var g gathered
	c := env.service()
	if c == nil {
		return g, errors.New("Hive's service is not reachable. A backup plan needs the live inventory. Check hive status.")
	}
	var diag bytes.Buffer
	local := env.local()
	local.Stdout, local.Stderr = io.Discard, &diag
	set := reconcile.ReadSettings(local)
	if set.Err != nil {
		return g, fmt.Errorf("Cannot read %s: %w", env.SettingsPath, set.Err)
	}
	if set.Broken(local) {
		return g, errors.New(firstLine(diag.String(), "The settings file is invalid. See hive validate."))
	}
	m, ok := reconcile.Inspect(local, "", set, "")
	if !ok {
		return g, errors.New(firstLine(diag.String(), "The installed configuration is invalid. See hive validate."))
	}
	g.folder, g.owner = m.Folder, set.Owner

	var live look.LiveStorage
	if err := c.JSON(ctx, "GET", wire.Storage, nil, &live); err != nil {
		return g, err
	}
	// Measurements are not needed, and their absence keeps this read cheap.
	var raw json.RawMessage
	if err := c.JSON(ctx, "GET", wire.Status, url.Values{"stats": {"0"}}, &raw); err != nil {
		return g, err
	}
	status, ok := readStatus(raw, "", "")
	if !ok {
		return g, errUnknownStatus
	}
	if status.Config != m.Folder {
		return g, fmt.Errorf("The service reads the config folder %s, but this command read %s. Run as the owner on the configured host.", status.Config, m.Folder)
	}
	if status.ConfigError != "" {
		return g, fmt.Errorf("The service cannot read the configuration: %s", status.ConfigError)
	}
	declared, ok := look.InspectStorage(m.Folder, m.Desired, "", "")
	if !ok {
		return g, errors.New("Cannot list the declared storage. See hive storage.")
	}
	live.Compare(declared)
	live.CompareViews(m.Desired)
	g.plan = f.build(m.Config, declared, live, status, scope)
	g.plan.ConfigRevision = configRevision(m.Folder)
	g.storage = hostStorage(m.Config, declared, g.plan)
	return g, nil
}

// hostStorage lists the storage of every app, whatever the scope: the
// sources and views of its mounts, and the folders it shares, used or not.
func hostStorage(cfg *config.Config, declared look.Storage, p backup.Plan) [][2]string {
	var out [][2]string
	add := func(zone, app, path string) {
		if filepath.IsAbs(path) {
			out = append(out, [2]string{path, fmt.Sprintf("storage of %s/%s", zone, cmp.Or(app, "the zone"))})
		}
	}
	for _, m := range declared.Mounts {
		add(m.Zone, m.App, m.Path)
		add(m.Zone, m.App, m.View)
	}
	for _, m := range p.Mounts {
		add(m.Zone, m.App, m.Path)
		add(m.Zone, m.App, m.View)
	}
	if cfg != nil {
		for _, z := range cfg.Zones {
			for _, a := range z.Apps {
				for _, folder := range a.Folders {
					add(z.Name, a.Name, folder.Path)
					add(z.Name, a.Name, config.ViewPath(a.Name, folder.Name))
				}
				for _, v := range a.Volumes {
					if v.Kind == config.VolumeBind {
						add(z.Name, a.Name, v.Source)
					}
				}
			}
		}
	}
	return out
}

func firstLine(s, fallback string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	line, _, _ := strings.Cut(s, "\n")
	return line
}

// planDocument is the plan with what only the CLI knows. The plan's own
// fields stay at the top level.
type planDocument struct {
	backup.Plan
	Outcome string       `json:"outcome"`
	Config  string       `json:"config"`
	Next    []suggestion `json:"next,omitempty"`
}

// backupRefusal is the one shape of every refusal and failure of the
// backup commands, before or after a plan exists.
type backupRefusal struct {
	Outcome string        `json:"outcome"`
	Scope   *backup.Scope `json:"scope,omitempty"`
	Input   string        `json:"input,omitempty"`
	Output  string        `json:"output,omitempty"`
	// Directory is a complete generation that a later step failed to
	// mark as LATEST. Empty when nothing was published.
	Directory string `json:"directory,omitempty"`
	// ConfigCheck is the comparison of hive backup verify --config.
	ConfigCheck *configCheck `json:"configCheck,omitempty"`
	Error       string       `json:"error"`
	Problems    []string     `json:"problems,omitempty"`
	Next        []suggestion `json:"next,omitempty"`
}

func refuse(env Env, o options, r backupRefusal) int {
	if r.Outcome == "" {
		r.Outcome = "refused"
	}
	if o.json {
		document(env, r)
		return exitRefused
	}
	fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, look.Prose(env.Stderr, r.Error, 0)))
	for _, p := range r.Problems {
		fmt.Fprintln(env.Stderr, "  - "+look.Prose(env.Stderr, p, 4))
	}
	printSuggestions(env.Stderr, r.Next)
	return exitRefused
}

func backupPlan(env Env, o options, _ []string) int {
	scope, ok := backupScope(env, o, false)
	if !ok {
		return exitUsage
	}
	if !o.json {
		if _, ok := asked(env, "backup plan"); !ok {
			return exitRefused
		}
	}
	f := env.backup.withDefaults()
	ctx, stop := f.signalContext()
	defer stop()
	g, err := gatherPlan(ctx, env, f, scope)
	if err != nil {
		return refuse(env, o, backupRefusal{Scope: &scope, Error: err.Error(),
			Next: []suggestion{{"Check that the service runs and the configuration is valid.", "hive status"}}})
	}
	d := planDocument{Plan: g.plan, Outcome: "planned", Config: g.folder}
	// Stable shapes for readers: an empty list, never null.
	d.Apps, d.Mounts, d.Jobs, d.Problems = nonNil(d.Apps), nonNil(d.Mounts), nonNil(d.Jobs), nonNil(d.Problems)
	code := exitDone
	if len(d.Problems) > 0 {
		// Each problem names its own check. Only the plan applies to all.
		d.Outcome, code = "refused", exitRefused
		d.Next = []suggestion{{"Fix each problem as it says, then plan again.", "hive backup plan " + scopeFlags(scope)}}
	} else if len(d.Jobs) > 0 {
		d.Next = []suggestion{{"Run the export scripts into a new private generation.", "hive backup prepare " + scopeFlags(scope) + " --output DIR"}}
	} else {
		d.Next = []suggestion{{"Record this plan, image IDs and storage metadata. No data is copied.", "hive backup prepare " + scopeFlags(scope) + " --output DIR"}}
	}
	if o.json {
		if document(env, d) != exitDone {
			return exitRefused
		}
		return code
	}
	writePlan(env.Stdout, d, scope)
	return code
}

func writePlan(w io.Writer, d planDocument, scope backup.Scope) {
	state, summary := "READY", "Nothing blocks this backup plan."
	if len(d.Jobs) == 0 {
		summary = "Nothing blocks this backup plan. No backup.sh runs in this scope: prepare writes metadata only."
	}
	if len(d.Problems) > 0 {
		state, summary = "REFUSED", fmt.Sprintf("%d problem(s) block this backup plan.", len(d.Problems))
	}
	look.Headline(w, state, "backup plan, "+scopeName(scope), summary)
	fields := [][2]string{{"config", d.Config}, {"config sha256", d.ConfigSHA256}}
	if d.ConfigRevision != "" {
		fields = append(fields, [2]string{"git revision", d.ConfigRevision + look.Muted(w, " (may not include uncommitted edits)")})
	}
	look.Fields(w, fields)
	if len(d.Apps) > 0 {
		look.Section(w, "Apps", "")
		var rows [][2]string
		for _, a := range d.Apps {
			rows = append(rows, [2]string{a.Zone + "/" + a.Name, orUnknown(a.ImageID)})
		}
		look.Fields(w, rows)
	}
	if len(d.Mounts) > 0 {
		look.Section(w, "Storage", "policy  source -> target")
		var rows [][2]string
		for _, m := range d.Mounts {
			source := m.Name
			if source == "" {
				source = m.Path
			}
			label, target := m.Zone+"/"+m.App, "-> "+orUnknown(m.Target)
			if m.App == "" {
				// A volume the zone keeps that no app mounts.
				label, target = m.Zone, "(retained, mounted by no app)"
			}
			rows = append(rows, [2]string{label, fmt.Sprintf("%-10s %s %s", orUnknown(m.Policy), orUnknown(source), target)})
		}
		look.Fields(w, rows)
	}
	if len(d.Jobs) > 0 {
		look.Section(w, "Exports", "backup.sh runs once per job")
		var rows [][2]string
		for _, j := range d.Jobs {
			label, what := j.Zone, "zone backup.sh"
			if j.App != "" {
				label, what = j.Zone+"/"+j.App, "app backup.sh"
			}
			if j.Verify != nil {
				what += " + verify.sh"
			}
			rows = append(rows, [2]string{label, what})
		}
		look.Fields(w, rows)
	}
	if len(d.Problems) > 0 {
		look.Section(w, "Problems", "")
		for _, p := range d.Problems {
			fmt.Fprintln(w, "  - "+look.Prose(w, p, 4))
		}
	}
	fmt.Fprintln(w, look.Muted(w, look.Prose(w, "A generation holds backup.sh exports and a manifest, never the data of files policies: your own backup tool must capture those paths. Protect secrets, images and host settings separately.", 0)))
	printSuggestions(w, d.Next)
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}

func orUnknown(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

// prepareDocument reports a published generation.
type prepareDocument struct {
	Outcome        string       `json:"outcome"`
	Scope          backup.Scope `json:"scope"`
	Config         string       `json:"config"`
	ConfigSHA256   string       `json:"configSHA256"`
	ConfigRevision string       `json:"configRevision,omitempty"`
	// MetadataOnly: the scope has no backup.sh, so the generation holds
	// the manifest and no exported data.
	MetadataOnly bool          `json:"metadataOnly"`
	Result       backup.Result `json:"result"`
	Next         []suggestion  `json:"next"`
}

func backupPrepare(env Env, o options, _ []string) int {
	scope, ok := backupScope(env, o, true)
	if !ok {
		return exitUsage
	}
	if o.output == "" {
		return usage(env, "hive backup prepare needs --output DIR: a folder you own, outside the config and the app data.")
	}
	f := env.backup.withDefaults()
	fail := func(err error, next ...suggestion) int {
		return refuse(env, o, backupRefusal{Scope: &scope, Output: o.output, Error: err.Error(), Next: next})
	}
	output, err := filepath.Abs(o.output)
	if err != nil {
		return fail(err)
	}
	// Who runs the scripts is checked before anything is asked or read.
	id, err := f.identity()
	if err != nil {
		return fail(err)
	}
	if env.Root || id.UID == 0 || id.EUID == 0 {
		return fail(errors.New("hive backup prepare never runs as root. Run it as the owner named in the settings, without sudo."))
	}
	if id.UID != id.EUID {
		return fail(errors.New("The real and effective users differ. Run hive backup prepare directly as the owner."))
	}
	if c := env.service(); c == nil && !o.json {
		asked(env, "backup prepare")
		return exitRefused
	}
	ctx, stop := f.signalContext()
	defer stop()
	before, err := gatherPlan(ctx, env, f, scope)
	if err != nil {
		return fail(err, suggestion{"Check that the service runs and the configuration is valid.", "hive status"})
	}
	if before.owner == "" || id.Name != before.owner {
		return fail(fmt.Errorf("Only the configured owner (%s) may prepare backups. This process runs as %s.", orUnknown(before.owner), id.Name))
	}
	planCmd := suggestion{"Review the plan and its problems.", "hive backup plan " + scopeFlags(scope)}
	if len(before.plan.Problems) > 0 {
		return refuse(env, o, backupRefusal{Scope: &scope, Output: o.output, Error: "The backup plan has problems. Nothing was run.",
			Problems: before.plan.Problems, Next: []suggestion{planCmd}})
	}
	if output, err = checkOutput(output, before.folder, env.SettingsPath, before.storage); err != nil {
		return fail(err)
	}
	recheck := func() (err error) {
		// Fail closed, whatever happens here.
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("The final check failed: %v", r)
			}
		}()
		if ctx.Err() != nil {
			return fmt.Errorf("Interrupted before publication: %w", ctx.Err())
		}
		after, err := gatherPlan(ctx, env, f, scope)
		switch {
		case err != nil:
			return fmt.Errorf("Cannot recheck the plan: %w", err)
		case len(after.plan.Problems) > 0:
			return fmt.Errorf("The plan has new problems: %s", after.plan.Problems[0])
		case after.folder != before.folder || after.owner != before.owner || !before.plan.SameInputs(after.plan):
			return errors.New("Configuration, images, containers or storage changed while the exports ran.")
		case ctx.Err() != nil:
			return fmt.Errorf("Interrupted before publication: %w", ctx.Err())
		}
		return nil
	}
	if !o.json {
		msg := fmt.Sprintf("Running %d export job(s). Ctrl-C stops them.", len(before.plan.Jobs))
		if len(before.plan.Jobs) == 0 {
			msg = "No backup.sh in this scope: writing the manifest only, with no exported data."
		}
		fmt.Fprintln(env.Stderr, look.Muted(env.Stderr, msg))
	}
	result, err := f.prepare(ctx, before.plan, output, recheck)
	if err != nil {
		return refuse(env, o, prepareFailure(ctx, scope, output, result.Directory, err, planCmd))
	}
	d := prepareDocument{Outcome: "prepared", Scope: scope, Config: before.folder, ConfigSHA256: before.plan.ConfigSHA256,
		ConfigRevision: before.plan.ConfigRevision, MetadataOnly: len(before.plan.Jobs) == 0, Result: result,
		Next: []suggestion{{"Check this generation again later, without running any script.", "hive backup verify --input " + result.Directory}}}
	if o.json {
		return document(env, d)
	}
	summary := fmt.Sprintf("%d export(s) passed their checks. Copy this generation off the host.", len(result.Exports))
	if d.MetadataOnly {
		summary = "Manifest only: no backup.sh in this scope, so no data was exported. Copy it off the host."
	}
	look.Headline(env.Stdout, "PREPARED", result.Directory, summary)
	fields := [][2]string{{"scope", scopeName(scope)}, {"exports", strconv.Itoa(len(result.Exports))},
		{"files", strconv.Itoa(result.Files)}, {"bytes", strconv.FormatInt(result.Bytes, 10)}, {"config sha256", d.ConfigSHA256}}
	if d.ConfigRevision != "" {
		fields = append(fields, [2]string{"git revision", d.ConfigRevision})
	}
	look.Fields(env.Stdout, fields)
	fmt.Fprintln(env.Stdout, look.Muted(env.Stdout, look.Prose(env.Stdout, "Pin this folder, not LATEST, which a later run moves. Data under files policies is not in it: your own backup tool must capture those paths.", 0)))
	printSuggestions(env.Stdout, d.Next)
	return exitDone
}

// prepareFailure describes a failed or interrupted prepare. Earlier
// generations are never touched. A run can still leave a complete
// generation when only moving LATEST failed: it is named for inspection,
// never recommended for use, since this run did not succeed.
func prepareFailure(ctx context.Context, scope backup.Scope, output, directory string, err error, planCmd suggestion) backupRefusal {
	r := backupRefusal{Outcome: "failed", Scope: &scope, Output: output, Directory: directory, Next: []suggestion{planCmd}}
	msg := sentence(err.Error())
	if ctx.Err() != nil {
		r.Outcome = "interrupted"
		if !strings.HasPrefix(msg, "Interrupted") {
			msg = "Interrupted: " + msg
		}
	}
	// Only the system's own error says the disk is full: a script's words
	// or a path that happens to contain them do not.
	if errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT) {
		msg += " The file system of " + output + " is full or over quota. Free space there or choose another --output, then prepare again."
	}
	if directory == "" {
		if !strings.Contains(strings.ToLower(msg), "nothing was published") {
			msg += " Nothing was published."
		}
		msg += " Earlier generations are kept."
	} else {
		msg += " Earlier generations are kept."
		r.Next = []suggestion{{"Inspect what this failed run left. It is not a successful backup.", "hive backup verify --input " + directory}, planCmd}
	}
	r.Error = msg
	return r
}

// sentence capitalizes a message and ends it with exactly one period.
func sentence(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimRight(s, ". ")
	if s == "" {
		return "Unknown error."
	}
	// A name such as main/notes or a path keeps its case: only a word
	// starts with a capital.
	if first, _, _ := strings.Cut(s, " "); !strings.ContainsAny(first, "/.:") {
		s = strings.ToUpper(s[:1]) + s[1:]
	}
	return s + "."
}

// checkOutput refuses an output root that overlaps the config, the
// settings, the service's socket folder or any storage of the host, in
// the plan's scope or not. Overlap is checked both ways, after resolving
// symbolic links.
func checkOutput(output, folder, settingsPath string, storage [][2]string) (string, error) {
	if fi, err := os.Lstat(output); err == nil && !fi.IsDir() {
		return "", fmt.Errorf("--output %s exists and is not a folder.", output)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", fmt.Errorf("--output %s: %w", output, err)
	}
	resolved := resolveExisting(output)
	// In a fixed order, so the same mistake gives the same answer.
	// The most specific first.
	guarded := append([][2]string{{folder, "the config folder"}}, storage...)
	if settingsPath != "" {
		guarded = append(guarded, [2]string{filepath.Dir(settingsPath), "Hive's settings folder"})
	}
	guarded = append(guarded, [2]string{"/run/hive", "Hive's runtime folder"},
		[2]string{plan.EtcDir, "Hive's settings and secrets"}, [2]string{filepath.Dir(plan.HomesDir), "Hive's zones and views"})
	for _, g := range guarded {
		for _, candidate := range []string{filepath.Clean(g[0]), resolveExisting(g[0])} {
			if overlaps(output, candidate) || overlaps(resolved, candidate) {
				return "", fmt.Errorf("--output %s overlaps %s (%s). Choose a separate folder you own.", output, g[1], g[0])
			}
		}
	}
	return output, nil
}

// resolveExisting resolves the links of the longest existing prefix.
func resolveExisting(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if real, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(real, rest)
		}
		if dir == filepath.Dir(dir) {
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
	}
}

func overlaps(a, b string) bool {
	return within(a, b) || within(b, a)
}

func within(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

// verifyDocument reports a checked generation.
type verifyDocument struct {
	Outcome string `json:"outcome"`
	Input   string `json:"input"`
	// ViaLatest: input is an output root, whose LATEST named the
	// generation that was checked (result.directory). Nothing else was.
	ViaLatest bool          `json:"viaLatest"`
	Result    backup.Result `json:"result"`
	// ConfigCheck is present only with --config.
	ConfigCheck *configCheck `json:"configCheck,omitempty"`
}

// configCheck compares a config folder with the digest a generation
// records. Match is true only when both digests are known and equal.
type configCheck struct {
	Folder   string `json:"folder"`
	Recorded string `json:"recordedSHA256"`
	Found    string `json:"foundSHA256,omitempty"`
	Match    bool   `json:"match"`
}

// backupVerify checks a generation on its own: no service, no installed
// settings, no script from the backup or from any configuration. With
// --config it also compares a config folder, read passively, with the
// digest the generation records.
func backupVerify(env Env, o options, _ []string) int {
	if o.input == "" {
		return usage(env, "hive backup verify needs --input DIR: a generation or the output root of hive backup prepare.")
	}
	input, err := filepath.Abs(o.input)
	if err != nil {
		return refuse(env, o, backupRefusal{Input: o.input, Error: err.Error()})
	}
	f := env.backup.withDefaults()
	ctx, stop := f.signalContext()
	defer stop()
	result, err := f.verify(ctx, input)
	if err != nil {
		outcome := "failed"
		if ctx.Err() != nil {
			outcome = "interrupted"
		}
		return refuse(env, o, backupRefusal{Outcome: outcome, Input: input, Error: err.Error()})
	}
	d := verifyDocument{Outcome: "verified", Input: input, Result: result, ViaLatest: filepath.Clean(result.Directory) != resolveExisting(input)}
	if o.config != "" {
		check, problems, err := compareConfig(o.config, result.ConfigSHA256)
		if err != nil {
			r := backupRefusal{Outcome: "failed", Input: input, Directory: result.Directory, ConfigCheck: check, Error: err.Error(), Problems: problems}
			if check != nil && check.Found != "" {
				r.Outcome = "mismatch"
			}
			return refuse(env, o, r)
		}
		d.ConfigCheck = check
	}
	if o.json {
		return document(env, d)
	}
	summary := "The manifest, file sizes and SHA-256 checksums match."
	if d.ConfigCheck != nil {
		summary = "The manifest, file sizes and SHA-256 checksums match, and so does the config folder."
	}
	look.Headline(env.Stdout, "VERIFIED", result.Directory, summary)
	fields := [][2]string{{"scope", scopeName(result.Scope)}, {"exports", strconv.Itoa(len(result.Exports))},
		{"files", strconv.Itoa(result.Files)}, {"bytes", strconv.FormatInt(result.Bytes, 10)},
		{"manifest sha256", result.ManifestSHA256}, {"config sha256", result.ConfigSHA256}}
	if !result.Created.IsZero() {
		fields = append(fields, [2]string{"created", result.Created.UTC().Format("2006-01-02 15:04:05 UTC")})
	}
	if d.ConfigCheck != nil {
		fields = append(fields, [2]string{"config folder", d.ConfigCheck.Folder + look.Muted(env.Stdout, " (same SHA-256)")})
	}
	if d.ViaLatest {
		fields = append([][2]string{{"selected by", filepath.Join(input, backup.LatestName)}}, fields...)
	}
	look.Fields(env.Stdout, fields)
	w := env.Stdout
	checked := "Checked: this one generation's manifest, its checksum and every exported file under data/."
	if len(result.Exports) == 0 {
		checked = "Checked: this one generation's manifest and its checksum. It holds no export, only the plan and storage metadata."
	}
	fmt.Fprintln(w, look.Prose(w, checked, 0))
	if d.ConfigCheck != nil {
		fmt.Fprintln(w, look.Prose(w, "The config folder holds the same files, backup scripts included, as when this generation was prepared. It was only read: nothing was applied or run.", 0))
	}
	if d.ViaLatest {
		fmt.Fprintln(w, look.Prose(w, "LATEST named this generation when it was read. Other generations of "+input+" were not checked.", 0))
	}
	fmt.Fprintln(w, look.Muted(w, look.Prose(w, "Not checked: data under files policies, images, secrets and host settings, which this generation does not hold. No script ran. Checksums detect damage, not tampering.", 0)))
	return exitDone
}

// compareConfig reads a config folder the way hive validate --offline
// does, confined to that folder, and compares its digest with recorded.
// It needs no service, settings or root, and runs nothing: backup scripts
// are read as bytes. A folder Hive cannot load never matches. The check is
// nil only when the folder cannot be named.
func compareConfig(folder, recorded string) (*configCheck, []string, error) {
	abs, err := filepath.Abs(folder)
	if err != nil {
		return nil, nil, fmt.Errorf("--config %s: %w", folder, err)
	}
	check := &configCheck{Folder: abs, Recorded: recorded}
	if !gitHash.MatchString(recorded) || len(recorded) != 64 {
		return check, nil, errors.New("The generation records no valid config digest, so no config folder can match it.")
	}
	root, err := os.OpenRoot(abs)
	if err != nil {
		return check, nil, fmt.Errorf("Cannot open the config folder %s: %w", abs, err)
	}
	defer root.Close()
	cfg, problems := config.Load(root.FS())
	if len(problems) > 0 {
		return check, problems, fmt.Errorf("The config folder %s is not a valid configuration, so it cannot match this generation. Fix it, or check out the recorded revision.", abs)
	}
	check.Found = cfg.BackupDigest()
	if check.Found != recorded {
		return check, nil, fmt.Errorf("The config folder %s differs from the one this generation recorded: its SHA-256 is %s, the generation's %s. A file, backup script or policy changed. The manifest's .plan.configRevision names the Git commit when one was recorded.", abs, check.Found, recorded)
	}
	check.Match = true
	return check, nil, nil
}

var gitHash = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// configRevision reads the commit of the config folder's Git checkout
// without running git: no hook, helper or repository config is executed.
// Only a full hexadecimal hash is ever reported. Uncommitted edits are
// not detected; the config digest is the authority.
func configRevision(folder string) string {
	for dir := folder; ; dir = filepath.Dir(dir) {
		gitDir := filepath.Join(dir, ".git")
		if fi, err := os.Lstat(gitDir); err == nil {
			if !fi.IsDir() {
				return ""
			}
			return headCommit(gitDir)
		}
		if dir == filepath.Dir(dir) {
			return ""
		}
	}
}

func headCommit(gitDir string) string {
	root, err := os.OpenRoot(gitDir)
	if err != nil {
		return ""
	}
	defer root.Close()
	head := readSmall(root, "HEAD", 4096)
	ref, symbolic := strings.CutPrefix(head, "ref: ")
	if !symbolic {
		return validHash(head)
	}
	if !strings.HasPrefix(ref, "refs/") || strings.Contains(ref, "..") || strings.ContainsAny(ref, "\\\x00") {
		return ""
	}
	if hash := validHash(readSmall(root, filepath.FromSlash(ref), 4096)); hash != "" {
		return hash
	}
	for line := range strings.SplitSeq(readSmall(root, "packed-refs", 4<<20), "\n") {
		if hash, name, ok := strings.Cut(line, " "); ok && name == ref {
			return validHash(hash)
		}
	}
	return ""
}

func validHash(s string) string {
	if s = strings.TrimSpace(s); gitHash.MatchString(s) {
		return s
	}
	return ""
}

// readSmall reads a regular file of the Git folder, up to limit. It never
// leaves the folder, follows a final link, or waits on a pipe or device.
func readSmall(root *os.Root, name string, limit int64) string {
	file, err := root.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return ""
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit {
		return ""
	}
	return strings.TrimRight(string(data), "\n")
}
