// Package cli is the hive command: it reads the command line, calls the
// packages that do the work, and prints what they found in plain sentences.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/ports"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Exit statuses.
const (
	exitDone    = 0
	exitRefused = 1
	exitUsage   = 2
)

// Env is everything the command touches outside itself. Tests replace it.
type Env struct {
	command        string // Resolved public command, for precise usage advice.
	Stdout, Stderr io.Writer
	Getenv         func(string) string // Optional terminal hints. Nil means plain output.
	// Stdin supplies the prune confirmation or a backup tar for verification.
	Stdin io.Reader
	// SettingsPath is the program's settings file.
	SettingsPath string
	// ResolvConf is the file that names the machine's own DNS servers
	// (/etc/resolv.conf). "hive setup" reads it when the settings name no
	// DNS server for the zones yet, and so does a dry run on a machine
	// where hive is not set up. Empty: there is no such file.
	ResolvConf string
	// State reads the machine.
	State state.Reader
	// InspectLocal reads only the ID and exposed ports of an owner build.
	InspectLocal func(plan.Owner, string) (string, error)
	// Machine changes it. Only "hive apply" and "hive prune" use it.
	Machine execute.Machine
	// Root says that the command runs as root.
	Root bool

	// Socket is where hive's service listens. When the socket is there,
	// everything that touches the machine is asked of the service, and
	// State and Machine are not used. Empty: there is no service to ask,
	// and the command acts on the machine itself, without a word about
	// it; that is the service carrying out a command, and the tests.
	Socket string
	// Install sets hive up on the machine. Only "hive setup" uses it.
	Install func(execute.Setup, func(line string)) error
	// Serve runs hive's service until it is stopped, and returns the exit
	// status. Only "hive serve" uses it, which systemd starts.
	Serve func() int
	// Checks makes the checks of "hive check" on the machine itself, for
	// "hive apply" to end with. fresh names the hostnames that the proxy
	// was just given. compared is the comparison of the machine with the
	// config that the apply made after its last change, a moment ago: the
	// checks read it and do not compare a second time. Nil: apply ends
	// without them.
	Checks func(fresh []string, compared *diff.Result) (look.Report, error)
	// Adapt gives Caddy's own reading of a set of the proxy's files, from a
	// copy of them. List and validate can ask about separate sites
	// concurrently. Status asks the service. Nil: Caddy cannot be asked.
	Adapt proxy.Adapter

	// backup replaces the backup planner, runner, identity and context
	// in tests. Zero: the real ones.
	backup backupFuncs
}

// service returns the way to hive's service, or nil when the service is
// not set up on this machine.
func (env Env) service() *client.Client {
	if env.Socket == "" {
		return nil
	}
	if c := client.New(env.Socket); c.Present() {
		return c
	}
	return nil
}

// direct says that the command acts on the machine itself because there
// is no service: it reads it (a dry run), or changes it. It says nothing
// where no service is expected.
func (env Env) direct(changes bool) {
	if env.Socket == "" {
		return
	}
	does := "reads the machine directly"
	if changes {
		does = "changes the machine directly"
	}
	look.Warn(env.Stderr, fmt.Sprintf("hive's service is not set up on this machine (there is no socket %s): this command %s, which needs root. \"sudo hive setup\" sets the service up.", env.Socket, does))
}

// options is the command line, read.
type options struct {
	compareService bool
	app            appOptions
	args           []string // what is not an option
	config         string
	scope          string
	newVolumes     []string
	refresh        bool
	dryRun         bool
	all, signal    bool
	writable       bool
	appName, share string
	zones          []string
	next           bool
	help           bool
	live           bool
	failures       bool

	watch, json, follow, change, offline, plain bool
	// noDNSCheck lets "hive apply" give the proxy a hostname that does not
	// resolve to this machine.
	noDNSCheck                               bool
	lines, since, interval, owner            string
	revision, timeout, digest, releaseDigest string
	path, expect                             string
	output, input, receipt                   string
	// expectPlan is the planSHA256 that "hive backup prepare" must find.
	expectPlan string
	// manifest and expectManifest are the separate manifest, and the
	// SHA-256 of the manifest, for "hive backup verify --input -".
	manifest, expectManifest string
	// allowStop lets "hive backup prepare" stop the apps of a zone while
	// it copies cold data.
	allowStop bool
	// recovery has "hive setup" hold every app until a restore is
	// released.
	recovery bool
	shareAt  string
	// dns is what "hive setup --dns" was given: addresses separated by
	// spaces. It may be empty on purpose; given says whether it was said.
	dns string
	// memory is what "hive setup --memory" was given.
	memory string
	// given are the options as they were written, to refuse those that
	// the command does not have.
	given []string
}

// command is one command of hive: what carries it out, its help, and the
// options it takes. "hive help" is not among them (Run).
type command struct {
	run     func(env Env, o options, rest []string) int
	help    string
	options []string
}

var commands = map[string]command{
	"new":              {newCommand, helpNew, []string{"--app", "--config", "--offline", "--zone", "--image", "--local-image", "--host", "--port", "--health", "--health-command", "--volume", "--volume-name", "--env", "--private", "--updates", "--zone-network", "--after", "--dry-run", "--json"}},
	"validate":         {validate, helpValidate, []string{"--config", "--offline", "--json"}},
	"apply":            {apply, helpApply, []string{"--dry-run", "--config", "--no-dns-check", "--json", "--app", "--share", "--zone", "--all", "--require-new-volume", "--refresh"}},
	"prune":            {prune, helpPrune, []string{"--zone"}},
	"ports":            {portsCommand, helpPorts, []string{"--app", "--zone", "--config", "--offline", "--next", "--json"}},
	"storage":          {storageCommand, helpStorage, []string{"--app", "--zone", "--config", "--offline", "--json", "--live"}},
	"share":            {shareCommand, helpShare, []string{"--app", "--config", "--offline", "--dry-run", "--json", "--at", "--writable"}},
	"list":             {listCommand, helpList, []string{"--app", "--zone", "--config", "--offline", "--json"}},
	"diagnose":         {diagnose, helpDiagnose, []string{"--app", "--zone", "--path", "--host", "--expect", "--json"}},
	"history":          {history, helpHistory, []string{"--app", "--zone", "-n", "--json"}},
	"wait":             {waitCommand, helpWait, []string{"--app", "--zone", "--revision", "--digest", "--release-digest", "--timeout", "--json"}},
	"status":           {status, helpStatus, []string{"--app", "--zone", "--watch", "--json", "--interval"}},
	"logs":             {logs, helpLogs, []string{"--app", "--zone", "-n", "--since", "-f"}},
	"check":            {check, helpCheck, []string{"--failures", "--json"}},
	"setup":            {setup, helpSetup, []string{"--owner", "--config", "--dns", "--memory", "--change", "--recovery"}},
	"release":          {nil, helpRelease, nil},
	"release status":   {releaseCommand("recovery"), helpReleaseStatus, []string{"--app", "--zone", "--json"}},
	"release hold":     {releaseCommand("hold"), helpReleaseHold, []string{"--app", "--json"}},
	"release resume":   {releaseCommand("resume"), helpReleaseResume, []string{"--app", "--json"}},
	"release retry":    {releaseCommand("retry"), helpReleaseRetry, []string{"--app", "--json", "--release-digest"}},
	"release rollback": {releaseCommand("rollback"), helpReleaseRollback, []string{"--app", "--json", "--release-digest"}},
	"release restore":  {releaseCommand("restore"), helpReleaseRestore, []string{"--app", "--json"}},
	"release replace":  {releaseCommand("replace"), helpReleaseReplace, []string{"--app", "--json"}},
	"release retire":   {releaseCommand("retire"), helpReleaseRetire, []string{"--app", "--json"}},
	"restart":          {restart, helpRestart, []string{"--app", "--json"}},
	"release update":   {update, helpReleaseUpdate, []string{"--app", "--signal", "--all", "--zone", "--dry-run", "--config", "--offline", "--json"}},
	"shell":            {shell, helpShell, []string{"--app"}},
	"version":          {version, helpVersion, []string{"--service", "--json"}},
	"backup":           {nil, helpBackup, nil},
	"backup plan":      {backupPlan, helpBackupPlan, []string{"--app", "--zone", "--all", "--json"}},
	"backup prepare":   {backupPrepare, helpBackupPrepare, []string{"--app", "--zone", "--all", "--allow-stop", "--expect-plan-sha256", "--output", "--json"}},
	"backup verify":    {backupVerify, helpBackupVerify, []string{"--input", "--expect-manifest-sha256", "--manifest", "--config", "--json"}},
	"backup restore":   {backupRestore, helpBackupRestore, []string{"--input", "--receipt", "--dry-run", "--json"}},
	"recovery":         {nil, helpRecovery, nil},
	"recovery release": {recoveryRelease, helpRecoveryRelease, []string{"--dry-run", "--json"}},
	// Hidden from the owner index. systemd starts the
	// service (hive.service), and "hive check" runs the probe inside a
	// zone, to see what the zone can reach.
	"serve": {help: helpServe, run: func(env Env, _ options, rest []string) int {
		if env.Serve == nil || len(rest) > 0 {
			return usage(env, "hive serve is hive's service. systemd starts it: see \"hive setup --help\".")
		}
		return env.Serve()
	}},
	"select-release": {help: helpSelectRelease, run: func(env Env, _ options, rest []string) int {
		if err := execute.SelectRelease(rest); err != nil {
			return failed(env, err)
		}
		return exitDone
	}},
	"probe": {help: helpProbe, run: func(env Env, _ options, rest []string) int {
		probe.Run(env.Stdout, rest)
		return exitDone
	}},
}

// parse reads the options, wherever they are among the arguments. After
// "--" or the beginning of a shell command, the rest belongs to the child.
func parse(args []string) (options, error) {
	var o options
	// One table per kind. The command list above decides where each
	// option is legal, including options written before the verb.
	flags := map[string]*bool{
		"--help": &o.help, "--plain": &o.plain, "--watch": &o.watch, "-f": &o.follow,
		"--json": &o.json, "--service": &o.compareService, "--change": &o.change,
		"--private": &o.app.private, "--zone-network": &o.app.network,
		"--offline": &o.offline, "--dry-run": &o.dryRun, "--live": &o.live,
		"--next": &o.next, "--no-dns-check": &o.noDNSCheck, "--refresh": &o.refresh,
		"--all": &o.all, "--signal": &o.signal, "--writable": &o.writable, "--failures": &o.failures,
		"--allow-stop": &o.allowStop, "--recovery": &o.recovery,
	}
	values := map[string]*string{
		"--app": &o.appName, "--share": &o.share,
		"--config": &o.config,
		"--host":   &o.app.host, "--port": &o.app.port, "--image": &o.app.image, "--local-image": &o.app.localImage, "--updates": &o.app.updates,
		"--health": &o.app.health, "--health-command": &o.app.command,
		"--after":    &o.app.after,
		"--revision": &o.revision, "--digest": &o.digest, "--release-digest": &o.releaseDigest, "--timeout": &o.timeout,
		"--path": &o.path, "--expect": &o.expect, "--at": &o.shareAt,
		"--output": &o.output, "--input": &o.input, "--receipt": &o.receipt, "--expect-plan-sha256": &o.expectPlan,
		"--expect-manifest-sha256": &o.expectManifest, "--manifest": &o.manifest,
		"-n": &o.lines, "--since": &o.since, "--interval": &o.interval,
		"--owner": &o.owner, "--dns": &o.dns, "--memory": &o.memory,
	}
	// Keep each name next to the mount it names. For a single volume
	// the former name-first spelling is still unambiguous.
	var leadingName string
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if len(o.args) == 1 && o.args[0] == "shell" && o.appName != "" && !strings.HasPrefix(arg, "-") {
			o.args = append(o.args, args[i:]...)
			break
		}
		if arg == "--" {
			o.args = append(o.args, args[i+1:]...)
			break
		}
		name, attached, has := strings.Cut(arg, "=")
		if !strings.HasPrefix(arg, "--") {
			name, attached, has = arg, "", false
			if strings.HasPrefix(arg, "-n") && len(arg) > 2 {
				name, attached, has = "-n", arg[2:], true
			}
		}
		switch name {
		case "-h":
			name = "--help"
		case "-w":
			name = "--watch"
		case "--follow":
			name = "-f"
		case "--lines":
			name = "-n"
		}
		repeated := name == "--zone" || name == "--volume" || name == "--volume-name" || name == "--env" || name == "--require-new-volume"
		if !repeated && slices.Contains(o.given, name) || name == "--plain" && o.plain {
			return o, fmt.Errorf("%s was given twice.", name)
		}
		if flag := flags[name]; flag != nil {
			if has {
				return o, fmt.Errorf("%s takes no value.", name)
			}
			*flag = true
			if name == "--help" || name == "--plain" {
				continue
			}
		} else if field := values[name]; field != nil || repeated {
			if !has && i+1 < len(args) && !strings.HasPrefix(args[i+1], "--") && args[i+1] != "-h" {
				i++
				attached, has = args[i], true
			}
			if err := optionValue(name, attached, has); err != nil {
				return o, err
			}
			switch name {
			case "--zone":
				if slices.Contains(o.zones, attached) {
					return o, fmt.Errorf("Zone %q was given twice.", attached)
				}
				o.zones = append(o.zones, attached)
				o.app.zone = attached
			case "--volume":
				if leadingName != "" && len(o.app.volumes) != 0 {
					return o, errors.New("For multiple volumes, put each --volume-name after the --volume it names.")
				}
				o.app.volumes = append(o.app.volumes, config.DraftVolume{Target: attached, Name: leadingName})
			case "--volume-name":
				n := len(o.app.volumes)
				if n == 0 && leadingName == "" {
					leadingName = attached
				} else if n > 0 && o.app.volumes[n-1].Name == "" {
					o.app.volumes[n-1].Name = attached
				} else {
					return o, errors.New("Use one --volume-name per --volume. Put each name after its mount path.")
				}
			case "--env":
				o.app.env = append(o.app.env, attached)
			case "--require-new-volume":
				if slices.Contains(o.newVolumes, attached) {
					return o, fmt.Errorf("--require-new-volume was given twice for %s.", attached)
				}
				o.newVolumes = append(o.newVolumes, attached)
			default:
				*field = attached
			}
		} else {
			if name == "--scope" {
				return o, errors.New("Choose --app APP or --share APP/NAME for the same guard. Review the entire plan before applying.")
			}
			if strings.HasPrefix(arg, "-") && arg != "-" {
				return o, fmt.Errorf("Unknown option %s.", name)
			}
			o.args = append(o.args, arg)
			continue
		}
		o.given = append(o.given, name)
	}
	if len(o.zones) > 1 && (len(o.args) == 0 || o.args[0] != "prune") {
		return o, errors.New("Choose one --zone. Only hive prune accepts multiple zones.")
	}
	return o, nil
}

// Keep empty --dns= distinct from a missing argument. In particular,
// a missing value must never swallow the next --dry-run or --help.
func optionValue(name, value string, given bool) error {
	switch name {
	case "--config":
		if value == "" || strings.HasPrefix(value, "--") {
			return errors.New("--config needs a folder after it.")
		}
	case "--app", "--zone":
		if given && value != "" && !zone.ValidName(value) {
			return fmt.Errorf("Invalid %s name %q. Use %s.", name, value, zone.NameRule)
		}
	case "--require-new-volume":
		if !config.ValidNewVolume(value) {
			return errors.New("--require-new-volume needs one simple volume name. See hive new --help.")
		}
	case "--share":
		if !reconcile.ValidScope("share:" + value) {
			return errors.New("--share needs APP/NAME. Use the app and folder names shown by hive storage.")
		}
	}
	// Setup gives a specific error for an explicitly empty memory limit.
	if !given || (value == "" && name != "--dns" && name != "--memory") {
		return fmt.Errorf("%s needs a value after it.", name)
	}
	return nil
}

// Run validates the entire invocation before touching the configured host.
func Run(args []string, env Env) int {
	if len(args) == 1 && args[0] == "--version" || len(args) == 2 && slices.Contains(args, "--version") && slices.Contains(args, "--plain") {
		env.presentation(options{plain: len(args) == 2}, "version")
		return version(env, options{}, nil)
	}
	o, err := parse(args)
	verb, rest := commandName(o.args)
	if _, ok := commands[verb]; ok {
		env.command = verb
	} else if group, _, ok := strings.Cut(verb, " "); ok && grouped(group) {
		env.command = group
	}
	if verb == "release update" && o.signal {
		env.command = "release update --signal"
	}
	if err != nil {
		if o.json || requests(args, "--json") {
			return jsonUsage(env, err.Error())
		}
		o.plain = o.plain || requests(args, "--plain", "--signal", "--next")
		env.presentation(o, verb)
		return usage(env, err.Error())
	}
	env.presentation(o, verb)
	if o.help || verb == "help" || grouped(verb) && len(o.given) == 0 {
		page, problem := helpPage(o, verb, rest)
		if problem != "" {
			if o.json {
				return jsonUsage(env, problem)
			}
			return usage(env, problem)
		}
		if o.json {
			return document(env, map[string]any{"ok": true, "outcome": "help", "help": page})
		}
		printHelp(env.Stdout, page)
		return exitDone
	}
	if len(args) == 0 || len(args) == 1 && o.plain {
		printHelp(env.Stdout, helpStart)
		return exitDone
	}
	if o.json {
		return jsonCommand(env, o, verb, rest)
	}
	return dispatch(env, o, verb, rest)
}

// commandName consumes only the command path, never a target.
func commandName(words []string) (string, []string) {
	if len(words) == 0 {
		return "", nil
	}
	if grouped(words[0]) && len(words) > 1 {
		return words[0] + " " + words[1], words[2:]
	}
	return words[0], words[1:]
}

// grouped says that a command is a group of actions.
func grouped(word string) bool {
	return word == "release" || word == "backup" || word == "recovery"
}

func unknownCommand(verb string) string {
	if verb == "" {
		return "Name a command."
	}
	if guides[verb] != "" {
		return fmt.Sprintf("%s is a help topic. Run hive help %s.", verb, verb)
	}
	if _, exists := commands["release "+verb]; exists {
		return fmt.Sprintf("Use hive release %s --help to see the new syntax.", verb)
	}
	if group, sub, ok := strings.Cut(verb, " "); ok && grouped(group) {
		return fmt.Sprintf("Unknown %s action %q. See hive %s --help.", group, sub, group)
	}
	return fmt.Sprintf("There is no command %q.", verb)
}

func dispatch(env Env, o options, verb string, rest []string) int {
	c, known := commands[verb]
	if !known {
		return usage(env, unknownCommand(verb))
	}
	if c.run == nil {
		return usage(env, fmt.Sprintf("Choose an action. See hive %s --help.", verb))
	}
	if o.offline && verb == "apply" {
		return usage(env, "Even a preview needs target state. For an isolated file check use hive validate --offline --config DIR.")
	}
	for _, flag := range o.given {
		if !slices.Contains(c.options, flag) {
			return usage(env, fmt.Sprintf("hive %s has no option %s.", verb, flag))
		}
	}
	if slices.Contains(o.given, "--volume-name") && len(o.app.volumes) == 0 {
		return usage(env, "--volume-name needs a --volume path.")
	}
	if o.offline && o.config == "" && !o.live {
		return usage(env, "--offline requires --config DIR. Specify an isolated configuration folder.")
	}
	// Preserve the typed operation used by the socket service. A missing
	// selector must never be treated as permission to apply the whole plan.
	switch verb {
	case "apply":
		if len(rest) > 0 || !oneSelector(o.all, o.appName, o.share, o.app.zone) {
			return usage(env, "Choose exactly one target for hive apply. Use --app APP, --share APP/NAME or --zone ZONE to refuse unrelated changes, or --all for the whole host.")
		}
		o.scope = o.appName
		if o.share != "" {
			o.scope = "share:" + o.share
		} else if o.app.zone != "" {
			o.scope = "zone:" + o.app.zone
		}
	case "release update":
		if o.signal && (len(rest) != 0 || o.appName == "" || o.app.zone != "" || o.all) {
			return usage(env, "A deployment signal requires one app. Use hive release update --signal --app APP. See hive help rights.")
		}
		if len(rest) > 0 || !oneSelector(o.all, o.appName, o.app.zone) {
			return usage(env, chooseUpdate)
		}
	case "list", "ports", "status", "storage", "logs", "history", "diagnose", "wait", "release status":
		if len(rest) > 0 || o.appName != "" && o.app.zone != "" {
			return usage(env, fmt.Sprintf("Choose one target. Use hive %s --app APP or hive %s --zone ZONE.", verb, verb))
		}
		optional := verb == "list" || verb == "ports" || verb == "status" || verb == "storage"
		if o.appName != "" {
			rest = []string{o.appName}
		} else if o.app.zone == "" && !optional {
			return usage(env, fmt.Sprintf("hive %s requires --app APP or --zone ZONE.", verb))
		}
	case "backup plan", "backup prepare", "backup verify", "backup restore", "recovery release":
		if len(rest) > 0 {
			return usage(env, fmt.Sprintf("hive %s takes no arguments. Name the target with options.", verb))
		}
	case "prune":
		if len(rest) > 0 {
			return usage(env, fmt.Sprintf("Use hive %s --zone ZONE to name a zone.", verb))
		}
		rest = o.zones
	default:
		if slices.Contains(c.options, "--app") {
			if len(rest) > 0 && verb != "share" && verb != "shell" {
				return usage(env, fmt.Sprintf("Use hive %s --app APP to name an application.", verb))
			}
			if o.appName != "" {
				rest = append([]string{o.appName}, rest...)
			} else {
				return usage(env, fmt.Sprintf("hive %s requires --app APP.", verb))
			}
		}
	}
	return c.run(env, o, rest)
}

// errRecoveryHeld refuses a change made as root without the service,
// which would otherwise bypass the recovery hold.
var errRecoveryHeld = errors.New("Recovery is held. Use hive backup restore and hive recovery release.")

// recoveryHeld says that root acts on the machine directly, without the
// service, while a restore holds every app. Tests and the service itself
// (no socket) are not held here: the service checks the hold on its side.
func recoveryHeld(env Env) bool {
	return env.Root && env.Socket != "" && (execute.RecoveryHold{}).Active()
}

func oneSelector(all bool, targets ...string) bool {
	count := 0
	if all {
		count++
	}
	for _, target := range targets {
		if target != "" {
			count++
		}
	}
	return count == 1
}

// named checks a word that was given as the name of a zone or of an app
// (what is "a zone" or "an app"), and says why it cannot be one.
func named(env Env, what, name string) bool {
	refusal := zone.NotAName(what, name)
	if refusal != "" {
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, refusal))
	}
	return refusal == ""
}

func usage(env Env, message string) int {
	fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, look.Prose(env.Stderr, message, 0)))
	if !strings.Contains(message, "--help") && !strings.Contains(message, "hive help ") {
		if _, ok := env.Stderr.(look.Terminal); ok {
			printSuggestions(env.Stderr, usageSteps(env))
		} else {
			fmt.Fprintln(env.Stderr, usageHint(env))
		}
	}
	return exitUsage
}

func usageHint(env Env) string {
	if env.command != "" {
		return "See hive " + env.command + " --help for usage."
	}
	return "See hive --help for available commands."
}

// A command and its "help COMMAND" form always show the same page.
// Specialized interfaces are discoverable only when explicitly selected.
func helpPage(o options, verb string, rest []string) (text, problem string) {
	if o.offline && o.help {
		return helpOffline, ""
	}
	if o.signal && verb == "release update" {
		return guides["rights"], ""
	}
	if verb == "help" {
		verb, rest = commandName(rest)
		if len(rest) != 0 {
			return "", "Choose a single command or topic."
		}
		if guide := guides[verb]; guide != "" {
			return guide, ""
		}
	}
	if verb == "" {
		return helpMain, ""
	}
	if c, ok := commands[verb]; ok {
		return c.help, ""
	}
	return "", unknownCommand(verb)
}

func (env Env) local() reconcile.Env {
	return reconcile.Env{Stdout: env.Stdout, Stderr: env.Stderr, Stdin: env.Stdin,
		SettingsPath: env.SettingsPath, ResolvConf: env.ResolvConf,
		State: env.State, Machine: env.Machine, Root: env.Root, Checks: env.Checks}
}

func apply(env Env, o options, rest []string) int {
	if o.noDNSCheck && o.dryRun {
		return usage(env, "--no-dns-check goes with a real apply: a dry run does not ask the DNS.")
	}
	if o.refresh && (!zone.ValidName(o.scope) || o.config != "" || len(o.newVolumes) > 0 || o.noDNSCheck) {
		return usage(env, "Use hive apply --app APP --refresh [--dry-run] [--json] for one installed app.")
	}
	if len(o.newVolumes) > 0 && !reconcile.ValidVolumeScope(o.scope) {
		return usage(env, "--require-new-volume needs --app APP or --share APP/NAME.")
	}
	if o.config != "" && !o.dryRun {
		flags := reconcile.Request{Scope: o.scope, NewVolumes: o.newVolumes}.ScopeFlags()
		message := fmt.Sprintf("hive apply takes no --config: it changes this machine, from the config folder that %s names.", env.SettingsPath)
		preview := "hive apply" + flags + " --dry-run --config " + draftArgument(o.config)
		if t, ok := env.Stderr.(look.Terminal); ok {
			fmt.Fprintln(t, look.Bad(t, message))
			printSuggestions(t, []suggestion{{"Preview this draft without changing the host.", preview}})
			return exitUsage
		}
		return usage(env, message+"\nTo preview this draft, run "+preview)
	}
	if c := env.service(); c != nil {
		return applyRemote(env, c, o)
	}
	if o.refresh {
		return failed(env, errors.New("--refresh needs Hive's service. No changes were made."))
	}
	if len(o.newVolumes) > 0 {
		return failed(env, errors.New("--require-new-volume needs Hive's service to check Podman. No changes were made."))
	}
	if !o.dryRun && recoveryHeld(env) {
		return failed(env, errRecoveryHeld)
	}
	env.direct(!o.dryRun)
	return reconcile.Apply(env.local(), reconcile.Request{Config: o.config, Scope: o.scope, DryRun: o.dryRun, NoDNSCheck: o.noDNSCheck, JSON: o.json})
}

// prune deletes the zones whose folder is gone. Named zones are deleted
// without a question; with no name, each zone is asked about.
func prune(env Env, o options, names []string) int {
	if o.config != "" {
		return usage(env, fmt.Sprintf("hive prune takes no --config: it changes this machine, from the config folder that %s names.", env.SettingsPath))
	}
	for _, name := range names {
		if !named(env, "a zone", name) {
			return exitRefused
		}
	}
	if c := env.service(); c != nil {
		return pruneRemote(env, c, names)
	}
	if recoveryHeld(env) {
		return failed(env, errRecoveryHeld)
	}
	env.direct(true)
	return reconcile.Prune(env.local(), names)
}

func portsCommand(env Env, o options, _ []string) int {
	if o.next && o.json {
		return usage(env, "Use --next for one number or --json for the port map including next.")
	}
	asked := o.app.zone
	if o.next && asked == "" {
		return usage(env, "--next needs a zone: hive ports --zone ZONE --next")
	}
	m, ok := o.inspect(env.local(), o.settings(env), asked)
	if !ok {
		return exitRefused
	}
	if o.appName != "" {
		asked = declaredAppZone(m.Config, o.appName)
		if asked == "" {
			return o.noDeclaredApp(env, m.Folder)
		}
	}
	return printPorts(env, o, m, ports.Map(m.Config, m.IDs, m.Created, m.Extra), asked)
}

func printPorts(env Env, o options, m *reconcile.Model, zones []ports.Zone, asked string) int {
	if o.json {
		return portJSON(env, zones, asked, o)
	}
	if o.offline {
		look.Warn(env.Stderr, offlinePorts)
	}
	if asked == "" && len(zones) == 0 {
		fmt.Fprintln(env.Stdout, look.Muted(env.Stdout, fmt.Sprintf("There are no zones: %s/zones is empty.", m.Folder)))
		return exitDone
	}
	t, interactive := env.Stdout.(look.Terminal)
	if interactive && !o.next {
		fmt.Fprintln(t, look.Heading(t, "Ports"), " ", look.Muted(t, "declared host -> container"))
	}
	for _, z := range zones {
		if asked != "" && z.Name != asked {
			continue
		}
		if !o.next {
			z.Provisional = o.offline
			z.App = o.appName
			if interactive {
				printPortBlock(t, z)
			} else {
				ports.Write(env.Stdout, z)
			}
			continue
		}
		next, ok := z.Next()
		if !ok {
			fmt.Fprintf(env.Stderr, "The block of the zone %s, %d-%d, is full. Put the app in another zone.\n", z.Name, z.First, z.Last)
			return exitRefused
		}
		fmt.Fprintln(env.Stdout, next)
	}
	return exitDone
}

// Look up the declaration, including apps which publish no ports.
func declaredAppZone(cfg *config.Config, name string) string {
	for _, z := range cfg.Zones {
		if slices.ContainsFunc(z.Apps, func(a config.App) bool { return a.Name == name }) {
			return z.Name
		}
	}
	return ""
}

func (o options) noDeclaredApp(env Env, folder string) int {
	return o.suggestList(env, folder, fmt.Sprintf("No app %s in %s.", o.appName, folder),
		suggestion{"Find declared apps in this configuration.", "hive list"})
}

// errNoCaddy says that this command cannot ask Caddy: a test.
var errNoCaddy = errors.New("this hive cannot ask Caddy")

// listCommand is "hive list": every zone and app of the config folder, with
// what the app's files say, and nothing of what runs. Like the port map it
// is worked out here, by whoever runs the command: hive's service is not
// asked and need not be there, and no zone is entered.
//
// The hostnames are read as "hive status" reads them: Caddy is given a copy
// of the proxy's files of the config folder, and says which names it would
// answer to.
func listCommand(env Env, o options, _ []string) int {
	asked := o.app.zone
	m, ok := o.inspect(env.local(), o.settings(env), "")
	if !ok {
		return exitRefused
	}
	if o.appName != "" {
		asked = declaredAppZone(m.Config, o.appName)
		if asked == "" {
			return o.noDeclaredApp(env, m.Folder)
		}
	} else if asked != "" && !reconcile.HasZone(m.Config, asked) {
		zones := "The config has no zone."
		if names := m.Config.ZoneNames(); len(names) > 0 {
			zones = "The zones are: " + strings.Join(names, ", ") + "."
		}
		if name := declaredAppZone(m.Config, asked); name != "" {
			message := fmt.Sprintf("There is no zone %s in %s. %s is an app in %s.", asked, m.Folder, asked, name)
			return o.suggestList(env, m.Folder, message, suggestion{"Inspect the app's zone in this configuration.", "hive list --zone " + name})
		}
		return failed(env, fmt.Errorf("There is no zone %s in %s. %s", asked, m.Folder, zones))
	}
	adapt := env.Adapt
	if adapt == nil {
		adapt = func(proxy.Set) ([]byte, error) { return nil, errNoCaddy }
	}
	var sites *proxy.Picture
	var err error
	if !o.offline {
		sites, err = proxy.Look(m.Desired.Proxy.Set(), adapt)
	}

	listing := look.Listing{
		Source: "declared", Offline: o.offline, Config: m.Folder, App: o.appName, Zones: []look.ListedZone{},
		PortsProvisional: o.offline, HostnamesComplete: sites != nil && len(sites.Problems) == 0,
	}
	hasApps := false
	for _, z := range m.Config.Zones {
		if asked != "" && z.Name != asked {
			continue
		}
		listed := look.ListedZone{Name: z.Name, Apps: []look.ListedApp{}}
		for _, a := range z.Apps {
			if o.appName != "" && a.Name != o.appName {
				continue
			}
			app := look.ListedApp{Name: a.Name, Zone: z.Name, Image: a.Image, Ports: a.Ports,
				AutoUpdate: a.AutoUpdate(), HasProxyFile: a.Proxy != nil,
				Hostnames: sites.Of(a.Name), PrivateHostnames: sites.PrivateOf(a.Name),
				Network: a.Network, NetworkAliases: a.NetworkAliases}
			if app.Ports == nil {
				app.Ports = []config.Port{}
			}
			if app.Hostnames == nil {
				app.Hostnames = []string{}
			}
			listed.Apps = append(listed.Apps, app)
			hasApps = true
		}
		listing.Zones = append(listing.Zones, listed)
	}
	if o.offline {
		listing.Notes = append(listing.Notes, "Offline draft. Ports are provisional. Hostnames are unknown (?) because Caddy was not run. Check hive ports and hive validate on the target.")
	} else if err != nil {
		listing.Notes = append(listing.Notes, sites.Note(err))
	} else if !listing.HostnamesComplete {
		listing.Notes = append(listing.Notes, "Some hostnames may be incorrect. To see the route errors, run hive validate"+o.fileFlags())
	}
	if o.json {
		document, err := json.MarshalIndent(listing, "", "  ")
		if err != nil {
			fmt.Fprintln(env.Stderr, err)
			return exitRefused
		}
		fmt.Fprintln(env.Stdout, string(document))
		return exitDone
	}
	shortened := look.List(env.Stdout, listing)
	if _, interactive := env.Stdout.(look.Terminal); interactive && hasApps {
		var hints [][2]string
		if !o.offline && o.config == "" {
			hints = append(hints, look.LiveAppHint(env.Stdout, o.appName))
		}
		if shortened {
			hints = append(hints, [2]string{"Full row values", look.Command(env.Stdout, "hive list --app APP"+o.fileFlags())})
		}
		look.Fields(env.Stdout, hints)
	}
	return exitDone
}

// Keep a draft lookup in the same folder, including its offline mode.
func (o options) suggestList(env Env, folder, message string, step suggestion) int {
	step.Command += o.fileFlags()
	next := []suggestion{step}
	if o.json {
		result := map[string]any{"outcome": "refused", "config": folder, "offline": o.offline, "error": message, "next": next}
		if o.appName != "" {
			result["app"] = o.appName
		} else {
			result["zone"] = o.app.zone
		}
		document(env, result)
	} else {
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, message))
		printSuggestions(env.Stderr, next)
	}
	return exitRefused
}
