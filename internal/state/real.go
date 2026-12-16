package state

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/program"
	"github.com/Sheraff/hive/internal/zone"
)

// Real reads the machine it runs on. It reads files and runs programs that
// only report: getent, systemctl (is-enabled, is-active), nft (list), and
// inside a zone systemctl (is-active, list-units) and Podman's list of secrets.
type Real struct{}

// Programs are named in full, and run the way package program says: hive
// runs as root, and nothing of the caller's environment may choose what runs.
const (
	journalctl = "/usr/bin/journalctl"
	getent     = "/usr/bin/getent"
	systemctl  = "/usr/bin/systemctl"
	nft        = "/usr/sbin/nft"
)

// limit is how long a program that reports may take. Each of them answers
// within a second on a machine that is well; a minute is for one that is
// busy starting its zones. A program that takes longer is stopped, and the
// read fails.
const limit = time.Minute

// run returns what a program printed and its exit status. err is set only
// when the program could not be run at all, or did not finish in time.
func run(path string, args ...string) (stdout, stderr string, status int, err error) {
	result, err := program.Run(program.How{Limit: limit}, path, args...)
	return result.Stdout, result.Stderr, result.Status, err
}

func (Real) Users() ([]User, error) {
	out, _, status, err := run(getent, "passwd")
	if err == nil && status != 0 {
		err = fmt.Errorf("%s passwd failed with status %d", getent, status)
	}
	return ParseUsers(out), err
}

func (Real) Groups() ([]Group, error) {
	out, _, status, err := run(getent, "group")
	if err == nil && status != 0 {
		err = fmt.Errorf("%s group failed with status %d", getent, status)
	}
	return ParseGroups(out), err
}

func (Real) Stat(path string) (Info, error) {
	fi, err := os.Lstat(path)
	if absent(err) {
		return Info{Kind: Absent}, nil
	}
	if err != nil {
		return Info{}, err
	}
	info := Info{Mode: fi.Mode().Perm(), ModTime: fi.ModTime()}
	if sys, ok := fi.Sys().(*syscall.Stat_t); ok {
		info.UID, info.GID = int(sys.Uid), int(sys.Gid)
		info.Dev, info.Ino = uint64(sys.Dev), sys.Ino
	}
	switch {
	case fi.Mode().IsRegular():
		info.Kind = File
		info.Size = fi.Size()
	case fi.IsDir():
		info.Kind = Dir
	case fi.Mode()&fs.ModeSymlink != 0:
		info.Kind = Link
		if info.Target, err = os.Readlink(path); err != nil {
			return Info{}, err
		}
	default:
		info.Kind = Other
	}
	return info, nil
}

func (Real) ReadFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func (Real) ReadDir(path string) ([]string, error) {
	entries, err := os.ReadDir(path)
	if absent(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names := make([]string, len(entries))
	for i, entry := range entries {
		names[i] = entry.Name()
	}
	return names, nil
}

// absent reports whether err says that nothing is at the path. A path that
// goes through a plain file is the same answer.
func absent(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func (Real) SystemUnit(name string) (Unit, error) {
	var unit Unit
	_, _, status, err := run(systemctl, "is-enabled", "--quiet", name)
	if err != nil {
		return unit, err
	}
	unit.Enabled = status == 0
	_, _, status, err = run(systemctl, "is-active", "--quiet", name)
	if err != nil {
		return unit, err
	}
	unit.Active = status == 0
	return unit, nil
}

// ZoneUnitsActive asks the zone's own systemd which of the units are
// active, all in one question. That systemd is asked the way hive runs
// anything in a zone (package inzone), so the question is put from inside
// the zone's limits.
//
// The unit's control group would not say it: it cannot tell a unit that is
// still starting, or one that failed and left a process behind, from one
// that runs.
//
// A zone whose drop-in is missing or whose user manager does not run has no
// active unit.
func (Real) ZoneUnitsActive(uid int, units []string) (map[string]bool, error) {
	active := map[string]bool{}
	if len(units) == 0 {
		return active, nil
	}
	dropIn, runs, err := ZoneRuns(uid)
	if absent(err) {
		return active, nil
	}
	if err != nil || !runs {
		return active, err
	}
	args, err := inzone.Command(uid, dropIn, append([]string{"systemctl", "--user", "is-active", "--"}, units...)...)
	if err != nil {
		// A drop-in with no settings: apply will write it again.
		return active, nil
	}
	out, errOut, status, err := run(inzone.Program, args...)
	if err != nil {
		return nil, err
	}
	// systemctl prints one word per unit, in the order asked, and ends
	// with 0 when one is active, with 3 or 4 when none is ("not active",
	// "no such unit").
	states := strings.Fields(out)
	if (status != 0 && status != 3 && status != 4) || len(states) != len(units) {
		return nil, fmt.Errorf("asking the systemd of the zone user %d about %s failed with status %d: %s", uid, strings.Join(units, ", "), status, strings.TrimSpace(out+errOut))
	}
	for i, unit := range units {
		active[unit] = states[i] == "active" || states[i] == "reloading"
	}
	return active, nil
}

// ZoneDNSScopes asks inside the zone instead of reading user-controlled
// transient files as root. If this fails, keep the warning for every scope.
func (Real) ZoneDNSScopes(uid int) map[string]bool {
	dropIn, runs, err := ZoneRuns(uid)
	if err != nil || !runs {
		return nil
	}
	args, err := inzone.Command(uid, dropIn, "systemctl", "--user", "list-units", "--plain", "--no-legend", "--full", "--no-pager", "run-p*-i*.scope")
	if err != nil {
		return nil
	}
	out, _, status, err := run(inzone.Program, args...)
	if err != nil || status != 0 {
		return nil
	}
	return dnsScopes(out)
}

func dnsScopes(list string) map[string]bool {
	scopes := map[string]bool{}
	for line := range strings.SplitSeq(list, "\n") {
		// UNIT LOAD ACTIVE SUB DESCRIPTION
		fields := strings.Fields(line)
		if len(fields) >= 6 && fields[4] == "[systemd-run]" && fields[5] == "/usr/lib/podman/aardvark-dns" {
			scopes[fields[0]] = true
		}
	}
	return scopes
}

// ZoneRuns reads a zone's drop-in and reports whether its user manager
// runs: only then can anything be asked inside the zone, or run in it. It is
// the one place that says so, for whoever reads the machine, changes it or
// runs a command in a zone. A drop-in that cannot be read is an error, the
// one of the file when it is not there.
func ZoneRuns(uid int) (dropIn []byte, runs bool, err error) {
	if dropIn, err = os.ReadFile(zone.DropIn(uid)); err != nil {
		return nil, false, fmt.Errorf("the settings of the zone user %d cannot be read: %w", uid, err)
	}
	_, _, status, err := run(systemctl, "is-active", "--quiet", zone.Manager(uid))
	return dropIn, err == nil && status == 0, err
}

// secretsScript prints what a zone's secret store holds, as JSON: every
// secret's name and labels. "podman secret inspect" without --showsecret
// never prints a secret's content. ("podman secret ls" has no labels.)
//
// A zone that never had a secret has no store, and Podman would make an
// empty one just to list it. Such a zone is not asked: reading a machine
// leaves nothing behind, in a zone either.
const secretsScript = `[ -e "$HOME/.local/share/containers/storage/secrets/secrets.json" ] || { echo "[]"; exit 0; }
ids=$(podman secret ls --quiet) || exit
[ -n "$ids" ] || { echo "[]"; exit 0; }
exec podman secret inspect -- $ids`

// ZoneSecrets asks Podman, inside the zone, what the zone's store holds.
func (Real) ZoneSecrets(uid int) ([]Secret, error) {
	dropIn, runs, err := ZoneRuns(uid)
	if absent(err) {
		return nil, nil
	}
	if err != nil || !runs {
		return nil, err
	}
	args, err := inzone.Command(uid, dropIn, "sh", "-c", secretsScript, "hive-secrets")
	if err != nil {
		return nil, nil
	}
	out, errOut, status, err := run(inzone.Program, args...)
	if err != nil {
		return nil, err
	}
	if status != 0 {
		return nil, fmt.Errorf("asking Podman for the secrets of the zone user %d failed with status %d: %s", uid, status, strings.TrimSpace(errOut))
	}
	return ParseSecrets(out)
}

// Mount reads the kernel's list of the mounts that this process sees.
func (Real) Mount(path string) (Mount, error) {
	list, err := os.ReadFile(mountTable)
	if err != nil {
		return Mount{}, err
	}
	return ParseMount(string(list), path), nil
}

func (Real) FirewallChain() (string, error) {
	out, errOut, status, err := run(nft, "list", "chain", "inet", "hive_zones", "output")
	if err != nil {
		return "", err
	}
	if status == 0 {
		return out, nil
	}
	// nft says this for a table or chain that is not loaded.
	if strings.Contains(errOut, "No such file or directory") {
		return "", nil
	}
	if os.Geteuid() != 0 {
		return "", fmt.Errorf("reading the firewall tables: %w", fs.ErrPermission)
	}
	return "", fmt.Errorf("nft list failed: %s", strings.TrimSpace(errOut))
}

// ReadHistory limits both the records selected and the text returned to
// the service. The service builds the pattern from a validated app or zone.
// Only root's own service journal can supply an update.
func ReadHistory(pattern string, n int) (string, error) {
	out, diagnostic, status, err := run(journalctl, "--no-pager", "--quiet", "--reverse", "--output=cat", "--case-sensitive=yes", "--lines", strconv.Itoa(n), "--grep=^"+pattern, "_SYSTEMD_UNIT=hive.service", "_UID=0")
	if err != nil {
		return "", err
	}
	// journalctl -g exits 1 with no output when there were no matches.
	if status == 1 && out == "" && diagnostic == "" {
		return "", nil
	}
	if status != 0 {
		return "", fmt.Errorf("journalctl failed with status %d: %s", status, strings.TrimSpace(diagnostic))
	}
	return out, nil
}
