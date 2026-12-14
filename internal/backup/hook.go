package backup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// How long one hook may take, and how long a stopped hook gets to end
// before it is killed. Tests shorten them.
var (
	prepareLimit = 4 * time.Hour
	verifyLimit  = time.Hour
	stopGrace    = 10 * time.Second
)

const defaultPath = "/usr/local/bin:/usr/bin:/bin"

// runHook runs a trusted owner script, as loaded, with /bin/sh in the job's
// own folder and process group. It fails unless the script exits 0 in time
// and leaves nothing running in its process group. Its input and output are
// /dev/null: what an export prints may hold the data it exports, and must
// not reach the logs of whatever schedules backups. Hive is no process
// supervisor: a trusted hook must not daemonize (setsid) to escape its group.
func runHook(ctx context.Context, j Job, hook string, script []byte, dir string, limit time.Duration) error {
	what := hookName(j, hook)
	if os.Getuid() == 0 || os.Geteuid() == 0 {
		return fmt.Errorf("refusing to run %s as root", what)
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s was not started: %w", what, err)
	}
	file, err := sealed(script)
	if err != nil {
		return fmt.Errorf("could not load %s: %w", what, err)
	}
	defer file.Close()
	limited, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	// The script is read from fd 3: neither its text nor a temporary path
	// shows in the command line.
	cmd := exec.CommandContext(limited, "/bin/sh", "/proc/self/fd/3")
	cmd.ExtraFiles = []*os.File{file}
	cmd.Dir, cmd.Env = dir, hookEnv(dir, j)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	err = cmd.Run()
	leaked := false
	if cmd.Process != nil {
		probe := syscall.Kill(-cmd.Process.Pid, 0)
		leaked = probe == nil || errors.Is(probe, syscall.EPERM)
		syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	exit, exited := errors.AsType[*exec.ExitError](err)
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("%s was cancelled and stopped", what)
	case limited.Err() != nil:
		return fmt.Errorf("%s did not finish within %s and was stopped", what, limit)
	case exited && exit.Exited():
		return fmt.Errorf("%s failed with exit status %d (Hive discards hook output; run the script by hand as Hive's owner to see why)", what, exit.ExitCode())
	case exited:
		return fmt.Errorf("%s was stopped by a signal (%s)", what, exit.ProcessState.String())
	case err != nil:
		return fmt.Errorf("could not run %s: %w", what, err)
	case leaked:
		return fmt.Errorf("%s exited but left processes running; they were stopped. Wait for every command a hook starts", what)
	}
	return nil
}

func hookName(j Job, hook string) string {
	if j.App == "" {
		return "zone " + j.Zone + " " + hook
	}
	return j.Zone + "/" + j.App + " " + hook
}

// sealed holds a script in memory that nobody, the script included, can
// change once it is loaded.
func sealed(script []byte) (*os.File, error) {
	fd, err := unix.MemfdCreate("hive-backup-hook", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), "hive-backup-hook")
	if _, err := file.Write(script); err != nil {
		file.Close()
		return nil, err
	}
	seals := unix.F_SEAL_WRITE | unix.F_SEAL_GROW | unix.F_SEAL_SHRINK | unix.F_SEAL_SEAL
	if _, err := unix.FcntlInt(file.Fd(), unix.F_ADD_SEALS, seals); err != nil {
		file.Close()
		return nil, err
	}
	return file, nil
}

// hookEnv is the owner's ordinary context, so that `hive shell` works, and
// the job's own variables. Nothing else is inherited: no credentials of a
// repository, an agent or a cloud reach a hook by accident.
func hookEnv(dir string, j Job) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = defaultPath
	}
	env := []string{
		"PATH=" + path,
		"HIVE_BACKUP_DIR=" + dir,
		"HIVE_BACKUP_ZONE=" + j.Zone,
		"HIVE_BACKUP_APP=" + j.App,
	}
	if u, err := user.Current(); err == nil {
		env = append(env, "HOME="+u.HomeDir, "USER="+u.Username, "LOGNAME="+u.Username)
	}
	for _, key := range []string{"LANG", "LC_ALL", "TZ"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}
