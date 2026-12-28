// Package inzone works out how a command is run inside a zone: as the zone's
// user, with the same view of the machine and the same limits as everything
// else the zone runs.
//
// The command is handed to the machine's systemd as a small unit of its own
// ("systemd-run"), with the user of the zone and every setting of the [Service]
// section of the zone's drop-in. Nothing of the zone user ever runs with
// root's view of the machine.
//
// Two other ways are not used, on purpose:
//   - "systemctl --user -M <user>@": for as long as it runs, systemd keeps a
//     helper process of the zone user outside the zone's view of the machine.
//     A zone user that got out of its container can reach every file and
//     local socket of the machine through it (/proc/<pid>/root).
//   - "sudo -u <user>": the command would run outside the zone's settings
//     altogether.
//
// This package only builds the command line. Who runs it decides what it
// may be: the state reader asks, the executor changes.
package inzone

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Program is what the command line of Command is for.
const Program = "/usr/bin/systemd-run"

var settingForm = regexp.MustCompile(`^[A-Za-z]+=`)

// Settings returns the lines of the [Service] section of a drop-in, as
// written. They are what makes a unit a part of the zone.
func Settings(dropIn []byte) []string {
	var settings []string
	inService := false
	for line := range strings.SplitSeq(string(dropIn), "\n") {
		if strings.HasPrefix(line, "[") {
			inService = strings.HasPrefix(line, "[Service]")
			continue
		}
		if inService && settingForm.MatchString(line) {
			settings = append(settings, line)
		}
	}
	return settings
}

// Command returns the arguments of systemd-run that run command in the zone
// of the user uid. dropIn is the content of the zone's installed drop-in
// (zone.DropIn). The exit status of systemd-run is then the command's own,
// and its input and output are the caller's.
//
// "systemctl" runs in the small unit directly and talks to the zone's own
// systemd. Any other command is started from there through the zone's user
// manager: the small unit is not one of that manager's own units, and Podman
// only works fully inside one of those.
func Command(uid int, dropIn []byte, command ...string) ([]string, error) {
	return Call{UID: uid, DropIn: dropIn}.Args(command...)
}

// Call is how one command is run in a zone, for a caller that needs more
// than Command gives: hive's service, which must be able to stop what it
// started and to give a command a terminal.
type Call struct {
	UID    int
	DropIn []byte
	// Unit names the small unit, and the unit that the zone's user manager
	// runs the command in ("<Unit>.service" in both). With a name, both
	// can be stopped: systemd owns them, and killing systemd-run stops
	// neither. Empty: systemd picks the names.
	Unit string
	// TTY gives the command a terminal of its own; systemd-run then needs
	// a terminal as its own input and output, and passes the size of that
	// terminal on when it changes. Without it, the command's input and
	// output are systemd-run's.
	TTY bool
	// Silent keeps systemd from writing "Started" and "Deactivated" in the
	// journal for the two units. For what is asked again and again.
	Silent bool
}

// TTYEnv is what the environment of systemd-run must hold for a Call with
// TTY: without it, systemd-run writes a window title to the terminal.
const TTYEnv = "SYSTEMD_ADJUST_TERMINAL_TITLE=0"

// UsesUserManager reports whether a call creates a second transient unit
// inside the zone. systemctl can talk to the manager from the outer unit.
func UsesUserManager(program string) bool { return program != "systemctl" }

// Args returns the arguments of systemd-run (Program) for the call.
func (c Call) Args(command ...string) ([]string, error) {
	if len(command) == 0 {
		return nil, errors.New("no command to run in the zone")
	}
	settings := Settings(c.DropIn)
	if len(settings) == 0 {
		return nil, errors.New("the zone's drop-in has no settings")
	}
	// Without --expand-environment=no, systemd fills in or drops arguments
	// such as "$HOME" and "${x}".
	how := []string{"--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no"}
	if c.TTY {
		how[3] = "--pty"
	}
	if c.Unit != "" {
		how = append(how, "--unit="+c.Unit)
	}
	if c.Silent {
		how = append(how, "--property=LogLevelMax=notice")
	}
	args := append(append([]string{}, how...), fmt.Sprintf("--property=User=%d", c.UID))
	for _, setting := range settings {
		args = append(args, "--property="+setting)
	}
	args = append(args, fmt.Sprintf("--setenv=XDG_RUNTIME_DIR=/run/user/%d", c.UID))
	if c.TTY {
		// For the systemd-run that the small unit runs.
		args = append(args, "--setenv="+TTYEnv)
	}
	args = append(args, "--")
	if UsesUserManager(command[0]) {
		args = append(append(append(args, "systemd-run", "--user"), how...), "--")
	}
	return append(args, command...), nil
}
