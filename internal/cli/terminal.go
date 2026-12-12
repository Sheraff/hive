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

// Help is authored as blocks separated by blank lines. The first is a
// title or synopsis. A flush-left heading introduces an indented block.
// Plain and JSON callers keep the original page verbatim.
func printHelp(w io.Writer, page string) {
	t, ok := w.(look.Terminal)
	if !ok {
		fmt.Fprint(w, page)
		return
	}
	for i, block := range strings.Split(strings.TrimSuffix(page, "\n"), "\n\n") {
		if i > 0 {
			fmt.Fprintln(t)
		}
		lines := strings.Split(block, "\n")
		if i == 0 && helpCommand(block) {
			// A synopsis is a usage pattern. Actual examples below stay copyable.
			for _, line := range lines {
				fmt.Fprintln(t, look.Heading(t, look.Prose(t, line, 0)))
			}
			continue
		}
		title := len(lines) > 1 && !strings.HasPrefix(lines[0], " ") && !strings.HasSuffix(lines[0], ".") && strings.HasPrefix(lines[1], " ")
		if i == 0 || title {
			fmt.Fprintln(t, look.Heading(t, look.Prose(t, lines[0], 0)))
			lines = lines[1:]
		}
		helpBody(t, lines)
	}
}

func helpCommand(text string) bool {
	return strings.HasPrefix(text, "hive ") || strings.HasPrefix(text, "sudo ")
}

// Keep examples and config snippets intact. Flow prose with the same
// indentation together when the authored lines don't fit the window.
func helpBody(t look.Terminal, lines []string) {
	if len(lines) == 0 {
		return
	}
	base := len(lines[0]) - len(strings.TrimLeft(lines[0], " "))
	narrow := false
	for _, line := range lines {
		narrow = narrow || t.Width > 0 && len(line) > t.Width
	}
	paragraph := func(text string, indent int) string {
		for narrow && len(lines) > 0 {
			next := strings.TrimLeft(lines[0], " ")
			if len(lines[0])-len(next) != indent || helpCommand(next) || strings.Contains(next, "  ") {
				break
			}
			text += " " + next
			lines = lines[1:]
		}
		return text
	}
	for len(lines) > 0 {
		line := lines[0]
		lines = lines[1:]
		text := strings.TrimLeft(line, " ")
		indent := len(line) - len(text)
		prefix := line[:indent]
		// Two or more spaces separate a command, option or term from its description.
		label, rest, columns := strings.Cut(text, "  ")
		switch {
		case indent > 0 && columns:
			description := strings.TrimLeft(rest, " ")
			start := len(line) - len(description)
			description = paragraph(description, start)
			gap := line[indent+len(label) : start]
			if narrow && start*2 > t.Width {
				start = indent + 2
				gap = "\n" + strings.Repeat(" ", start)
			}
			fmt.Fprintln(t, prefix+look.Command(t, label)+gap+look.Muted(t, look.Prose(t, description, start)))
		case indent > 0 && helpCommand(text), indent > 2 && strings.HasPrefix(text, "--"):
			fmt.Fprintln(t, prefix+look.Command(t, text))
		case indent >= 4 && indent != base+2:
			// A two-space step under an example is prose. Other deep
			// indentation belongs to the literal configuration.
			fmt.Fprintln(t, line)
		default:
			fmt.Fprintln(t, prefix+look.Prose(t, paragraph(text, indent), indent))
		}
	}
}
