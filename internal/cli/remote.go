package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// What follows asks hive's service. The service does the work as root and
// decides who may ask (the owner and root); this side only asks and prints.

const setupExample = "sudo hive setup --owner USER --config DIR"

// asked returns the way to the service for a command that has no other way
// to work. Without a service it says how to get one.
func asked(env Env, verb string) (*client.Client, bool) {
	if c := env.service(); c != nil {
		return c, true
	}
	socket := env.Socket
	if socket == "" {
		socket = wire.Socket
	}
	if t, ok := env.Stderr.(look.Terminal); ok {
		look.Headline(t, "REFUSED", "hive "+verb, "Hive's service is not set up on this machine.")
		look.Fields(t, [][2]string{{"Missing socket", socket}})
		printSuggestions(t, []suggestion{{"To install Hive, replace USER with the owner and DIR with the configuration folder.", setupExample}})
	} else {
		fmt.Fprintf(env.Stderr, "hive %s asks hive's service, which is not set up on this machine: there is no socket %s.\nSet it up once, as root: sudo hive setup --owner <your user name> --config <config folder>\n", verb, socket)
	}
	return nil, false
}

// failed prints why the service could not be asked, or what it refused.
func failed(env Env, err error) int {
	fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, fmt.Sprint(err)))
	return exitRefused
}

// stream asks for something whose answer is printed as it comes, and
// returns its exit status.
func stream(env Env, c *client.Client, method, path string, query url.Values) int {
	status, err := c.Stream(context.Background(), method, path, query, env.Stdout, env.Stderr)
	if err != nil {
		return failed(env, err)
	}
	return status
}

func applyRemote(env Env, c *client.Client, o options) int {
	endpoint := wire.Apply
	if o.dryRun {
		endpoint = wire.PreviewApply
	}
	query := url.Values{}
	if o.json {
		query.Set(wire.JSON, "1")
	}
	if o.noDNSCheck {
		query.Set(wire.NoDNSCheck, "1")
	}
	if o.config != "" {
		folder, err := filepath.Abs(o.config)
		if err != nil {
			return failed(env, fmt.Errorf("--config %s: %w", o.config, err))
		}
		query.Set("config", folder)
	}
	intent := wire.ApplyAll
	if o.scope != "" {
		intent = wire.ApplyScoped
		query.Set("scope", o.scope)
	}
	if len(o.newVolumes) > 0 {
		intent = wire.ApplyFresh
		query["new-volume"] = o.newVolumes
	}
	if o.refresh {
		intent = wire.ApplyRefresh
	}
	query.Set("intent", string(intent))
	if o.json {
		return resultStream(env, c, endpoint, query)
	}
	return stream(env, c, "POST", endpoint, query)
}

// pruneRemote deletes zones through the service. The questions are asked
// here, where the terminal is; the service is sent the names.
func pruneRemote(env Env, c *client.Client, names []string) int {
	if len(names) == 0 {
		var gone wire.Gone
		if err := c.JSON(context.Background(), "GET", wire.Prune, nil, &gone); err != nil {
			return failed(env, err)
		}
		if len(gone.Zones) == 0 {
			reconcile.NothingToPrune(env.Stdout, gone.Config)
			return exitDone
		}
		var candidates []reconcile.GoneZone
		for _, z := range gone.Zones {
			candidates = append(candidates, reconcile.GoneZone{Name: z.Name, User: z.User, UID: z.UID, Home: z.Home})
		}
		if names = reconcile.AskWhich(env.local(), candidates, "hive prune"); len(names) == 0 {
			return exitDone
		}
	}
	return stream(env, c, "POST", wire.Prune, url.Values{"zone": names})
}

// oneApp reads the one app that a command is about.
func oneApp(env Env, verb string, rest []string) (string, bool) {
	if len(rest) != 1 {
		usage(env, fmt.Sprintf("hive %s takes one app: hive %s --app APP", verb, verb))
		return "", false
	}
	return rest[0], named(env, "an app", rest[0])
}

var errUnknownStatus = errors.New("Status unknown. Check that the client and service match with hive version --service.")

func status(env Env, o options, _ []string) int {
	query := url.Values{}
	if o.appName != "" {
		query.Set("app", o.appName)
	} else if o.app.zone != "" {
		query.Set("zone", o.app.zone)
	}
	if o.interval != "" {
		if seconds, err := strconv.ParseFloat(o.interval, 64); err != nil || !(seconds >= 0.5 && seconds <= 3600) {
			return usage(env, "--interval takes a number of seconds, from 0.5 to 3600.")
		}
		if !o.watch {
			return usage(env, "--interval goes with --watch.")
		}
		query.Set("interval", o.interval)
	}
	c, ok := asked(env, "status")
	if !ok {
		return exitRefused
	}
	show := func(data []byte, again bool) error {
		picture, ok := readStatus(data, o.appName, o.app.zone)
		if !ok {
			return errUnknownStatus
		}
		if o.json {
			return json.NewEncoder(env.Stdout).Encode(struct {
				look.Status
				OK      bool   `json:"ok"`
				Outcome string `json:"outcome"`
			}{picture, true, "observed"})
		}
		// The times are shown as this machine's clock shows them.
		picture.Time = picture.Time.Local()
		var page bytes.Buffer
		var w io.Writer = &page
		if t, interactive := env.Stdout.(look.Terminal); interactive {
			if o.watch {
				// Recheck width after a resize. Clear in the same write as
				// the new frame, and only on an interactive watch.
				if f, ok := t.Writer.(*os.File); ok {
					t.Width = terminalWidth(f)
				}
				page.WriteString("\x1b[H\x1b[2J")
			}
			t.Writer = &page
			w = t
		} else if o.watch && again {
			page.WriteByte('\n')
		}
		if picture.App != "" {
			look.One(w, picture)
		} else {
			look.Table(w, picture)
		}
		if o.watch {
			fmt.Fprintln(w, "\n"+look.Muted(w, picture.Time.Format("15:04:05")+". Ctrl-C stops the watch."))
		}
		_, err := env.Stdout.Write(page.Bytes())
		return err
	}
	if !o.watch {
		var data json.RawMessage
		err := c.JSON(context.Background(), "GET", wire.Status, query, &data)
		if err == nil {
			err = show(data, false)
		}
		if err == nil {
			return exitDone
		}
		if _, refused := errors.AsType[*client.Refused](err); refused || !o.json {
			return failed(env, err)
		}
		result := map[string]any{"outcome": "unknown", "error": err.Error()}
		if o.appName != "" {
			result["app"] = o.appName
		} else if o.app.zone != "" {
			result["zone"] = o.app.zone
		}
		document(env, result)
		return exitRefused
	}
	query.Set("watch", "1")
	again := false
	err := c.Watch(context.Background(), wire.Status, query, func(document []byte) error {
		err := show(document, again)
		again = true
		return err
	})
	return failed(env, err)
}

// Empty hosts can have "zones":null. A missing field or a CLI result in
// place of the service snapshot cannot establish what the caller asked for.
func readStatus(data []byte, app, zoneName string) (look.Status, bool) {
	var fields cliResult
	var p look.Status
	if json.Unmarshal(data, &fields) != nil || fields["zones"] == nil ||
		fields["error"] != nil || fields["ok"] != nil || fields["outcome"] != nil ||
		json.Unmarshal(data, &p) != nil || p.Time.IsZero() || p.Config == "" || p.App != app || p.Zone != zoneName {
		return look.Status{}, false
	}
	// Older services can ignore a zone query. Require both the echoed
	// selector and the matching row on every watch frame.
	if zoneName != "" && (len(p.Zones) != 1 || p.Zones[0].Name != zoneName) {
		return look.Status{}, false
	}
	if app != "" && (len(p.Zones) != 1 || len(p.Zones[0].Apps) != 1 ||
		p.Zones[0].Apps[0].Name != app || len(p.Zones[0].Strays) != 0) {
		return look.Status{}, false
	}
	for _, z := range p.Zones {
		if !zone.ValidName(z.Name) || z.Apps == nil ||
			!slices.Contains([]string{look.ZoneRunning, look.ZoneMissing, look.ZoneStopped, look.ZoneUnknown}, z.State) {
			return look.Status{}, false
		}
		seen := map[string]bool{}
		for _, a := range z.Apps {
			// Compare only facts from the same sample. The later inspection
			// can legitimately disagree if the container has been replaced.
			state := z.State
			if z.State == look.ZoneRunning {
				state, _ = look.Verdict(p.Time, config.Start{}, a.Systemd, a.Container)
			}
			if seen[a.Name] || !zone.ValidName(a.Name) || a.Zone != z.Name || a.Unit != a.Name+".service" ||
				a.State != state || (a.Detail != nil) != (app != "") ||
				a.Container == nil && a.Health != "" ||
				a.Container != nil && (z.State != look.ZoneRunning || a.Container.Name != a.Name ||
					a.Container.Health != a.Health || a.Container.ImageID != a.ImageID) {
				return look.Status{}, false
			}
			seen[a.Name] = true
		}
	}
	return p, true
}

func logs(env Env, o options, _ []string) int {
	path, query := wire.Logs, url.Values{"app": {o.appName}}
	if o.app.zone != "" {
		path, query = wire.LogsZone, url.Values{"zone": {o.app.zone}}
	}
	if o.lines != "" {
		if n, err := strconv.Atoi(o.lines); o.lines != "all" && (err != nil || n < 0) {
			return usage(env, "-n takes a number of lines, or \"all\".")
		}
		query.Set("lines", o.lines)
	}
	if o.since != "" {
		query.Set("since", o.since)
	}
	if o.follow {
		query.Set("follow", "1")
	}
	c, ok := asked(env, "logs")
	if !ok {
		return exitRefused
	}
	return stream(env, c, "GET", path, query)
}

// restart is "hive restart --app APP".
func restart(env Env, o options, rest []string) int {
	app, ok := oneApp(env, "restart", rest)
	if !ok {
		return exitUsage
	}
	c, ok := asked(env, "restart")
	if !ok {
		return exitRefused
	}
	if o.json {
		return resultStream(env, c, wire.RestartResult, url.Values{"app": {app}})
	}
	return stream(env, c, "POST", wire.Restart, url.Values{"app": {app}})
}

const chooseUpdate = "Choose exactly one target for hive release update. Use --app APP for an owner update, or --zone ZONE or --all for automatic checks."

// Separate endpoints ensure a new client never sends a named operation
// to an older server which could widen it to the whole zone.
func update(env Env, o options, rest []string) int {
	scope, target := "all", ""
	if o.appName != "" {
		scope, target = "app", o.appName
		if o.signal {
			scope = "signal"
		}
	} else if o.app.zone != "" {
		scope, target = "zone", o.app.zone
	}
	if scope == "signal" && o.dryRun {
		return usage(env, "Deployment signals are live requests. See hive help rights for receiver behavior.")
	}
	if o.dryRun {
		return updateScope(env, o, scope, target)
	}
	if o.config != "" {
		return usage(env, "--config requires hive release update --dry-run. No updates started.")
	}
	if scope == "app" {
		return releaseCommand("update")(env, o, []string{target})
	}
	c, ok := asked(env, "release update")
	if !ok {
		return exitRefused
	}
	query := url.Values{}
	path, result := wire.UpdateZone, wire.UpdateZoneResult
	switch scope {
	case "signal":
		path, result = wire.Signal, wire.SignalResult
		query.Set("app", target)
	case "all":
		path, result = wire.UpdateAll, wire.UpdateAllResult
	case "zone":
		query.Set("zone", target)
	}
	if o.json {
		return resultStream(env, c, result, query)
	}
	return stream(env, c, "POST", path, query)
}

func shell(env Env, _ options, rest []string) int {
	if len(rest) == 0 {
		return usage(env, "hive shell takes an app, and a command if not a shell: hive shell --app APP [-- COMMAND ...]")
	}
	if !named(env, "an app", rest[0]) {
		return exitUsage
	}
	c, ok := asked(env, "shell")
	if !ok {
		return exitRefused
	}
	status, err := c.Shell(rest[0], rest[1:], env.Stdin, env.Stdout, env.Stderr)
	if err != nil {
		return failed(env, err)
	}
	return status
}

func check(env Env, o options, rest []string) int {
	if len(rest) > 0 {
		return usage(env, "hive check takes no argument: hive check [--failures] [--json]")
	}
	c, ok := asked(env, "check")
	if !ok {
		return exitRefused
	}
	var report look.Report
	if err := c.JSON(context.Background(), "GET", wire.Check, nil, &report); err != nil {
		return failed(env, err)
	}
	switch {
	case o.json && o.failures:
		total := len(report.Checks)
		report.Checks = slices.DeleteFunc(report.Checks, func(c look.Check) bool { return c.OK })
		if code := document(env, struct {
			look.Report
			Total  int `json:"total"`
			Failed int `json:"failed"`
		}{report, total, len(report.Checks)}); code != exitDone {
			return code
		}
	case o.json:
		if code := document(env, report); code != exitDone {
			return code
		}
	case o.failures:
		report.PrintFailures(env.Stdout)
	default:
		report.Print(env.Stdout)
	}
	if !report.OK {
		return exitRefused
	}
	return exitDone
}

// errNoInstall says that this command cannot set hive up: a test.
var errNoInstall = errors.New("this hive cannot set a machine up")

// How long "hive setup" waits for the service to answer on its socket.
const setupWait = 10 * time.Second

// setup sets hive up on the machine: "sudo hive setup".
func setup(env Env, o options, rest []string) int {
	if len(rest) > 0 {
		return usage(env, "hive setup takes no argument: hive setup [--owner <user>] [--config <folder>] [--dns \"<addresses>\"] [--memory <amount>] [--change] [--recovery]")
	}
	if !env.Root {
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, "hive setup installs hive on this machine and needs root."), "Run it with sudo:", look.Command(env.Stderr, "sudo hive setup ..."))
		return exitRefused
	}
	if env.Install == nil {
		return failed(env, errNoInstall)
	}
	var current *settings.Settings
	switch set := reconcile.ReadSettings(env.local()); {
	case errors.Is(set.Err, os.ErrNotExist):
	case len(set.Problems) > 0 && o.change && o.owner != "" && o.config != "":
		// The file is written again.
	case set.Broken(env.local()):
		if set.Err == nil {
			if t, ok := env.Stderr.(look.Terminal); ok {
				printSuggestions(t, []suggestion{{"Correct the file or replace USER and DIR to rewrite the settings.", setupExample + " --change"}})
			} else {
				fmt.Fprintln(env.Stderr, "Correct the file, or write it again: sudo hive setup --owner <your user name> --config <config folder> --change")
			}
		}
		return exitRefused
	default:
		current = &set.Settings
	}
	config := o.config
	if config != "" {
		var err error
		if config, err = filepath.Abs(config); err != nil {
			return failed(env, fmt.Errorf("--config %s: %w", o.config, err))
		}
	}
	asked := settings.Asked{Owner: o.owner, Config: config, Change: o.change}
	refuse := func(problems []string) int {
		reconcile.List(env.Stderr, "hive setup refuses, for", "reason", problems)
		fmt.Fprintln(env.Stderr, look.Muted(env.Stderr, "Nothing was changed."))
		return exitRefused
	}
	if slices.Contains(o.given, "--dns") {
		servers, problems := settings.ParseDNS(o.dns)
		if len(problems) > 0 {
			for i := range problems {
				problems[i] = "--dns: " + problems[i]
			}
			return refuse(problems)
		}
		asked.DNS = &servers
	}
	if slices.Contains(o.given, "--memory") {
		if _, problem := settings.ParseMemory(o.memory); problem != "" {
			return refuse([]string{"--memory: " + problem})
		}
		asked.Memory = o.memory
	}
	wanted, refusal := settings.Choose(current, asked)
	if refusal != "" {
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, refusal))
		fmt.Fprintln(env.Stderr, look.Muted(env.Stderr, "Nothing was changed."))
		return exitRefused
	}
	if _, problems := settings.Parse("what was asked", settings.Format(wanted)); len(problems) > 0 {
		return refuse(problems)
	}
	t, interactive := env.Stdout.(look.Terminal)
	var next []suggestion
	if interactive {
		fmt.Fprintln(t, look.Heading(t, "Hive setup"))
		look.Fields(t, [][2]string{{"Owner", wanted.Owner}, {"Config", wanted.Config}, {"Settings", env.SettingsPath}})
	}
	// A machine that is set up for the first time, and is given no DNS
	// server for the zones, gets the ones it uses itself.
	if current == nil && asked.DNS == nil {
		const how = "edit the line \"dns\" of %s, or run: sudo hive setup --dns \"<addresses>\" --change"
		taken, left, none := reconcile.Resolvers(env.local())
		wanted.DNS = taken
		if interactive {
			look.Section(t, "Default DNS", reconcile.ResolvConfName(env.local()))
			if len(taken) > 0 {
				look.Fields(t, [][2]string{{"Servers", settings.FormatDNS(taken)}})
				fmt.Fprintln(t, look.Prose(t, "Zones may reach only port 53 of these addresses.", 0))
				if left != "" {
					look.Warn(t, left)
				}
			} else {
				look.Warn(t, "No DNS servers selected because "+none+". Zones cannot resolve names or pull images until DNS is set.")
			}
			next = append(next, suggestion{"To change DNS, edit the dns setting or replace ADDRESSES with the new servers.", `sudo hive setup --dns "ADDRESSES" --change`})
		} else if len(taken) > 0 {
			fmt.Fprintf(env.Stdout, "No DNS server was named for the zones, so the nameservers of %s are taken: dns = %s.%s Zones may reach port 53 of each address of that line, and no other port.\nTo name others, "+how+". Review the host and firewall changes first with hive apply --all --dry-run.\n",
				reconcile.ResolvConfName(env.local()), settings.FormatDNS(taken), left, env.SettingsPath)
		} else {
			fmt.Fprintf(env.Stdout, "No DNS server was named for the zones. They would be the nameservers of %s, and %s. dns is written empty: zones resolve no name, and cannot pull an image, until it is set.\nTo set it, "+how+". Then review the host and firewall changes with hive apply --all --dry-run.\n",
				reconcile.ResolvConfName(env.local()), none, env.SettingsPath)
		}
	}
	// The same for the memory that a zone may take: the usual amount.
	if current == nil && asked.Memory == "" && interactive {
		look.Section(t, "Default memory", wanted.Memory)
		fmt.Fprintln(t, look.Prose(t, "Everything a zone runs shares this limit, with no swap.", 0))
		next = append(next, suggestion{"Edit the memory setting or replace AMOUNT with the new limit. Changing this limit restarts the zones.", "sudo hive setup --memory AMOUNT --change"})
	} else if current == nil && asked.Memory == "" {
		fmt.Fprintf(env.Stdout, "No amount of memory was named for the zones, so the usual one is taken: memory = %s. Everything a zone runs may take that much together, and no swap.\nTo name another, edit the line \"memory\" of %s, or run: sudo hive setup --memory <amount> --change. Changing this limit restarts the zones. Review every proposed change with hive apply --all --dry-run.\n",
			wanted.Memory, env.SettingsPath)
	}
	if interactive {
		look.Section(t, "Installation", "")
	}
	err := env.Install(execute.Setup{Settings: wanted, SettingsPath: env.SettingsPath, Recovery: o.recovery}, func(line string) {
		fmt.Fprintln(env.Stdout, line)
	})
	if err != nil {
		fmt.Fprintln(env.Stderr, look.Bad(env.Stderr, fmt.Sprintf("hive setup FAILED: %v", err)))
		fmt.Fprintln(env.Stderr, look.Prose(env.Stderr, "Correct the cause and run it again: it goes on from where the machine is.", 0))
		return exitRefused
	}
	// The proof that it works: the service is asked, through its socket.
	if c := env.service(); c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), setupWait)
		defer cancel()
		var picture look.Status
		if err := c.JSON(ctx, "GET", wire.Status, nil, &picture); err != nil {
			if _, ok := errors.AsType[*client.Refused](err); !ok {
				return failed(env, fmt.Errorf("hive is installed, but its service did not answer: %w", err))
			}
			// It answered: the config has a problem, which is not setup's.
		}
		if wanted.Owner == "root" {
			fmt.Fprintln(env.Stdout, look.Good(env.Stdout, "hive's service answers."), "Its owner is root: no other user may use hive on this machine.")
		} else {
			fmt.Fprintf(env.Stdout, "%s %s can run hive without sudo, for example: %s\n", look.Good(env.Stdout, "hive's service answers."), wanted.Owner, look.Command(env.Stdout, "hive status"))
		}
	}
	if o.recovery {
		// The hold, not this advice, keeps the apps stopped.
		fmt.Fprintln(env.Stdout, look.Prose(env.Stdout, "Recovery is held: no app starts, and Hive refuses changes, until hive recovery release. Keep the machine isolated.", 0))
		printSuggestions(env.Stdout, append(next, suggestion{"As the owner, check the pinned generation and its receipt. Nothing is changed.", "hive backup restore --input GENERATION --receipt FILE --dry-run"}))
		return exitDone
	}
	if len(next) > 0 {
		printSuggestions(t, append(next, suggestion{"Review every proposed host and firewall change.", "hive apply --all --dry-run"}))
	}
	return exitDone
}

// A distinct path prevents an older daemon silently carrying out an
// operation whose result the caller would be unable to interpret.
func resultStream(env Env, c *client.Client, path string, q url.Values) int {
	var reply, diag bytes.Buffer
	code, err := c.Stream(context.Background(), "POST", path, q, &reply, &diag)
	if err == nil && validStreamResult(path, q, code, reply.Bytes()) {
		if path != wire.SignalResult {
			io.Copy(env.Stderr, &diag)
		}
		if _, err := io.Copy(env.Stdout, &reply); err != nil {
			return failed(env, err)
		}
		return code
	}
	result := map[string]any{"ok": false, "outcome": "unknown", "error": "Connection lost. Inspect the current state before retrying."}
	if app := q.Get("app"); app != "" {
		result["app"] = app
	}
	if selected := q.Get("zone"); selected != "" {
		result["zone"] = selected
	}
	if path == wire.Apply || path == wire.PreviewApply {
		// Show what was requested, without implying the service checked it.
		selector := reconcile.Request{Scope: q.Get("scope")}.Target()
		result["scope"] = selector.Scope
		if selector.Target != "" {
			result["target"] = selector.Target
		}
		if names := q["new-volume"]; len(names) > 1 {
			result["requestedNewVolumes"] = names
		} else if len(names) == 1 {
			result["requestedNewVolume"] = names[0]
		}
		if q.Get("intent") == string(wire.ApplyRefresh) {
			result["requestedRefresh"] = true
		}
	}
	if err == nil {
		result["error"] = "Unexpected service response. Inspect the current state before retrying."
		result["next"] = []suggestion{{"Check that the client and running service match.", "hive version --service"}}
	}
	if denied, ok := errors.AsType[*client.Refused](err); ok && denied.Status >= 400 && denied.Status < 500 {
		result["status"] = denied.Status
		result["error"] = denied.Message
		result["outcome"] = "refused"
	}
	document(env, result)
	return exitRefused
}
