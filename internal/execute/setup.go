package execute

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"

	"github.com/Sheraff/hive/internal/assets"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/wire"
	"github.com/Sheraff/hive/internal/zone"
)

// What "hive setup" installs, besides the settings file.
const (
	// Program is where the hive program is installed. The service's unit
	// names this path.
	Program       = "/usr/local/bin/hive"
	SocketUnit    = "hive.socket"
	ServiceUnit   = "hive.service"
	socketUnitAt  = plan.SystemUnitsDir + "/" + SocketUnit
	serviceUnitAt = plan.SystemUnitsDir + "/" + ServiceUnit
	// The timer that has hive's service update every zone, and the unit
	// that it starts.
	updateTimerAt = plan.SystemUnitsDir + "/" + plan.UpdateTimer
	updateUnitAt  = plan.SystemUnitsDir + "/" + plan.UpdateUnit
)

// Setup is what "hive setup" is asked to do.
type Setup struct {
	// Settings is what the settings file must hold.
	Settings settings.Settings
	// SettingsPath is where that file is.
	SettingsPath string
	// Recovery is only for an isolated, empty restore target.
	Recovery bool
}

// Install sets hive up on the machine, or sets it up again with a newer
// program: the program itself, its settings, the socket and service units,
// and the timer that has every zone updated. say is told what was done, one
// line at a time. It must run as root. Run twice, the second run changes
// nothing but restarts the service, so that the program that answers is the
// one that is installed.
func Install(s Setup, say func(line string)) error {
	owner := s.Settings.Owner
	users, err := state.Real{}.Users()
	if err != nil {
		return err
	}
	found := false
	for _, u := range users {
		if u.Name != owner {
			continue
		}
		found = true
		if zone.IsUID(u.UID) {
			return fmt.Errorf("%s is a zone's user (ID %d) and cannot be the owner: no zone has rights on hive", owner, u.UID)
		}
	}
	if !found {
		return fmt.Errorf("there is no user %s on this machine to be the owner", owner)
	}
	if info, err := os.Stat(s.Settings.Config); err != nil || !info.IsDir() {
		return fmt.Errorf("the config folder %s does not exist or is not a folder", s.Settings.Config)
	}
	hold := RecoveryHold{}
	if s.Recovery {
		if owner == "root" {
			return errors.New("recovery requires a non-root Hive owner")
		}
		if err := recoverySettings(s.SettingsPath); err != nil {
			return err
		}
		if err := emptyRecoveryTarget(plan.HomesDir, plan.QuadletsDir, plan.FoldersDir); err != nil {
			return err
		}
		if err := hold.Begin(); err != nil {
			return fmt.Errorf("cannot put Hive into recovery: %w", err)
		}
		say("Recovery is held. Restore a verified generation before starting any applications.")
	} else if hold.Active() {
		return errors.New("this host is held for recovery. Use hive backup restore and hive recovery release")
	}

	// The program: the one that runs now, copied to its place.
	self, err := os.Executable()
	if err != nil {
		return err
	}
	changed, err := installProgram(self)
	if err != nil {
		return err
	}
	said(say, changed, "The program is installed as "+Program+".", Program+" is this program already.")

	// Its settings.
	if err := os.Mkdir(plan.EtcDir, 0o755); err == nil {
		// A rescue shell can have umask 077. Zones must be able to
		// traverse this directory to read the installed common files.
		if err := os.Chmod(plan.EtcDir, 0o755); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrExist) {
		return err
	}
	changed, err = writeIfDiffers(s.SettingsPath, settings.Format(s.Settings))
	if err != nil {
		return err
	}
	said(say, changed, fmt.Sprintf("%s is written: %s.", s.SettingsPath, s.Settings.Summary()),
		fmt.Sprintf("%s already says: %s.", s.SettingsPath, s.Settings.Summary()))

	// The units. A changed socket unit is only read by systemd when the
	// socket is restarted; the service is stopped for that moment.
	socketChanged, err := writeIfDiffers(socketUnitAt, assets.Read(assets.ServiceSocket))
	if err != nil {
		return err
	}
	serviceChanged, err := writeIfDiffers(serviceUnitAt, assets.Read(assets.ServiceUnit))
	if err != nil {
		return err
	}
	timerChanged, err := writeIfDiffers(updateTimerAt, assets.Read(assets.UpdateTimer))
	if err != nil {
		return err
	}
	updateChanged, err := writeIfDiffers(updateUnitAt, assets.Read(assets.UpdateUnit))
	if err != nil {
		return err
	}
	units := fmt.Sprintf("%s, %s, %s and %s", SocketUnit, ServiceUnit, plan.UpdateTimer, plan.UpdateUnit)
	said(say, socketChanged || serviceChanged || timerChanged || updateChanged, fmt.Sprintf("%s are installed in %s.", units, plan.SystemUnitsDir),
		units+" are installed already.")
	if socketChanged || serviceChanged || timerChanged || updateChanged {
		if err := run(systemctl, "daemon-reload"); err != nil {
			return err
		}
	}
	socketRuns := run(systemctl, "is-active", "--quiet", SocketUnit) == nil
	serviceRuns := run(systemctl, "is-active", "--quiet", ServiceUnit) == nil
	if socketChanged && socketRuns {
		if err := run(systemctl, "stop", ServiceUnit); err != nil {
			return err
		}
		if err := run(systemctl, "restart", SocketUnit); err != nil {
			return err
		}
		serviceRuns = false
	}
	if err := run(systemctl, "enable", "--quiet", "--now", SocketUnit); err != nil {
		return fmt.Errorf("%w. See: systemctl status %s", err, SocketUnit)
	}
	say(fmt.Sprintf("%s is enabled and listens on %s, now and from every boot on.", SocketUnit, wire.Socket))
	// A service that runs is the old program, or has the old settings.
	if serviceRuns {
		if err := run(systemctl, "restart", ServiceUnit); err != nil {
			return fmt.Errorf("%w. See: systemctl status %s", err, ServiceUnit)
		}
		say(ServiceUnit + " is restarted: the installed program answers from now on.")
	} else {
		say(ServiceUnit + " starts when something first asks it.")
	}
	// The timer, last: its first tick finds the service that is installed.
	// A timer that runs reads a changed file only when it is restarted.
	if timerChanged && run(systemctl, "is-active", "--quiet", plan.UpdateTimer) == nil {
		if err := run(systemctl, "restart", plan.UpdateTimer); err != nil {
			return fmt.Errorf("%w. See: systemctl status %s", err, plan.UpdateTimer)
		}
	}
	if err := run(systemctl, "enable", "--quiet", "--now", plan.UpdateTimer); err != nil {
		return fmt.Errorf("%w. See: systemctl status %s", err, plan.UpdateTimer)
	}
	if s.Recovery {
		say(plan.UpdateTimer + " is enabled. Its update service skips every run while recovery is held.")
	} else {
		say(plan.UpdateTimer + " is enabled and runs: every half hour, hive looks for newer images in every zone.")
	}
	return nil
}

func said(say func(string), changed bool, did, same string) {
	if changed {
		say(did)
	} else {
		say(same)
	}
}

// installProgram copies the program that runs to its installed place,
// unless it runs from there or the installed one is the same.
func installProgram(self string) (changed bool, err error) {
	here, err := os.Stat(self)
	if err != nil {
		return false, err
	}
	if there, err := os.Stat(Program); err == nil && os.SameFile(here, there) {
		return false, nil
	}
	content, err := os.ReadFile(self)
	if err != nil {
		return false, err
	}
	if installed, err := os.ReadFile(Program); err == nil && bytes.Equal(installed, content) {
		return false, os.Chmod(Program, 0o755)
	}
	// Written under another name and moved into place: a service that
	// runs the old program keeps running it until it is restarted.
	return true, writeFile(Program, content, 0o755, 0, 0)
}

// writeIfDiffers installs a root-owned file that everyone may read, unless
// it is there with that content.
func writeIfDiffers(path string, content []byte) (changed bool, err error) {
	current, err := os.ReadFile(path)
	if err == nil && bytes.Equal(current, content) {
		return false, nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, writeFile(path, content, 0o644, 0, 0)
}

// Installed lists everything "hive setup" puts on a machine, for the help.
func Installed(settingsPath string) string {
	return strings.Join([]string{Program, settingsPath, socketUnitAt, serviceUnitAt, updateTimerAt, updateUnitAt}, ", ")
}
