package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Real runs commands in the zones of the machine it runs on. It must run
// as root.
type Real struct {
	calls *zoneCalls
}

// zoneCalls shares the names issued by this service with concurrent
// comparisons. A zone controls its transient directory, so a name prefix
// alone cannot identify our units.
type zoneCalls struct {
	state.Reader
	active sync.Map // exact transient unit path -> zone UID
}

func (c *zoneCalls) track(uid int, unit string) func() {
	path := fmt.Sprintf("/run/user/%d/systemd/transient/%s.service", uid, unit)
	c.active.Store(path, uid)
	return func() { c.active.Delete(path) }
}

func (c *zoneCalls) Stat(path string) (state.Info, error) {
	// Match at the time of the read. A short call can end before the
	// comparison has finished walking the directory.
	uid, running := c.active.Load(path)
	info, err := c.Reader.Stat(path)
	info.HiveCall = running && info.Kind == state.File && info.UID == uid
	return info, err
}

// A program gets an environment of its own: the service runs as root, and
// nothing of a caller's environment reaches it.
var cleanEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}

// unitPrefix starts the name of every unit that the service has systemd
// run for a caller, on the machine and inside a zone.
const unitPrefix = "hive-call-"

// The control groups of those units. systemd keeps every unit's processes
// in a folder of this tree; a zone's own systemd has its part of it.
const (
	systemGroups = "/sys/fs/cgroup/system.slice"
	userGroups   = "/sys/fs/cgroup/user.slice"
)

func zoneGroups(uid int, unit string) string {
	return fmt.Sprintf("%s/user-%d.slice/user@%d.service/*/%s.service", userGroups, uid, uid, unit)
}

// InZone runs a command in a zone.
//
// The command is two units of systemd: a small one on the machine, as the
// zone's user and under the zone's settings, and from inside it a unit of
// the zone's own systemd (package inzone says why). systemd owns both, so
// ending the program that asked for them stops neither. That is why the
// units have names: when ctx ends, the service kills what runs in them.
func (m Real) InZone(ctx context.Context, uid int, run Run) (int, error) {
	if !zone.IsUID(uid) {
		return -1, fmt.Errorf("%d is not the ID of a zone", uid)
	}
	dropIn, runs, err := state.ZoneRuns(uid)
	if errors.Is(err, os.ErrNotExist) || (err == nil && !runs) {
		return -1, ErrZoneStopped
	}
	if err != nil {
		return -1, err
	}

	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return -1, err
	}
	unit := unitPrefix + hex.EncodeToString(random)
	args, err := inzone.Call{UID: uid, DropIn: dropIn, Unit: unit, TTY: run.Terminal != nil, Silent: run.Silent}.Args(run.Command...)
	if err != nil {
		return -1, ErrZoneStopped // a drop-in with no settings
	}
	if m.calls != nil && inzone.UsesUserManager(run.Command[0]) {
		done := m.calls.track(uid, unit)
		defer done()
	}
	return carry(ctx, exec.CommandContext(ctx, inzone.Program, args...), run, func() { stopCall(uid, unit) })
}

// lastWait is the time that a command gets at its end, for two things. A
// command that was stopped and is still there after that time is killed.
// And what a command wrote last is waited for that long when the command
// has ended and something that it left behind holds its output open; what
// comes later is dropped.
var lastWait = 2 * time.Second

// carry runs a command for a caller, and returns its exit status. cmd ends
// with ctx: when ctx ends first, stop is called, which stops what the
// command started, and the error is the one of ctx.
//
// The pipes, or the terminal, are the service's own: what the caller sends
// and gets is copied, and nothing of the caller is handed over.
func carry(ctx context.Context, cmd *exec.Cmd, run Run, stop func()) (int, error) {
	// Root's current folder may be one a zone user cannot enter.
	cmd.Env, cmd.Dir = cleanEnv, "/"
	stopped := false
	cmd.Cancel = func() error {
		stopped = true
		stop()
		return nil
	}
	cmd.WaitDelay = lastWait

	// shown is closed when everything that a terminal showed is passed on.
	shown := make(chan struct{})
	var slave *os.File
	if run.Terminal == nil {
		close(shown)
		cmd.Stdout, cmd.Stderr = run.Stdout, run.Stderr
		if run.Stdin != nil {
			// Not cmd.Stdin: the end of the command would wait for the end
			// of the caller's input.
			input, err := cmd.StdinPipe()
			if err != nil {
				return -1, err
			}
			go func() {
				io.Copy(input, run.Stdin)
				input.Close() // the input has ended: the command sees it
			}()
		}
	} else {
		master, other, err := openTerminal()
		if err != nil {
			return -1, fmt.Errorf("no terminal could be made: %w", err)
		}
		defer master.Close()
		slave = other
		setSize(master, run.Terminal.Rows, run.Terminal.Cols)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = slave, slave, slave
		// The terminal is systemd-run's own, so that it hears of a new
		// size and passes it on.
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
		cmd.Env = append(slices.Clone(cleanEnv), inzone.TTYEnv)
		if run.Stdin != nil {
			go io.Copy(master, run.Stdin)
		}
		out := run.Stdout
		if out == nil {
			out = io.Discard
		}
		go func() {
			defer close(shown)
			// Reading from a terminal whose other end is closed fails;
			// that is its end.
			io.Copy(out, master)
		}()
		if run.Terminal.Resize != nil {
			resizing, done := context.WithCancel(context.Background())
			defer done()
			go func() {
				for {
					select {
					case <-resizing.Done():
						return
					case size := <-run.Terminal.Resize:
						setSize(master, size[0], size[1])
					}
				}
			}()
		}
	}

	err := cmd.Start()
	if slave != nil {
		slave.Close() // the command has its own
	}
	if err != nil && ctx.Err() != nil {
		return -1, ctx.Err()
	}
	if err != nil {
		return -1, fmt.Errorf("could not run %s: %w", cmd.Path, err)
	}
	err = cmd.Wait()
	select {
	case <-shown:
	case <-time.After(lastWait):
	}
	switch exit, exited := errors.AsType[*exec.ExitError](err); {
	case stopped:
		return -1, ctx.Err()
	case exited:
		return exit.ExitCode(), nil
	case err != nil && !errors.Is(err, exec.ErrWaitDelay):
		return -1, err
	}
	return 0, nil
}

// stopCall stops what a call started: the processes of the unit inside the
// zone, everything they started, and the small unit on the machine.
//
// "podman exec" keeps the process it runs inside the container, in the
// container's own control group, where stopping a unit does not reach it.
// It is found as a descendant of the unit's processes, so the descendants
// are collected first and killed with them.
func stopCall(uid int, unit string) {
	inside, _ := filepath.Glob(zoneGroups(uid, unit))
	killGroups(inside, uid)
	killGroups([]string{systemGroups + "/" + unit + ".service"}, -1)
}

// killGroups kills every process of some control groups and every
// descendant of those processes, until none is left. With a zone's ID,
// only processes of that zone (its user, its sub-IDs) are killed.
func killGroups(groups []string, zoneUID int) {
	deadline := time.Now().Add(5 * time.Second)
	for {
		var pids []int
		for _, group := range groups {
			pids = append(pids, groupProcesses(group)...)
		}
		if len(pids) == 0 {
			return
		}
		for _, pid := range withDescendants(pids) {
			if zoneUID < 0 || ownedByZone(pid, zoneUID) {
				syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		if time.Now().After(deadline) {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// groupProcesses lists the processes of a control group. A group that is
// gone has none.
func groupProcesses(group string) []int {
	content, err := os.ReadFile(group + "/cgroup.procs")
	if err != nil {
		return nil
	}
	var pids []int
	for field := range strings.FieldsSeq(string(content)) {
		if pid, err := strconv.Atoi(field); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids
}

// withDescendants returns the processes and everything that descends from
// them, the descendants first.
func withDescendants(pids []int) []int {
	children := map[int][]int{}
	entries, _ := os.ReadDir("/proc")
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil {
			continue
		}
		if parent, ok := parentOf(pid); ok {
			children[parent] = append(children[parent], pid)
		}
	}
	seen := map[int]bool{}
	var out []int
	var walk func(pid int)
	walk = func(pid int) {
		if seen[pid] {
			return
		}
		seen[pid] = true
		for _, child := range children[pid] {
			walk(child)
		}
		out = append(out, pid)
	}
	for _, pid := range pids {
		walk(pid)
	}
	return out
}

// parentOf reads a process's parent from /proc/<pid>/stat: the second
// field after the program's name, which is in brackets and may hold
// anything.
func parentOf(pid int) (int, bool) {
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, false
	}
	end := strings.LastIndex(string(stat), ")")
	if end < 0 {
		return 0, false
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 2 {
		return 0, false
	}
	parent, err := strconv.Atoi(fields[1])
	return parent, err == nil
}

// ownedByZone reports whether a process runs as a zone's user or as one of
// its sub-IDs.
func ownedByZone(pid, uid int) bool {
	info, err := os.Stat(fmt.Sprintf("/proc/%d", pid))
	if err != nil {
		return false
	}
	sys, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	first, last := zone.SubIDs(uid)
	owner := int(sys.Uid)
	return owner == uid || (owner >= first && owner <= last)
}

// Sweep stops what an earlier service left behind: units it had started
// for callers and could not stop, because it was killed. A service that
// is stopped the normal way leaves none.
func (Real) Sweep() (found int) {
	inside, _ := filepath.Glob(fmt.Sprintf("%s/user-*.slice/user@*.service/*/%s*.service", userGroups, unitPrefix))
	for _, group := range inside {
		// .../user-<uid>.slice/...: the zone whose processes may be killed.
		var uid int
		rest := strings.TrimPrefix(group, userGroups+"/user-")
		if _, err := fmt.Sscanf(rest, "%d.slice", &uid); err != nil || !zone.IsUID(uid) {
			continue
		}
		killGroups([]string{group}, uid)
		found++
	}
	outside, _ := filepath.Glob(systemGroups + "/" + unitPrefix + "*.service")
	killGroups(outside, -1)
	return found + len(outside)
}

func (Real) Memory(uid int) (memory, swap string, err error) {
	group := fmt.Sprintf("%s/user-%d.slice/user@%d.service", userGroups, uid, uid)
	read := func(name string) string {
		var content []byte
		if err == nil {
			content, err = os.ReadFile(filepath.Join(group, name))
		}
		return strings.TrimSpace(string(content))
	}
	return read("memory.max"), read("memory.swap.max"), err
}

func (Real) Listeners() ([]look.Listener, error) {
	var out []look.Listener
	for _, file := range []struct {
		path string
		udp  bool
	}{{"/proc/net/tcp", false}, {"/proc/net/tcp6", false}, {"/proc/net/udp", true}, {"/proc/net/udp6", true}} {
		content, err := os.ReadFile(file.path)
		if errors.Is(err, os.ErrNotExist) {
			continue // a machine without IPv6
		}
		if err != nil {
			return nil, err
		}
		out = append(out, look.ParseListeners(string(content), file.udp)...)
	}
	return out, nil
}

func (Real) Network() (Network, error) {
	var n Network
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return n, err
	}
	for _, a := range addresses {
		ipnet, ok := a.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() || ipnet.IP.IsLinkLocalUnicast() || ipnet.IP.IsMulticast() {
			continue
		}
		if len(n.Own) < 16 {
			n.Own = append(n.Own, ipnet.IP.String())
		}
	}
	routes, err := os.ReadFile("/proc/net/route")
	if err != nil {
		return n, err
	}
	n.Gateway = look.ParseGateway(string(routes))
	return n, nil
}

func (Real) Dial(address string, port int) string {
	return probe.Try(probe.TCP(address, port))
}

func (Real) Knock(port int) string {
	return probe.Knock("127.0.0.1", port)
}

func (Real) Self() string {
	self, err := os.Executable()
	if err != nil {
		return "/usr/local/bin/hive"
	}
	return self
}

// Adapt asks Caddy how it reads a set of the proxy's files. It is the one
// thing of the executor that the service uses outside "hive apply": Caddy
// reads a copy in a temporary folder, and prints.
func (Real) Adapt(set proxy.Set) ([]byte, error) {
	return execute.Adapt(set)
}

func (Real) Site(address, host string, withTLS bool) (int, string) {
	return probe.Site(address, host, withTLS)
}
