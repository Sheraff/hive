package service

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/zone"
)

const (
	scratchMiB = 1 << 20
	// What the zone and the machine must have free: the save's cap and the
	// spare.
	scratchNeed = uint64(inzone.ImageScratchMemoryMax) + imageScratchSpare
)

func meminfoWith(availableKiB string) string {
	return "MemTotal:       16000000 kB\nMemFree:         1000000 kB\nMemAvailable:   " + availableKiB + " kB\nBuffers:          100000 kB\n"
}

// scratchMachine points the memory reads at a made-up machine, where the
// zone uid has the limit and the use given and the machine has available
// KiB available. An empty value leaves its file out.
func scratchMachine(t *testing.T, uid int, limit, current, meminfo string) {
	t.Helper()
	root := t.TempDir()
	group := filepath.Join(root, fmt.Sprintf("user-%d.slice/user@%d.service", uid, uid))
	if err := os.MkdirAll(group, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, content := range map[string]string{"memory.max": limit, "memory.current": current} {
		if content != "" {
			if err := os.WriteFile(filepath.Join(group, name), []byte(content+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	info := filepath.Join(root, "meminfo")
	if meminfo != "" {
		if err := os.WriteFile(info, []byte(meminfo), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	groups, mem := scratchGroups, scratchMeminfo
	scratchGroups, scratchMeminfo = root, info
	t.Cleanup(func() { scratchGroups, scratchMeminfo = groups, mem })
}

func TestScratchMemoryFits(t *testing.T) {
	plenty := meminfoWith("8000000")
	need := scratchNeed
	if need != 2048*scratchMiB {
		t.Errorf("a save in the scratch needs %d MiB free, want 2048", need/scratchMiB)
	}
	fits := []struct {
		name, limit, current, meminfo string
	}{
		{"no limit of the zone's own", "max", "123456789", plenty},
		{"a limit with room", fmt.Sprint(8192 * scratchMiB), fmt.Sprint(1024 * scratchMiB), plenty},
		{"exactly enough", fmt.Sprint(need + 100), "100", meminfoWith(fmt.Sprint(need / 1024))},
		{"the most a file can say", "18446744073709551615", "0", meminfoWith("18446744073709551615")},
	}
	for _, c := range fits {
		if err := scratchMemoryFits(c.limit, c.current, c.meminfo, need); err != nil {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	refused := []struct {
		name, limit, current, meminfo string
	}{
		{"one byte short in the zone", fmt.Sprint(need + 99), "100", plenty},
		{"a zone over its limit", fmt.Sprint(1024 * scratchMiB), fmt.Sprint(1025 * scratchMiB), plenty},
		{"a 2 GiB zone with anything in it", fmt.Sprint(2 * 1024 * scratchMiB), "4096", plenty},
		{"one KiB short on the machine", "max", "0", meminfoWith(fmt.Sprint(need/1024 - 1))},
		{"no MemAvailable", "max", "0", "MemTotal: 16000000 kB\nMemFree: 8000000 kB\n"},
		{"MemAvailable in another unit", "max", "0", "MemAvailable: 8000000 MB\n"},
		{"MemAvailable that is not a number", "max", "0", meminfoWith("-1")},
		{"a limit that is not a number", "8G", "0", plenty},
		{"a negative limit", "-1", "0", plenty},
		{"no use", "max", "", plenty},
		{"a use that is not a number", "max", "max", plenty},
		{"a use past 64 bits", "max", "18446744073709551616", plenty},
	}
	for _, c := range refused {
		err := scratchMemoryFits(c.limit, c.current, c.meminfo, need)
		if !errors.Is(err, errImageScratchMemory) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
}

func TestImageScratchMemoryReadsTheZone(t *testing.T) {
	scratchMachine(t, 2003, fmt.Sprint(4096*scratchMiB), fmt.Sprint(512*scratchMiB), meminfoWith("8000000"))
	if err := imageScratchMemory(2003); err != nil {
		t.Errorf("room in the zone and on the machine: %v", err)
	}
	// Another zone's control group is not this one's.
	if err := imageScratchMemory(2004); !errors.Is(err, errImageScratchMemory) {
		t.Errorf("a zone with no control group: %v", err)
	}
	scratchMachine(t, 2003, fmt.Sprint(4096*scratchMiB), fmt.Sprint(3000*scratchMiB), meminfoWith("8000000"))
	if err := imageScratchMemory(2003); !errors.Is(err, errImageScratchMemory) {
		t.Errorf("a full zone: %v", err)
	}
	scratchMachine(t, 2003, "max", "0", meminfoWith("1000000"))
	if err := imageScratchMemory(2003); !errors.Is(err, errImageScratchMemory) {
		t.Errorf("a busy machine: %v", err)
	}
	scratchMachine(t, 2003, "max", "0", "")
	if err := imageScratchMemory(2003); !errors.Is(err, errImageScratchMemory) {
		t.Errorf("no /proc/meminfo: %v", err)
	}
	scratchMachine(t, 2003, "", "0", meminfoWith("8000000"))
	if err := imageScratchMemory(2003); !errors.Is(err, errImageScratchMemory) {
		t.Errorf("no memory.max: %v", err)
	}
}

func TestCallArgsImageScratch(t *testing.T) {
	const uid = 2003
	const unit = unitPrefix + "0123456789abcdef"
	installed := []byte("[Service]\nTemporaryFileSystem=/run:ro\n" + zone.ImageScratchSetting(uid) + "\nMemoryMax=4G\n")
	without := []byte("[Service]\nTemporaryFileSystem=/run:ro\nMemoryMax=4G\n")
	save := []string{"podman", "image", "save", "--quiet", "--format", "oci-archive", "--uncompressed", "0123"}

	t.Run("a save in the scratch", func(t *testing.T) {
		scratchMachine(t, uid, fmt.Sprint(4096*scratchMiB), fmt.Sprint(256*scratchMiB), meminfoWith("8000000"))
		args, err := callArgs(uid, installed, unit, Run{Command: save, ImageScratch: true})
		if err != nil {
			t.Fatal(err)
		}
		inner := args[slices.Index(args, "systemd-run"):]
		for _, want := range []string{
			"--property=RuntimeDirectory=hive-image/" + unit,
			"--property=RuntimeDirectoryMode=0700",
			"--property=MemoryMax=1792M",
			"--property=MemorySwapMax=0",
			"--setenv=TMPDIR=/run/user/2003/hive-image/" + unit,
		} {
			if !slices.Contains(inner, want) {
				t.Errorf("the save's unit lacks %q: %q", want, inner)
			}
			if slices.Contains(args[:len(args)-len(inner)], want) {
				t.Errorf("the small unit has %q", want)
			}
		}
		if !slices.Equal(args[len(args)-len(save):], save) {
			t.Errorf("the command is not passed as it is: %q", args)
		}
		if slices.Contains(args, "--property="+zone.ImageScratchSetting(uid)) {
			t.Error("the small unit mounts the scratch")
		}
	})
	t.Run("no scratch in the zone's drop-in", func(t *testing.T) {
		scratchMachine(t, uid, "max", "0", meminfoWith("8000000"))
		_, err := callArgs(uid, without, unit, Run{Command: save, ImageScratch: true})
		if !errors.Is(err, errImageScratchUnavailable) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("the drop-in is checked before the memory", func(t *testing.T) {
		scratchMachine(t, uid, "", "", "")
		_, err := callArgs(uid, without, unit, Run{Command: save, ImageScratch: true})
		if !errors.Is(err, errImageScratchUnavailable) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("not enough memory", func(t *testing.T) {
		scratchMachine(t, uid, fmt.Sprint(2048*scratchMiB), fmt.Sprint(64*scratchMiB), meminfoWith("8000000"))
		_, err := callArgs(uid, installed, unit, Run{Command: save, ImageScratch: true})
		if !errors.Is(err, errImageScratchMemory) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("memory that cannot be read", func(t *testing.T) {
		scratchMachine(t, uid, "", "", "")
		_, err := callArgs(uid, installed, unit, Run{Command: save, ImageScratch: true})
		if !errors.Is(err, errImageScratchMemory) {
			t.Errorf("got %v", err)
		}
	})
	t.Run("not for anything but a save without a terminal", func(t *testing.T) {
		scratchMachine(t, uid, "max", "0", meminfoWith("8000000"))
		for name, run := range map[string]Run{
			"a terminal":     {Command: save, ImageScratch: true, Terminal: &Terminal{Rows: 24, Cols: 80}},
			"an image load":  {Command: []string{"podman", "image", "load"}, ImageScratch: true},
			"a shell":        {Command: []string{"sh", "-c", strings.Join(save, " ")}, ImageScratch: true},
			"systemctl":      {Command: []string{"systemctl", "--user", "status"}, ImageScratch: true},
			"nothing to run": {ImageScratch: true},
		} {
			_, err := callArgs(uid, installed, unit, run)
			if err == nil || errors.Is(err, errImageScratchUnavailable) || errors.Is(err, errImageScratchMemory) || errors.Is(err, ErrZoneStopped) {
				t.Errorf("%s: %v", name, err)
			}
		}
	})
	t.Run("ordinary calls are unaffected", func(t *testing.T) {
		// No memory to read: an ordinary call reads none.
		scratchMachine(t, uid, "", "", "")
		for _, dropIn := range [][]byte{installed, without} {
			for _, run := range []Run{
				{Command: save},
				{Command: []string{"podman", "ps"}, Silent: true},
				{Command: []string{"podman", "exec", "-it", "web", "sh"}, Terminal: &Terminal{Rows: 24, Cols: 80}},
				{Command: []string{"systemctl", "--user", "is-active", "x.service"}},
			} {
				got, err := callArgs(uid, dropIn, unit, run)
				if err != nil {
					t.Fatalf("%q: %v", run.Command, err)
				}
				want, err := inzone.Call{UID: uid, DropIn: without, Unit: unit, TTY: run.Terminal != nil, Silent: run.Silent}.Args(run.Command...)
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(got, want) {
					t.Errorf("%q:\ngot  %q\nwant %q", run.Command, got, want)
				}
			}
		}
		if _, err := callArgs(uid, []byte("[Unit]\n"), unit, Run{Command: save}); !errors.Is(err, ErrZoneStopped) {
			t.Errorf("a drop-in with no settings: %v", err)
		}
	})
}
