package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/testkit"
	"golang.org/x/sys/unix"
)

func TestSessionHints(t *testing.T) {
	for name, plain := range map[string]bool{
		"TERM=": true, "TERM=dumb": true, "CODEX_CI=1": true, "CODEX_THREAD_ID=123": true,
		"GEMINI_CLI=1": true, "CLAUDECODE=1": true, "CI=TRUE": true, "GITHUB_ACTIONS=true": true,
		"CI=false": false, "CODEX_CI=0": false, "NO_COLOR=1": false, "T3CODE_THREAD_ID=123": false,
		"CLAUDE_AGENT_SDK_VERSION=1.2": false, "GEMINI_CLI_VERSION=1": false,
	} {
		key, value, _ := strings.Cut(name, "=")
		env := map[string]string{"TERM": "xterm"}
		env[key] = value
		if plainSession(func(k string) string { return env[k] }) != plain {
			t.Errorf("%s: expected plain=%v", name, plain)
		}
	}
}

func TestPlainFlag(t *testing.T) {
	for _, args := range [][]string{{}, {"--help"}, {"version", "--json"}, {"release", "--help"}, {"status", "--help", "--json"}} {
		want, diag, code := runEnv(t, Env{}, args...)
		got, d, c := runEnv(t, Env{}, append([]string{"--plain"}, args...)...)
		if c != code || d != diag || got != want {
			t.Errorf("--plain %v: %d %q %q", args, c, got, d)
		}
	}
	for _, cmd := range []string{"shell --app web -- echo --plain --json", "shell --app web echo --plain --json"} {
		o, err := parse(strings.Fields(cmd))
		if err != nil || o.plain || o.json || !slices.Equal(o.args, []string{"shell", "echo", "--plain", "--json"}) {
			t.Fatalf("%s: %v %v", cmd, o, err)
		}
	}
	for _, cmd := range []string{"--plain --plain", "--plain=1"} {
		if _, _, code := runEnv(t, Env{}, strings.Fields(cmd)...); code != exitUsage {
			t.Fatalf("%s: expected usage error, got %d", cmd, code)
		}
	}
}

// Use a real terminal and pipe. A buffer would miss both terminal detection
// and regressions where watch decides to clear the screen on its own.
func testOutput(t *testing.T, width uint16) (*os.File, func() string) {
	t.Helper()
	var in, out *os.File
	var err error
	if width == 0 {
		in, out, err = os.Pipe()
	} else {
		in, err = os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
		if err != nil {
			t.Fatal(err)
		}
		fd := int(in.Fd())
		if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
			t.Fatal(err)
		}
		n, err := unix.IoctlGetUint32(fd, unix.TIOCGPTN)
		if err != nil {
			t.Fatal(err)
		}
		if err := unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: 24, Col: width}); err != nil {
			t.Fatal(err)
		}
		out, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
		if err != nil {
			t.Fatal(err)
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { out.Close(); in.Close() })
	return out, func() string {
		out.Close()
		data, err := io.ReadAll(in)
		if err != nil && !(width > 0 && errors.Is(err, unix.EIO)) {
			t.Fatal(err)
		}
		return strings.ReplaceAll(string(data), "\r\n", "\n")
	}
}

func TestStatusTerminal(t *testing.T) {
	const clear = "\x1b[H\x1b[2J"
	const sample = `{` + statusHeader + `,"zones":[{"name":"apps","state":"running","apps":[{"name":"web","unit":"web.service","zone":"apps","state":"failed","systemd":{"active":"failed"},"cpuPercent":1.3,"memoryBytes":8388608}]}]}`
	read := func(width uint16, hint, flags string) string {
		t.Helper()
		watch := strings.Contains(flags, "--watch")
		body := sample
		if strings.Contains(flags, "--app") {
			body = statusWeb
		}
		if watch {
			body += "\n" + body + "\n"
		}
		env := statusReply(t, 200, body)
		var diag bytes.Buffer
		writer, text := testOutput(t, width)
		env.Stdout, env.Stderr = writer, &diag
		hints := map[string]string{"TERM": "xterm-256color"}
		if key, val, ok := strings.Cut(hint, "="); ok {
			hints[key] = val
		}
		env.Getenv = func(key string) string { return hints[key] }
		code := Run(strings.Fields("status "+flags), env)
		result := text()
		// The fixture closes the watch after both valid samples. As with
		// any unexpected disconnect the final exit must be nonzero.
		if watch && code != exitRefused || !watch && code != exitDone {
			t.Fatal(code, result, diag.String())
		}
		return result
	}
	pipe := read(0, "", "--watch")
	if strings.Contains(pipe, "\x1b") || strings.Count(pipe, "ZONE") != 2 || strings.Count(pipe, "8.0 MiB") != 2 {
		t.Fatal(pipe)
	}
	for _, hint := range []string{"TERM=dumb", "CODEX_CI=1", "CLAUDECODE=1", "GEMINI_CLI=1", "CI=true"} {
		if got := read(42, hint, "--watch"); got != pipe {
			t.Errorf("%s: %q, want %q", hint, got, pipe)
		}
	}
	if got := read(42, "", "--watch --plain"); got != pipe {
		t.Fatalf("plain watch: %q", got)
	}
	styled := read(42, "", "--watch")
	if strings.Count(styled, clear) != 2 || !strings.Contains(styled, "\x1b[31mfailed") {
		t.Fatalf("interactive watch: %q", styled)
	}
	nocolor := read(42, "NO_COLOR=0", "--watch")
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	if nocolor != sgr.ReplaceAllString(styled, "") || strings.Count(nocolor, "failed") != 2 || strings.Contains(strings.ReplaceAll(nocolor, clear, ""), "\x1b") {
		t.Fatalf("no color: %q", nocolor)
	}
	const details = "  Live app details  hive status --app APP\n"
	if got := read(150, "NO_COLOR=1", ""); strings.Contains(got, "\x1b") || got != read(0, "", "")+details {
		t.Fatalf("wide terminal: %q", got)
	}
	compact := strings.Join(strings.Fields(read(42, "NO_COLOR=1", "")), " ")
	testkit.Wants(t, "compact status", compact, "Live app details hive status --app APP", "Configured ports and routes hive list")
	if got := read(42, "", ""); strings.Contains(got, clear) || !strings.Contains(got, "\x1b[31mfailed") {
		t.Fatalf("single frame: %q", got)
	}

	const app = "--app web"
	plain := read(0, "", app)
	if strings.Contains(plain, "\x1b") || plain != read(42, "", app+" --plain") || plain != read(42, "CODEX_THREAD_ID=test", app) {
		t.Fatalf("plain app status: %q", plain)
	}
	styled, nocolor = read(42, "", app), read(42, "NO_COLOR=1", app)
	if !strings.Contains(styled, "31mFAILED") || strings.Contains(nocolor, "\x1b") ||
		!strings.Contains(nocolor, "Next steps") || strings.Contains(nocolor, "Live app details") || nocolor == plain {
		t.Fatalf("interactive app status: %q, %q", styled, nocolor)
	}
	if got := read(42, "", app+" --watch"); strings.Count(got, clear+styled) != 2 {
		t.Fatalf("app watch: %q", got)
	}
	for _, flags := range []string{"--json", app + " --json"} {
		if got := read(42, "", flags); !json.Valid([]byte(got)) || got != read(0, "", flags) {
			t.Fatalf("%s: %q", flags, got)
		}
	}
}

func TestStreamsKeepFileDescriptors(t *testing.T) {
	f, _ := testOutput(t, 80)
	for _, verb := range []string{"shell", "logs", "probe", "serve", "select-release"} {
		env := Env{Stdout: f, Stderr: f, Getenv: func(key string) string {
			if key == "TERM" {
				return "xterm"
			}
			return ""
		}}
		env.presentation(options{}, verb)
		if env.Stdout != f || env.Stderr != f {
			t.Errorf("%s must receive the original descriptors", verb)
		}
	}
}

func runTerminal(t *testing.T, width uint16, hint string, args ...string) (string, string, int) {
	t.Helper()
	return runTerminalEnv(t, Env{}, width, hint, args...)
}

func runTerminalEnv(t *testing.T, env Env, width uint16, hint string, args ...string) (string, string, int) {
	t.Helper()
	out, readOut := testOutput(t, width)
	diag, readDiag := testOutput(t, width)
	env.Stdout, env.Stderr = out, diag
	env.Getenv = func(key string) string {
		switch key {
		case "TERM":
			return "xterm"
		case hint:
			return "1"
		}
		return ""
	}
	code := Run(args, env)
	return readOut(), readDiag(), code
}

func TestHelpTerminal(t *testing.T) {
	style := look.Terminal{Color: true}
	for _, tc := range []struct{ args, heading, command string }{
		{"", "Inspect", "hive status"},
		{"", "Inspect", "hive status --app APP"},
		{"list --help", "hive list", "hive status --app APP"},
		{"status --help", "hive status", "hive status --app APP"},
		{"--help", "Configure", "new"},
		{"help rollout", "Require fresh storage", "hive apply --app APP --require-new-volume NAME --dry-run"},
		{"help release", "Control automatic updates", "hold"},
		{"release update --help", "One zone or the whole host", "hive release status --app APP"},
		{"setup --help", "sudo hive setup", "sudo ./hive setup --owner USER --config DIR"},
		{"new --help", "hive new --app APP", "--host HOST --health /ready --volume /data --dry-run"},
	} {
		args := strings.Fields(tc.args)
		out, diag, code := runTerminal(t, 80, "", args...)
		if code != 0 || diag != "" || !strings.Contains(out, "1;36m"+tc.heading) || !strings.Contains(out, look.Command(style, tc.command)) {
			t.Errorf("%s: %d %q %q", tc.args, code, out, diag)
		}
	}
	plain, _, _ := runTerminal(t, 42, "", "--plain")
	agent, _, _ := runTerminal(t, 42, "CODEX_THREAD_ID")
	narrow, _, _ := runTerminal(t, 42, "NO_COLOR")
	if plain != helpStart || agent != plain || strings.Contains(narrow, "\x1b") || !strings.Contains(narrow, "hive release update --app APP --dry-run\n    Check") {
		t.Fatal(plain, agent, narrow)
	}
	status, _, _ := runTerminal(t, 44, "NO_COLOR", "help", "status")
	if strings.Join(strings.Fields(status), " ") != strings.Join(strings.Fields(helpStatus), " ") {
		t.Fatal(status)
	}
	for line := range strings.SplitSeq(status, "\n") {
		if len(line) > 44 {
			t.Errorf("status help overflow: %q", line)
		}
	}
}

func TestUsageTerminal(t *testing.T) {
	for _, args := range [][]string{{"apply", "--missing"}, {"apply"}, {"apply", "--app", "bad.name"}} {
		out, diag, code := runTerminal(t, 60, "", args...)
		if code != exitUsage || out != "" || !strings.Contains(diag, "31m") || !strings.Contains(diag, "Next steps") || !strings.Contains(diag, "hive apply --help") {
			t.Fatal(code, out, diag)
		}
		_, narrow, _ := runTerminal(t, 44, "NO_COLOR", args...)
		for line := range strings.SplitSeq(narrow, "\n") {
			if len(line) > 44 {
				t.Errorf("usage overflow: %q", line)
			}
		}
		_, plain, _ := runTerminal(t, 0, "", args...)
		_, late, _ := runTerminal(t, 60, "", append(args, "--plain")...)
		if plain != late || strings.Contains(late, "\x1b") {
			t.Fatal(plain, late)
		}
		out, diag, code = runTerminal(t, 60, "", append(args, "--json")...)
		if code != exitUsage || diag != "" || !json.Valid([]byte(out)) || strings.Contains(out, "\\u001b") {
			t.Fatal(code, out, diag)
		}
	}
}

func TestListTerminal(t *testing.T) {
	image := "registry.example/reader@sha256:" + strings.Repeat("a", 64)
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                           "import sites/*.caddy\nhttp://, https:// {\n respond 403\n}\n",
		"zones/books/reader/reader.container": "[Container]\nImage=" + image + "\n",
	})
	env := listEnv(t, converged(t))
	env.SettingsPath = settingsFor(t, dir)
	read := func(width uint16, args ...string) string {
		t.Helper()
		out, diag, code := runTerminalEnv(t, env, width, "NO_COLOR", append([]string{"list"}, args...)...)
		if code != 0 || diag != "" {
			t.Fatal(code, out, diag)
		}
		return out
	}
	// A zone with one app is still an overview. Selecting that app
	// expands its row and lets the live command name the app directly.
	compact := read(80, "--zone", "books")
	testkit.Wants(t, "compact list", compact, "Live app details  hive status --app APP", "Full row values   hive list --app APP")
	if strings.Contains(compact, image) {
		t.Fatal(compact)
	}
	plain := read(0)
	if got := read(160); got != plain+"  Live app details  hive status --app APP\n" {
		t.Fatal(got)
	}
	single := read(80, "--app", "reader")
	testkit.Wants(t, "single app", single, image, "Live app details  hive status --app reader")
	if strings.Contains(single, "hive list --app") || !strings.Contains(plain, image) ||
		strings.Contains(plain, "hive status") || read(80, "--plain") != plain {
		t.Fatal(single, plain)
	}
	if got := read(80, "--json"); !json.Valid([]byte(got)) || !strings.Contains(got, image) || strings.Contains(got, "hive status") {
		t.Fatal(got)
	}
	// A draft can refer to an entirely different host.
	for _, flags := range []string{"--config", "--offline --config"} {
		args := append(strings.Fields(flags), dir)
		out := read(80, append(args, "--zone", "books")...)
		if strings.Contains(out, image) || strings.Contains(out, "hive status") || !strings.Contains(out, "hive list --app APP "+flags+" "+draftArgument(dir)) {
			t.Fatal(out)
		}
		for _, full := range []string{read(80, append(args, "--app", "reader")...), read(160, args...), read(80, append(args, "--plain")...), read(0, args...)} {
			if !strings.Contains(full, image) || strings.Contains(full, "hive list --app") || strings.Contains(full, "hive status") {
				t.Fatal(full)
			}
		}
	}
	env.SettingsPath = settingsFor(t, testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/.gitkeep": ""}))
	if out := read(80); strings.Contains(out, "hive status") {
		t.Fatal(out)
	}
}

func TestDraftTerminal(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                    "import sites/*.caddy\n",
		"zones/apps/web/web.container": "[Container]\nUser=1000:1000\nEnvironment=TOKEN=existing-value\nPublishPort=0.0.0.0:20000:9090\n",
	})
	base := []string{"--offline", "--config", dir}
	for line, want := range map[string][]string{
		"validate": {"32mVALID", "Notes", "33m! Offline draft", "Next steps", "hive validate --config " + draftArgument(dir)},
		"ports":    {"provisional ID 2000", "33m0.0.0.0:20000 -> 9090", "open to the network", "next free", "20001"},
		"share --app web /home/ada/Books --at /books --dry-run":                          {"36mPREVIEW", "Files", "32m+books = /home/ada/Books", "33m! The whole zone", "36mhive apply --share web/books --dry-run"},
		"new --app book --zone apps --image example.org/book:main --port 8080 --dry-run": {"36mPREVIEW", "Files", "2m@@", "32m+Image=example.org/book:main"},
	} {
		out, diag, code := runTerminal(t, 60, "", append(base, strings.Fields(line)...)...)
		if code != 0 || strings.Contains(out+diag, "existing-value") {
			t.Fatalf("%s: %d %q %q", line, code, out, diag)
		}
		testkit.Wants(t, line, out, want...)
	}
	out, diag, code := runTerminal(t, 60, "", append(base, "ports", "--zone", "apps", "--next")...)
	if code != 0 || out != "20001\n" || diag != offlinePorts+"\n" {
		t.Fatal(code, out, diag)
	}
}

func TestServiceTerminal(t *testing.T) {
	_, diag, code := runTerminal(t, 60, "", "status")
	if code != exitRefused || !strings.Contains(diag, "31mREFUSED") || !strings.Contains(diag, "36msudo hive setup --owner USER --config DIR") {
		t.Fatal(code, diag)
	}
	for _, line := range []string{"shell --app web", "logs --app web", "release update --app web --signal"} {
		_, diag, code := runTerminal(t, 60, "", strings.Fields(line)...)
		if code != exitRefused || strings.Contains(diag, "\x1b") {
			t.Fatal(code, diag)
		}
	}
	var output bytes.Buffer
	env := Env{Root: true, SettingsPath: t.TempDir() + "/missing", ResolvConf: resolvConf(t, "nameserver 192.0.2.1\n"),
		Stdout: look.Terminal{Writer: &output, Width: 56, Color: true}, Stderr: &output,
		Install: func(s execute.Setup, say func(string)) error {
			say("installation progress")
			return nil
		},
	}
	if code := Run([]string{"setup", "--owner", "ada", "--config", "/srv/hive"}, env); code != exitDone {
		t.Fatal(code, output.String())
	}
	testkit.Wants(t, "setup", output.String(), "36mHive setup", "192.0.2.1", "Default memory", "installation progress",
		`sudo hive setup --dns "ADDRESSES" --change`, "sudo hive setup --memory AMOUNT --change", "36mhive apply --all --dry-run")
}
