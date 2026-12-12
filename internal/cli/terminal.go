package cli

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/Sheraff/hive/internal/client"
	"github.com/Sheraff/hive/internal/look"
)

// An agent can run inside a real PTY. Use session markers, not package
// versions or authentication variables a developer might also inherit.
func plainSession(getenv func(string) string) bool {
	if getenv == nil || getenv("TERM") == "" || strings.EqualFold(getenv("TERM"), "dumb") || getenv("CODEX_THREAD_ID") != "" {
		return true
	}
	for _, key := range []string{"CODEX_CI", "GEMINI_CLI", "CLAUDECODE", "CI", "GITHUB_ACTIONS", "GITLAB_CI", "BUILDKITE", "TF_BUILD", "CIRCLECI"} {
		value := getenv(key)
		if value == "1" || strings.EqualFold(value, "true") {
			return true
		}
	}
	return false
}

// Only wrap text output that Hive renders. In particular client.Shell
// must see the actual terminal descriptors to negotiate a PTY.
func (env *Env) presentation(o options, verb string) {
	if o.plain || o.json || o.signal || o.next || plainSession(env.Getenv) {
		return
	}
	switch verb {
	case "shell", "logs", "probe", "select-release", "serve":
		if !o.help {
			return
		}
	}
	wrap := func(w io.Writer) io.Writer {
		if f, ok := w.(*os.File); ok && client.IsTerminal(f) {
			return look.Terminal{Writer: w, Width: terminalWidth(f), Color: env.Getenv("NO_COLOR") == ""}
		}
		return w
	}
	env.Stdout = wrap(env.Stdout)
	env.Stderr = wrap(env.Stderr)
}

func terminalWidth(f *os.File) int {
	width := client.TerminalWidth(f)
	if width <= 0 {
		return 80
	}
	return width
}

// Decorate only the index headings, synopsis and example commands in
// Hive's own help. The same text is used verbatim for plain and JSON help.
func printHelp(w io.Writer, page string) {
	if t, ok := w.(look.Terminal); !ok || !t.Color {
		fmt.Fprint(w, page)
		return
	}
	for i, line := range strings.Split(strings.TrimSuffix(page, "\n"), "\n") {
		switch {
		case i == 0, line == "Inspect", line == "Prepare a change", line == "Configure", line == "Operate", line == "Administer":
			line = look.Heading(w, line)
		case strings.HasPrefix(line, "  hive "), strings.HasPrefix(line, "  sudo hive "):
			command, rest, found := strings.Cut(line[2:], "  ")
			line = "  " + look.Command(w, command)
			if found {
				line += "  " + rest
			}
		}
		fmt.Fprintln(w, line)
	}
}
