package service

import (
	"cmp"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/look"
)

func journalCommand(fields, lines, since string, follow bool) []string {
	command := []string{"journalctl", "--user", "--no-pager", "--quiet", "-o", "json",
		"--output-fields=" + fields, "--lines=" + lines}
	if since != "" {
		command = append(command, "--since="+since)
	}
	if follow {
		command = append(command, "--follow")
	}
	return command
}

// Match by name so output survives container replacements.
func logsCommand(app, lines, since string, follow bool) []string {
	return append(journalCommand(look.JournalFields, lines, since, follow), "CONTAINER_NAME="+app)
}

// logs streams app output oldest first. Each app's error output goes to
// the caller's error output.
func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if !journalTarget(w, r.URL.Path, q) {
		return
	}
	app, selected := q.Get("app"), q.Get("zone")
	z, err := s.installedTarget(app, selected)
	if err != nil {
		answer(w, err)
		return
	}
	// What follows "--since" is journalctl's to read ("-1h", "today",
	// "2026-12-10 08:00"). It is passed in one piece, after "--since=".
	since, follow := q.Get("since"), q.Get("follow") != ""
	count := q.Get("lines")
	switch {
	case count == "" && since != "":
		count = "all"
	case count == "":
		count = "100"
	case count != "all":
		if n, err := strconv.Atoi(count); err != nil || n < 0 {
			fail(w, http.StatusBadRequest, fmt.Sprintf("-n takes a number of lines, or \"all\"; got %q.", count))
			return
		}
	}
	// Repeated matches of the same journal field are alternatives. One
	// reader preserves the order and applies -n once across the zone.
	var command []string
	containers := map[string]string{}
	if selected != "" {
		command = journalCommand(look.ZoneJournalFields, count, since, follow)
		for _, a := range z.Apps {
			command = append(command, "CONTAINER_NAME="+a.Name)
			containers[a.Name] = ""
		}
	} else {
		command = logsCommand(app, count, since, follow)
		containers[app] = ""
	}
	out := newStream(w, r)
	where := s.Now().Location()
	sent := 0
	reader := &lines{each: func(line string) {
		if strings.TrimSpace(line) == "" {
			return
		}
		entry, err := look.ParseLogLine(line)
		if err != nil || selected != "" && entry.Container == "" {
			return
		}
		name := cmp.Or(entry.App, app)
		container, installed := containers[name]
		if !installed {
			return
		}
		if app != "" {
			entry.App = "" // Single-app logs have no labels.
		}
		// A new container: the app was restarted, or deployed.
		if container != "" && entry.Container != container {
			fmt.Fprintf(out.Err(), "-- a new container of %s: %s --\n", name, entry.Container)
		}
		containers[name] = entry.Container
		sent++
		if entry.Err {
			fmt.Fprintln(out.Err(), entry.Format(where))
		} else {
			fmt.Fprintln(out.Out(), entry.Format(where))
		}
	}}
	status, err := s.Machine.InZone(r.Context(), z.UID, Run{
		Command: command,
		Stdout:  reader, Stderr: out.Err(),
	})
	reader.Close()
	switch {
	case errors.Is(err, ErrZoneStopped):
		fmt.Fprintln(out.Err(), stopped(z).Error())
		status = 1
	case err != nil:
		// The caller went away (the stream goes nowhere then), or the
		// service stops.
		fmt.Fprintf(out.Err(), "The logs stopped: %v\n", err)
		status = 1
	case status == 0 && sent == 0 && !follow:
		source := app
		if selected != "" {
			source = "its installed apps"
		}
		fmt.Fprintf(out.Err(), "The journal of the zone %s has no output of %s for what was asked.\n", z.Name, source)
	}
	out.Exit(status)
}
