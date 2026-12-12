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
	fmt.Fprintf(env.Stderr, "hive %s asks hive's service, which is not set up on this machine: there is no socket %s.\nSet it up once, as root: sudo hive setup --owner <your user name> --config <config folder>\n", verb, socket)
	return nil, false
}

// failed prints why the service could not be asked, or what it refused.
func failed(env Env, err error) int {
	fmt.Fprintln(env.Stderr, err)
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
			fmt.Fprintf(env.Stderr, "--config %s: %v\n", o.config, err)
			return exitRefused
		}
		query.Set("config", folder)
	}
	intent := wire.ApplyAll
	if o.scope != "" {
		intent = wire.ApplyScoped
		query.Set("scope", o.scope)
	}
	if o.newVolume != "" {
		intent = wire.ApplyFresh
		query.Set("new-volume", o.newVolume)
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
			fmt.Fprintf(env.Stdout, "Nothing to delete: every zone on this machine has its folder in %s/zones.\n", gone.Config)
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

func status(env Env, o options, rest []string) int {
	if len(rest) > 1 {
		return usage(env, "hive status takes one app at most: hive status [--app APP] [--watch] [--json]")
	}
	query := url.Values{}
	if len(rest) == 1 {
		if !named(env, "an app", rest[0]) {
			return exitUsage
		}
		query.Set("app", rest[0])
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
		picture, ok := readStatus(data, query.Get("app"))
		if !ok {
			return errors.New("Status unknown. Check that the client and service match with hive version --service.")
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
			fmt.Fprintf(&page, "\n%s. Ctrl-C stops the watch.\n", picture.Time.Format("15:04:05"))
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
		if app := query.Get("app"); app != "" {
			result["app"] = app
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
func readStatus(data []byte, app string) (look.Status, bool) {
	var fields cliResult
	var p look.Status
	if json.Unmarshal(data, &fields) != nil || fields["zones"] == nil ||
		fields["error"] != nil || fields["ok"] != nil || fields["outcome"] != nil ||
		json.Unmarshal(data, &p) != nil || p.Time.IsZero() || p.Config == "" || p.App != app {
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
		for _, a := range z.Apps {
			// Compare only facts from the same sample. The later inspection
			// can legitimately disagree if the container has been replaced.
			state := z.State
			if z.State == look.ZoneRunning {
				state, _ = look.Verdict(p.Time, config.Start{}, a.Systemd, a.Container)
			}
			if !zone.ValidName(a.Name) || a.Zone != z.Name || a.Unit != a.Name+".service" ||
				a.State != state || (a.Detail != nil) != (app != "") ||
				a.Container == nil && a.Health != "" ||
				a.Container != nil && (z.State != look.ZoneRunning || a.Container.Name != a.Name ||
					a.Container.Health != a.Health || a.Container.ImageID != a.ImageID) {
				return look.Status{}, false
			}
		}
	}
	return p, true
}

func logs(env Env, o options, rest []string) int {
	app, ok := oneApp(env, "logs", rest)
	if !ok {
		return exitUsage
	}
	query := url.Values{"app": {app}}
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
	return stream(env, c, "GET", wire.Logs, query)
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
		return usage(env, "hive check takes no argument: hive check [--json]")
	}
	c, ok := asked(env, "check")
	if !ok {
		return exitRefused
	}
	var document json.RawMessage
	if err := c.JSON(context.Background(), "GET", wire.Check, nil, &document); err != nil {
		return failed(env, err)
	}
	var report look.Report
	if err := json.Unmarshal(document, &report); err != nil {
		return failed(env, fmt.Errorf("the answer of hive's service cannot be read: %w", err))
	}
	if o.json {
		var pretty bytes.Buffer
		json.Indent(&pretty, bytes.TrimSpace(document), "", "  ")
		fmt.Fprintln(env.Stdout, pretty.String())
	} else {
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
		return usage(env, "hive setup takes no argument: hive setup [--owner <user>] [--config <folder>] [--dns \"<addresses>\"] [--memory <amount>] [--change]")
	}
	if !env.Root {
		fmt.Fprintln(env.Stderr, "hive setup installs hive on this machine and needs root. Run it with sudo: sudo hive setup ...")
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
			fmt.Fprintln(env.Stderr, "Correct the file, or write it again: sudo hive setup --owner <your user name> --config <config folder> --change")
		}
		return exitRefused
	default:
		current = &set.Settings
	}
	config := o.config
	if config != "" {
		var err error
		if config, err = filepath.Abs(config); err != nil {
			fmt.Fprintf(env.Stderr, "--config %s: %v\n", o.config, err)
			return exitRefused
		}
	}
	asked := settings.Asked{Owner: o.owner, Config: config, Change: o.change}
	if slices.Contains(o.given, "--dns") {
		servers, problems := settings.ParseDNS(o.dns)
		if len(problems) > 0 {
			for i := range problems {
				problems[i] = "--dns: " + problems[i]
			}
			reconcile.List(env.Stderr, "hive setup refuses, for", "reason", problems)
			fmt.Fprintln(env.Stderr, "Nothing was changed.")
			return exitRefused
		}
		asked.DNS = &servers
	}
	if slices.Contains(o.given, "--memory") {
		if _, problem := settings.ParseMemory(o.memory); problem != "" {
			reconcile.List(env.Stderr, "hive setup refuses, for", "reason", []string{"--memory: " + problem})
			fmt.Fprintln(env.Stderr, "Nothing was changed.")
			return exitRefused
		}
		asked.Memory = o.memory
	}
	wanted, refusal := settings.Choose(current, asked)
	if refusal != "" {
		fmt.Fprintf(env.Stderr, "%s\nNothing was changed.\n", refusal)
		return exitRefused
	}
	if _, problems := settings.Parse("what was asked", settings.Format(wanted)); len(problems) > 0 {
		reconcile.List(env.Stderr, "hive setup refuses, for", "reason", problems)
		fmt.Fprintln(env.Stderr, "Nothing was changed.")
		return exitRefused
	}
	// A machine that is set up for the first time, and is given no DNS
	// server for the zones, gets the ones it uses itself.
	if current == nil && asked.DNS == nil {
		const how = "edit the line \"dns\" of %s, or run: sudo hive setup --dns \"<addresses>\" --change"
		taken, left, none := reconcile.Resolvers(env.local())
		wanted.DNS = taken
		if len(taken) > 0 {
			fmt.Fprintf(env.Stdout, "No DNS server was named for the zones, so the nameservers of %s are taken: dns = %s.%s Zones may reach port 53 of each address of that line, and no other port.\nTo name others, "+how+". Review the host and firewall changes first with hive apply --all --dry-run.\n",
				reconcile.ResolvConfName(env.local()), settings.FormatDNS(taken), left, env.SettingsPath)
		} else {
			fmt.Fprintf(env.Stdout, "No DNS server was named for the zones. They would be the nameservers of %s, and %s. dns is written empty: zones resolve no name, and cannot pull an image, until it is set.\nTo set it, "+how+". Then review the host and firewall changes with hive apply --all --dry-run.\n",
				reconcile.ResolvConfName(env.local()), none, env.SettingsPath)
		}
	}
	// The same for the memory that a zone may take: the usual amount.
	if current == nil && asked.Memory == "" {
		fmt.Fprintf(env.Stdout, "No amount of memory was named for the zones, so the usual one is taken: memory = %s. Everything a zone runs may take that much together, and no swap.\nTo name another, edit the line \"memory\" of %s, or run: sudo hive setup --memory <amount> --change. Changing this limit restarts the zones. Review every proposed change with hive apply --all --dry-run.\n",
			wanted.Memory, env.SettingsPath)
	}
	err := env.Install(execute.Setup{Settings: wanted, SettingsPath: env.SettingsPath}, func(line string) {
		fmt.Fprintln(env.Stdout, line)
	})
	if err != nil {
		fmt.Fprintf(env.Stderr, "hive setup FAILED: %v\nCorrect the cause and run it again: it goes on from where the machine is.\n", err)
		return exitRefused
	}
	// The proof that it works: the service is asked, through its socket.
	if c := env.service(); c != nil {
		ctx, cancel := context.WithTimeout(context.Background(), setupWait)
		defer cancel()
		var picture look.Status
		if err := c.JSON(ctx, "GET", wire.Status, nil, &picture); err != nil {
			if _, ok := errors.AsType[*client.Refused](err); !ok {
				fmt.Fprintf(env.Stderr, "hive is installed, but its service did not answer: %v\n", err)
				return exitRefused
			}
			// It answered: the config has a problem, which is not setup's.
		}
		if wanted.Owner == "root" {
			fmt.Fprintln(env.Stdout, "hive's service answers. Its owner is root: no other user may use hive on this machine.")
		} else {
			fmt.Fprintf(env.Stdout, "hive's service answers. %s can run hive without sudo, for example: hive status\n", wanted.Owner)
		}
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
		if volume := q.Get("new-volume"); volume != "" {
			result["requestedNewVolume"] = volume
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
