package execute

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/program"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Real changes the machine it runs on. It must run as root.
type Real struct {
	initial map[string]string // source tag to owner image ID for this apply only
	// Sites gives Caddy's reading of the proxy's files of a plan, for the
	// check before an apply. hive's service gives the one it keeps for
	// its looks, so Caddy is asked once for files that did not change.
	// Without it, Caddy is asked.
	Sites func(proxy.Set) (*proxy.Picture, error)
	// Installing lets the service report first-install progress until
	// verification and commit finish. Its return value clears the report.
	Installing func(uid int, app string) func()
}

// ForApply isolates first-install image selections from concurrent
// previews and from the immutable desired config used for drift checks.
func (r Real) ForApply() Real {
	r.initial = make(map[string]string)
	return r
}

// Programs are named in full, and run the way package program says: hive
// runs as root, and nothing of the caller's environment may choose what runs.
const (
	systemctl = "/usr/bin/systemctl"
	loginctl  = "/usr/bin/loginctl"
	getent    = "/usr/bin/getent"
	groupadd  = "/usr/sbin/groupadd"
	useradd   = "/usr/sbin/useradd"
	usermod   = "/usr/sbin/usermod"
	userdel   = "/usr/sbin/userdel"
	nft       = "/usr/sbin/nft"
	rm        = "/usr/bin/rm"
	podman    = "/usr/bin/podman"
	newuidmap = "/usr/bin/newuidmap"
	// Quadlet, the part of Podman that turns a .container file into a unit.
	// With --dryrun it reads a folder and names the line it refuses.
	quadlet = "/usr/lib/systemd/user-generators/podman-user-generator"
	// The unit that gives every user manager a message bus of its own
	// (package dbus-user-session). Without it Podman cannot give its helper
	// process a unit of its own: the helper then lives in the unit of the
	// first container that was started, and is killed with it. And no
	// command but systemctl can be run in a zone.
	userBus = "/usr/lib/systemd/user/dbus.socket"
)

// The packages that hold the above and that a fresh Debian lacks.
const packages = "podman uidmap passt crun aardvark-dns catatonit dbus-user-session nftables"

// How long a program may take. Starting a unit includes pulling its image.
const (
	short = 2 * time.Minute
	long  = 20 * time.Minute
)

// failure is a program that ran and did not succeed.
type failure struct {
	command string
	status  int
	output  string
}

func (f *failure) Error() string {
	if f.output == "" {
		return fmt.Sprintf("%s failed with status %d", f.command, f.status)
	}
	return fmt.Sprintf("%s failed with status %d: %s", f.command, f.status, f.output)
}

// status returns the exit status behind err, or -1.
func status(err error) int {
	if f, ok := errors.AsType[*failure](err); ok {
		return f.status
	}
	return -1
}

// command runs a program and returns what it printed. A status other than 0
// is an error that holds what the program said.
type command struct {
	timeout time.Duration
	stdin   []byte
	env     []string // on top of the clean environment (package program)
}

func (c command) run(path string, args ...string) (string, error) {
	if c.timeout == 0 {
		c.timeout = short
	}
	result, err := program.Run(program.How{Limit: c.timeout, Stdin: c.stdin, Env: c.env}, path, args...)
	if err != nil {
		return result.Stdout, err
	}
	if result.Status != 0 {
		said := strings.TrimSpace(result.Stderr)
		if said == "" {
			said = strings.TrimSpace(result.Stdout)
		}
		return result.Stdout, &failure{command: program.Name(path, args...), status: result.Status, output: said}
	}
	return result.Stdout, nil
}

func run(path string, args ...string) error {
	_, err := command{}.run(path, args...)
	return err
}

// Do carries out one change.
func (r Real) Do(c diff.Change) error {
	switch c.Kind {
	case diff.InstallFile:
		if err := r.prepareRelease(c.Zone, c.File); err != nil {
			return err
		}
		return installFile(c.File)
	case diff.CreateDir:
		return createDir(c.Dir)
	case diff.SetOwnerMode:
		return setOwnerMode(c.Dir)
	case diff.MakeLink:
		return makeLink(c.Link)
	case diff.Remove:
		return remove(c.Path)
	case diff.CreateUser:
		return createUser(c.Zone)
	case diff.AddSubIDs:
		ids := fmt.Sprintf("%d-%d", c.Zone.SubIDFirst, c.Zone.SubIDLast)
		return run(usermod, "--add-subuids", ids, "--add-subgids", ids, c.Zone.User)
	case diff.DenyCron:
		return denyCron(c.Zone.User)
	case diff.EnableLinger:
		return run(loginctl, "enable-linger", c.Zone.User)
	case diff.ReloadSystemd:
		return run(systemctl, "daemon-reload")
	case diff.EnableUnit:
		return run(systemctl, "enable", "--quiet", c.Unit)
	case diff.StartUnit:
		return r.systemUnit("start", c)
	case diff.ReloadUnit:
		return r.systemUnit("reload", c)
	case diff.RestartUnit:
		return r.systemUnit("restart", c)
	case diff.ZoneReload:
		_, err := inZone(c.Zone, short, "systemctl", "--user", "daemon-reload")
		return err
	case diff.ZoneStart, diff.ZoneRestart:
		verb := "start"
		if c.Kind == diff.ZoneRestart {
			verb = "restart"
		}
		return r.startUnit(c.Zone, c.Unit, verb)
	case diff.ZoneStop:
		return zoneStop(c.Zone, c.Unit)
	case diff.RemoveNetwork:
		// The generated service has no ExecStop. Stopping it first waits
		// for its dependents to release the network. Never force removal:
		// Podman would also delete containers still using it.
		if err := zoneStop(c.Zone, plan.NetworkUnit); err != nil {
			return err
		}
		_, err := inZone(c.Zone, short, "podman", "network", "rm", plan.NetworkName)
		if status(err) == 1 { // already absent, e.g. after an interrupted apply
			return nil
		}
		return err
	case diff.RegistryLogin:
		return installLogin(c.Zone)
	case diff.StoreSecret:
		return storeSecret(c.Zone, c.Secret)
	case diff.RemoveSecret:
		return removeSecret(c.Zone, c.Secret.Name)
	case diff.MountFolder:
		return mountFolder(c.Folder, c.Creates)
	case diff.UnmountFolder:
		return unmountFolder(c.Unit, c.Path)
	case diff.RemoveFolder:
		return removeFolder(c.Unit, c.Path)
	}
	return fmt.Errorf("hive has no way to carry out a change of the kind %q", c.Kind)
}

// systemUnit starts, reloads or restarts a unit of the machine. After the
// firewall unit, the table that is loaded must name the zones: no zone is
// touched on the word of a unit alone.
func (r Real) systemUnit(verb string, c diff.Change) error {
	timeout := short
	if c.Zone != nil {
		// A user manager that stops waits for its containers.
		timeout = long
	}
	if _, err := (command{timeout: timeout}).run(systemctl, verb, c.Unit); err != nil {
		return fmt.Errorf("%w. See: systemctl status %s", err, c.Unit)
	}
	if c.Unit != plan.FirewallUnit {
		return nil
	}
	chain, err := state.Real{}.FirewallChain()
	if err != nil {
		return err
	}
	if !strings.Contains(chain, "skuid { "+zone.FirewallIDs()+" }") {
		return fmt.Errorf("%s ran, but the table inet hive_zones that is loaded does not name the zones' IDs (%s). See: nft list table inet hive_zones", c.Unit, zone.FirewallIDs())
	}
	return nil
}

// errNotRunning says that a zone's user manager does not run, so that
// nothing can be asked of it.
var errNotRunning = errors.New("the zone is not running")

// inZone runs a command in a zone (package inzone says how) and returns what
// it printed.
func inZone(z *plan.Zone, timeout time.Duration, args ...string) (string, error) {
	return inZoneWith(z, command{timeout: timeout}, args...)
}

// inZoneWith is inZone for a command that is given something to read.
func inZoneWith(z *plan.Zone, how command, args ...string) (string, error) {
	dropIn, runs, err := state.ZoneRuns(z.UID)
	if err != nil {
		return "", err
	}
	if !runs {
		return "", fmt.Errorf("%w: %s is not active", errNotRunning, z.Manager)
	}
	argv, err := inzone.Command(z.UID, dropIn, args...)
	if err != nil {
		return "", fmt.Errorf("%s: %w", z.DropIn.Path, err)
	}
	return how.run(inzone.Program, argv...)
}

// zoneUnitActive asks a zone's systemd whether a unit is active.
func zoneUnitActive(z *plan.Zone, unit string) (bool, error) {
	_, err := inZone(z, short, "systemctl", "--user", "is-active", "--quiet", unit)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, errNotRunning), status(err) == 3, status(err) == 4:
		return false, nil
	}
	return false, err
}

// zoneStop stops a unit of a zone. A unit that is not there, or a zone that
// does not run, is a unit that is stopped.
//
// A container whose program ends on the stop signal leaves its unit "failed"
// (status 143). The unit is stopped because its app is gone from the config,
// so that state is forgotten too: nothing of the app is left to show up
// among the zone's failed units.
func zoneStop(z *plan.Zone, unit string) error {
	_, err := inZone(z, long, "systemctl", "--user", "stop", unit)
	if errors.Is(err, errNotRunning) {
		return nil
	}
	if err != nil {
		if active, askErr := zoneUnitActive(z, unit); askErr != nil || active {
			return err
		}
	}
	// Fails for a unit that systemd has not loaded, which is as good.
	inZone(z, short, "systemctl", "--user", "reset-failed", unit)
	return nil
}

// WaitForUnit waits for a unit that the zone's user manager is starting.
// "start" on a unit that is being started waits for that to end, and on one
// that runs it does nothing.
func (r Real) WaitForUnit(z *plan.Zone, unit string) error {
	if err := r.startUnit(z, unit, "start"); err != nil {
		return err
	}
	active, err := zoneUnitActive(z, unit)
	if err != nil {
		return err
	}
	if !active {
		return fmt.Errorf("%s started and is not active any more", unit)
	}
	return nil
}

// Check asks nft, Quadlet and Caddy to read what is about to be installed,
// and the DNS about new hostnames.
func (r Real) Check(d *plan.Desired, o Options) (Verdict, error) {
	refused, notes := r.checkReleases(d, ReleaseStore{}, r.LocalImages)
	if len(refused) != 0 {
		return Verdict{Refusals: refused}, nil
	}
	for i := range d.Zones {
		if err := checkNativeReturn(&d.Zones[i]); err != nil {
			return Verdict{Refusals: []string{err.Error()}}, nil
		}
	}
	refusals, err := checkZones(d)
	if err != nil || len(refusals) > 0 {
		return Verdict{Refusals: refusals}, err
	}
	sites := r.Sites
	if sites == nil {
		sites = func(set proxy.Set) (*proxy.Picture, error) { return proxy.Look(set, Adapt) }
	}
	v, err := checkProxy(d, o, sites, probe.Resolve)
	v.Notes = append(v.Notes, notes...)
	return v, err
}

// checkZones asks nft and Quadlet.
func checkZones(d *plan.Desired) ([]string, error) {
	var missing []string
	for _, path := range []string{podman, newuidmap, quadlet, nft, inzone.Program, loginctl, useradd} {
		if info, err := os.Stat(path); err != nil || info.Mode()&0o111 == 0 {
			missing = append(missing, path)
		}
	}
	if _, err := os.Stat(userBus); err != nil {
		missing = append(missing, userBus)
	}
	if len(missing) > 0 {
		return []string{fmt.Sprintf("This machine lacks what zones need: %s. Install the packages first:\n    sudo apt-get install --no-install-recommends %s",
			strings.Join(missing, ", "), packages)}, nil
	}

	var refusals []string
	// nft reads the table and loads nothing.
	if _, err := (command{stdin: d.Firewall.Table.Content}).run(nft, "--check", "--file", "-"); err != nil {
		if status(err) < 0 {
			return nil, err
		}
		refusals = append(refusals, fmt.Sprintf("nft refuses the firewall table of the zones (%s): %v", d.Firewall.Table.Path, err))
	}

	for i := range d.Zones {
		refusal, err := checkQuadlets(&d.Zones[i])
		if err != nil {
			return nil, err
		}
		if refusal != "" {
			refusals = append(refusals, refusal)
		}
	}
	return refusals, nil
}

// checkQuadlets lets Quadlet read a zone's Quadlet files from a folder of
// their own, before any of them is installed.
func checkQuadlets(z *plan.Zone) (string, error) {
	if len(z.Apps) == 0 {
		return "", nil
	}
	dir, err := os.MkdirTemp("", "hive-quadlet-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	if z.Network != nil {
		if err := os.WriteFile(filepath.Join(dir, plan.NetworkFile), z.Network.Content, 0o600); err != nil {
			return "", err
		}
	}
	for _, app := range z.Apps {
		if err := os.WriteFile(filepath.Join(dir, filepath.Base(app.Container.Path)), app.Container.Content, 0o600); err != nil {
			return "", err
		}
	}
	_, err = command{env: []string{"QUADLET_UNIT_DIRS=" + dir}}.run(quadlet, "--user", "--dryrun")
	if err == nil {
		return "", nil
	}
	if status(err) < 0 {
		return "", err
	}
	// Quadlet names the files by their place in the folder it was given.
	said := strings.ReplaceAll(err.Error(), dir+"/", "")
	if z.Network != nil {
		return fmt.Sprintf("Quadlet refuses a .container or .network file of the zone %s: %s", z.Name, said), nil
	}
	return fmt.Sprintf("Quadlet refuses a .container file of the zone %s: %s", z.Name, said), nil
}

// createUser creates a zone's group and user. The group has the same name
// and number. useradd must not pick sub-IDs of its own: the zone gets the
// block that the firewall expects, as a change of its own.
func createUser(z *plan.Zone) error {
	if err := waitUntilForgotten(z.UID); err != nil {
		return err
	}
	id := strconv.Itoa(z.UID)
	// A run that stopped between the two commands has left the group.
	line, err := command{}.run(getent, "group", z.User)
	switch {
	case err == nil:
		if fields := strings.Split(strings.TrimSpace(line), ":"); len(fields) < 3 || fields[2] != id {
			return fmt.Errorf("the group %s exists with another ID than %d. Delete it: sudo groupdel %s", z.User, z.UID, z.User)
		}
	case status(err) == 2: // no such group
		if err := run(groupadd, "--gid", id, z.User); err != nil {
			return err
		}
	default:
		return err
	}
	return run(useradd, "--uid", id, "--gid", id, "--comment", z.Comment,
		"--home-dir", z.Home.Path, "--no-create-home", "--shell", plan.Shell,
		"-K", "SUB_UID_COUNT=0", "-K", "SUB_GID_COUNT=0", z.User)
}

// Where systemd's login service keeps what it knows about a user, by ID.
const loginUsers = "/run/systemd/users"

// How long hive waits for the login service to forget an ID. The service
// keeps a user for 10 seconds after its last process is gone.
const forgetWait = 30 * time.Second

// waitUntilForgotten returns when systemd's login service holds nothing
// under the ID uid.
//
// The service keeps a user that was removed for 10 seconds. A new user that
// takes the same ID within that time is recorded under the old name, and
// then forgotten together with it: its user manager is stopped again and
// lingering is lost. So no user is created under an ID that the service
// still holds: createUser waits here first. DeleteZone does not wait: an ID
// that nothing takes again needs no wait, and one that is taken again is
// waited for where it is taken.
func waitUntilForgotten(uid int) error {
	path := fmt.Sprintf("%s/%d", loginUsers, uid)
	deadline := time.Now().Add(forgetWait)
	for {
		if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("systemd's login service still holds the ID %d, from a user that was there before (%s). A user created now would be recorded under the old name. See: loginctl list-users", uid, path)
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// DeleteZone deletes a zone user and everything it owns, and the views of
// the shared folders of its apps.
func (r Real) DeleteZone(user state.User) error {
	// Re-read immediately before the first destructive action. A batch or
	// confirmation can take time, and user names and IDs can be reused.
	users, err := (state.Real{}).Users()
	if err != nil {
		return fmt.Errorf("cannot recheck zone accounts: %w", err)
	}
	if err := user.CheckPrune(users); err != nil {
		return err
	}
	uid := user.UID
	// What may already be gone is not an error: a zone that was half set
	// up, or half deleted, is deleted like any other.
	command{}.run(loginctl, "disable-linger", user.Name)
	// Stopping the user manager stops its containers with it.
	if _, err := (command{timeout: long}).run(systemctl, "stop", zone.Manager(uid), fmt.Sprintf("user-runtime-dir@%d.service", uid)); err != nil {
		return err
	}
	// Whatever still runs as the user or as one of its sub-IDs was started
	// outside its user manager.
	if err := killAll(uid); err != nil {
		return err
	}
	if err := os.RemoveAll(fmt.Sprintf("%s/%d", plan.QuadletsDir, uid)); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Dir(zone.DropIn(uid))); err != nil {
		return err
	}
	// The views of the folders that its apps shared: the zone is stopped,
	// so nothing holds them. The folders themselves are their owner's, and
	// stay as they are.
	if err := removeFoldersOf(uid); err != nil {
		return err
	}
	if err := run(systemctl, "daemon-reload"); err != nil {
		return err
	}
	if err := os.Remove(plan.CrontabsDir + "/" + user.Name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := allowCron(user.Name); err != nil {
		return err
	}
	if err := pruneReleases(recovery.Directory, 0, uid, strings.TrimPrefix(user.Name, zone.UserPrefix)); err != nil {
		return err
	}
	// userdel also removes the group and the sub-ID entries.
	if err := run(userdel, user.Name); err != nil {
		return err
	}
	// Not "userdel --remove": container files belong to sub-IDs, not to
	// the user. Only a home under the zones' folder is ever deleted.
	if home := filepath.Clean(user.Home); strings.HasPrefix(home, plan.HomesDir+"/") {
		if err := run(rm, "-rf", "--one-file-system", "--", home); err != nil {
			return err
		}
	}
	return nil
}

// killAll kills every process that runs as the user uid or as one of its
// sub-IDs, and waits until they are gone: userdel refuses a user that still
// has a process.
func killAll(uid int) error {
	first, last := zone.SubIDs(uid)
	deadline := time.Now().Add(10 * time.Second)
	for {
		entries, err := os.ReadDir("/proc")
		if err != nil {
			return err
		}
		found := 0
		for _, entry := range entries {
			pid, err := strconv.Atoi(entry.Name())
			if err != nil {
				continue
			}
			info, err := os.Stat("/proc/" + entry.Name())
			if err != nil {
				continue // it ended meanwhile
			}
			sys, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				continue
			}
			if owner := int(sys.Uid); owner == uid || (owner >= first && owner <= last) {
				syscall.Kill(pid, syscall.SIGKILL)
				found++
			}
		}
		if found == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%d processes of the user %d could not be killed", found, uid)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
