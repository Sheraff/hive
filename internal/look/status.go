package look

import (
	"fmt"
	"io"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

// Suggestions describes how to inspect one observed app. No suggested action
// changes the host or assumes that a prior deployment finished.
func (s Status) Suggestions() []Suggestion {
	if len(s.Zones) != 1 || len(s.Zones[0].Apps) != 1 {
		return nil
	}
	z := s.Zones[0]
	a := z.Apps[0]
	if !zone.ValidName(a.Name) || s.App != "" && a.Name != s.App {
		return nil
	}
	var next []Suggestion
	if a.Release != nil {
		next = append(next, Suggestion{"Review saved images and any unfinished deployment.", "hive release status --app " + a.Name})
	}
	switch {
	case s.ConfigError != "":
		next = append(next, Suggestion{"Check the configuration after fixing the files.", "hive validate"})
	case a.Quadlet != "" && a.Quadlet != QuadletMatching, z.State == ZoneMissing, z.State == ZoneStopped,
		a.State == Missing, a.Detail != nil && a.Detail.ProxyProblem != "":
		next = append(next, Suggestion{"Preview the full plan and flag changes outside this app.", "hive apply --app " + a.Name + " --dry-run"})
	case !a.Up() || a.InspectionProblem() != "" || a.Health == "starting":
		next = append(next, Suggestion{"Check the installed files and container health.", "hive diagnose --app " + a.Name})
	}
	if a.Detail != nil && len(a.Detail.Recent) > 0 || a.State == Failed || a.State == Restarting || a.Health == "unhealthy" {
		next = append(next, Suggestion{"Read the last 50 lines of app output.", "hive logs --app " + a.Name + " -n 50"})
	}
	return next
}

// PrintSuggestions puts the purpose immediately above each copyable command.
func PrintSuggestions(w io.Writer, next []Suggestion) {
	for _, step := range next {
		fmt.Fprintf(w, "\n%s\n  %s\n", step.Purpose, step.Command)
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
	if r := a.Release; r != nil && (r.Pending || r.RecoveryRequired) && !r.InProgress && state != "" {
		return state, "Recovery required."
	}
	switch a.State {
	case Running:
		switch a.Health {
		case "healthy":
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
	state, message := appHeadline(a)
	fmt.Fprintf(w, "%s   %s/%s   %s\n", state, z.Name, a.Name, message)
	var stats []string
	if a.Since > 0 {
		stats = append(stats, "Uptime "+Uptime(s.Time.Unix()-a.Since))
	}
	if a.Systemd.Load != "" && a.Systemd.Load != "not-found" {
		stats = append(stats, fmt.Sprintf("Automatic restarts %d", a.Restarts))
	}
	if a.CPUPercent != nil {
		stats = append(stats, fmt.Sprintf("CPU %.1f%%", *a.CPUPercent))
	}
	if len(stats) != 0 {
		fmt.Fprintln(w, strings.Join(stats, "   "))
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
	if a.Quadlet != "" && (len(a.Ports)+len(a.Hostnames) > 0 || a.Network != "" || a.Detail != nil && len(a.Detail.Secrets)+len(a.Detail.Volumes) > 0) {
		notes = append(notes, "Ports, hostnames, networks, mounts and secret names come from the config.")
	}
	// A running app's only Verdict note is its failed health check, already
	// covered by the headline and probe details.
	if a.State != Running {
		for _, note := range a.Notes {
			notes = append(notes, a.Unit+"   "+note)
		}
	}
	under(w, notes)
}
