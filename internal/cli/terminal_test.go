package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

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
		if watch {
			body += "\n" + sample + "\n"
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
	if strings.Count(nocolor, clear) != 2 || strings.Contains(strings.ReplaceAll(nocolor, clear, ""), "\x1b") || !strings.Contains(nocolor, "MEMORY 8.0 MiB") {
		t.Fatalf("no color: %q", nocolor)
	}
	if got := read(150, "NO_COLOR=1", ""); strings.Contains(got, "\x1b") || got != read(0, "", "") {
		t.Fatalf("wide terminal: %q", got)
	}
	if got := read(42, "", ""); strings.Contains(got, clear) || !strings.Contains(got, "\x1b[31mfailed") {
		t.Fatalf("single frame: %q", got)
	}
	if got := read(42, "", "--json"); !json.Valid([]byte(got)) || got != read(0, "", "--json") {
		t.Fatalf("JSON: %q", got)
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
