package inzone

import (
	"reflect"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/assets"
)

const dropIn = `# A comment.
[Unit]
Requires=hive-zones-firewall.service

[Service]
# Another comment.
TemporaryFileSystem=/run:ro
BindPaths=/run/user/2000
  Indented=ignored
Environment=CONTAINERS_CONF_OVERRIDE=/etc/hive/zone-containers.conf

ProtectProc=invisible

[Install]
WantedBy=nothing
`

func TestSettings(t *testing.T) {
	want := []string{
		"TemporaryFileSystem=/run:ro",
		"BindPaths=/run/user/2000",
		"Environment=CONTAINERS_CONF_OVERRIDE=/etc/hive/zone-containers.conf",
		"ProtectProc=invisible",
	}
	if got := Settings([]byte(dropIn)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := Settings([]byte("[Unit]\nAfter=x\n")); len(got) != 0 {
		t.Errorf("a drop-in without a [Service] section has the settings %q", got)
	}
}

func TestCommand(t *testing.T) {
	t.Run("systemctl talks to the zone's systemd directly", func(t *testing.T) {
		got, err := Command(2000, []byte(dropIn), "systemctl", "--user", "is-active", "demo-clock.service")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no",
			"--property=User=2000",
			"--property=TemporaryFileSystem=/run:ro",
			"--property=BindPaths=/run/user/2000",
			"--property=Environment=CONTAINERS_CONF_OVERRIDE=/etc/hive/zone-containers.conf",
			"--property=ProtectProc=invisible",
			"--setenv=XDG_RUNTIME_DIR=/run/user/2000",
			"--", "systemctl", "--user", "is-active", "demo-clock.service",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	})
	t.Run("any other command goes through the zone's user manager", func(t *testing.T) {
		got, err := Command(2001, []byte(dropIn), "podman", "ps", "--format", "{{.Names}} $HOME")
		if err != nil {
			t.Fatal(err)
		}
		tail := strings.Join(got[len(got)-13:], " ")
		want := "-- systemd-run --user --quiet --collect --wait --pipe --expand-environment=no -- podman ps --format {{.Names}} $HOME"
		if tail != want {
			t.Errorf("the command line ends with %q, want %q", tail, want)
		}
		if got[5] != "--property=User=2001" {
			t.Errorf("the user is given as %q", got[5])
		}
	})
	t.Run("the caller's words never come before the double dash", func(t *testing.T) {
		got, err := Command(2000, []byte(dropIn), "--property=User=0", "x")
		if err != nil {
			t.Fatal(err)
		}
		dashes := 0
		for _, arg := range got {
			if arg == "--" {
				dashes++
			}
			if arg == "--property=User=0" && dashes == 0 {
				t.Error("a word of the command is read as an option of systemd-run")
			}
		}
	})
	t.Run("refused", func(t *testing.T) {
		if _, err := Command(2000, []byte(dropIn)); err == nil {
			t.Error("no command: no error")
		}
		if _, err := Command(2000, []byte("[Unit]\nAfter=x\n"), "true"); err == nil {
			t.Error("a drop-in with no settings: no error")
		}
	})
}

// The drop-in that hive installs has settings, and every one of its lines
// in [Service] is passed on.
func TestTheInstalledDropInIsUnderstood(t *testing.T) {
	settings := Settings(assets.Read(assets.UserManager))
	if len(settings) < 10 {
		t.Fatalf("only %d settings were read from the drop-in: %q", len(settings), settings)
	}
	for _, want := range []string{"TemporaryFileSystem=/run:ro", "ProtectProc=invisible", "InaccessiblePaths=/home /root"} {
		found := false
		for _, s := range settings {
			found = found || s == want
		}
		if !found {
			t.Errorf("the setting %q is not passed on", want)
		}
	}
}

// What hive's service adds: names for the two units, so that it can stop
// them, a terminal, and silence in the journal.
func TestCall(t *testing.T) {
	short := []byte("[Service]\nTemporaryFileSystem=/run:ro\n")
	t.Run("named and silent", func(t *testing.T) {
		got, err := Call{UID: 2000, DropIn: short, Unit: "hive-call-0123", Silent: true}.Args("podman", "ps")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no", "--unit=hive-call-0123", "--property=LogLevelMax=notice",
			"--property=User=2000", "--property=TemporaryFileSystem=/run:ro", "--setenv=XDG_RUNTIME_DIR=/run/user/2000",
			"--", "systemd-run", "--user",
			"--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no", "--unit=hive-call-0123", "--property=LogLevelMax=notice",
			"--", "podman", "ps",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	})
	t.Run("with a terminal", func(t *testing.T) {
		got, err := Call{UID: 2000, DropIn: short, Unit: "hive-call-0123", TTY: true}.Args("podman", "exec", "--interactive", "--tty", "--", "web", "sh")
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"--quiet", "--collect", "--wait", "--pty", "--expand-environment=no", "--unit=hive-call-0123",
			"--property=User=2000", "--property=TemporaryFileSystem=/run:ro", "--setenv=XDG_RUNTIME_DIR=/run/user/2000",
			"--setenv=" + TTYEnv,
			"--", "systemd-run", "--user",
			"--quiet", "--collect", "--wait", "--pty", "--expand-environment=no", "--unit=hive-call-0123",
			"--", "podman", "exec", "--interactive", "--tty", "--", "web", "sh",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
	})
	t.Run("the settings of the zone are still required", func(t *testing.T) {
		if _, err := (Call{UID: 2000, DropIn: []byte("[Unit]\n"), Unit: "x"}).Args("podman", "ps"); err == nil {
			t.Error("a call without the zone's settings was built")
		}
	})
}
