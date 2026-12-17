package cli

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestCommandHelpAliases(t *testing.T) {
	for name, cmd := range commands {
		if !strings.HasPrefix(strings.TrimPrefix(cmd.help, "sudo "), "hive "+name) {
			t.Errorf("%s needs its own synopsis", name)
		}
		for _, line := range []string{name + " --help", "help " + name} {
			out, stderr, code := runEnv(t, Env{}, strings.Fields(line)...)
			if code != exitDone || stderr != "" || out != cmd.help {
				t.Errorf("hive %s returned %d, %q, %q", line, code, out, stderr)
			}
		}
	}
}

func TestUpdateHelpNamesAutomaticFallback(t *testing.T) {
	out, diag, code := runEnv(t, Env{}, "release", "update", "--help")
	page := strings.Join(strings.Fields(out), " ")
	if code != exitDone || diag != "" || !strings.Contains(page, "confirmed startup failure") ||
		!strings.Contains(page, "restore the last verified image") || strings.Contains(page, "restore the previous image") {
		t.Fatal(code, out, diag)
	}
}

// Exercise the examples in the actual pages, including guides. Run with
// no service, owner settings, installed host or privileges. A missing app
// or service is expected here. A usage error means the example is broken.
func TestHelpExamples(t *testing.T) {
	dir := t.TempDir()
	env := Env{SettingsPath: filepath.Join(dir, "absent")}
	pages := map[string]string{"start": helpStart, "index": helpMain, "offline": helpOffline}
	for name, c := range commands {
		pages[name] = c.help
	}
	for name, guide := range guides {
		pages[name] = guide
	}

	replace := strings.NewReplacer(
		"APP", "app", "ZONE", "zone", "NAME", "data", "SOURCE", "/home/owner/library",
		"HOST", "app.example.org", "IMAGE", "registry.example/app:main",
		"DIGEST", "sha256:"+strings.Repeat("a", 64), "SHA", strings.Repeat("b", 40), "HEX", strings.Repeat("c", 64),
		"DIR", dir, "COMMAND", "status", "USER", "owner", "AMOUNT", "4G",
		`"ADDRESSES"`, "192.0.2.53",
	)
	for page, body := range pages {
		for line := range strings.SplitSeq(body, "\n") {
			if len(line) > 79 || strings.TrimRight(line, " \t") != line {
				t.Errorf("%s: check terminal width or trailing space in %q", page, line)
			}
		}
		// An indented command can have a description in a second column.
		// Join wrapped examples before separating those columns.
		body = strings.ReplaceAll(body, " \\\n      ", " ")
		for line := range strings.SplitSeq(body, "\n") {
			if !strings.HasPrefix(line, "  ") {
				continue
			}
			command := strings.TrimPrefix(strings.TrimSpace(line), "sudo ")
			example, ok := strings.CutPrefix(strings.TrimPrefix(command, "./"), "hive ")
			if !ok {
				continue
			}
			example, _, _ = strings.Cut(example, "  ")
			args := strings.Fields(replace.Replace(example))
			if _, diag, code := runEnv(t, env, args...); code == exitUsage {
				t.Errorf("%s: invalid example %q: %s", page, example, diag)
			}
		}
	}
}
