package service

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/look"
)

// logsCommand is the command that reads an app's output from the journal
// of its zone. A container writes to the journal (the zones' Podman
// settings), so the output outlives the container: a restart or a deploy
// replaces the container and the lines stay.
func logsCommand(app, lines, since string, follow bool) []string {
	command := []string{"journalctl", "--user", "--no-pager", "--quiet", "-o", "json",
		"--output-fields=" + look.JournalFields, "--lines=" + lines}
	if since != "" {
		command = append(command, "--since="+since)
	}
	if follow {
		command = append(command, "--follow")
	}
	return append(command, "CONTAINER_NAME="+app)
}

// logs answers GET /v1/logs: an app's own output, oldest first. What the
// app wrote to its error output goes to the caller's error output.
func (s *Server) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	name := q.Get("app")
	z, err := s.installedApp(name)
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
	out := newStream(w, r)
	where := s.Now().Location()
	sent, container := 0, ""
	reader := &lines{each: func(line string) {
		if strings.TrimSpace(line) == "" {
			return
		}
		entry, err := look.ParseLogLine(line)
		if err != nil {
			return
		}
		// A new container: the app was restarted, or deployed.
		if container != "" && entry.Container != container {
			fmt.Fprintf(out.Err(), "-- a new container of %s: %s --\n", name, entry.Container)
		}
		container = entry.Container
		sent++
		if entry.Err {
			fmt.Fprintln(out.Err(), entry.Format(where))
		} else {
			fmt.Fprintln(out.Out(), entry.Format(where))
		}
	}}
	status, err := s.Machine.InZone(r.Context(), z.UID, Run{
		Command: logsCommand(name, count, since, follow),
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
		fmt.Fprintf(out.Err(), "The journal of the zone %s has no output of %s for what was asked.\n", z.Name, name)
	}
	out.Exit(status)
}
