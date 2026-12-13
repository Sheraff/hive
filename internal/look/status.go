package look

import (
	"fmt"
	"io"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

// Suggestions separates follow-up checks from optional inspection of one
// observed app. No suggested action changes the host.
func (s Status) Suggestions() (next, explore []Suggestion) {
	if len(s.Zones) != 1 || len(s.Zones[0].Apps) != 1 {
		return nil, nil
	}
	z := s.Zones[0]
	a := z.Apps[0]
	if !zone.ValidName(a.Name) || s.App != "" && a.Name != s.App {
		return nil, nil
	}
	if r := a.Release; r != nil {
		if r.needsAttention() {
			next = append(next, r.review(a.Name))
		} else {
			explore = append(explore, r.review(a.Name))
		}
	}
	switch {
	case s.ConfigError != "":
		next = append(next, Suggestion{"Check the configuration after fixing the files.", "hive validate"})
	case z.State == ZoneMissing:
		next = append(next, MissingZoneAdvice(z.Name))
	case a.Quadlet != "" && a.Quadlet != QuadletMatching, z.State == ZoneStopped,
		a.State == Missing, a.Detail != nil && a.Detail.ProxyProblem != "":
		next = append(next, Suggestion{"Preview the full plan and flag changes outside this app.", "hive apply --app " + a.Name + " --dry-run"})
	case !a.Up() || a.InspectionProblem() != "" || a.Health == "starting" || a.LatestCheckFailed():
		next = append(next, Suggestion{"Check the installed files and container health.", "hive diagnose --app " + a.Name})
	}
	logs := Suggestion{"Read the last 50 lines of app output.", "hive logs --app " + a.Name + " -n 50"}
	if a.State == Failed || a.State == Restarting || a.Health == "unhealthy" || a.LatestCheckFailed() {
		next = append(next, logs)
	} else if a.Detail != nil && len(a.Detail.Recent) > 0 {
		if !a.Up() || a.InspectionProblem() != "" || a.Health == "starting" || a.Release != nil && a.Release.RecoveryRequired {
			next = append(next, logs)
		} else {
			explore = append(explore, logs)
		}
	}
	return next, explore
}

// MissingZoneAdvice previews the account and all apps in a declared zone.
func MissingZoneAdvice(name string) Suggestion {
	if !zone.ValidName(name) {
		return Suggestion{"Check the declared zones.", "hive list"}
	}
	return Suggestion{"Preview zone creation.", "hive apply --zone " + name + " --dry-run"}
}

// Inline joins a short purpose and its command in one sentence.
func (s Suggestion) Inline() string {
	return strings.TrimSuffix(s.Purpose, ".") + " with " + s.Command + "."
}

const viewRelease = "View saved images and update policy."

func (r Release) review(app string) Suggestion {
	purpose := viewRelease
	switch {
	case r.InProgress:
		purpose = "Check the saved result after the deployment ends."
	case r.RecoveryRequired:
		purpose = "Review the interrupted deployment and saved images."
	case r.Pending:
		purpose = "Check the pending deployment."
	case r.needsAttention():
		purpose = "Review saved images and update policy."
	}
	return Suggestion{purpose, "hive release status --app " + app}
}

// PrintSuggestions puts the purpose immediately above each copyable command.
func PrintSuggestions(w io.Writer, next []Suggestion) {
	if _, interactive := w.(Terminal); interactive {
		printGroup(w, "Next steps", next)
		return
	}
	for _, step := range next {
		fmt.Fprintf(w, "\n%s\n  %s\n", step.Purpose, step.Command)
	}
}

func printGroup(w io.Writer, title string, steps []Suggestion) {
	if len(steps) == 0 {
		return
	}
	Section(w, title, "")
	for i, step := range steps {
		if i == 0 || step.Purpose != steps[i-1].Purpose {
			fmt.Fprintln(w, "  "+Muted(w, Prose(w, step.Purpose, 2)))
		}
		fmt.Fprintln(w, "  "+Command(w, step.Command))
	}
}

func quadletWarning(a App) string {
	switch a.Quadlet {
	case QuadletChanged:
		return "The installed .container file differs from the config."
	case QuadletDesired:
		return "Declared in the config only. No installed .container file was found."
	case QuadletInstalled:
		return "Installed here but absent from this zone in the config."
	case QuadletUnverified:
		return "Hive could not compare the installed .container file with the config."
	}
	return ""
}

// An inspection problem takes the headline, so an interrupted deployment
// still needs its full recovery warning in the updates section.
func (a App) showsRecovery() bool {
	if a.Release == nil || !a.Release.RecoveryRequired || a.Release.InProgress || a.State == "" {
		return false
	}
	return a.State != Running || a.Container != nil && a.Container.State == "running" && a.InspectionProblem() == ""
}

// LatestCheckFailed reports a failed probe even while Podman still reports
// the container as healthy, before enough consecutive checks have failed.
func (a App) LatestCheckFailed() bool {
	if a.Detail == nil || a.Detail.HealthCheck == nil {
		return false
	}
	h := a.Detail.HealthCheck
	return h.FailingStreak > 0 || h.LastAt > 0 && h.LastExitCode != 0
}

func appHeadline(a App) (string, string) {
	if a.State == Running {
		if a.Container == nil || a.Container.State != "running" {
			return "UNKNOWN", "Podman could not confirm a running container."
		}
		if problem := a.InspectionProblem(); problem != "" {
			if a.Detail != nil && a.Detail.InspectedState == "running" {
				return "RUNNING", problem
			}
			return "UNKNOWN", "Running at the first sample. " + problem
		}
	}
	state := strings.ToUpper(a.State)
	if a.showsRecovery() {
		return state, "Recovery required."
	}
	switch a.State {
	case Running:
		switch a.Health {
		case "healthy":
			if a.LatestCheckFailed() {
				return state, "The most recent health check failed."
			}
			return state, "The container passed its health check."
		case "unhealthy":
			return state, "The container failed its health check."
		case "starting":
			return state, "The health check has not passed yet."
		case "":
			return state, "No container health check is configured."
		}
		return state, "Container health is unconfirmed."
	case Starting:
		return state, "The service is starting."
	case Stopping:
		return state, "The service is stopping."
	case Restarting:
		return state, "systemd is trying to start the service again."
	case Stopped:
		return state, "The service is stopped."
	case Failed:
		return state, "systemd reports a failed service."
	case Missing:
		return state, "The service is not installed."
	default:
		return "UNKNOWN", "Hive could not confirm the app's state."
	}
}

func appIntro(w io.Writer, s Status, z Zone, a App) {
	t, interactive := w.(Terminal)
	state, message := appHeadline(a)
	target := z.Name + "/" + a.Name
	var stats []part
	if a.Since > 0 {
		stats = append(stats, part{"Uptime", Uptime(s.Time.Unix() - a.Since), bold})
	}
	if a.Systemd.Load != "" && a.Systemd.Load != "not-found" {
		stats = append(stats, part{"Automatic restarts", fmt.Sprint(a.Restarts), bold})
	}
	if a.CPUPercent != nil {
		stats = append(stats, part{"CPU", fmt.Sprintf("%.1f%%", *a.CPUPercent), bold})
	}
	if interactive {
		t.appHeader(a, state, target, message)
		if a.MemoryBytes != nil {
			stats = append(stats, part{"Memory", Bytes(*a.MemoryBytes), bold})
		}
		if len(stats) > 0 {
			t.line("", 0, stats)
		}
	} else {
		Headline(w, state, target, message)
		var values []string
		for _, stat := range stats {
			values = append(values, stat.label+" "+stat.value)
		}
		if len(values) > 0 {
			fmt.Fprintln(w, strings.Join(values, "   "))
		}
	}
	notes := append([]string{}, s.Notes...)
	if s.ConfigError != "" {
		notes = append(notes, "Showing installed apps only. "+s.ConfigError)
	} else if warning := quadletWarning(a); warning != "" {
		notes = append(notes, warning)
	}
	if z.Note != "" {
		notes = append(notes, "Zone "+z.Name+"   "+z.Note)
	}
	if a.Detail != nil && a.Detail.ProxyProblem != "" {
		notes = append(notes, a.Detail.ProxyProblem)
	}
	if !interactive && a.Quadlet != "" && (len(a.Ports)+len(a.Hostnames) > 0 || a.Network != "" || a.Detail != nil && len(a.Detail.Secrets)+len(a.Detail.Volumes) > 0) {
		notes = append(notes, "Ports, hostnames, networks, mounts and secret names come from the config.")
	}
	// A running app's only Verdict note is its failed health check, already
	// covered by the headline and probe details.
	if a.State != Running {
		for _, note := range a.Notes {
			notes = append(notes, a.Unit+"   "+note)
		}
	}
	if interactive {
		for _, note := range notes {
			Warn(t, note)
		}
	} else {
		under(w, notes)
	}
}
