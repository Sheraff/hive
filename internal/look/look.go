// Package look turns what systemd and Podman say about a zone into the
// picture that "hive status", "hive logs", "hive release update" and "hive check"
// show. It only reads text and computes: the service runs the commands, and
// the command prints what this package renders.
//
// The types here are also the JSON of "hive status --json" and
// "hive check --json", for agents and for the dashboard.
package look

import (
	"fmt"
	"slices"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/plan"
)

// Status combines the configured apps with what the machine reports.
// The status command also includes installed apps missing from the config.
type Status struct {
	Time   time.Time `json:"time"`
	Config string    `json:"config"` // the config folder
	// ConfigError explains why only installed apps could be shown.
	ConfigError string `json:"configError,omitempty"`
	Zones       []Zone `json:"zones"`
	// App is set when one app was asked about: then Zones holds that app
	// alone, with its Detail.
	App string `json:"app,omitempty"`
	// Zone is set only for a zone request, even on a single-zone host.
	Zone string `json:"zone,omitempty"`
	// Notes say what could not be shown, when something could not.
	Notes []string `json:"notes,omitempty"`
	// For one app, keep checks prompted by a problem separate from
	// optional ways to inspect a healthy deployment.
	Next    []Suggestion `json:"next,omitempty"`
	Explore []Suggestion `json:"explore,omitempty"`
}

// Suggestion pairs a command with the question or task it addresses.
type Suggestion struct {
	Purpose string `json:"purpose"`
	Command string `json:"command"`
}

// The states of a zone.
const (
	ZoneRunning = "running"
	ZoneStopped = "stopped" // its user manager does not run
	ZoneMissing = "missing" // its user does not exist: "hive apply" has not made it
	ZoneUnknown = "unknown" // it could not be asked
)

// ShellRootOnly is the only non-default zone shell policy.
const ShellRootOnly = "root-only"

// Zone is a zone in the live picture.
type Zone struct {
	Name  string `json:"name"`
	User  string `json:"user"`
	UID   int    `json:"uid"`
	State string `json:"state"`
	Shell string `json:"shell,omitempty"` // installed policy
	// Note says what is wrong with the zone, when something is.
	Note string `json:"note,omitempty"`
	Apps []App  `json:"apps"`
	// Strays are containers that run in the zone and that the config does
	// not have.
	Strays []string `json:"strays,omitempty"`
}

// The states of an app: hive's one word for it, from what systemd says about
// the unit and what Podman says about the container.
const (
	Running    = "running"
	Starting   = "starting"
	Stopping   = "stopping"
	Stopped    = "stopped"
	Failed     = "failed"
	Restarting = "restarting" // it failed, and systemd is about to start it again
	Missing    = "missing"    // its unit is not installed
	Unknown    = "unknown"
)

// Quadlet compares the desired .container file with its installed copy.
// It says nothing about whether systemd or Podman has reloaded that file.
const (
	QuadletMatching   = "matching"
	QuadletChanged    = "changed"
	QuadletDesired    = "desired-only"
	QuadletInstalled  = "installed-only"
	QuadletUnverified = "unverified"
)

// App is one declared or installed app.
type App struct {
	Release *Release `json:"release,omitempty"`
	Name    string   `json:"name"`
	Zone    string   `json:"zone"`
	Unit    string   `json:"unit"`
	Quadlet string   `json:"quadlet,omitempty"`
	// State is hive's word for the app (Running, Stopped, ...).
	State string `json:"state"`
	// Health is Podman's word for the container's health check: "healthy",
	// "unhealthy", "starting", or "" when the container has no check or
	// there is no container.
	Health string `json:"health"`
	// Since is when the app came to run, in seconds since 1970. 0 when it
	// does not run.
	Since    int64 `json:"since"`
	Restarts int   `json:"restarts"` // by systemd, after a failure
	// CPUPercent is the share of one processor the container used between
	// two looks; 100 is one whole processor. Null when it was not measured.
	CPUPercent  *float64 `json:"cpuPercent"`
	MemoryBytes *int64   `json:"memoryBytes"`
	Image       string   `json:"image"`   // the name the container was started from
	ImageID     string   `json:"imageId"` // which image that name was then
	// Version is the image's own version (the label
	// org.opencontainers.image.version), when it has one.
	Version string `json:"version,omitempty"`
	// Metrics lists endpoints advertised by the running container.
	// Hive does not probe them.
	Metrics *Metrics `json:"metrics,omitempty"`
	// Ports are declared in the config, not observed live.
	Ports []config.Port `json:"ports"`
	// Network and NetworkAliases are the declarations in the app's file.
	Network        string   `json:"network,omitempty"`
	NetworkAliases []string `json:"networkAliases,omitempty"`
	// Hostnames are the names the web proxy answers to for this app: the
	// site addresses of its proxy.caddy, as Caddy itself reads them.
	Hostnames []string `json:"hostnames"`
	// PrivateHostnames are those of them that are private: served on this
	// machine's Tailscale addresses only. Left out when there is none.
	PrivateHostnames []string   `json:"privateHostnames,omitempty"`
	Systemd          Unit       `json:"systemd"`
	Container        *Container `json:"container"` // null when Podman has none
	// Notes say what does not fit in a word: why it failed, or that
	// systemd and Podman disagree.
	Notes  []string `json:"notes,omitempty"`
	Detail *Detail  `json:"detail,omitempty"`
}

// Up reports whether the app runs: its unit counts as started for systemd,
// and its health check, if it has one, does not fail. It is what "hive
// restart" and "hive release update" call a success.
func (a App) Up() bool {
	return a.State == Running && a.Container != nil && a.Container.State == "running" && a.Health != "unhealthy"
}

// Ready reports whether the app is up and settled: Podman confirms its
// container and image, and its health check, if it has one, has passed. Up
// also accepts a check that has not passed yet.
func (a App) Ready() bool {
	return a.Up() && a.Container.ID != "" && a.ImageID != "" && (a.Health == "" || a.Health == "healthy")
}

// ReadinessProblem checks the app, its release and its network in one
// observation. Callers establish which installed units they are checking.
func (a App) ReadinessProblem() string {
	switch {
	case a.Release != nil && a.Release.Unsettled():
		return a.Release.Description()
	case a.State != Running:
		return "The app is " + a.State + "."
	case a.Health != "" && a.Health != "healthy":
		return "Container health is " + a.Health + "."
	case !a.Ready():
		return "Podman did not confirm a running image."
	}
	networks := a.Container.Networks
	switch a.Network {
	case config.NetworkFile:
		if len(networks) != 1 || networks[0] != plan.NetworkName {
			return "Podman did not confirm the expected zone.network attachment."
		}
	case "", "none":
		if slices.Contains(networks, plan.NetworkName) || a.Network == "none" && len(networks) > 0 {
			return "Podman reports an unexpected network attachment."
		}
	default:
		return "Unknown network declaration."
	}
	return ""
}

// Sample is what Podman measured of one container at one moment.
type Sample struct {
	Name        string
	ContainerID string
	CPUNano     int64 // processor time used since the container started
	MemoryBytes int64
	MemoryLimit int64
	Processes   int
	AtNano      int64 // when it was measured
}

// ZoneAnswers is what one zone answered. Units, Containers and the samples
// are as the parsers of this package return them.
type ZoneAnswers struct {
	State      string // ZoneRunning, ...
	Note       string
	Units      map[string]Unit
	Containers []Container
	// Before and After are two measurements a moment apart. Either can be
	// nil.
	Before, After map[string]Sample
}

// ZoneOf is one zone of the config, with its apps: what Build starts from.
type ZoneOf struct {
	Name string
	User string
	UID  int
	Apps []AppOf
}

// AppOf is one app of the config.
type AppOf struct {
	Name      string
	Unit      string
	Quadlet   string
	Ports     []config.Port
	Hostnames []string
	// PrivateHostnames are those of the hostnames that are private.
	PrivateHostnames []string
	Network          string
	NetworkAliases   []string
	// Start is what the app's .container file says about its start.
	Start config.Start
}

// Build makes the picture: every zone and app of the config, in the config's
// order, each with what its zone answered. An app the machine knows nothing
// about is still there, as unknown.
func Build(now time.Time, folder string, zones []ZoneOf, answers map[string]ZoneAnswers) Status {
	s := Status{Time: now, Config: folder}
	for _, z := range zones {
		a, asked := answers[z.Name]
		if !asked {
			a = ZoneAnswers{State: ZoneUnknown}
		}
		zone := Zone{Name: z.Name, User: z.User, UID: z.UID, State: a.State, Note: a.Note, Apps: []App{}}
		known := map[string]bool{}
		for _, app := range z.Apps {
			known[app.Name] = true
			zone.Apps = append(zone.Apps, buildApp(now, z, app, a))
		}
		for _, c := range a.Containers {
			if !known[c.Name] {
				zone.Strays = append(zone.Strays, c.Name)
			}
		}
		slices.Sort(zone.Strays)
		s.Zones = append(s.Zones, zone)
	}
	return s
}

func buildApp(now time.Time, z ZoneOf, of AppOf, a ZoneAnswers) App {
	app := App{Name: of.Name, Zone: z.Name, Unit: of.Unit, Quadlet: of.Quadlet, Ports: of.Ports,
		Hostnames: of.Hostnames, PrivateHostnames: of.PrivateHostnames,
		Network: of.Network, NetworkAliases: of.NetworkAliases}
	if app.Ports == nil {
		app.Ports = []config.Port{}
	}
	if app.Hostnames == nil {
		app.Hostnames = []string{}
	}
	switch a.State {
	case ZoneMissing:
		app.State = Missing
		return app
	case ZoneStopped:
		app.State = Stopped
		return app
	case ZoneUnknown:
		app.State = Unknown
		return app
	}
	unit := a.Units[of.Unit]
	app.Systemd = unit
	app.Restarts = unit.Restarts
	for i := range a.Containers {
		if a.Containers[i].Name == of.Name {
			c := a.Containers[i]
			app.Container = &c
			app.Health = c.Health
			app.Image, app.ImageID = c.Image, c.ImageID
			app.Version = c.Labels["org.opencontainers.image.version"]
			app.Metrics = c.metrics(z.UID)
		}
	}
	app.State, app.Notes = Verdict(now, of.Start, unit, app.Container)
	if app.State == Running {
		app.Since = unit.ActiveSince
	}
	if after, ok := a.After[of.Name]; ok && app.Container != nil && after.ContainerID == app.Container.ID {
		memory := after.MemoryBytes
		app.MemoryBytes = &memory
		if before, ok := a.Before[of.Name]; ok {
			app.CPUPercent = CPUPercent(before, after)
		}
	}
	return app
}

// CPUPercent is the share of one processor that a container used between
// two samples. Nil when the two are not of the same container, or not in
// order.
func CPUPercent(before, after Sample) *float64 {
	elapsed := after.AtNano - before.AtNano
	used := after.CPUNano - before.CPUNano
	if before.ContainerID != after.ContainerID || elapsed <= 0 || used < 0 {
		return nil
	}
	percent := float64(used) / float64(elapsed) * 100
	return &percent
}

// How long after its health check an app whose file has Notify=healthy may
// still be starting before hive says that Podman's message was lost.
const lostReadyMargin = 5

// Verdict is hive's word for an app, and what must be said next to it.
//
// An app whose unit systemd is still starting is starting, whatever its
// container says. A healthy container under such a unit is the normal end
// of every start: the unit of an app counts as started when the container
// is healthy and has stayed up five more seconds (the two ExecStartPost=
// lines of its file), and systemd ends the wait at TimeoutStartSec.
//
// One case gets a note. With Notify=healthy in its file, the unit waits for
// a message of Podman instead, which can get lost: the container is then
// healthy while its unit stays "activating" until TimeoutStartSec, when
// systemd stops the container and starts it again. Such an app is healthy
// within the time of one health check from its container's start, so a
// healthy container that is older than that, and a margin, under a unit
// that is still starting, is that case.
func Verdict(now time.Time, start config.Start, u Unit, c *Container) (state string, notes []string) {
	up := c != nil && c.State == "running"
	switch {
	case u == (Unit{}):
		return Unknown, []string{"systemd did not report its unit."}
	case u.Load == "not-found":
		note := "its unit is not installed."
		if up {
			note = "a container of that name runs, but its unit is not installed."
		}
		return Missing, []string{note}
	case u.Active == "active":
		if !up {
			return Unknown, []string{"systemd counts the unit as running, but Podman has no running container of that name."}
		}
		if c.Health == "unhealthy" {
			return Running, []string{"its health check fails."}
		}
		return Running, nil
	case u.Active == "activating" && u.Sub == "auto-restart":
		return Restarting, []string{fmt.Sprintf("it failed (%s) and systemd is about to start it again.", u.Result)}
	case u.Active == "activating":
		if start.NotifyHealthy && up && c.Health == "healthy" && c.StartedAt > 0 && now.Unix()-c.StartedAt > start.HealthTimeout+lostReadyMargin {
			note := "The container is healthy. With Notify=healthy, systemd may miss Podman's startup notification."
			if stop := u.StartedAt + u.TimeoutStartSec; u.StartedAt > 0 && u.TimeoutStartSec > 0 {
				note += fmt.Sprintf(" Startup times out at %s.", time.Unix(stop, 0).In(now.Location()).Format("15:04:05"))
			}
			return Starting, []string{note}
		}
		return Starting, nil
	case u.Active == "deactivating":
		return Stopping, nil
	case u.Active == "failed" && stoppedByHand(u) && !up:
		return Stopped, []string{"it was stopped. The process exited with status 143, which systemd records as a failure."}
	case u.Active == "failed":
		return Failed, []string{failure(u)}
	case u.Active == "inactive":
		if up {
			return Stopped, []string{"its unit is stopped, but a container of that name runs."}
		}
		return Stopped, nil
	}
	return Unknown, []string{fmt.Sprintf("systemd says %q (%s).", u.Active, u.Sub)}
}

// stoppedByHand reports whether a unit that systemd counts as failed was in
// fact stopped: its main process ended with status 143 (128 + 15, the stop
// signal). A unit of hive that ends like that by itself is started again by
// systemd (Restart=on-failure), so one that stays down was stopped by
// "systemctl stop".
func stoppedByHand(u Unit) bool {
	return u.Result == "exit-code" && u.ExitStatus == 143
}

// failure says in words why systemd counts a unit as failed.
func failure(u Unit) string {
	switch u.Result {
	case "exit-code":
		return fmt.Sprintf("its main process ended with status %d.", u.ExitStatus)
	case "timeout":
		return "it did not start within its time (TimeoutStartSec), or did not stop within its time."
	case "start-limit-hit":
		return "it was started too often in a short time, and systemd gave up."
	case "oom-kill":
		return "it was killed for using too much memory."
	case "signal", "core-dump":
		return "its main process was killed by a signal."
	}
	return fmt.Sprintf("systemd's reason: %s.", u.Result)
}
