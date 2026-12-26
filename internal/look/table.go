package look

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/zone"
)

// Table prints the status as one table, and under it what does not fit in
// a row.
func Table(w io.Writer, s Status) {
	networks := optionalColumn{}
	rows := [][]string{{"ZONE", "APP", "STATE", "HEALTH", "UPTIME", "RESTARTS", "CPU", "MEMORY", "IMAGE", "PORT", "HOSTNAME"}}
	notes := append([]string{}, s.Notes...)
	if s.ConfigError != "" && len(s.Zones) == 0 {
		Headline(w, "UNKNOWN", "HOST", "No installed zones found. Hive could not read the configuration.")
		under(w, append(notes, s.ConfigError))
		return
	}
	if s.ConfigError != "" {
		notes = append(notes, "Showing installed apps only. "+s.ConfigError)
	}
	_, interactive := w.(Terminal)
	var next, explore []Suggestion
	var manual, restricted []string
	var hasApps, declared, storage bool
	for _, z := range s.Zones {
		if z.Shell == ShellRootOnly {
			restricted = append(restricted, z.Name)
		}
		switch z.State {
		case ZoneMissing:
			note := fmt.Sprintf("Zone %s has no account %s.", z.Name, z.User)
			preview := MissingZoneAdvice(z.Name)
			if interactive {
				if !slices.Contains(next, preview) {
					next = append(next, preview)
				}
			} else {
				note += " " + preview.Inline()
			}
			notes = append(notes, note)
		case ZoneStopped:
			notes = append(notes, fmt.Sprintf("Zone %s is stopped. %s", z.Name, z.Note))
		case ZoneUnknown:
			notes = append(notes, fmt.Sprintf("Hive could not inspect zone %s. %s", z.Name, z.Note))
		}
		if len(z.Apps) == 0 {
			rows = append(rows, []string{z.Name, "-", z.State, "-", "-", "-", "-", "-", "-", "-", "-"})
		}
		var manualApps []string
		for _, a := range z.Apps {
			hasApps = true
			rows = append(rows, row(w, s.Time, a))
			networks.add("NETWORK", networkCell(a.Network, a.NetworkAliases), len(rows)-1)
			if a.Quadlet != "" {
				declared = declared || len(a.Ports)+len(a.Hostnames) > 0 || a.Network != ""
				storage = storage || a.Detail != nil && len(a.Detail.Secrets)+len(a.Detail.Volumes) > 0
			}
			label := z.Name + "/" + a.Name + "   "
			if warning := quadletWarning(a); warning != "" && s.ConfigError == "" {
				notes = append(notes, label+warning)
			}
			if g := a.Release; g != nil {
				switch {
				case !g.needsAttention():
					if g.Policy == recovery.Manual {
						manual = append(manual, z.Name+"/"+a.Name)
						manualApps = append(manualApps, a.Name)
					}
				case !zone.ValidName(a.Name):
					notes = append(notes, label+g.Description())
				case interactive:
					notes = append(notes, label+g.Description())
					next = append(next, g.review(a.Name))
				default:
					notes = append(notes, label+g.Summary(a.Name))
				}
			}
			for _, note := range a.Notes {
				notes = append(notes, label+note)
			}
		}
		if len(manualApps) > 1 && zone.ValidName(z.Name) {
			explore = append(explore, Suggestion{viewRelease, "hive release status --zone " + z.Name})
		} else if len(manualApps) == 1 && zone.ValidName(manualApps[0]) {
			explore = append(explore, Suggestion{viewRelease, "hive release status --app " + manualApps[0]})
		}
		for _, name := range z.Strays {
			notes = append(notes, fmt.Sprintf("The zone %s has a container %s that the config does not have.", z.Name, name))
		}
	}
	if len(rows) == 1 {
		noZones(w, s.Config)
		under(w, notes)
		return
	}
	networks.appendTo(rows)
	shortened := overview(w, rows, false)
	var hints [][2]string
	if interactive && hasApps {
		hints = append(hints, LiveAppHint(w, ""))
	}
	if shortened && hasApps {
		command := "hive list"
		if s.Zone != "" {
			command += " --zone " + s.Zone
		}
		hints = append(hints, [2]string{"Configured ports and routes", Command(w, command)})
	} else if storage || declared {
		hint := "Ports, hostnames and networks come from the config."
		if storage {
			hint = "Ports, hostnames, networks, mounts and secret names come from the config."
		}
		if interactive {
			fmt.Fprintln(w, Muted(w, Prose(w, hint, 0)))
		} else {
			notes = append(notes, hint)
		}
	}
	Fields(w, hints)
	if len(manual) > 0 {
		fmt.Fprintln(w, Muted(w, Prose(w, "Manual updates only for "+strings.Join(manual, ", ")+".", 0)))
	}
	shellAccess(w, restricted)
	under(w, notes)
	PrintSuggestions(w, next)
	printGroup(w, "Explore", explore)
}

func shellAccess(w io.Writer, zones []string) {
	if len(zones) > 0 {
		fmt.Fprintln(w, Muted(w, Prose(w, "Root-only shell access in "+strings.Join(zones, ", ")+".", 0)))
	}
}

// LiveAppHint points to a single app's status, using APP in overviews.
func LiveAppHint(w io.Writer, app string) [2]string {
	if app == "" {
		app = "APP"
	}
	return [2]string{"Live app details", Command(w, "hive status --app "+app)}
}

// Hide a column until at least one app has a value for it.
type optionalColumn map[int]string

func (c optionalColumn) add(heading, value string, row int) {
	if value != "" {
		c[0] = heading
		c[row] = value
	}
}

func (c optionalColumn) appendTo(rows [][]string) {
	if len(c) == 0 {
		return
	}
	for i := range rows {
		value := c[i]
		if value == "" {
			value = "-"
		}
		rows[i] = append(rows[i], value)
	}
}

func networkCell(network string, aliases []string) string {
	if len(aliases) > 0 {
		return network + " (" + strings.Join(aliases, ",") + ")"
	}
	return network
}

// noZones is the one sentence in place of a table without a row.
func noZones(w io.Writer, folder string) {
	fmt.Fprintf(w, "There are no zones: %s is empty.\n", Bold(w, folder+"/zones"))
}

// under prints what does not fit in a row, after an empty line.
func under(w io.Writer, notes []string) {
	if len(notes) > 0 {
		if _, ok := w.(Terminal); ok {
			Section(w, "Notes", "")
		} else {
			fmt.Fprintln(w)
		}
		for _, note := range notes {
			Warn(w, note)
		}
	}
}

func row(w io.Writer, now time.Time, a App) []string {
	uptime, cpu, memory, image, health := "-", "-", "-", "-", "-"
	if a.Since > 0 {
		uptime = Uptime(now.Unix() - a.Since)
	}
	if a.CPUPercent != nil {
		cpu = fmt.Sprintf("%.1f%%", *a.CPUPercent)
	}
	if a.MemoryBytes != nil {
		memory = Bytes(*a.MemoryBytes)
	}
	if a.Health != "" {
		health = a.Health
		// The summary normally has only a single sample. If a detailed
		// inspection is available, respect any later evidence of failure.
		if health == "healthy" && (!a.Up() || a.Detail != nil && (a.InspectionProblem() != "" || a.LatestCheckFailed())) {
			health = Warning(w, health)
		}
	}
	switch {
	case a.Version != "":
		image = a.Version
	case len(a.ImageID) >= 12:
		image = a.ImageID[:12]
	}
	return []string{a.Zone, a.Name, a.State, health, uptime, fmt.Sprint(a.Restarts), cpu, memory, image, portCell(a.Ports), hostnameCell(a.Hostnames, a.PrivateHostnames)}
}

// portCell is the PORT cell of an app's row, in "hive status" and in "hive
// list": the ports on the machine itself first, as they always were; then,
// after the word "open:", those that are open to the network. A row says
// it itself, with no column and no line more.
func portCell(ports []config.Port) string {
	var local, open []string
	for _, p := range ports {
		if p.Open() {
			open = append(open, fmt.Sprint(p.Host))
		} else {
			local = append(local, fmt.Sprint(p.Host))
		}
	}
	port := strings.Join(local, ",")
	if len(open) > 0 {
		port = strings.TrimSpace(port + " open:" + strings.Join(open, ","))
	}
	if port == "" {
		port = "-"
	}
	return port
}

// hostnameCell is the HOSTNAME cell of an app's row, in both tables. A
// private hostname is marked, as an open port is in its cell.
func hostnameCell(hostnames, private []string) string {
	if len(hostnames) == 0 {
		return "-"
	}
	marked := slices.Clone(hostnames)
	for i, host := range marked {
		if slices.Contains(private, host) {
			marked[i] += " (private)"
		}
	}
	return strings.Join(marked, ",")
}

func columnWidths(rows [][]string) []int {
	width := make([]int, len(rows[0]))
	for _, row := range rows {
		for i, cell := range row {
			width[i] = max(width[i], textWidth(cell))
		}
	}
	return width
}

// Columns aligns a rectangular table with a header row. Measure before
// adding style codes. A label may contain a tab, so do not feed cells into
// a tabwriter. Only the interactive layout folds trailing fields below a row.
func Columns(w io.Writer, rows [][]string) error {
	if len(rows) == 0 {
		return nil
	}
	head := rows[0]
	width := columnWidths(rows)
	t, interactive := w.(Terminal)
	count := len(head)
	if interactive && t.Width > 0 {
		used := 0
		for i, n := range width {
			if used+n > t.Width {
				count = i
				break
			}
			used += n + 2
		}
		// If even the row identity would be split, label every field.
		if count < 2 {
			count = 0
		}
	}
	for index, row := range rows {
		var line strings.Builder
		for i, cell := range row[:count] {
			text := cell
			if index == 0 {
				text = Heading(w, cell)
			} else if interactive {
				text = tableValue(w, head[i], cell)
			}
			line.WriteString(text)
			if i+1 < count {
				line.WriteString(strings.Repeat(" ", width[i]-textWidth(cell)+2))
			}
		}
		if count > 0 {
			if _, err := fmt.Fprintln(w, strings.TrimRight(line.String(), " ")); err != nil {
				return err
			}
		}
		if index > 0 && count < len(head) {
			if err := t.details(head[count:], row[count:]); err != nil {
				return err
			}
			if count == 0 && index < len(rows)-1 {
				if _, err := fmt.Fprintln(w); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// Uptime writes a number of seconds as people read it: "42s", "5m 12s",
// "3h 04m", "12d 3h".
func Uptime(seconds int64) string {
	if seconds < 0 {
		seconds = 0
	}
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", seconds)
	case seconds < 3600:
		return fmt.Sprintf("%dm %02ds", seconds/60, seconds%60)
	case seconds < 86400:
		return fmt.Sprintf("%dh %02dm", seconds/3600, seconds%3600/60)
	}
	return fmt.Sprintf("%dd %dh", seconds/86400, seconds%86400/3600)
}

// Bytes writes a size in the unit that keeps it short: "88.0 KiB",
// "23.4 MiB".
func Bytes(n int64) string {
	units := []string{"B", "KiB", "MiB", "GiB", "TiB"}
	value := float64(n)
	i := 0
	for value >= 1024 && i < len(units)-1 {
		value /= 1024
		i++
	}
	if i == 0 {
		return fmt.Sprintf("%d B", n)
	}
	return fmt.Sprintf("%.1f %s", value, units[i])
}

// One prints the runtime observation, warnings, details and next steps.
func One(w io.Writer, s Status) {
	if len(s.Zones) != 1 || len(s.Zones[0].Apps) != 1 || s.App != "" && s.App != s.Zones[0].Apps[0].Name {
		fmt.Fprintln(w, State(w, "UNKNOWN")+"   Hive did not return a single matching app.")
		return
	}
	a := s.Zones[0].Apps[0]
	appIntro(w, s, s.Zones[0], a)
	t, interactive := w.(Terminal)
	d := a.Detail
	if d == nil {
		d = &Detail{}
	}
	page := appView{a, d, s.Time.Location(), interactive}
	service, build := page.service(), page.build()
	if s.Zones[0].Shell == ShellRootOnly {
		service.add("Shell access", "Root only")
	}
	network, podman := page.networks()
	health, memory, access := page.health(), page.memory(), page.access()

	if interactive {
		t.appFields("Runtime", "", slices.Concat(health, service, memory, podman))
		t.appFields("Image & updates", "", build)
		hint := ""
		if len(a.Ports)+len(d.Volumes) > 0 {
			hint = "declared host -> container"
		}
		t.appFields("Configuration", hint, slices.Concat(network, access))
	} else {
		slices.Concat(service, build, network, podman, health, memory, access).plain(w)
	}
	if len(d.Recent) > 0 {
		if interactive {
			Section(t, "Recent output", a.Unit)
		} else {
			fmt.Fprintf(w, "\nRecent output from %s\n", a.Unit)
		}
		for _, line := range d.Recent {
			fmt.Fprintf(w, "  %s\n", line.format(w, page.where))
		}
	}
	next, explore := s.Next, s.Explore
	if next == nil && explore == nil {
		next, explore = s.Suggestions()
	}
	PrintSuggestions(w, next)
	printGroup(w, "Explore", explore)
}

// appView collects the same facts for both layouts. The terminal groups
// observations separately from configuration, while plain text keeps the
// existing field order and wording.
type appView struct {
	app         App
	detail      *Detail
	where       *time.Location
	interactive bool
}

func (v appView) when(seconds int64) string {
	return time.Unix(seconds, 0).In(v.where).Format("2006-01-02 15:04:05")
}

func (v appView) service() appFields {
	a := v.app
	var service appFields
	if u := a.Systemd; u.Load != "" {
		unit := service.add("unit", fmt.Sprintf("%s: %s (%s)", a.Unit, u.Active, u.Sub))
		if u.Active == "active" && u.ActiveSince > 0 {
			if v.interactive {
				unit.more("since", v.when(u.ActiveSince), muted)
			} else {
				unit.parts[0].value += " since " + v.when(u.ActiveSince)
			}
		}
		if u.Result != "" && u.Result != "success" {
			unit.more("result", u.Result, bad)
		}
		if u.MainPID > 0 {
			limit := "no limit"
			if u.TimeoutStartSec > 0 {
				limit = Uptime(u.TimeoutStartSec)
			}
			var process *appField
			if v.interactive {
				process = service.add("main PID", fmt.Sprint(u.MainPID))
			} else {
				process = service.add("", fmt.Sprintf("main process %d", u.MainPID))
			}
			if u.StartedAt > 0 {
				process.more("started", v.when(u.StartedAt), muted)
			}
			process.more("startup timeout", limit, "")
		}
	}
	if c := a.Container; c != nil {
		container := service.add("container", short(c.ID))
		container.more("", c.Status, "")
		if c.StartedAt > 0 {
			container.more("started", v.when(c.StartedAt), muted)
		}
		if v.detail.Processes > 0 {
			container.more("", fmt.Sprintf("%d processes", v.detail.Processes), "")
		}
	} else if a.Systemd.Load != "" {
		service.prose("container", "none: Podman has no container of that name", muted)
	}
	return service
}

func (v appView) build() appFields {
	a, d := v.app, v.detail
	var build appFields
	if c := a.Container; c != nil {
		build.add("image", c.Image)
		imageID := short(c.ImageID)
		var image *appField
		if v.interactive {
			image = build.add("image ID", imageID)
		} else {
			image = build.add("", "id "+imageID)
		}
		if d.ImageCreated > 0 {
			image.more("built", v.when(d.ImageCreated), muted)
		}
		if a.Version != "" {
			image.more("version", a.Version, "")
		}
		if d.Revision != "" {
			image.more("revision", d.Revision, "")
		}
		if d.ImageDigest != "" {
			digest := build.add("", d.ImageDigest)
			if v.interactive {
				digest.label = "digest"
			}
		}
	}
	if r := a.Release; r != nil {
		updates := r.Description()
		if a.showsRecovery() {
			updates = r.interruption()
		}
		build.prose("updates", updates, updateColor(r))
		if saved := r.VerifiedDigest; saved != "" && saved != d.ImageDigest {
			if v.interactive {
				build.add("saved", saved)
			} else {
				build.add("", "saved release digest "+saved)
			}
			if d.ImageDigest != "" {
				build.prose("", "The container digest above can identify an index. Use --release-digest for the saved release.", muted)
			}
		}
	}
	return build
}

func (v appView) networks() (network, podman appFields) {
	a := v.app
	if a.Network != "" {
		names := networkCell(a.Network, a.NetworkAliases)
		if !v.interactive {
			names += " in the config"
		}
		network.add("network", names)
		if a.Network == config.NetworkFile {
			network.prose("", "Members can reach each other's listening ports directly. Published ports may hide the caller's address.", warning)
		}
	}
	if c := a.Container; c != nil && (a.Network == config.NetworkFile || len(c.Networks) > 0) {
		names := strings.Join(c.Networks, ", ")
		if names == "" {
			names = "none"
		}
		podman.add("Podman", "named networks: "+names)
	}
	return network, podman
}

func (v appView) health() appFields {
	a, d := v.app, v.detail
	var health appFields
	if h := d.HealthCheck; h != nil {
		check := health.add("health", h.Status)
		check.parts[0].color = appHealthColor(a)
		if h.LastAt > 0 {
			result, color := "passed", ""
			if h.LastExitCode != 0 {
				result, color = fmt.Sprintf("failed with status %d", h.LastExitCode), bad
			}
			at := time.Unix(h.LastAt, 0).In(v.where).Format("15:04:05")
			if v.interactive {
				check.more("last check", at, muted)
				check.more("", fmt.Sprintf("%s in %d ms", result, h.LastMillis), color)
			} else {
				check.more("", fmt.Sprintf("last check at %s %s in %d ms", at, result, h.LastMillis), "")
			}
		}
		if h.FailingStreak > 0 {
			check.more("", fmt.Sprintf("%d failed in a row", h.FailingStreak), bad)
		}
		if h.LastExitCode != 0 && h.LastOutput != "" {
			if v.interactive {
				health.add("output", h.LastOutput)
			} else {
				health.add("", "it said: "+h.LastOutput)
			}
		}
	} else if a.Container != nil && a.Health != "" {
		health.add("health", a.Health+" in the initial sample").parts[0].color = warning
	}
	return health
}

func (v appView) memory() appFields {
	a, d := v.app, v.detail
	var memory appFields
	if a.MemoryBytes != nil {
		// Podman gives the limit of the container itself, and the memory
		// of the machine for a container that has none. The zone's limit
		// is the one that holds then.
		zoneLimit := d.ZoneMemory > 0 && (d.MemoryLimit == 0 || d.ZoneMemory <= d.MemoryLimit)
		if v.interactive {
			limits := appField{label: "memory"}
			if zoneLimit {
				limits.more("shared zone limit", Bytes(d.ZoneMemory), "")
			} else if d.MemoryLimit > 0 {
				limits.more("limit", Bytes(d.MemoryLimit), "")
			}
			if a.Systemd.MemoryPeak > 0 {
				limits.more("unit peak (+ Podman helpers)", Bytes(a.Systemd.MemoryPeak), "")
			}
			if len(limits.parts) > 0 {
				memory = append(memory, limits)
			}
		} else {
			line := Bytes(*a.MemoryBytes) + " now"
			if zoneLimit {
				line += "; everything its zone runs may take " + Bytes(d.ZoneMemory) + " together"
			} else if d.MemoryLimit > 0 {
				line += ", of " + Bytes(d.MemoryLimit) + " allowed"
			}
			if a.Systemd.MemoryPeak > 0 {
				line += "; the unit's peak, Podman's helpers included: " + Bytes(a.Systemd.MemoryPeak)
			}
			memory.add("memory", line)
		}
	}
	return memory
}

func (v appView) access() appFields {
	a, d := v.app, v.detail
	var access appFields
	for i, p := range a.Ports {
		name := ""
		if i == 0 {
			name = "ports"
		}
		if v.interactive {
			port := access.add(name, fmt.Sprintf("%s:%d -> %d", p.Address, p.Host, p.Container))
			if p.Open() {
				port.more("", "open on all IPv4 and IPv6 addresses", warning)
			}
		} else {
			line := fmt.Sprintf("%s:%d on this machine -> %d in the container", p.Address, p.Host, p.Container)
			if p.Open() {
				line += ", declared open on all IPv4 and IPv6 addresses"
			}
			access.add(name, line)
		}
	}
	for i, host := range a.Hostnames {
		name := ""
		if i == 0 {
			name = "hostnames"
		}
		if slices.Contains(a.PrivateHostnames, host) {
			host += " (private)"
		}
		access.add(name, host)
	}
	if len(d.Secrets) > 0 {
		// The names only: hive never shows what a secret holds.
		names := strings.Join(d.Secrets, ", ")
		if v.interactive {
			access.add("secrets", names).more("from", d.SecretsFrom, "")
		} else {
			access.add("secrets", fmt.Sprintf("%s (declared in config, from %s)", names, d.SecretsFrom))
		}
	}
	for i, volume := range d.Volumes {
		if v.interactive {
			access.mount(volume)
			continue
		}
		name := ""
		if i == 0 {
			name = "volumes"
		}
		line, where := volumeLines(volume)
		access.add(name, line)
		if where != "" {
			access.add("", "  "+where)
		}
	}
	if d.Source != "" {
		access.add("config", d.Source)
	}
	if d.Installed != "" {
		if !v.interactive && d.Source != "" && (a.Quadlet == "" || a.Quadlet == QuadletMatching) {
			access.add("", "installed as "+d.Installed)
		} else {
			access.add("installed", d.Installed)
		}
	}
	return access
}

func (lines appFields) plain(w io.Writer) {
	if len(lines) > 0 {
		fmt.Fprintln(w)
	}
	for _, line := range lines {
		fmt.Fprintf(w, "  %-10s ", line.label)
		for i, p := range line.parts {
			if i > 0 {
				fmt.Fprint(w, ", ")
			}
			if p.label != "" {
				fmt.Fprint(w, p.label, " ")
			}
			fmt.Fprint(w, p.value)
		}
		fmt.Fprintln(w)
	}
}

// volumeLines says one thing an app has mounted: what it is and where the
// app sees it, and for a named volume, on a line of its own, where its
// files are on this machine. A line of the file that hive does not take
// apart is shown as written.
func volumeLines(v Volume) (line, where string) {
	options := ""
	if v.Options != "" {
		options = " (" + v.Options + ")"
	}
	switch v.Kind {
	case config.VolumeNamed:
		return fmt.Sprintf("%s -> %s in the container%s", v.Name, v.Target, options), "on this machine: " + v.Path
	case config.VolumeBind:
		return fmt.Sprintf("%s on this machine -> %s in the container%s", v.Path, v.Target, options), ""
	case VolumeShared:
		return fmt.Sprintf("%s on this machine, a folder of %s's that the app shares -> %s in the container%s", v.Path, v.Owner, v.Target, options),
			fmt.Sprintf("through its view, %s, where %s's user and own group appear as %s, the app's", v.View, v.Owner, v.As)
	case config.VolumeAnonymous:
		return fmt.Sprintf("a volume without a name -> %s in the container", v.Target), ""
	case config.VolumeUnit:
		return fmt.Sprintf("%s -> %s in the container%s: the volume of a file %s, and hive installs no such file", v.Name, v.Target, options, v.Name), ""
	}
	return v.Line + " (as its file says)", ""
}

func short(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}
