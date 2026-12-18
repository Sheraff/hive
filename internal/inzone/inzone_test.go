package inzone

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/assets"
	"github.com/Sheraff/hive/internal/zone"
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

// A drop-in that mounts the RAM scratch space of zone uid, as hive writes
// it.
func scratchDropIn(uid int) []byte {
	return []byte("[Service]\nTemporaryFileSystem=/run:ro\n" + zone.ImageScratchSetting(uid) + "\nMemoryMax=4G\n")
}

var imageSave = []string{"podman", "image", "save", "--quiet", "--format", "oci-archive", "--uncompressed", "$HOME"}

func TestImageScratch(t *testing.T) {
	t.Run("the save alone gets the scratch, its own folder and a memory cap", func(t *testing.T) {
		got, err := Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "hive-call-0123", ImageScratch: true}.Args(imageSave...)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{
			"--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no", "--unit=hive-call-0123",
			"--property=User=2000", "--property=TemporaryFileSystem=/run:ro", "--property=MemoryMax=4G",
			"--setenv=XDG_RUNTIME_DIR=/run/user/2000",
			"--", "systemd-run", "--user",
			"--quiet", "--collect", "--wait", "--pipe", "--expand-environment=no", "--unit=hive-call-0123",
			"--property=RuntimeDirectory=hive-image/hive-call-0123",
			"--property=RuntimeDirectoryMode=0700",
			"--property=MemoryMax=1792M",
			"--property=MemorySwapMax=0",
			"--property=OOMScoreAdjust=1000",
			"--setenv=TMPDIR=/run/user/2000/hive-image/hive-call-0123",
			"--", "sh", "-c", checkImageScratch + `exec "$@"`, "hive-image-save", "78", "1610612736", "1879048192",
			"podman", "image", "save", "--quiet", "--format", "oci-archive", "--uncompressed", "$HOME",
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("got  %q\nwant %q", got, want)
		}
		if ImageScratchMemoryMax != zone.ImageScratchBytes+256<<20 {
			t.Errorf("the save's memory cap is %d", ImageScratchMemoryMax)
		}
		// No mount of its own on either unit: inside the zone it would keep
		// Podman from running newuidmap, and outside it is not needed.
		for _, arg := range got {
			if strings.HasPrefix(arg, "--property=TemporaryFileSystem=/run/user") {
				t.Errorf("a unit mounts the scratch itself: %q", arg)
			}
		}
	})
	t.Run("a Docker archive stays private until Podman finishes", func(t *testing.T) {
		cmd := []string{"podman", "image", "save", "--quiet", "--format", "docker-archive", "abcd"}
		call := Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "hive-call-0123", ImageScratch: true}
		got, err := call.Args(cmd...)
		if err != nil || !slices.Contains(got, checkImageScratch+saveDockerArchive) || !slices.Equal(got[len(got)-len(cmd):], cmd) {
			t.Fatalf("Docker save: %q, %v", got, err)
		}
		call.ImageScratch = false
		got, err = call.Args(cmd...)
		if err != nil || slices.Contains(got, "sh") || !slices.Equal(got[len(got)-len(cmd):], cmd) {
			t.Fatalf("disk retry: %q, %v", got, err)
		}
	})
	t.Run("the small unit never mounts the scratch", func(t *testing.T) {
		for _, command := range [][]string{{"podman", "ps"}, {"systemctl", "--user", "is-active", "x.service"}, imageSave} {
			got, err := Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "hive-call-0123"}.Args(command...)
			if err != nil {
				t.Fatal(err)
			}
			for _, arg := range got {
				if strings.Contains(arg, "hive-image") || strings.Contains(arg, "TMPDIR") || strings.Contains(arg, "MemorySwapMax") || strings.Contains(arg, "RuntimeDirectory") {
					t.Errorf("%q without ImageScratch has %q", command, arg)
				}
			}
			if !slices.Contains(got, "--property=MemoryMax=4G") {
				t.Errorf("the zone's other settings are lost: %q", got)
			}
		}
	})
	t.Run("only a similar line is kept", func(t *testing.T) {
		other := strings.Replace(zone.ImageScratchSetting(2000), "size=", "size=1", 1)
		got, err := Call{UID: 2000, DropIn: []byte("[Service]\n" + other + "\n"), Unit: "x"}.Args("podman", "ps")
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(got, "--property="+other) {
			t.Errorf("a line that is not hive's own was dropped: %q", got)
		}
		if HasImageScratch(2000, []byte("[Service]\n"+other+"\n")) {
			t.Error("a different line counts as the scratch")
		}
		if HasImageScratch(2001, scratchDropIn(2000)) {
			t.Error("another zone's line counts as the scratch")
		}
		if !HasImageScratch(2000, scratchDropIn(2000)) {
			t.Error("hive's own line does not count as the scratch")
		}
		if HasImageScratch(2000, []byte("[Unit]\n"+zone.ImageScratchSetting(2000)+"\n")) {
			t.Error("a line outside [Service] counts as the scratch")
		}
	})
	t.Run("refused", func(t *testing.T) {
		for name, call := range map[string]struct {
			call    Call
			command []string
		}{
			"with a terminal":         {Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "hive-call-0123", TTY: true, ImageScratch: true}, imageSave},
			"another command":         {Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "hive-call-0123", ImageScratch: true}, []string{"podman", "image", "load"}},
			"systemctl":               {Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "hive-call-0123", ImageScratch: true}, []string{"systemctl", "--user", "status"}},
			"a shell":                 {Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "hive-call-0123", ImageScratch: true}, []string{"sh", "-c", "podman image save x"}},
			"no unit":                 {Call{UID: 2000, DropIn: scratchDropIn(2000), ImageScratch: true}, imageSave},
			"a unit that is a path":   {Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "../x", ImageScratch: true}, imageSave},
			"a unit with a dot":       {Call{UID: 2000, DropIn: scratchDropIn(2000), Unit: "x.service", ImageScratch: true}, imageSave},
			"no scratch in the zone":  {Call{UID: 2000, DropIn: []byte("[Service]\nTemporaryFileSystem=/run:ro\n"), Unit: "hive-call-0123", ImageScratch: true}, imageSave},
			"another zone's scratch":  {Call{UID: 2001, DropIn: scratchDropIn(2000), Unit: "hive-call-0123", ImageScratch: true}, imageSave},
			"the scratch and nothing": {Call{UID: 2000, DropIn: []byte("[Service]\n" + zone.ImageScratchSetting(2000) + "\n"), Unit: "x"}, []string{"podman", "ps"}},
		} {
			if got, err := call.call.Args(call.command...); err == nil {
				t.Errorf("%s: built %q", name, got)
			}
		}
	})
}
