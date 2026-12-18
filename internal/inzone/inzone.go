// Package inzone works out how a command is run inside a zone: as the zone's
// user, with the same view of the machine and the same limits as everything
// else the zone runs.
//
// The command is handed to the machine's systemd as a small unit of its own
// ("systemd-run"), with the user of the zone and the isolation settings of
// the zone's drop-in. The image scratch mount belongs only to the manager.
// Nothing of the zone user ever runs with root's view of the machine.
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
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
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
	// ImageScratch gives a "podman image save" without a terminal a
	// folder of its own in the zone's RAM scratch space as its temporary
	// directory (TMPDIR), and caps the memory of the unit inside the zone
	// at ImageScratchMemoryMax, without swap. Only that unit gets these
	// settings: a mount of its own there would keep rootless Podman from
	// running newuidmap, so the space is the one that the zone's user
	// manager mounts (zone.ImageScratchSetting), and the folder is the
	// unit's RuntimeDirectory=, which systemd removes when the unit stops.
	// It needs a Unit, and the zone's drop-in must mount the space
	// (HasImageScratch).
	ImageScratch bool
}

// ImageScratchMemoryMax is the most memory, in bytes, of the unit that
// saves an image with Call.ImageScratch: the whole scratch space, which
// counts as its memory, and room for Podman itself.
const ImageScratchMemoryMax = zone.ImageScratchBytes + 256<<20

// ScratchUnavailable is the guard's exit status before it execs Podman.
const ScratchUnavailable = 78

// The installed drop-in may precede the user manager's next restart.
// Check the actual mount inside that manager's namespace. Otherwise a
// missing mount would put the save in the zone's ordinary runtime folder,
// which also holds its bus and Podman's sockets. Check the memory limit
// on this unit too, in case the controller was not delegated. Require
// exactly one mount result, since another mount can hide the intended one.
const checkImageScratch = `{
	read -r base type bytes options || exit "$1"
	if read -r extra; then exit "$1"; fi
} <<EOF
$(findmnt -rnbo TARGET,FSTYPE,SIZE,OPTIONS -T "$TMPDIR")
EOF
[ "$base" = "${TMPDIR%/*}" ] && [ "$type" = tmpfs ] || exit "$1"
[ "$bytes" -gt 0 ] && [ "$bytes" -le "$2" ] || exit "$1"
for option in rw noswap nosuid nodev noexec; do
	case ",$options," in *,"$option",*) ;; *) exit "$1" ;; esac
done
IFS=: read -r _ _ group < /proc/self/cgroup || exit "$1"
read -r limit < "/sys/fs/cgroup$group/memory.max" || exit "$1"
[ "$limit" -le "$3" ] || exit "$1"
shift 3
`

// OCI stages the entire image before writing to stdout. Docker archives
// can emit one layer before the next fills TMPDIR. Finish those inside
// the same capped tmpfs first, so even then a disk retry is still safe.
const saveDockerArchive = `"$@" --output "$TMPDIR/image.tar" >/dev/null || exit $?
exec cat "$TMPDIR/image.tar"`

// HasImageScratch reports whether the zone's drop-in mounts the zone's
// scratch space for image exports, with exactly the line that hive writes.
func HasImageScratch(uid int, dropIn []byte) bool {
	return slices.Contains(Settings(dropIn), zone.ImageScratchSetting(uid))
}

// scratchUnit is what a unit's name may be when it names a folder too.
var scratchUnit = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,99}$`)

// TTYEnv is what the environment of systemd-run must hold for a Call with
// TTY: without it, systemd-run writes a window title to the terminal.
const TTYEnv = "SYSTEMD_ADJUST_TERMINAL_TITLE=0"

// Args returns the arguments of systemd-run (Program) for the call.
func (c Call) Args(command ...string) ([]string, error) {
	if len(command) == 0 {
		return nil, errors.New("no command to run in the zone")
	}
	// The scratch space is the user manager's own mount: the small unit
	// does not need it.
	scratch := zone.ImageScratchSetting(c.UID)
	settings := slices.DeleteFunc(Settings(c.DropIn), func(s string) bool { return s == scratch })
	if len(settings) == 0 {
		return nil, errors.New("the zone's drop-in has no settings")
	}
	inner, err := c.scratch(command)
	if err != nil {
		return nil, err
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
	if command[0] != "systemctl" {
		args = append(args, "systemd-run", "--user")
		args = append(args, how...)
		args = append(args, inner...)
		args = append(args, "--")
		if c.ImageScratch {
			save := `exec "$@"`
			if slices.Contains(command, "docker-archive") {
				save = saveDockerArchive
			}
			args = append(args, "sh", "-c", checkImageScratch+save, "hive-image-save", fmt.Sprint(ScratchUnavailable),
				fmt.Sprint(zone.ImageScratchBytes), fmt.Sprint(ImageScratchMemoryMax))
		}
	}
	return append(args, command...), nil
}

// scratch returns the options of the unit inside the zone that an
// ImageScratch call adds, or none without it.
func (c Call) scratch(command []string) ([]string, error) {
	if !c.ImageScratch {
		return nil, nil
	}
	if c.TTY || len(command) < 3 || command[0] != "podman" || command[1] != "image" || command[2] != "save" {
		return nil, errors.New("the RAM scratch is only for \"podman image save\" without a terminal")
	}
	if !scratchUnit.MatchString(c.Unit) {
		return nil, errors.New("the RAM scratch needs a unit with a plain name")
	}
	if !HasImageScratch(c.UID, c.DropIn) {
		return nil, errors.New("the zone's drop-in does not mount the RAM scratch")
	}
	// RuntimeDirectory= of a user unit is a path in the zone's runtime
	// directory, where the space is mounted.
	return []string{
		"--property=RuntimeDirectory=" + zone.ImageScratchDir + "/" + c.Unit,
		"--property=RuntimeDirectoryMode=0700",
		fmt.Sprintf("--property=MemoryMax=%dM", ImageScratchMemoryMax>>20),
		"--property=MemorySwapMax=0",
		"--property=OOMScoreAdjust=1000",
		"--setenv=TMPDIR=" + zone.ImageScratchPath(c.UID) + "/" + c.Unit,
	}, nil
}
