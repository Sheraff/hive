package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/wire"
)

type diagnosis struct {
	look.Report
	Action     string        `json:"action"`
	RouteState string        `json:"routeState"`
	Next       []suggestion  `json:"next,omitempty"`
	App        string        `json:"app"`
	Zone       string        `json:"zone,omitempty"`
	Quadlet    string        `json:"quadlet,omitempty"`
	State      string        `json:"state,omitempty"`
	Health     string        `json:"health,omitempty"`
	Restarts   int           `json:"restarts"`
	Revision   string        `json:"revision,omitempty"`
	Digest     string        `json:"imageDigest,omitempty"`
	Hostnames  []string      `json:"hostnames,omitempty"`
	Release    *look.Release `json:"release,omitempty"`
	Route      *routeCheck   `json:"route,omitempty"`

	latestCheckFailed bool
}

const latestCheckWarning = "The most recent health check failed."

type routeCheck struct {
	Host     string `json:"host,omitempty"`
	Path     string `json:"path"`
	Expected int    `json:"expected"`
	Status   int    `json:"status,omitempty"`
	Private  bool   `json:"private"`
}

func diagnose(env Env, o options, _ []string) int {
	if o.app.zone != "" {
		if o.path != "" || o.app.host != "" || o.expect != "" {
			return usage(env, "--path, --host and --expect require --app APP. Zone diagnosis makes no HTTPS requests.")
		}
		return diagnoseZone(env, o)
	}
	name := o.appName
	d := diagnosis{App: name, Action: "diagnose", RouteState: "skipped"}
	if o.path != "" {
		if !probe.SimplePath(o.path) {
			return usage(env, "--path needs a simple absolute path such as /ready, without a query or fragment.")
		}
		if o.app.host != "" && !settings.ValidHostname(o.app.host) {
			return usage(env, "--host needs the app's lowercase DNS name without a scheme, port or path.")
		}
		r := &routeCheck{Path: o.path, Host: o.app.host, Expected: 200}
		if o.expect != "" {
			status, err := strconv.Atoi(o.expect)
			if err != nil || status < 200 || status > 499 || len(o.expect) != 3 {
				return usage(env, "--expect needs one HTTP status from 200 to 499.")
			}
			r.Expected = status
		}
		d.Route = r
	} else if o.expect != "" || o.app.host != "" {
		return usage(env, "--expect and --host require --path.")
	}
	var picture look.Status
	d.Time = time.Now()
	if c := env.service(); c == nil {
		d.Add("service", "Hive's service is available", "Missing service socket. Check hive.socket.")
		d.suggest(suggestion{"Review how to set up Hive on this host.", "hive setup --help"})
	} else if err := c.JSON(context.Background(), "GET", wire.Status, url.Values{"stats": {"0"}, "recent": {"0"}, "app": {name}}, &picture); err != nil {
		d.Add("status", "Hive can inspect "+name, err.Error())
	} else {
		d.inspect(picture, probe.LocalHTTPS)
	}
	d.finish()
	if o.json {
		if document(env, d) != exitDone {
			return exitRefused
		}
	} else {
		d.print(env.Stdout)
	}
	if !d.OK {
		return exitRefused
	}
	return exitDone
}

func diagnoseZone(env Env, o options) int {
	apps, err := inspectZone(env.service(), o.app.zone)
	if o.json {
		result := map[string]any{"action": "diagnose", "zone": o.app.zone, "apps": apps}
		if err != nil {
			result["apps"], result["error"] = []diagnosis{}, err.Error()
		}
		if document(env, result) != exitDone {
			return exitRefused
		}
	} else if err != nil {
		return failed(env, err)
	} else {
		for i, d := range apps {
			if i != 0 {
				fmt.Fprintln(env.Stdout)
			}
			d.print(env.Stdout)
		}
	}
	if err != nil || slices.ContainsFunc(apps, func(d diagnosis) bool { return !d.OK }) {
		return exitRefused
	}
	return exitDone
}

// The zone sample names the apps. Each later app sample includes its own
// container inspection and proxy comparison. Recheck membership before
// using any detail because the app may have moved between samples.
func inspectZone(c *client.Client, selected string) ([]diagnosis, error) {
	if c == nil {
		return nil, fmt.Errorf("Missing service socket. Check hive.socket or see hive setup --help.")
	}
	sample := func(scope, target string) (look.Status, error) {
		q := url.Values{"stats": {"0"}, scope: {target}}
		if scope == "app" {
			q.Set("recent", "0")
		}
		var data json.RawMessage
		if err := c.JSON(context.Background(), "GET", wire.Status, q, &data); err != nil {
			return look.Status{}, err
		}
		p, ok := readStatus(data, q.Get("app"), q.Get("zone"))
		if !ok {
			return look.Status{}, fmt.Errorf("Hive could not verify the apps in zone %s. Check hive version --service.", selected)
		}
		return p, nil
	}
	p, err := sample("zone", selected)
	if err != nil {
		return nil, err
	}
	z := p.Zones[0]
	if len(z.Apps) == 0 {
		return nil, fmt.Errorf("No apps to diagnose in zone %s. See hive status --zone %s.", selected, selected)
	}
	apps := make([]diagnosis, 0, len(z.Apps))
	for _, a := range z.Apps {
		d := diagnosis{App: a.Name, Zone: selected, Action: "diagnose", RouteState: "skipped"}
		d.Time = time.Now()
		detail, err := sample("app", a.Name)
		if err != nil || detail.Zones[0].Name != selected {
			d.Add("status", "Hive can inspect "+a.Name+" in "+selected, "Could not confirm the app in this zone. It may have moved or been removed.")
			d.suggest(suggestion{"Check the current apps in this zone.", "hive status --zone " + selected})
		} else {
			d.inspect(detail, nil)
		}
		d.finish()
		apps = append(apps, d)
	}
	return apps, nil
}

func (d *diagnosis) inspect(p look.Status, get func(host, path string, private bool) (int, string)) {
	if p.App != d.App || len(p.Zones) != 1 || len(p.Zones[0].Apps) != 1 || p.Zones[0].Apps[0].Name != d.App {
		d.Add("status", "Snapshot belongs to "+d.App, "Unexpected status response. Check the installed Hive version.")
		return
	}
	z := p.Zones[0]
	a := z.Apps[0]
	d.Time, d.Zone, d.Quadlet = p.Time, z.Name, a.Quadlet
	d.State, d.Health, d.Restarts = a.State, a.Health, a.Restarts
	d.latestCheckFailed = a.LatestCheckFailed()
	d.Release = a.Release
	var proxyProblem string
	if detail := a.Detail; detail != nil {
		if (len(detail.Revision) == 40 || len(detail.Revision) == 64) && gitRevision.MatchString(detail.Revision) {
			d.Revision = detail.Revision
		}
		if recovery.ValidDigest(detail.ImageDigest) {
			d.Digest = detail.ImageDigest
		}
		proxyProblem = detail.ProxyProblem
	}
	preview := suggestion{"Review the full plan and flag changes outside this app.", "hive apply --app " + d.App + " --dry-run"}
	var problem string
	switch {
	case p.ConfigError != "":
		problem = p.ConfigError
		d.suggest(suggestion{"Check the configuration after fixing the files.", "hive validate"})
	case a.Quadlet == look.QuadletInstalled:
		problem = "Only the installed Quadlet exists. Check for a removal or zone move."
	case a.Quadlet == look.QuadletDesired:
		problem = "The app is declared but its Quadlet is missing."
	case a.Quadlet == look.QuadletChanged:
		problem = "The installed Quadlet differs from the declaration."
	case a.Quadlet != look.QuadletMatching:
		problem = "Hive could not verify the installed Quadlet."
	}
	if problem != "" && p.ConfigError == "" {
		d.suggest(preview)
	}
	d.Add("config", "The installed Quadlet matches the declaration.", problem)
	if z.State != look.ZoneRunning {
		d.Add("zone", z.Name+" runs", strings.TrimSpace("Zone "+z.Name+" is "+z.State+". "+z.Note))
		d.suggest(suggestion{"Check the zone and host services.", "hive check"})
	} else {
		inspection := a.InspectionProblem()
		runProblem := inspection
		if a.State != look.Running {
			runProblem = "The app is " + a.State + "."
		} else if a.Container == nil || a.Container.State != "running" {
			runProblem = "Podman did not confirm a running container."
		}
		if runProblem != "" {
			runProblem = strings.Join(append([]string{runProblem}, a.Notes...), " ")
		}
		d.Add("runtime", fmt.Sprintf("%s/%s runs, %d automatic restarts", z.Name, d.App, a.Restarts), runProblem)
		if inspection != "" || a.Container == nil || a.Container.State != "running" {
			// The earlier sample is no longer evidence of health.
			d.Health = ""
		} else {
			switch a.Health {
			case "":
				d.Add("health", "No container health check is configured.", "")
			case "healthy":
				d.Add("health", "The container passed its health check.", "")
			default:
				d.Add("health", "The container passed its health check.", "Container health is "+a.Health+".")
			}
		}
	}
	if r := d.Release; r != nil {
		switch {
		case r.InProgress:
			d.Add("updates", "Release is settled", "A deployment is active. Wait for it to finish.")
		case r.RecoveryRequired || r.Pending:
			d.Add("updates", "Release is settled", "Hive could not confirm how the last deployment ended. The candidate may have changed data.")
		case r.Problem != "":
			d.Add("updates", "Release is settled", r.Problem)
		case r.Pinned:
			d.Add("updates", r.Description(), "")
		default:
			policy := updatePolicy(r.Policy, r.Held && !r.Local)
			switch len(r.Rejected) {
			case 0:
			case 1:
				policy += " Hive skips one rejected image."
			default:
				policy += fmt.Sprintf(" Hive skips %d rejected images.", len(r.Rejected))
			}
			d.Add("updates", policy, "")
		}
		if r.Unsettled() || len(r.Rejected) > 0 || r.Held {
			d.suggest(inspectRelease(d.App))
		}
	}
	if len(p.Notes) > 0 {
		proxyProblem = strings.Join(p.Notes, " ")
	}
	if proxyProblem != "" {
		d.Add("proxy", "Declared routes match installed files", proxyProblem)
		if p.ConfigError == "" {
			d.suggest(preview)
		}
	} else if a.Detail != nil && a.Detail.ProxyChecked && len(a.Hostnames) > 0 {
		d.Hostnames = a.Hostnames
		d.Add("proxy", "Installed proxy files match for "+strings.Join(a.Hostnames, ", ")+".", "")
	}
	if d.Route != nil {
		if problem != "" || proxyProblem != "" {
			d.Add("route", "Requested route can be checked", "Skipped. Hive could not verify the declaration or installed files.")
			return
		}
		if a.Detail == nil || !a.Detail.ProxyChecked {
			d.Add("route", "The service checked the proxy files", "Skipped. Upgrade the Hive service to verify the installed routes.")
			return
		}
		d.checkRoute(a, get)
	}
}

func (d *diagnosis) checkRoute(a look.App, get func(host, path string, private bool) (int, string)) {
	r := d.Route
	if r.Host == "" && len(a.Hostnames) == 1 {
		r.Host = a.Hostnames[0]
	}
	if len(a.Hostnames) == 0 {
		d.Add("route", "The app has a declared hostname", "Skipped. This app has no declared hostname.")
		d.suggest(inspectApp(d.App))
		return
	}
	if !settings.ValidHostname(r.Host) || !slices.Contains(a.Hostnames, r.Host) {
		d.Add("route", "The hostname belongs to this app", "Skipped. Choose a concrete --host from "+strings.Join(a.Hostnames, ", ")+".")
		return
	}
	r.Private = slices.Contains(a.PrivateHostnames, r.Host)
	status, why := get(r.Host, r.Path, r.Private)
	d.RouteState = "failed"
	if status > 0 {
		r.Status = status
	}
	if why != "" {
		d.suggest(suggestion{"Check the local proxy and host services.", "hive check"})
	} else if status != r.Expected {
		why = fmt.Sprintf("Got HTTP %d instead of %d.", status, r.Expected)
		d.suggest(inspectLogs(d.App))
	} else {
		d.RouteState = "passed"
	}
	d.Add("route", fmt.Sprintf("GET https://%s%s through the local proxy returned HTTP %d.", r.Host, r.Path, r.Expected), why)
}

func (d *diagnosis) suggest(step suggestion) {
	if !slices.ContainsFunc(d.Next, func(s suggestion) bool { return s.Command == step.Command }) {
		d.Next = append(d.Next, step)
	}
}

func (d *diagnosis) finish() {
	if d.Route != nil && d.RouteState == "skipped" && !slices.ContainsFunc(d.Checks, func(c look.Check) bool { return c.Part == "route" }) {
		d.Add("route", "The requested route can be checked", "Skipped. Hive could not inspect the installed app.")
	}
	d.Close()
	for _, check := range d.Checks {
		if check.OK {
			continue
		}
		switch check.Part {
		case "runtime":
			if d.Release == nil || !d.Release.RecoveryRequired {
				d.suggest(inspectApp(d.App))
			}
			d.suggest(inspectLogs(d.App))
		case "health":
			d.suggest(suggestion{"Inspect the last health probe and the running image.", "hive status --app " + d.App})
			d.suggest(inspectLogs(d.App))
		}
	}
	if d.OK && d.Route == nil && len(d.Hostnames) > 0 {
		d.suggest(suggestion{"Learn how to choose a safe path for a local HTTPS check.", "hive diagnose --help"})
	}
}

// Name only an observed runtime state. A failed configuration or route
// check does not imply a failed container, and a stale sample is inconclusive.
func (d diagnosis) print(w io.Writer) {
	_, interactive := w.(look.Terminal)
	warnProbe := interactive && d.Health == "healthy" && d.latestCheckFailed
	target, state := d.App, strings.ToUpper(d.State)
	if d.Zone != "" {
		target = d.Zone + "/" + target
	}
	if state == "" {
		state = "UNKNOWN"
	}
	var message, health string
	meaning := "UNKNOWN"
	for _, c := range d.Checks {
		if c.Part == "health" && c.OK {
			health = c.What
		}
		if c.OK {
			continue
		}
		if c.Part == "zone" || c.Part == "runtime" && d.State == look.Running {
			state = "UNKNOWN"
		}
		// A skipped request and an unfinished probe leave the answer open.
		// Configuration and route failures matter even on a healthy app.
		switch {
		case c.Part == "config", c.Part == "proxy", c.Part == "route" && d.RouteState == "failed",
			c.Part == "health" && d.Health == "unhealthy",
			c.Part == "updates" && (d.Release == nil || !d.Release.InProgress):
			meaning = "FAILED"
		}
		if message == "" {
			switch c.Part {
			case "config":
				message = "The installed configuration could not be verified."
			case "runtime", "zone":
				message = "Hive could not confirm a running app."
			case "health":
				message = "The container did not pass its health check."
			case "updates":
				message = "Check the saved release."
			case "proxy":
				message = "Hive could not verify the installed routes."
			case "route":
				message = "The local HTTPS check did not pass."
				if interactive && d.RouteState == "skipped" {
					message = "The local HTTPS check was skipped."
				}
			default:
				message = "Hive could not inspect the app."
			}
		}
	}
	if r := d.Release; r != nil && (r.Pending || r.RecoveryRequired) && !r.InProgress {
		message = "Recovery required."
		meaning = "FAILED"
	}
	if message == "" {
		message = health
		if warnProbe {
			message = latestCheckWarning
		}
	}
	if state == "FAILED" {
		meaning = "FAILED"
	} else if d.OK && state == "RUNNING" && d.Health == "healthy" && !warnProbe {
		meaning = "HEALTHY"
	}
	look.HeadlineAs(w, state, target, message, meaning)
	var fields [][2]string
	add := func(part, text string) {
		if interactive {
			fields = append(fields, [2]string{part, text})
		} else {
			fmt.Fprintln(w, text)
		}
	}
	if !interactive {
		fmt.Fprintln(w)
	}
	for _, c := range d.Checks {
		switch {
		case c.Part == "route" && !c.OK:
			if d.RouteState == "skipped" {
				add(c.Part, look.Warning(w, "Local HTTPS check skipped. "+strings.TrimPrefix(c.Problem, "Skipped. ")))
			} else {
				add(c.Part, look.Bad(w, fmt.Sprintf("GET https://%s%s through the local proxy failed. %s", d.Route.Host, d.Route.Path, c.Problem)))
			}
		case !c.OK:
			add(c.Part, look.Bad(w, c.Problem))
			if c.Part == "updates" && d.Release != nil && d.Release.Held && !d.Release.Pinned {
				add("", updatePolicy(d.Release.Policy, !d.Release.Local))
			}
		case c.Part == "runtime":
			if d.Restarts > 0 {
				add(c.Part, fmt.Sprintf("Automatic restarts   %d", d.Restarts))
			}
		case c.Part == "health" && warnProbe:
			if !d.OK {
				add(c.Part, look.Warning(w, latestCheckWarning))
			}
		case c.What != message:
			add(c.Part, c.What)
		}
	}
	if d.Route == nil {
		add("route", look.Muted(w, "Local HTTPS check skipped. No --path supplied. Hive made no HTTPS request."))
	}
	if len(fields) > 0 {
		look.Section(w, "Checks", "")
		describeFields(w, fields)
	}
	printSuggestions(w, d.Next)
}

// Only flow explanatory prose. Identifiers, digests and paths use Fields directly.
func describeFields(w io.Writer, fields [][2]string) {
	width := 0
	for _, field := range fields {
		width = max(width, len(field[0]))
	}
	for i := range fields {
		fields[i][1] = look.Prose(w, fields[i][1], width+4)
	}
	look.Fields(w, fields)
}
