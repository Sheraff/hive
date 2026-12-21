package config

import (
	"fmt"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Port is one PublishPort= line of a .container file.
type Port struct {
	Value     string `json:"-"` // as written, without the spaces around it
	Address   string `json:"address"`
	Host      int    `json:"host"`      // the port on the machine
	Container int    `json:"container"` // the port inside the container
}

// The two addresses a container publishes on, and no other.
const (
	// LocalAddress is the machine itself: only this machine reaches the
	// port, and that is where the web proxy finds the app.
	LocalAddress = "127.0.0.1"
	// OpenAddress is every address of the machine. A port published there
	// is open to the network: whatever reaches the machine reaches the
	// port, without the web proxy in front. That is over IPv6 too: Podman
	// reads 0.0.0.0 as "no address", and its helper (pasta) then listens
	// for IPv4 and IPv6 together.
	OpenAddress = "0.0.0.0"
)

// mayPublishOn is the one place that says on which addresses of the machine
// a container may publish a port. There are two: the machine's own loopback,
// and every address of the machine, which a file asks for by writing it out
// (0.0.0.0). Nothing else, with no exception: no other address, no IPv6, no
// other way to write the two.
func mayPublishOn(address string) bool {
	return address == LocalAddress || address == OpenAddress
}

// Open reports whether the port is open to the network: published on every
// address of the machine, not on its loopback alone. The app's own file
// says so and nothing else does; in exchange hive shows such a port
// wherever it shows ports.
func (p Port) Open() bool {
	return p.Address == OpenAddress
}

// publishChoices says in words what the two addresses mean. Every message
// about the address of a port ends with it.
const publishChoices = "On " + LocalAddress + " only this machine reaches the port, which is where the web proxy finds the app. On " + OpenAddress + " the port is open to the network: it answers on every address of the machine, IPv4 and IPv6, without the web proxy in front."

// A publish line is written in full: address, port on the machine, port in
// the container. Podman's shorter forms publish on every address or on a
// port of its choice: a port is open to the network only when its line
// says so.
var publishForm = regexp.MustCompile(`^([0-9.]+|\[[0-9a-fA-F:.]+\]):([0-9]+):([0-9]+)(/(tcp|udp))?$`)

// A file of an app's secrets folder, as named in a Secret= line. The name
// goes into a Podman secret name and into a path, so it is kept plain.
var secretFileForm = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// The kinds of a Volume: what an app has mounted, by how its line is
// written.
const (
	// VolumeNamed is a volume of the zone's Podman, with a name. Its files
	// are in the zone's home.
	VolumeNamed = "volume"
	// VolumeBind is a folder or a file of the machine, by its full path.
	VolumeBind = "bind"
	// VolumeAnonymous is a volume without a name: the line holds only the
	// path in the container.
	VolumeAnonymous = "anonymous"
	// VolumeUnit names a .volume file of Quadlet ("data.volume:/data").
	// hive installs no such file.
	VolumeUnit = "unit"
	// VolumeOther is a Volume= line that hive does not take apart: a
	// source that systemd or Quadlet works out ("%h/data", "./data").
	VolumeOther = "other"
	// VolumeMount is a Mount= line. hive does not take those apart either.
	VolumeMount = "mount"
)

// Volume is one Volume= or Mount= line of a .container file: something of
// the machine that the app reads or writes. hive refuses nothing about
// these lines and does nothing for them: Podman makes a named volume when
// the container first starts. "hive status <app>" lists them, so that
// everything an app can reach outside its container is in view.
type Volume struct {
	Line string // as written, with its key: "Volume=web-data:/data:ro"
	Kind string // VolumeNamed, ...
	// Source is the volume's name (VolumeNamed), the path on the machine
	// (VolumeBind) or the .volume file (VolumeUnit).
	Source  string
	Target  string // where the app sees it, in the container
	Options string // what follows the second colon, as written: "ro", "Z,U"
}

// A name that Podman accepts for a volume.
var volumeNameForm = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]*$`)

// parseVolume reads the value of a Volume= line as Quadlet does: up to
// three parts between colons, the source, the path in the container and
// the options. A line with one part is a volume without a name. Nothing is
// refused: what hive cannot name is kept as written.
func parseVolume(value string) Volume {
	v := Volume{Line: "Volume=" + value, Kind: VolumeOther}
	parts := strings.SplitN(value, ":", 3)
	if len(parts) == 1 {
		v.Kind, v.Target = VolumeAnonymous, parts[0]
		return v
	}
	source := parts[0]
	switch {
	case strings.HasPrefix(source, "/"):
		v.Kind = VolumeBind
	case !volumeNameForm.MatchString(source):
		return v
	case strings.HasSuffix(source, ".volume"):
		v.Kind = VolumeUnit
	default:
		v.Kind = VolumeNamed
	}
	v.Source, v.Target = source, parts[1]
	if len(parts) == 3 {
		v.Options = parts[2]
	}
	return v
}

// setting is one "Key=Value" line of a unit file.
type setting struct {
	Section, Key, Value string
}

// settings reads the "Key=Value" lines of a unit file, whatever their
// section, each line by itself: a line that goes on in the next one, with a
// backslash at its end, is read as two.
func settings(content []byte) []setting {
	var out []setting
	var section string
	for raw := range strings.SplitSeq(string(content), "\n") {
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") {
			section = line
			continue
		}
		if key, value, found := strings.Cut(line, "="); found {
			out = append(out, setting{section, strings.TrimSpace(key), strings.TrimSpace(value)})
		}
	}
	return out
}

// checkContainer reads what hive needs from a .container file and returns
// what it refuses in it. app is the name of the app the file belongs to,
// and lines are the file's settings.
func checkContainer(app string, lines []setting) (ports []Port, secrets []string, volumes []Volume, problems []string) {
	seen := map[string]bool{}
	var mounts []Volume
	for _, s := range lines {
		switch s.Key {
		case "PodmanArgs":
			if option := publishOption(s.Value); option != "" {
				problems = append(problems, fmt.Sprintf(
					"PodmanArgs=%s: publish ports with PublishPort=, not through PodmanArgs=: hive would not see the port. (It reads %q as a publish option; write other options in their long form.)",
					s.Value, option))
			}
			if option := networkOption(s.Value); option != "" {
				problems = append(problems, fmt.Sprintf(
					"PodmanArgs=%s: a container's network is not chosen through PodmanArgs= (%s): hive would not see it. Remove the option, and publish the app's ports with PublishPort=. %s",
					s.Value, option, noNetwork))
			}
			if option := podOption(s.Value); option != "" {
				problems = append(problems, fmt.Sprintf(
					"PodmanArgs=%s: a container does not join a pod (%s): %s Remove the option.",
					s.Value, option, podNetwork))
			}
		case "Network":
			if problem := networkProblem(s.Value); problem != "" {
				problems = append(problems, "Network="+s.Value+": "+problem)
			}
		case "Pod":
			if s.Value != "" { // a line without a value names no pod
				problems = append(problems, fmt.Sprintf(
					"Pod=%s: a container does not join a pod: %s Remove the line.",
					s.Value, podNetwork))
			}
		case "PublishPort":
			port, problem := parsePort(s.Value)
			if problem != "" {
				problems = append(problems, "PublishPort="+s.Value+": "+problem)
				continue
			}
			ports = append(ports, port)
		case "Secret":
			file, problem := parseSecret(app, s.Value)
			if problem != "" {
				problems = append(problems, "Secret="+s.Value+": "+problem)
				continue
			}
			if !seen[file] {
				seen[file] = true
				secrets = append(secrets, file)
			}
		// Read for storage and status. A line without a value empties the list, as systemd
		// and Quadlet read it.
		case "Volume":
			if s.Value == "" {
				volumes = nil
				continue
			}
			volumes = append(volumes, parseVolume(s.Value))
		case "Mount":
			if s.Value == "" {
				mounts = nil
				continue
			}
			mounts = append(mounts, Volume{Line: "Mount=" + s.Value, Kind: VolumeMount})
		}
	}
	return ports, secrets, append(volumes, mounts...), problems
}

// image returns what a .container file names as its image: the value of its
// Image= line, as written. hive does not take it apart and refuses nothing
// about it: "hive list" shows it. A line written twice counts once, the
// last one, as systemd reads it. "" for a file without the line.
func image(lines []setting) string {
	value := ""
	for _, s := range lines {
		if s.Key == "Image" {
			value = s.Value
		}
	}
	return value
}

// publishOption returns the word of a PodmanArgs= value that publishes a
// port, or "": "--publish", "--publish-all" and "-P", with or without a
// value attached by "=", and every word that begins with "-p", which is the
// short option alone or with its value right after it ("-p8080:80",
// "-p=8080:80"). One-dash options run together ("-dp 8080:80") are not
// taken apart.
func publishOption(args string) string {
	for word := range strings.FieldsSeq(args) {
		if strings.HasPrefix(strings.Trim(word, `"'`), "-p") || option(word, "--publish", "--publish-all", "-P") != "" {
			return word
		}
	}
	return ""
}

// noNetwork says what to write for a container that needs no network. The
// two refusals of a network that a file chooses end with it.
const noNetwork = "For a container that needs no network at all, write Network=none."

// networkProblem checks each Network= line, including empty ones, wherever
// it is written. The loader then checks membership against the zone's file.
func networkProblem(value string) string {
	switch {
	case value == "none" || value == NetworkFile:
		return ""
	case value == "host":
		return "a container does not get the machine's own network: the app could listen on the home network, on ports that no file names. Remove the line and publish the app's ports with PublishPort=."
	}
	return "only Network=zone.network and Network=none are supported. Other values could join an unmanaged network or open ports that no PublishPort= line names. Remove the line, and publish the app's ports with PublishPort=. " + noNetwork
}

// networkOption returns the word of a PodmanArgs= value that chooses the
// container's network ("--network", "--net", with or without a value
// attached), or "". Which network it names is not looked at, "none"
// included: a network is said in a Network= line, where it is checked.
func networkOption(args string) string {
	return option(args, "--network", "--net")
}

// podNetwork says why a container joins no pod. The containers of a pod
// have one network between them, the pod's, which no file of the config
// describes: it is the same as "Network=container:".
const podNetwork = "it would share the pod's network with the pod's other containers, and hive does not manage that network."

// podOption returns the word of a PodmanArgs= value that puts the container
// in a pod ("--pod", "--pod-id-file"), or "". No pod has to be there
// before: "--pod new:<name>" makes one.
func podOption(args string) string {
	return option(args, "--pod", "--pod-id-file")
}

// option returns the first word of a PodmanArgs= value that is one of the
// named options, alone or with its value attached by "=", or "".
func option(args string, names ...string) string {
	for word := range strings.FieldsSeq(args) {
		name, _, _ := strings.Cut(strings.Trim(word, `"'`), "=")
		if slices.Contains(names, name) {
			return word
		}
	}
	return ""
}

// parsePort reads the value of a PublishPort= line. Whether the port is in
// the block of its zone is checked later, when the zone's user ID is known.
func parsePort(value string) (Port, string) {
	m := publishForm.FindStringSubmatch(value)
	if m == nil {
		return Port{}, "write the address and both ports, for example " + LocalAddress + ":20000:3000. " + publishChoices + " \"hive ports --zone ZONE --next\" gives a free port."
	}
	host, err1 := strconv.Atoi(m[2])
	inside, err2 := strconv.Atoi(m[3])
	if err1 != nil || err2 != nil || inside < 1 || inside > 65535 {
		return Port{}, "a port is a number from 1 to 65535."
	}
	if !mayPublishOn(m[1]) {
		return Port{}, fmt.Sprintf(
			"publish on %s or on %s, and on no other address: %s is neither. %s",
			LocalAddress, OpenAddress, m[1], publishChoices)
	}
	return Port{Value: value, Address: m[1], Host: host, Container: inside}, ""
}

// parseSecret reads the value of a Secret= line and returns the name of the
// file it stands for in the app's secrets folder. The secret is named
// <app>:<file>, and options may follow after a comma.
func parseSecret(app, value string) (string, string) {
	name, _, _ := strings.Cut(value, ",")
	name = strings.TrimSpace(name)
	file, found := strings.CutPrefix(name, app+":")
	if !found {
		return "", fmt.Sprintf(
			"name the secret %s:<file>, where <file> is a file of the app's secrets folder. For example Secret=%s:.env,target=/app/.env",
			app, app)
	}
	if !secretFileForm.MatchString(file) || file == "." || file == ".." {
		return "", "the file name after the colon may hold letters, digits, dots, dashes and underscores only."
	}
	return file, ""
}

// Start is what a .container file says about the start of its app.
type Start struct {
	// NotifyHealthy says that the file has Notify=healthy: the unit counts
	// as started when a message of Podman reaches systemd, and that message
	// can get lost (README, "When an app counts as started").
	NotifyHealthy bool
	// HealthTimeout is how long one health check may take, in seconds: the
	// file's HealthTimeout=, or Podman's own 30 seconds.
	HealthTimeout int64
	// WaitsHealthy says that the file has the line that waits for the
	// health check (WaitLine): the unit counts as started only when its
	// container is healthy. Without it the unit counts as started as soon
	// as Podman has made the container, whatever becomes of it.
	WaitsHealthy bool
}

// The two lines of [Service] that make a unit count as started when its
// container is healthy and has stayed up five more seconds.
const (
	WaitLine = "ExecStartPost=/usr/bin/podman wait --condition=healthy %N"
	StayLine = "ExecStartPost=/usr/bin/sleep 5"
)

// What Podman gives a health check that names no time of its own.
const podmanHealthTimeout = 30

// InstalledRuntime reads the startup and network expectations of an
// already installed unit when its editable source differs or is absent.
func InstalledRuntime(app string, content []byte) (Start, string) {
	lines := settings(content)
	start, _, _ := checkStart(app, lines)
	for _, line := range lines {
		if line.Section == "[Container]" && line.Key == "Network" {
			return start, line.Value
		}
	}
	return start, ""
}

// checkStart reads how a .container file makes its unit count as started.
// It returns what hive refuses in that, and what the owner should know.
//
// A wait for the health check that cannot end well is refused: "podman
// wait --condition=healthy" ends at once with status 125 for a container
// that has no health check, and for a name that no container has. The unit
// would fail at every start.
func checkStart(app string, lines []setting) (start Start, warnings, problems []string) {
	start.HealthTimeout = podmanHealthTimeout
	name, health := "", false
	var waits []string
	for _, s := range lines {
		switch s.Key {
		case "Notify":
			start.NotifyHealthy = s.Value == "healthy"
		case "ContainerName":
			name = s.Value
		case "HealthCmd":
			health = s.Value != "" && s.Value != "none"
		case "HealthTimeout":
			start.HealthTimeout = healthTimeout(s.Value)
		case "ExecStartPost":
			if waitsForHealth(s.Value) {
				waits = append(waits, s.Value)
			}
		}
	}
	start.WaitsHealthy = len(waits) > 0
	for _, wait := range waits {
		if !health {
			problems = append(problems, fmt.Sprintf(
				"ExecStartPost=%s: this waits for the container's health check, and the file has no HealthCmd= line. Without a health check \"podman wait\" ends at once with status 125, and the app would fail at every start. Add a HealthCmd= line, or remove this one.",
				wait))
		}
		if !strings.Contains(wait, "%N") || name == app {
			continue
		}
		named := fmt.Sprintf("the file names its container %s (ContainerName=%s)", name, name)
		if name == "" {
			named = fmt.Sprintf("the file has no ContainerName= line, so Podman names the container systemd-%s", app)
		}
		problems = append(problems, fmt.Sprintf(
			"ExecStartPost=%s: %%N stands for the file's name, %s, and %s. The wait would find no container %s and end at once with status 125, and the app would fail at every start. Write ContainerName=%s.",
			wait, app, named, app, app))
	}
	if start.NotifyHealthy {
		instead := fmt.Sprintf("Remove the line and write these two under [Service] instead: %q and %q.", WaitLine, StayLine)
		if len(waits) > 0 {
			instead = "Remove the line: the file already waits for the health check with ExecStartPost=."
		}
		warnings = append(warnings,
			"Notify=healthy: Podman's message that the container is healthy can get lost on its way to systemd; the app then runs but counts as starting, until systemd stops it and starts it again. "+instead)
	}
	return start, warnings, problems
}

// waitsForHealth reports whether the command of an ExecStartPost= line is
// "podman wait" for a healthy container.
func waitsForHealth(command string) bool {
	words := strings.Fields(command)
	for i, word := range words {
		// systemd's marks in front of a program ("-", "@", "+", "!", ":").
		program := strings.TrimLeft(word, "-@+!:")
		if path.Base(program) != "podman" || i+1 >= len(words) || words[i+1] != "wait" {
			continue
		}
		rest := " " + strings.Join(words[i+2:], " ") + " "
		return strings.Contains(rest, " --condition=healthy ") || strings.Contains(rest, " --condition healthy ")
	}
	return false
}

// healthTimeout reads the value of a HealthTimeout= line, in seconds: a
// length of time as Podman writes it ("5s", "1m30s"), or a number of
// seconds. What it cannot read is Podman's own.
func healthTimeout(value string) int64 {
	if d, err := time.ParseDuration(value); err == nil && d > 0 {
		return int64((d + time.Second - 1) / time.Second)
	}
	if n, err := strconv.ParseInt(value, 10, 64); err == nil && n > 0 {
		return n
	}
	return podmanHealthTimeout
}

// AutoUpdate also identifies native declarations for migration warnings.
// Hive never runs a zone-wide Podman update.
func (a App) AutoUpdate() string {
	if a.Policy != "" {
		return string(a.Policy)
	}
	var policy string
	for _, s := range settings(a.Container) {
		if s.Section == "[Container]" && s.Key == "AutoUpdate" {
			policy = s.Value
		}
	}
	switch policy {
	case "", "local", "registry":
		return policy
	default:
		return "unknown"
	}
}

// A common mistake when moving an offline draft is replacing every
// loopback port, including both probes. Limit this hint to the template
// in hive new. A separate internal health port can be intentional.
func healthPortHint(lines []setting, ports []Port) string {
	if len(ports) != 1 || ports[0].Host == ports[0].Container {
		return ""
	}
	p := ports[0]
	prefix := fmt.Sprintf("wget -q -O /dev/null http://127.0.0.1:%d/", p.Host)
	for _, s := range lines {
		if s.Section == "[Container]" && (s.Key == "HealthCmd" || s.Key == "HealthStartupCmd") && strings.HasPrefix(s.Value, prefix) {
			return fmt.Sprintf("%s probes the host port %d from inside the container. Did you mean %d? When moving a draft, change the host port only in PublishPort and reverse_proxy.", s.Key, p.Host, p.Container)
		}
	}
	return ""
}

// Recognize just the single literal upstream emitted by hive new.
// A site can intentionally proxy another application, so a mismatch
// is a cue for review. Only Caddy interprets the site.
var singleUpstream = regexp.MustCompile(`^[a-z0-9.-]+ \{\n(?:[ \t]+import (?:private|hive_internal)\n)?[ \t]+reverse_proxy 127\.0\.0\.1:([1-9][0-9]{0,4})\n\}\n?$`)

func (a App) proxyPortHint(published map[int]string) string {
	if len(a.Ports) != 1 || a.Ports[0].Open() {
		return ""
	}
	match := singleUpstream.FindSubmatch(a.Proxy)
	if match == nil {
		return ""
	}
	upstream, _ := strconv.Atoi(string(match[1]))
	host := a.Ports[0].Host
	if upstream == host {
		return ""
	}
	owner := ""
	if path := published[upstream]; path != "" {
		owner = " That port is declared by " + path + "."
	}
	return fmt.Sprintf("%s points to 127.0.0.1:%d.%s To reach %s, use reverse_proxy 127.0.0.1:%d to match PublishPort in %s.", a.ProxyPath(), upstream, owner, a.Name, host, a.ContainerPath())
}
