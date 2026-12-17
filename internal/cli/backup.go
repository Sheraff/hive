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
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/backup"
	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/wire"
)

// The backup commands work out a plan on the owner's side, from the local
// config and read-only answers of the service. Only the owner may back up
// or restore. The service receives logical store and image IDs, never an
// output path, a command or a script.

// backupFuncs are the planner, the generation functions and the service
// connection. Tests replace them. Nil fields are the real ones.
type backupFuncs struct {
	build   func(*config.Config, look.Storage, look.LiveStorage, look.Status, backup.Scope) backup.Plan
	stores  func(*config.Config, look.Storage) ([]backup.Store, error)
	prepare func(ctx context.Context, p backup.Plan, output string, allowStop bool, remote backup.Remote, recheck func(backup.Plan) error) (backup.Result, error)
	// prepareStream owns the channel fd from the call on, and closes it.
	prepareStream func(ctx context.Context, p backup.Plan, fd, bufferBytes int, allowStop bool, remote backup.Remote, recheck func(backup.Plan) error) (backup.Result, error)
	// channel checks fd before anything else of this process is opened.
	channel func(fd int) error
	verify  func(context.Context, string) (backup.Result, error)
	// A nil separate manifest means the stream's manifest comes first.
	verifyStream func(ctx context.Context, src, manifest io.Reader, expectedSHA256 string) (backup.Result, error)
	restore      func(ctx context.Context, input, receipt string, dryRun bool, local backup.Local, remote backup.Remote) (backup.RecoveryResult, error)
	// remote is the service, as the generation functions use it.
	remote   func(*client.Client) backup.Remote
	identity func() (identity, error)
	ctx      context.Context // the parent of the command's context
	// settle is the pause before an inconclusive plan is read again.
	settle time.Duration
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
	if f.stores == nil {
		f.stores = backup.ConfigStores
	}
	if f.prepare == nil {
		f.prepare = backup.Prepare
	}
	if f.prepareStream == nil {
		f.prepareStream = backup.PrepareStream
	}
	if f.channel == nil {
		f.channel = inheritedSocket
	}
	if f.verify == nil {
		f.verify = backup.Verify
	}
	if f.verifyStream == nil {
		f.verifyStream = backup.VerifyStream
	}
	if f.restore == nil {
		f.restore = backup.Restore
	}
	if f.remote == nil {
		f.remote = func(c *client.Client) backup.Remote { return c }
	}
	if f.identity == nil {
		f.identity = osIdentity
	}
	if f.ctx == nil {
		f.ctx = context.Background()
	}
	if f.settle == 0 {
		f.settle = time.Second
	}
	return f
}

// signalContext stops a long command on Ctrl-C, on systemd's or a
// scheduler's SIGTERM, and when its terminal goes away (SIGHUP).
func (f backupFuncs) signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(f.ctx, os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
}

// ownerProcess checks who runs the command before anything is read or
// asked: the owner, directly, never root.
func ownerProcess(env Env, f backupFuncs, verb string) (identity, error) {
	id, err := f.identity()
	if err != nil {
		return id, err
	}
	if env.Root || id.UID == 0 || id.EUID == 0 {
		return id, fmt.Errorf("hive %s never runs as root. Run it as the owner named in the settings, without sudo.", verb)
	}
	if id.UID != id.EUID {
		return id, fmt.Errorf("The real and effective users differ. Run hive %s directly as the owner.", verb)
	}
	return id, nil
}

// isOwner compares the process with the configured owner.
func isOwner(id identity, owner, verb string) error {
	if owner == "" || id.Name != owner {
		return fmt.Errorf("Only the configured owner (%s) may run hive %s. This process runs as %s.", orUnknown(owner), verb, id.Name)
	}
	return nil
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

// installedConfig is the installed configuration, read locally as the
// owner, with its declared storage.
type installedConfig struct {
	model    *reconcile.Model
	owner    string
	declared look.Storage
}

// readInstalled reads the settings and the config folder they name. Any
// problem is an error: backups never work from a partial picture.
func readInstalled(env Env) (installedConfig, error) {
	var in installedConfig
	var diag bytes.Buffer
	local := env.local()
	local.Stdout, local.Stderr = io.Discard, &diag
	set := reconcile.ReadSettings(local)
	if set.Err != nil {
		return in, fmt.Errorf("Cannot read %s: %w", env.SettingsPath, set.Err)
	}
	if set.Broken(local) {
		return in, errors.New(firstLine(diag.String(), "The settings file is invalid. See hive validate."))
	}
	m, ok := reconcile.Inspect(local, "", set, "")
	if !ok {
		return in, errors.New(firstLine(diag.String(), "The installed configuration is invalid. See hive validate."))
	}
	declared, ok := look.InspectStorage(m.Folder, m.Desired, "", "")
	if !ok {
		return in, errors.New("Cannot list the declared storage. See hive storage.")
	}
	in.model, in.owner, in.declared = m, set.Owner, declared
	return in, nil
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
	in, err := readInstalled(env)
	if err != nil {
		return g, err
	}
	m := in.model
	g.folder, g.owner = m.Folder, in.owner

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
	declared := in.declared
	live.Compare(declared)
	live.CompareViews(m.Desired)
	g.plan = f.build(m.Config, declared, live, status, scope)
	g.plan.ConfigRevision = configRevision(m.Folder)
	g.storage = hostStorage(m.Config, declared, g.plan)
	return g, nil
}

// gatherReviewed is gatherPlan with one retry for an inconclusive read. When
// the state of an app or zone could not be read, it reads every input
// again, once, and only that second reading counts. It never repeats a
// refusal that rests on a fact, nor an error.
func gatherReviewed(ctx context.Context, env Env, f backupFuncs, scope backup.Scope) (gathered, error) {
	g, err := gatherPlan(ctx, env, f, scope)
	if err != nil || !g.plan.Inconclusive() {
		return g, err
	}
	retry, cancel := context.WithTimeout(ctx, backup.ObservationRetry)
	defer cancel()
	pause := time.NewTimer(f.settle)
	defer pause.Stop()
	select {
	case <-retry.Done():
		if ctx.Err() != nil {
			return gathered{}, fmt.Errorf("Interrupted while planning: %w", ctx.Err())
		}
		return g, nil
	case <-pause.C:
	}
	again, err := gatherPlan(retry, env, f, scope)
	if retry.Err() != nil && ctx.Err() == nil {
		return g, nil // keep the original observation and its diagnosis
	}
	return again, err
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
	for _, s := range p.Stores {
		add(s.Zone, "", s.Path)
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
	// PlanSHA256 is the digest that prepare --expect-plan-sha256 takes.
	// A refused plan has none.
	PlanSHA256 string `json:"planSHA256,omitempty"`
	Outcome    string `json:"outcome"`
	// Code, Phase, Zone and App say which observed state refused the plan.
	Code   string       `json:"code,omitempty"`
	Phase  string       `json:"phase,omitempty"`
	Zone   string       `json:"zone,omitempty"`
	App    string       `json:"app,omitempty"`
	Config string       `json:"config"`
	Next   []suggestion `json:"next,omitempty"`
}

// backupRefusal is the one shape of every refusal and failure of the
// backup and recovery commands, before or after a plan exists.
type backupRefusal struct {
	Outcome       string `json:"outcome"`
	RecoveryPhase string `json:"recoveryPhase,omitempty"`
	// Code and Phase classify the refusal, when it has a known reason.
	// Zone, App and Artifact say what it concerns.
	Code     string          `json:"code,omitempty"`
	Phase    string          `json:"phase,omitempty"`
	Zone     string          `json:"zone,omitempty"`
	App      string          `json:"app,omitempty"`
	Artifact string          `json:"artifact,omitempty"`
	Timings  *backup.Timings `json:"timings,omitempty"`

	Scope   *backup.Scope `json:"scope,omitempty"`
	Input   string        `json:"input,omitempty"`
	Receipt string        `json:"receipt,omitempty"`
	Output  string        `json:"output,omitempty"`
	// Directory is a complete generation that a later step failed to
	// mark as LATEST. Empty when nothing was published.
	Directory string `json:"directory,omitempty"`
	// ConfigCheck is the comparison of hive backup verify --config.
	ConfigCheck *configCheck `json:"configCheck,omitempty"`
	// Stops are the interruptions a refused prepare would have made.
	Stops    []backup.Stop `json:"stops,omitempty"`
	Error    string        `json:"error"`
	Problems []string      `json:"problems,omitempty"`
	Next     []suggestion  `json:"next,omitempty"`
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
	if len(r.Stops) > 0 {
		writeStops(env.Stderr, r.Stops, nil)
	}
	writeBackupTimings(env.Stderr, r.Timings)
	printSuggestions(env.Stderr, r.Next)
	return exitRefused
}

// inspectFailure is the read-only command that shows the state behind a
// failure to plan.
func inspectFailure(f *backup.Failure) suggestion {
	cmd, what := "hive status", "the host"
	switch {
	case f.App != "":
		cmd, what = cmd+" --app "+f.App, "app "+f.App
	case f.Zone != "":
		cmd, what = cmd+" --zone "+f.Zone, "zone "+f.Zone
	}
	return suggestion{"See the current state of " + what + ".", cmd}
}

// A one-off command suggested after a review must keep the review's
// guard, including when the owner supplied it but forgot --allow-stop.
func prepareCommand(p backup.Plan, output, digest string) string {
	return prepareCommandTo(p, "--output "+backupPathArg(output), digest)
}

// prepareCommandTo takes the options that say where the generation goes.
func prepareCommandTo(p backup.Plan, target, digest string) string {
	cmd := "hive backup prepare " + scopeFlags(p.Scope)
	if len(p.Stops) > 0 {
		cmd += " --allow-stop"
	}
	return cmd + " " + target + " --expect-plan-sha256 " + digest
}

var plainBackupPath = regexp.MustCompile(`^[a-zA-Z0-9._/-]+$`)

// backupPathArg keeps a path in a suggested command one shell argument.
func backupPathArg(path string) string {
	if plainBackupPath.MatchString(path) {
		return path
	}
	return "'" + strings.ReplaceAll(path, "'", `'\''`) + "'"
}

func stoppedApps(stops []backup.Stop) int {
	n := 0
	for _, s := range stops {
		n += len(s.Apps)
	}
	return n
}

func stoppedZones(stops []backup.Stop) string {
	zones := make([]string, len(stops))
	for i, s := range stops {
		zones[i] = s.Zone
	}
	return strings.Join(zones, ", ")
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
	g, err := gatherReviewed(ctx, env, f, scope)
	if err != nil {
		return refuse(env, o, backupRefusal{Scope: &scope, Error: err.Error(), Code: "plan_blocked", Phase: backup.PhasePlan,
			Next: []suggestion{{"Check that the service runs and the configuration is valid.", "hive status"}}})
	}
	d := planDocument{Plan: g.plan, PlanSHA256: g.plan.SHA256(), Outcome: "planned", Config: g.folder}
	// Stable shapes for readers: an empty list, never null.
	d.Apps, d.Mounts, d.Stores, d.Stops, d.Problems = nonNil(d.Apps), nonNil(d.Mounts), nonNil(d.Stores), nonNil(d.Stops), nonNil(d.Problems)
	code := exitDone
	switch {
	case len(d.Problems) > 0:
		// Each problem names its own check. Only the plan applies to all.
		d.Outcome, code = "refused", exitRefused
		d.Code, d.Phase = "plan_blocked", backup.PhasePlan
		d.Next = []suggestion{{"Fix each problem as it says, then plan again.", "hive backup plan " + scopeFlags(scope)}}
		if why := d.Failure; why != nil {
			d.Code, d.Phase, d.Zone, d.App = why.Code, why.Phase, why.Zone, why.App
			d.Next = append([]suggestion{inspectFailure(why)}, d.Next...)
		}
	case len(d.Stops) > 0:
		d.Next = []suggestion{{fmt.Sprintf("Run this plan once. This stops %d app(s) in zone(s) %s until the copy ends.", stoppedApps(d.Stops), stoppedZones(d.Stops)), prepareCommand(d.Plan, "DIR", d.PlanSHA256)}}
	default:
		d.Next = []suggestion{{"Run this plan once to archive the data and images. No app stops.", prepareCommand(d.Plan, "DIR", d.PlanSHA256)}}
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

// storeRole says what a backup does with a store.
func storeRole(s backup.Store) string {
	switch {
	case s.Policy == backup.PolicyCold && s.Path != "":
		return "Hive copies " + s.Path + " while the zone is stopped"
	case s.Policy == backup.PolicyCold:
		return "Hive copies it while the zone is stopped"
	case s.Policy == backup.PolicyFiles && s.External:
		return "your backup tool captures " + s.Path
	case s.Policy == backup.PolicyFiles:
		return "Hive archives it while the app runs"
	case s.Policy == backup.PolicyDisposable && s.Path != "":
		return "left out, provide " + s.Path + " empty before restore"
	case s.Policy == backup.PolicyDisposable:
		return "left out, recreated empty"
	}
	return "?"
}

// restoreRole says what a restore does with a store.
func restoreRole(s backup.Store) string {
	switch {
	case s.Policy == backup.PolicyCold && s.Path != "":
		return "imported to " + s.Path + ", which must be absent or empty"
	case s.External:
		return "restored at " + s.Path + " by your recovery, named in the receipt"
	case s.Policy == backup.PolicyDisposable && s.Path != "":
		return "provide " + s.Path + " empty before restore"
	case s.Policy == backup.PolicyDisposable:
		return "created empty"
	}
	return "imported into a new, empty volume"
}

func writeStores(w io.Writer, stores []backup.Store, role func(backup.Store) string) {
	rows := make([][2]string, len(stores))
	for i, s := range stores {
		rows[i] = [2]string{s.ID, fmt.Sprintf("%-10s %s", s.Policy, role(s))}
	}
	look.Fields(w, rows)
}

// writeStops shows each interrupted zone, and marks the apps that are
// outside the selected scope: they stop too.
func writeStops(w io.Writer, stops []backup.Stop, inScope []backup.App) {
	look.Section(w, "Stops", "stopped together while cold data is copied")
	selected := map[string]bool{}
	for _, a := range inScope {
		selected[a.Zone+"/"+a.Name] = true
	}
	var rows [][2]string
	for _, s := range stops {
		names := make([]string, len(s.Apps))
		for i, a := range s.Apps {
			names[i] = a
			if inScope != nil && !selected[s.Zone+"/"+a] {
				names[i] += " (outside the scope)"
			}
		}
		rows = append(rows, [2]string{s.Zone, strings.Join(names, ", ")})
	}
	look.Fields(w, rows)
}

func writePlan(w io.Writer, d planDocument, scope backup.Scope) {
	state, summary := "READY", "Nothing blocks this backup plan. No app stops: Hive archives the data while apps run."
	if len(d.Stops) > 0 {
		summary = fmt.Sprintf("Nothing blocks this backup plan. It stops %d app(s) in %d zone(s) while it copies cold data: prepare needs --allow-stop.", stoppedApps(d.Stops), len(d.Stops))
	}
	if len(d.Problems) > 0 {
		state, summary = "REFUSED", fmt.Sprintf("%d problem(s) block this backup plan.", len(d.Problems))
	}
	look.Headline(w, state, "backup plan, "+scopeName(scope), summary)
	fields := [][2]string{{"config", d.Config}, {"config sha256", d.ConfigSHA256}}
	if d.ConfigRevision != "" {
		fields = append(fields, [2]string{"git revision", d.ConfigRevision + look.Muted(w, " (may not include uncommitted edits)")})
	}
	if d.PlanSHA256 != "" {
		fields = append(fields, [2]string{"plan sha256", d.PlanSHA256})
	}
	look.Fields(w, fields)
	if len(d.Apps) > 0 {
		look.Section(w, "Apps", "image archived by ID")
		var rows [][2]string
		for _, a := range d.Apps {
			rows = append(rows, [2]string{a.Zone + "/" + a.Name, orUnknown(a.ImageID)})
		}
		look.Fields(w, rows)
	}
	if len(d.Stops) > 0 {
		writeStops(w, d.Stops, d.Apps)
	}
	if len(d.Stores) > 0 {
		look.Section(w, "Data", "policy  what a backup does")
		writeStores(w, d.Stores, storeRole)
	}
	if len(d.Mounts) > 0 {
		look.Section(w, "Mounts", "store  source -> target")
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
			store := m.Store
			if store == "" {
				store = orUnknown(m.Policy)
			}
			rows = append(rows, [2]string{label, fmt.Sprintf("%s  %s %s", store, orUnknown(source), target)})
		}
		look.Fields(w, rows)
	}
	if len(d.Problems) > 0 {
		look.Section(w, "Problems", "")
		for _, p := range d.Problems {
			fmt.Fprintln(w, "  - "+look.Prose(w, p, 4))
		}
	}
	fmt.Fprintln(w, look.Muted(w, look.Prose(w, "A generation holds archives of the copied data, every running image and a manifest. Host paths that your backup tool captures are not in it. Protect secrets, registry access and host settings separately.", 0)))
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

// handoff is what the external backup program needs from a generation:
// which one to pin, the digest its receipt names, and the original host
// paths it must capture in the same run and later restore. Directory is
// empty for a streamed generation, which has no folder on this host.
type handoff struct {
	Generation     string          `json:"generation"`
	Directory      string          `json:"directory"`
	ManifestSHA256 string          `json:"manifestSHA256"`
	ConfigSHA256   string          `json:"configSHA256"`
	External       []externalInput `json:"external"`
}

// externalInput is one original host path, by store ID.
type externalInput struct {
	ID   string `json:"id"`
	Path string `json:"path"`
}

// handoffOf binds a result to the paths of the stores it names. Every
// external ID must be a store of stores: Hive never names a path it did
// not plan.
func handoffOf(r backup.Result, stores []backup.Store) (handoff, error) {
	h := handoff{Generation: r.Generation, Directory: r.Directory, ManifestSHA256: r.ManifestSHA256, ConfigSHA256: r.ConfigSHA256, External: []externalInput{}}
	for _, id := range r.External {
		i := slices.IndexFunc(stores, func(s backup.Store) bool { return s.ID == id })
		if i < 0 || !stores[i].External || stores[i].Path == "" {
			return h, fmt.Errorf("The generation names an external input %s that the plan does not.", id)
		}
		h.External = append(h.External, externalInput{ID: id, Path: stores[i].Path})
	}
	for _, s := range stores {
		if s.External && !slices.Contains(r.External, s.ID) {
			return h, fmt.Errorf("The generation leaves out the external input %s of the plan.", s.ID)
		}
	}
	return h, nil
}

func countImages(artifacts []backup.Artifact) int {
	n := 0
	for _, a := range artifacts {
		if strings.HasPrefix(a.ID, backup.ImageKey("")) {
			n++
		}
	}
	return n
}

func writeExternal(w io.Writer, inputs []externalInput) {
	if len(inputs) == 0 {
		return
	}
	look.Section(w, "External inputs", "your backup tool captures these paths")
	rows := make([][2]string, len(inputs))
	for i, e := range inputs {
		rows[i] = [2]string{e.ID, e.Path}
	}
	look.Fields(w, rows)
}

// directoryHandoff refuses a generation without its folder, the one thing
// that the backup program has to copy.
func directoryHandoff(r backup.Result, p backup.Plan) (handoff, error) {
	h, err := handoffOf(r, p.Stores)
	if err == nil && r.Directory == "" {
		err = errors.New("The generation does not name its folder.")
	}
	return h, err
}

// streamHandoff refuses a streamed result that names a folder, or that does
// not identify what was sent.
func streamHandoff(r backup.Result, p backup.Plan) (handoff, error) {
	h, err := handoffOf(r, p.Stores)
	switch {
	case err != nil:
		return h, err
	case r.Directory != "":
		return h, errors.New("The streamed generation names a folder on this host.")
	case r.Generation == "" || !sha256Hex.MatchString(r.ManifestSHA256):
		return h, errors.New("The streamed generation lacks its name or manifest SHA-256.")
	case r.ConfigSHA256 != p.ConfigSHA256:
		return h, errors.New("The streamed generation records another configuration than the plan.")
	}
	return h, nil
}

// prepareDocument reports a published or streamed generation.
type prepareDocument struct {
	Outcome        string       `json:"outcome"`
	Scope          backup.Scope `json:"scope"`
	Config         string       `json:"config"`
	ConfigSHA256   string       `json:"configSHA256"`
	ConfigRevision string       `json:"configRevision,omitempty"`
	// PlanSHA256 is the digest of the plan as it was before the stops.
	PlanSHA256 string `json:"planSHA256"`
	// Stops are the zones whose apps were stopped and started again.
	Stops   []backup.Stop   `json:"stops"`
	Timings *backup.Timings `json:"timings"`
	Result  backup.Result   `json:"result"`
	Handoff handoff         `json:"handoff"`
	Next    []suggestion    `json:"next"`
}

// onlyRestarted reports whether expected is before, except for the new
// containers of the apps that the capture stopped.
func onlyRestarted(before, expected backup.Plan) bool {
	if len(before.Apps) != len(expected.Apps) {
		return false
	}
	stopped := map[string]bool{}
	for _, s := range before.Stops {
		for _, a := range s.Apps {
			stopped[s.Zone+"/"+a] = true
		}
	}
	e := expected
	e.Apps = slices.Clone(expected.Apps)
	for i := range e.Apps {
		if stopped[e.Apps[i].Zone+"/"+e.Apps[i].Name] {
			e.Apps[i].ContainerID, e.Apps[i].StartedAt = before.Apps[i].ContainerID, before.Apps[i].StartedAt
		}
	}
	return before.SameInputs(e)
}

func backupPrepare(env Env, o options, _ []string) int {
	started := time.Now()
	scope, ok := backupScope(env, o, true)
	if !ok {
		return exitUsage
	}
	stream, problem := prepareTarget(o)
	if problem != "" {
		return usage(env, problem)
	}
	if slices.Contains(o.given, "--expect-plan-sha256") && !sha256Hex.MatchString(o.expectPlan) {
		return usage(env, "--expect-plan-sha256 needs the planSHA256 of hive backup plan: 64 lowercase hexadecimal digits.")
	}
	f := env.backup.withDefaults()
	beforeCapture := func(r backupRefusal) int {
		ms := time.Since(started).Milliseconds()
		r.Timings = &backup.Timings{PlanMS: ms, TotalMS: ms, Zones: []backup.ZoneTiming{}}
		r.Scope, r.Output, r.Phase = &scope, o.output, backup.PhasePlan
		return refuse(env, o, r)
	}
	fail := func(code string, err error, next ...suggestion) int {
		return beforeCapture(backupRefusal{Code: code, Error: err.Error(), Next: next})
	}
	output := "" // stays empty for a stream
	if !stream.on() {
		var err error
		if output, err = filepath.Abs(o.output); err != nil {
			return fail("invalid_output", err)
		}
	}
	// Who runs it is checked before anything is asked or read.
	id, err := ownerProcess(env, f, "backup prepare")
	if err != nil {
		return fail("permission_required", err)
	}
	if stream.on() {
		if err := f.channel(stream.fd); err != nil {
			return fail("invalid_stream", err)
		}
	}
	c := env.service()
	if c == nil && !o.json {
		asked(env, "backup prepare")
		return exitRefused
	}
	ctx, stop := f.signalContext()
	defer stop()
	before, err := gatherReviewed(ctx, env, f, scope)
	if err != nil {
		return fail("plan_blocked", err, suggestion{"Check that the service runs and the configuration is valid.", "hive status"})
	}
	if err := isOwner(id, before.owner, "backup prepare"); err != nil {
		return fail("permission_required", err)
	}
	planCmd := suggestion{"Review the plan and its problems.", "hive backup plan " + scopeFlags(scope)}
	if len(before.plan.Problems) > 0 {
		r := backupRefusal{Code: "plan_blocked", Error: "The backup plan has problems. Nothing was stopped or copied.",
			Problems: before.plan.Problems, Next: []suggestion{planCmd}}
		if why := before.plan.Failure; why != nil {
			r.Code, r.Phase, r.Zone, r.App = why.Code, why.Phase, why.Zone, why.App
			r.Next = append([]suggestion{inspectFailure(why)}, r.Next...)
		}
		return beforeCapture(r)
	}
	// Extra to every later comparison: it binds this run to the plan the
	// user reviewed. The stops it shows may differ, so it comes first.
	digest := before.plan.SHA256()
	if o.expectPlan != "" && digest != o.expectPlan {
		return beforeCapture(backupRefusal{Code: backup.CodePlanChanged,
			Error: "The backup plan is not the one with the SHA-256 given to --expect-plan-sha256. Configuration, images, containers or storage changed since, or the target differs. Nothing was stopped or copied.",
			Next:  []suggestion{{"Review the current plan and use its SHA-256.", planCmd.Command}}})
	}
	if len(before.plan.Stops) > 0 && !o.allowStop {
		allow := suggestion{"Allow these stops for this run.", prepareCommand(before.plan, output, digest)}
		if stream.on() {
			allow = suggestion{"Allow these stops for this run, from the program that passes the descriptor.", prepareCommandTo(before.plan, stream.flags(), digest)}
		}
		return beforeCapture(backupRefusal{Code: "permission_required", Stops: before.plan.Stops,
			Error: fmt.Sprintf("This backup stops %d app(s) in zone(s) %s while it copies cold data. Nothing was stopped or copied. Add --allow-stop to allow it.", stoppedApps(before.plan.Stops), stoppedZones(before.plan.Stops)),
			Next:  []suggestion{allow, planCmd}})
	}
	if !stream.on() {
		if output, err = checkOutput(output, before.folder, env.SettingsPath, before.storage); err != nil {
			return fail("invalid_output", err)
		}
	}
	recheck := func(expected backup.Plan) (err error) {
		// Fail closed, whatever happens here.
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("The final check failed: %v", r)
			}
		}()
		if ctx.Err() != nil {
			return fmt.Errorf("Interrupted before publication: %w", ctx.Err())
		}
		if !onlyRestarted(before.plan, expected) {
			return errors.New("The expected plan after the capture differs from the prepared one in more than the restarted apps.")
		}
		after, err := gatherReviewed(ctx, env, f, scope)
		switch {
		case err != nil:
			return &backup.Failure{Code: backup.CodeObservationFailed, Phase: "recheck", Cause: fmt.Errorf("Cannot recheck the plan: %w", err)}
		case after.plan.Failure != nil:
			why := *after.plan.Failure
			why.Phase = "recheck"
			return &why
		case len(after.plan.Problems) > 0:
			return fmt.Errorf("The plan has new problems: %s", after.plan.Problems[0])
		case after.folder != before.folder || after.owner != before.owner || !expected.SameInputs(after.plan):
			return expected.ChangeFailure(after.plan, "recheck", "Configuration, images, containers or storage changed during the backup")
		}
		if !stream.on() {
			if _, err := checkOutput(output, after.folder, env.SettingsPath, after.storage); err != nil {
				return err
			}
		}
		if ctx.Err() != nil {
			return fmt.Errorf("Interrupted before publication: %w", ctx.Err())
		}
		return nil
	}
	planMS := time.Since(started).Milliseconds()
	var finishProgress func()
	if !o.json {
		msg := "No app stops: archiving data and images while apps run. Ctrl-C cancels."
		if len(before.plan.Stops) > 0 {
			msg = fmt.Sprintf("Hive will stop %d app(s) in zone(s) %s for the cold copy and request a restart even if the copy fails. Ctrl-C cancels.", stoppedApps(before.plan.Stops), stoppedZones(before.plan.Stops))
			if stream.on() {
				msg += " It aborts the run when a stopped zone has waited 5 seconds in total for buffer space."
			}
		}
		fmt.Fprintln(env.Stderr, look.Muted(env.Stderr, look.Prose(env.Stderr, msg, 0)))
		ctx, finishProgress = prepareProgress(ctx, env.Stderr, stream.on())
	}
	var result backup.Result
	if stream.on() {
		result, err = f.prepareStream(ctx, before.plan, stream.fd, stream.bufferBytes(), o.allowStop, f.remote(c), recheck)
	} else {
		result, err = f.prepare(ctx, before.plan, output, o.allowStop, f.remote(c), recheck)
	}
	if result.Timings == nil {
		result.Timings = &backup.Timings{}
	}
	result.Timings.PlanMS, result.Timings.TotalMS = planMS, time.Since(started).Milliseconds()
	if finishProgress != nil {
		finishProgress()
	}
	if err != nil {
		return refuse(env, o, prepareFailure(ctx, scope, output, stream, result, err, planCmd))
	}
	result.Artifacts, result.External = nonNil(result.Artifacts), nonNil(result.External)
	var h handoff
	if stream.on() {
		h, err = streamHandoff(result, before.plan)
	} else {
		h, err = directoryHandoff(result, before.plan)
	}
	if err != nil {
		return refuse(env, o, prepareFailure(ctx, scope, output, stream, result, &backup.Failure{Code: "handoff_failed", Phase: "publish", Cause: err}, planCmd))
	}
	d := prepareDocument{Outcome: "prepared", Scope: scope, Config: before.folder, ConfigSHA256: before.plan.ConfigSHA256,
		ConfigRevision: before.plan.ConfigRevision, PlanSHA256: digest, Stops: nonNil(before.plan.Stops), Timings: result.Timings, Result: result, Handoff: h,
		Next: []suggestion{{"Check this generation again later, offline.", "hive backup verify --input " + backupPathArg(result.Directory)}}}
	if stream.on() {
		// The receiver decides when the backup is complete: there is
		// nothing on this host to verify or copy.
		d.Outcome, d.Next = "streamed", []suggestion{}
	}
	if o.json {
		return document(env, d)
	}
	w := env.Stdout
	if stream.on() {
		look.Headline(w, "STREAMED", result.Generation, "Hive sent every archive and the manifest to the receiving program.")
	} else {
		look.Headline(w, "PREPARED", result.Directory, "Copy this generation off the host, with the external inputs of the same run.")
	}
	fields := [][2]string{{"scope", scopeName(scope)}, {"generation", result.Generation}, {"manifest sha256", result.ManifestSHA256},
		{"config sha256", d.ConfigSHA256}, {"plan sha256", d.PlanSHA256}}
	if d.ConfigRevision != "" {
		fields = append(fields, [2]string{"git revision", d.ConfigRevision})
	}
	fields = append(fields, [2]string{"archives", fmt.Sprintf("%d, %d of them images", len(result.Artifacts), countImages(result.Artifacts))},
		[2]string{"files", strconv.Itoa(result.Files)}, [2]string{"bytes", strconv.FormatInt(result.Bytes, 10)})
	if len(d.Stops) > 0 {
		fields = append(fields, [2]string{"stopped", fmt.Sprintf("%d app(s) in zone(s) %s, started again", stoppedApps(d.Stops), stoppedZones(d.Stops))})
	}
	look.Fields(w, fields)
	writeBackupTimings(w, d.Timings)
	writeExternal(w, h.External)
	note := "Pin this folder, not LATEST, which a later run moves. A restore needs a receipt that names this generation, its manifest SHA-256 and every external input above, once restored."
	if stream.on() {
		note = "Hive kept no copy on this host. This is not a finished backup until the receiving program has stored and read back every archive and the manifest, with the external inputs of the same run."
	}
	fmt.Fprintln(w, look.Muted(w, look.Prose(w, note, 0)))
	printSuggestions(w, d.Next)
	return exitDone
}

// prepareFailure describes a failed or interrupted prepare. Earlier
// generations are never touched. A run can still leave a complete
// generation when only moving LATEST failed: it is named for inspection,
// never recommended for use, since this run did not succeed. A failed
// stream leaves nothing here, but its receiver may hold a part of it.
func prepareFailure(ctx context.Context, scope backup.Scope, output string, stream streamTarget, result backup.Result, err error, planCmd suggestion) backupRefusal {
	directory := result.Directory
	r := backupRefusal{Outcome: "failed", Scope: &scope, Output: output, Directory: directory, Timings: result.Timings, Next: []suggestion{planCmd}}
	why, _ := errors.AsType[*backup.Failure](err)
	if why != nil {
		r.Code, r.Phase, r.Zone, r.App, r.Artifact = why.Code, why.Phase, why.Zone, why.App, why.Artifact
	} else if ctx.Err() == nil {
		r.Code, r.Phase = "capture_failed", "capture"
	}
	msg := sentence(err.Error())
	if ctx.Err() != nil {
		r.Outcome = "interrupted"
		if !strings.HasPrefix(msg, "Interrupted") {
			msg = "Interrupted: " + msg
		}
	}
	// Only the system's own error says the disk is full: an app's words
	// or a path that happens to contain them do not.
	if !stream.on() && (errors.Is(err, syscall.ENOSPC) || errors.Is(err, syscall.EDQUOT)) {
		msg += " The file system of " + output + " is full or over quota. Free space there or choose another --output, then prepare again."
	}
	if stream.on() {
		msg += " This run is not a backup: discard what the receiving program got from it."
		r.Directory = ""
		r.Next = []suggestion{{streamAdvice(r.Code, stream), planCmd.Command}}
	} else if directory == "" {
		if !strings.Contains(strings.ToLower(msg), "nothing was published") {
			msg += " Nothing was published."
		}
		msg += " Earlier generations are kept."
	} else {
		msg += " Earlier generations are kept."
		r.Next = []suggestion{{"Inspect what this failed run left. It is not a successful backup.", "hive backup verify --input " + backupPathArg(directory)}, planCmd}
	}
	if why != nil && (why.App != "" || why.Zone != "") {
		r.Next = append([]suggestion{inspectFailure(why)}, r.Next...)
	}
	switch {
	case r.Timings == nil || r.Timings.Zones == nil:
		r.Next = append([]suggestion{{"Check that every stopped app runs again.", "hive status"}}, r.Next...)
	case len(r.Timings.Zones) == 0:
		if !strings.Contains(strings.ToLower(msg), "nothing was stopped") && !strings.Contains(strings.ToLower(msg), "nothing was copied or stopped") {
			msg += " Hive did not stop any apps."
		}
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
// settings, nothing run from the backup or from any configuration. With
// --config it also compares a config folder, read passively, with the
// digest the generation records. With --input - the generation is a tar on
// standard input, and nothing of it is written.
func backupVerify(env Env, o options, _ []string) int {
	if o.input == "" {
		return usage(env, "hive backup verify needs --input DIR for a generation or output root, or --input - for a tar stream.")
	}
	if problem := streamProblem(o); problem != "" {
		return usage(env, problem)
	}
	stream := o.input == streamInput
	input := o.input
	if !stream {
		var err error
		if input, err = filepath.Abs(o.input); err != nil {
			return refuse(env, o, backupRefusal{Input: o.input, Error: err.Error()})
		}
	}
	f := env.backup.withDefaults()
	ctx, stop := f.signalContext()
	defer stop()
	var result backup.Result
	var err error
	if stream {
		result, err = verifyInput(ctx, env, f, o)
	} else {
		result, err = f.verify(ctx, input)
	}
	if err != nil {
		outcome := "failed"
		if ctx.Err() != nil {
			outcome = "interrupted"
		}
		return refuse(env, o, backupRefusal{Outcome: outcome, Input: input, Error: err.Error()})
	}
	result.Artifacts, result.External = nonNil(result.Artifacts), nonNil(result.External)
	d := verifyDocument{Outcome: "verified", Input: input, Result: result, ViaLatest: !stream && filepath.Clean(result.Directory) != resolveExisting(input)}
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
	w := env.Stdout
	title, summary := result.Directory, "The manifest and every archive match."
	if d.ConfigCheck != nil {
		summary = "The manifest and every archive match, and so does the config folder."
	}
	if stream {
		title = "standard input"
	}
	look.Headline(w, "VERIFIED", title, summary)
	fields := [][2]string{{"scope", scopeName(result.Scope)}, {"generation", result.Generation},
		{"archives", fmt.Sprintf("%d, %d of them images", len(result.Artifacts), countImages(result.Artifacts))},
		{"files", strconv.Itoa(result.Files)}, {"bytes", strconv.FormatInt(result.Bytes, 10)},
		{"manifest sha256", result.ManifestSHA256}, {"config sha256", result.ConfigSHA256}}
	if !result.Created.IsZero() {
		fields = append(fields, [2]string{"created", result.Created.UTC().Format("2006-01-02 15:04:05 UTC")})
	}
	if len(result.External) > 0 {
		fields = append(fields, [2]string{"external inputs", strings.Join(result.External, ", ")})
	}
	if d.ConfigCheck != nil {
		fields = append(fields, [2]string{"config folder", d.ConfigCheck.Folder + look.Muted(w, " (same SHA-256)")})
	}
	if d.ViaLatest {
		fields = append([][2]string{{"selected by", filepath.Join(input, backup.LatestName)}}, fields...)
	}
	look.Fields(w, fields)
	fmt.Fprintln(w, look.Prose(w, "Checked: this one generation's manifest, its checksum, and the size, SHA-256 and contents of every archive, images included.", 0))
	if d.ConfigCheck != nil {
		fmt.Fprintln(w, look.Prose(w, "The config folder holds the same files and policies as when this generation was prepared. It was only read: nothing was applied or run.", 0))
	}
	if d.ViaLatest {
		fmt.Fprintln(w, look.Prose(w, "LATEST named this generation when it was read. Other generations of "+input+" were not checked.", 0))
	}
	limits := "Not checked: the external inputs your backup tool holds, secrets and host settings. Nothing ran. Checksums detect damage, not tampering."
	if stream {
		fmt.Fprintln(w, look.Prose(w, "The manifest has the SHA-256 you expected. Nothing from the stream was saved.", 0))
		limits = "Not checked: the external inputs your backup tool holds, secrets and host settings. Nothing ran. This result is only as trustworthy as the source of that SHA-256."
	}
	fmt.Fprintln(w, look.Muted(w, look.Prose(w, limits, 0)))
	return exitDone
}

// verifyInput checks the generation on standard input. The separate
// manifest, when there is one, is opened before anything of it is read.
func verifyInput(ctx context.Context, env Env, f backupFuncs, o options) (backup.Result, error) {
	if env.Stdin == nil {
		return backup.Result{}, errors.New("There is no standard input to read.")
	}
	var manifest io.Reader // stays nil, not a nil *os.File, without one
	var file *os.File
	if o.manifest != "" {
		var err error
		if file, err = openPlain(o.manifest); err != nil {
			return backup.Result{}, fmt.Errorf("Cannot read --manifest %s: %w. Save the manifest in a regular file first.", o.manifest, err)
		}
		manifest = file
	}
	return untilDone(ctx, func() (backup.Result, error) {
		if file != nil {
			defer file.Close()
		}
		return f.verifyStream(ctx, env.Stdin, manifest, o.expectManifest)
	})
}

// openPlain opens a regular file for reading. It never follows a final
// link, or waits on a pipe or device.
func openPlain(name string) (*os.File, error) {
	file, err := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		// Only the wording: the open itself refused the link.
		if info, lerr := os.Lstat(name); lerr == nil && info.Mode()&fs.ModeSymlink != 0 {
			return nil, errors.New("it is a symbolic link")
		}
		return nil, err
	}
	info, err := file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("it is not a regular file")
	}
	if err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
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

// compareConfig reads a config folder the way hive validate --offline
// does, confined to that folder, and compares its digest with recorded.
// It needs no service, settings or root, and runs nothing. A folder Hive
// cannot load never matches. The check is nil only when the folder cannot
// be named.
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
		return check, nil, fmt.Errorf("The config folder %s differs from the one this generation recorded: its SHA-256 is %s, the generation's %s. A file or policy changed. The manifest's .plan.configRevision names the Git commit when one was recorded.", abs, check.Found, recorded)
	}
	check.Match = true
	return check, nil, nil
}

// sha256Hex matches the digests printed in the plan and handoff.
var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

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
