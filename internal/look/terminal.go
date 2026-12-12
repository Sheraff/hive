package look

import (
	"fmt"
	"io"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Terminal opts a text renderer into the interactive layout. Plain writers
// (including buffers used by the service) always get the stable text format.
type Terminal struct {
	io.Writer
	Width int
	Color bool
}

const (
	bold    = "1"
	muted   = "2"
	bad     = "31"
	good    = "32"
	warning = "33"
	accent  = "36"
)

func style(w io.Writer, code, text string) string {
	if t, ok := w.(Terminal); ok && t.Color && code != "" && text != "" && !strings.Contains(text, "\x1b[") {
		return "\x1b[" + code + "m" + text + "\x1b[0m"
	}
	return text
}

// Callers may already have highlighted a value before passing it to Fields,
// Columns or Headline. Count the text, never the style sequences.
var rendition = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func textWidth(s string) int {
	if strings.Contains(s, "\x1b[") {
		s = rendition.ReplaceAllString(s, "")
	}
	return utf8.RuneCountInString(s)
}

func Bold(w io.Writer, s string) string     { return style(w, bold, s) }
func Muted(w io.Writer, s string) string    { return style(w, muted, s) }
func Good(w io.Writer, s string) string     { return style(w, good, s) }
func Warning(w io.Writer, s string) string  { return style(w, warning, s) }
func Bad(w io.Writer, s string) string      { return style(w, bad, s) }
func Heading(w io.Writer, s string) string  { return style(w, bold+";"+accent, s) }
func Command(w io.Writer, s string) string  { return style(w, accent, s) }
func Addition(w io.Writer, s string) string { return Good(w, s) }

// Warn adds a visible warning marker even on a color-free terminal.
func Warn(w io.Writer, text string) {
	if _, ok := w.(Terminal); ok {
		text = Warning(w, "! "+Prose(w, text, 2))
	}
	fmt.Fprintln(w, text)
}

// Section separates a group of related observations from the preceding one.
func Section(w io.Writer, title, hint string) {
	line := Heading(w, title)
	if hint != "" {
		gap := "   "
		if t, ok := w.(Terminal); ok && t.Width > 0 && textWidth(title)+len(gap)+textWidth(hint) > t.Width {
			gap = "\n  "
		}
		line += gap + Muted(w, hint)
	}
	fmt.Fprintln(w, "\n"+line)
}

// Treat Hive's inline examples as single words. Breaking before --dry-run
// or --release-digest can leave a different, executable command on a line.
// The prefix also allows a quote or style code immediately before "hive".
var inlineCommand = regexp.MustCompile(`^[^ ]*?(?:sudo )?hive (?:` +
	`(?:share|new) .+? --dry-run\b|` +
	`(?:release )?[a-z-]+(?: --(?:all|refresh|dry-run|help|live|(?:app|zone|share|require-new-volume|release-digest) [^ ]+))+` +
	`)`)

func proseWord(line string) (word, rest string, more bool) {
	n := len(inlineCommand.FindString(line))
	end, rest, more := strings.Cut(line[n:], " ")
	return line[:n+len(end)], rest, more
}

// Prose wraps explanatory text for a terminal, indenting continuation lines.
// The caller indents the first line. Keep paths, commands and raw data out.
func Prose(w io.Writer, s string, indent int) string {
	t, ok := w.(Terminal)
	if !ok {
		return s
	}
	width := t.Width - indent
	if !strings.Contains(s, "\n") && (width <= 0 || textWidth(s) <= width) {
		return s
	}
	var out strings.Builder
	next := "\n" + strings.Repeat(" ", indent)
	for i, line := range strings.Split(s, "\n") {
		if i > 0 {
			out.WriteString(next)
		}
		used := 0
		for j := 0; ; j++ {
			word, rest, more := proseWord(line)
			n := textWidth(word)
			if j > 0 {
				if width > 0 && used+1+n > width && n > 0 {
					out.WriteString(next)
					used = 0
				} else {
					out.WriteByte(' ')
					used++
				}
			}
			out.WriteString(word)
			used += n
			if !more {
				break
			}
			line = rest
		}
	}
	return out.String()
}

// A running service by itself says nothing about container health.
func stateColor(state string) string {
	switch strings.ToUpper(state) {
	case "HEALTHY", "READY", "CREATED", "UPDATED", "VALID", "CURRENT", "OK", "APPLIED", "RESTORED", "SUCCEEDED",
		"RESTARTED", "RESUMED", "RETIRED", "RECOVERED", "REVERTED", "VERIFIED", "COMPLETED", "UNCHANGED", "PASSED":
		return good
	case "UNHEALTHY", "FAIL", "FAILED", "REFUSED", "ERROR", "TIMEOUT", "PARTIAL", "REJECTED":
		return bad
	case "HELD", "SKIPPED", "PENDING", "STARTING", "RESTARTING", "UNKNOWN", "STOPPED", "STOPPING", "MISSING", "IN PROGRESS", "UNVERIFIED", "ROLLED BACK":
		return warning
	case "PREVIEW", "HISTORY", "APPLYING", "CHECKING":
		return accent
	}
	return ""
}

// State highlights a status label, preserving its original spelling.
func State(w io.Writer, state string) string {
	if code := stateColor(state); code != "" {
		return style(w, code, state)
	}
	return Bold(w, state)
}

// Headline shows the outcome, target and its explanation in that order.
func Headline(w io.Writer, state, target, summary string) {
	HeadlineAs(w, state, target, summary, state)
}

// HeadlineAs colors the headline according to the observation behind it.
// For example, RUNNING can describe a container with an unhealthy probe.
func HeadlineAs(w io.Writer, state, target, summary, meaning string) {
	if t, ok := w.(Terminal); ok {
		t.headline(state, target, summary, stateColor(meaning))
		return
	}
	fmt.Fprintf(w, "%s   %s   %s\n", state, target, summary)
}

func (t Terminal) headline(state, target, message, color string) {
	emphasis := bold
	if color != "" {
		emphasis += ";" + color
	}
	parts := []part{{"", state, emphasis}, {"", target, bold}}
	if t.Width > 0 && textWidth(state)+textWidth(target)+textWidth(message)+6 > t.Width {
		t.line("", 0, parts)
		fmt.Fprintln(t, "  "+style(t, color, Prose(t, message, 2)))
		return
	}
	t.line("", 0, append(parts, part{"", message, color}))
}

// Fields aligns short labels and preserves the full value of each field.
func Fields(w io.Writer, fields [][2]string) {
	width := 0
	for _, f := range fields {
		width = max(width, textWidth(f[0]))
	}
	for _, f := range fields {
		if t, ok := w.(Terminal); ok {
			t.line(f[0], width, []part{{value: f[1]}})
		} else {
			fmt.Fprintf(w, "  %s%s  %s\n", f[0], strings.Repeat(" ", width-textWidth(f[0])), f[1])
		}
	}
}

// A field can have several parts (e.g. a container ID, status and start
// time). Keep these separate until we know the terminal width. A value
// such as a path or a digest stays intact even if it contains spaces.
type part struct {
	label, value, color string
}

// Measure before styling. Wrap between facts, and give long values their
// own line when they won't fit beside the label.
func (t Terminal) line(label string, width int, parts []part) {
	// Flush a complete line at once, including on streamed requests.
	var line strings.Builder
	width = max(width, textWidth(label))
	indent := 0
	if width > 0 {
		indent = width + 4
	}
	used := 0
	if label != "" {
		line.WriteString("  " + Muted(t, label))
		used = textWidth(label) + 2
	}
	for i, p := range parts {
		first, _, _ := strings.Cut(p.value, "\n")
		n := textWidth(p.label) + textWidth(first)
		if p.label != "" {
			n++
		}
		start := indent
		if i > 0 {
			start = used + 3
		}
		if t.Width > 0 && start+n > t.Width {
			if used > 0 {
				line.WriteByte('\n')
				used = 0
			}
			start = indent
			if start+n > t.Width {
				start = min(start, 4)
				if n <= t.Width && start+n > t.Width {
					start = 0
				}
			}
		}
		line.WriteString(strings.Repeat(" ", start-used))
		if p.label != "" {
			line.WriteString(Muted(t, p.label))
			if t.Width > 0 && start+n > t.Width {
				// Even a label and its value alone may not fit together.
				n = textWidth(first)
				start = min(start, max(0, t.Width-n))
				line.WriteString("\n" + strings.Repeat(" ", start))
			} else {
				line.WriteByte(' ')
			}
		}
		line.WriteString(style(t, p.color, p.value))
		used = start + n
	}
	fmt.Fprintln(t, line.String())
}

func tableValue(w io.Writer, label, value string) string {
	if value == "-" {
		return Muted(w, value)
	}
	switch label {
	case "STATE", "HEALTH", "RESULT":
		if strings.HasPrefix(value, "rolled back") {
			return Warning(w, value)
		}
		return State(w, value)
	case "APP", "ZONE":
		return Bold(w, value)
	case "LOCAL TIME":
		return Muted(w, value)
	case "PORT":
		if strings.Contains(value, "open:") {
			return Warning(w, value)
		}
	case "HOSTNAME":
		if value == "?" {
			return Warning(w, value)
		}
	}
	return value
}

// Keep each label beside its value where possible. Do not truncate or
// break a long identifier to make it fit a particularly narrow window.
func (t Terminal) details(labels, values []string) error {
	var b strings.Builder
	used := 0
	for i, value := range values {
		label := labels[i]
		n := textWidth(label) + 1 + textWidth(value)
		if used > 0 && used+2+n > t.Width {
			b.WriteByte('\n')
			used = 0
		}
		b.WriteString("  " + Muted(t, label))
		if n+2 > t.Width {
			b.WriteByte('\n')
			used = textWidth(value)
			if used+2 <= t.Width {
				b.WriteString("  ")
				used += 2
			}
		} else {
			b.WriteByte(' ')
			used += 2 + n
		}
		b.WriteString(tableValue(t, label, value))
	}
	_, err := fmt.Fprintln(t, b.String())
	return err
}
