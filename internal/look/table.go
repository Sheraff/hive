package look

import (
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/config"
)

// Table prints the status as one table, and under it what does not fit in
// a row.
func Table(w io.Writer, s Status) {
	networks := optionalColumn{}
	rows := [][]string{{"ZONE", "APP", "STATE", "HEALTH", "UPTIME", "RESTARTS", "CPU", "MEMORY", "IMAGE", "PORT", "HOSTNAME"}}
	notes := append([]string{}, s.Notes...)
	if s.ConfigError != "" && len(s.Zones) == 0 {
		fmt.Fprintln(w, "UNKNOWN   HOST   No installed zones found. Hive could not read the configuration.")
		under(w, append(notes, s.ConfigError))
		return
	}
	if s.ConfigError != "" {
		notes = append(notes, "Showing installed apps only. "+s.ConfigError)
	}
	declared, storage := false, false
	for _, z := range s.Zones {
		switch z.State {
		case ZoneMissing:
			notes = append(notes, fmt.Sprintf("Zone %s has no account %s. Preview host changes with hive apply --all --dry-run.", z.Name, z.User))
		case ZoneStopped:
			notes = append(notes, fmt.Sprintf("Zone %s is stopped. %s", z.Name, z.Note))
		case ZoneUnknown:
			notes = append(notes, fmt.Sprintf("Hive could not inspect zone %s. %s", z.Name, z.Note))
		}
		if len(z.Apps) == 0 {
			rows = append(rows, []string{z.Name, "-", z.State, "-", "-", "-", "-", "-", "-", "-", "-"})
		}
		for _, a := range z.Apps {
			rows = append(rows, row(s.Time, a))
			networks.add("NETWORK", networkCell(a.Network, a.NetworkAliases), len(rows)-1)
			if a.Quadlet != "" {
				declared = declared || len(a.Ports)+len(a.Hostnames) > 0 || a.Network != ""
				storage = storage || a.Detail != nil && len(a.Detail.Secrets)+len(a.Detail.Volumes) > 0
			}
			label := z.Name + "/" + a.Name + "   "
			if warning := quadletWarning(a); warning != "" && s.ConfigError == "" {
				notes = append(notes, label+warning)
			}
			if g := a.Release; g != nil && (g.Policy == "manual" || g.Held || g.Pending || len(g.Rejected) > 0 || g.Problem != "") {
				notes = append(notes, label+g.Summary(a.Name))
			}
			for _, note := range a.Notes {
				notes = append(notes, label+note)
			}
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
	Columns(w, rows)
	if storage {
		notes = append(notes, "Ports, hostnames, networks, mounts and secret names come from the config.")
	} else if declared {
		notes = append(notes, "Ports, hostnames and networks come from the config.")
	}
	under(w, notes)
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
	fmt.Fprintf(w, "There are no zones: %s/zones is empty.\n", folder)
}

// under prints what does not fit in a row, after an empty line.
func under(w io.Writer, notes []string) {
	if len(notes) > 0 {
		fmt.Fprintln(w)
		for _, note := range notes {
			fmt.Fprintln(w, note)
		}
	}
}

func row(now time.Time, a App) []string {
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

// Columns aligns a rectangular table with a header row. Measure before
// adding style codes. A label may contain a tab, so do not feed cells into
// a tabwriter. Only the interactive layout folds trailing fields below a row.
func Columns(w io.Writer, rows [][]string) error {
	if len(rows) == 0 {
		return nil
	}
	head := rows[0]
	width := make([]int, len(head))
	for _, row := range rows {
		for i, cell := range row {
			width[i] = max(width[i], len([]rune(cell)))
		}
	}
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
				line.WriteString(strings.Repeat(" ", width[i]-len([]rune(cell))+2))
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
		fmt.Fprintln(w, "UNKNOWN   Hive did not return a single matching app.")
		return
	}
	a := s.Zones[0].Apps[0]
	appIntro(w, s, s.Zones[0], a)
	where := s.Time.Location()
	when := func(seconds int64) string {
		return time.Unix(seconds, 0).In(where).Format("2006-01-02 15:04:05")
	}
	var lines [][2]string
	add := func(name, format string, args ...any) {
		lines = append(lines, [2]string{name, fmt.Sprintf(format, args...)})
	}

	if u := a.Systemd; u.Load != "" {
		unit := fmt.Sprintf("%s: %s (%s)", a.Unit, u.Active, u.Sub)
		if u.Active == "active" && u.ActiveSince > 0 {
			unit += " since " + when(u.ActiveSince)
		}
		if u.Result != "" && u.Result != "success" {
			unit += ", result " + u.Result
		}
		add("unit", "%s", unit)
		if u.MainPID > 0 {
			limit := "no limit"
			if u.TimeoutStartSec > 0 {
				limit = Uptime(u.TimeoutStartSec)
			}
			add("", "main process %d, started %s, startup timeout %s", u.MainPID, when(u.StartedAt), limit)
		}
	}
	d := a.Detail
	if d == nil {
		d = &Detail{}
	}
	if c := a.Container; c != nil {
		line := fmt.Sprintf("%s, %s", short(c.ID), c.Status)
		if c.StartedAt > 0 {
			line += ", started " + when(c.StartedAt)
		}
		if d.Processes > 0 {
			line += fmt.Sprintf(", %d processes", d.Processes)
		}
		add("container", "%s", line)
		add("image", "%s", c.Image)
		image := "id " + short(c.ImageID)
		if d.ImageCreated > 0 {
			image += ", built " + when(d.ImageCreated)
		}
		if a.Version != "" {
			image += ", version " + a.Version
		}
		if d.Revision != "" {
			image += ", revision " + d.Revision
		}
		add("", "%s", image)
		if d.ImageDigest != "" {
			add("", "%s", d.ImageDigest)
		}
	} else if a.Systemd.Load != "" {
		add("container", "none: Podman has no container of that name")
	}
	if r := a.Release; r != nil {
		updates := r.Description()
		if (r.RecoveryRequired || r.Pending) && !r.InProgress {
			updates = r.interruption()
		}
		add("updates", "%s", updates)
		if saved := a.Release.VerifiedDigest; saved != "" && saved != d.ImageDigest {
			add("", "saved release digest %s", saved)
			if d.ImageDigest != "" {
				add("", "The container digest above can identify an index. Use --release-digest for the saved release.")
			}
		}
	}
	if a.Network != "" {
		add("network", "%s in the config", networkCell(a.Network, a.NetworkAliases))
		if a.Network == config.NetworkFile {
			add("", "Members can reach each other's listening ports directly. Published ports may hide the caller's address.")
		}
	}
	if c := a.Container; c != nil && (a.Network == config.NetworkFile || len(c.Networks) > 0) {
		names := strings.Join(c.Networks, ", ")
		if names == "" {
			names = "none"
		}
		add("Podman", "named networks: %s", names)
	}
	if h := d.HealthCheck; h != nil {
		line := h.Status
		if h.LastAt > 0 {
			result := "passed"
			if h.LastExitCode != 0 {
				result = fmt.Sprintf("failed with status %d", h.LastExitCode)
			}
			line += fmt.Sprintf(", last check at %s %s in %d ms", time.Unix(h.LastAt, 0).In(where).Format("15:04:05"), result, h.LastMillis)
		}
		if h.FailingStreak > 0 {
			line += fmt.Sprintf(", %d failed in a row", h.FailingStreak)
		}
		add("health", "%s", line)
		if h.LastExitCode != 0 && h.LastOutput != "" {
			add("", "it said: %s", h.LastOutput)
		}
	} else if a.Container != nil && a.Health != "" {
		add("health", "%s in the initial sample", a.Health)
	}
	if a.MemoryBytes != nil {
		// Podman gives the limit of the container itself, and the memory
		// of the machine for a container that has none. The zone's limit
		// is the one that holds then.
		line := Bytes(*a.MemoryBytes) + " now"
		switch {
		case d.ZoneMemory > 0 && (d.MemoryLimit == 0 || d.ZoneMemory <= d.MemoryLimit):
			line += "; everything its zone runs may take " + Bytes(d.ZoneMemory) + " together"
		case d.MemoryLimit > 0:
			line += ", of " + Bytes(d.MemoryLimit) + " allowed"
		}
		if a.Systemd.MemoryPeak > 0 {
			line += "; the unit's peak, Podman's helpers included: " + Bytes(a.Systemd.MemoryPeak)
		}
		add("memory", "%s", line)
	}
	for i, p := range a.Ports {
		name := ""
		if i == 0 {
			name = "ports"
		}
		line := fmt.Sprintf("%s:%d on this machine -> %d in the container", p.Address, p.Host, p.Container)
		if p.Open() {
			line += ", declared open on all IPv4 and IPv6 addresses"
		}
		add(name, "%s", line)
	}
	for i, host := range a.Hostnames {
		name := ""
		if i == 0 {
			name = "hostnames"
		}
		if slices.Contains(a.PrivateHostnames, host) {
			host += " (private)"
		}
		add(name, "%s", host)
	}
	if len(d.Secrets) > 0 {
		// The names only: hive never shows what a secret holds.
		add("secrets", "%s (declared in config, from %s)", strings.Join(d.Secrets, ", "), d.SecretsFrom)
	}
	for i, v := range d.Volumes {
		name := ""
		if i == 0 {
			name = "volumes"
		}
		line, where := volumeLines(v)
		add(name, "%s", line)
		if where != "" {
			add("", "  %s", where)
		}
	}
	if d.Source != "" {
		add("config", "%s", d.Source)
	}
	if d.Installed != "" {
		if d.Source != "" && (a.Quadlet == "" || a.Quadlet == QuadletMatching) {
			add("", "installed as %s", d.Installed)
		} else {
			add("installed", "%s", d.Installed)
		}
	}
	if len(lines) > 0 {
		fmt.Fprintln(w)
	}
	if _, interactive := w.(Terminal); interactive {
		Fields(w, lines)
	} else {
		for _, line := range lines {
			fmt.Fprintf(w, "  %-10s %s\n", line[0], line[1])
		}
	}
	if len(d.Recent) > 0 {
		fmt.Fprintf(w, "\nRecent output from %s\n", a.Unit)
		for _, line := range d.Recent {
			fmt.Fprintf(w, "  %s\n", line.Format(where))
		}
	}
	next := s.Next
	if next == nil {
		next = s.Suggestions()
	}
	PrintSuggestions(w, next)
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
