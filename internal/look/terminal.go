package look

import (
	"fmt"
	"io"
	"strings"
)

// Terminal opts a text renderer into the interactive layout. Plain writers
// (including buffers used by the service) always get the stable text format.
type Terminal struct {
	io.Writer
	Width int
	Color bool
}

func style(w io.Writer, code, text string) string {
	if t, ok := w.(Terminal); ok && t.Color && text != "" {
		return "\x1b[" + code + "m" + text + "\x1b[0m"
	}
	return text
}

// Heading emphasizes a heading without changing its text or indentation.
func Heading(w io.Writer, s string) string { return style(w, "1", s) }

// Command distinguishes a suggested command from its explanation.
func Command(w io.Writer, s string) string { return style(w, "36", s) }

func stateLabel(w io.Writer, state string) string {
	switch strings.ToUpper(state) {
	case "HEALTHY", "READY", "CREATED", "UPDATED", "VALID", "CURRENT", "OK", "APPLIED", "RESTORED", "SUCCEEDED":
		return style(w, "32", state)
	case "UNHEALTHY", "FAILED", "REFUSED", "ERROR", "TIMEOUT", "PARTIAL":
		return style(w, "31", state)
	case "HELD", "SKIPPED", "PENDING", "STARTING", "RESTARTING", "UNKNOWN", "STOPPED":
		return style(w, "33", state)
	}
	return Heading(w, state)
}

// Headline shows the outcome, target and its explanation in that order.
func Headline(w io.Writer, state, target, summary string) {
	fmt.Fprintf(w, "%s   %s   %s\n", stateLabel(w, state), target, summary)
}

// Fields aligns short labels and preserves the full value of each field.
func Fields(w io.Writer, fields [][2]string) {
	width := 0
	for _, f := range fields {
		width = max(width, len([]rune(f[0])))
	}
	for _, f := range fields {
		fmt.Fprintf(w, "  %s%s  %s\n", Heading(w, f[0]), strings.Repeat(" ", width-len([]rune(f[0]))), f[1])
	}
}

// Addition marks a complete added line, including its leading plus sign.
func Addition(w io.Writer, s string) string { return style(w, "32", s) }

func tableValue(w io.Writer, label, value string) string {
	switch label {
	case "STATE", "HEALTH", "RESULT":
		if value != "-" {
			if strings.HasPrefix(value, "rolled back") {
				return style(w, "33", value)
			}
			return stateLabel(w, value)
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
		n := len([]rune(label)) + 1 + len([]rune(value))
		if used > 0 && used+2+n > t.Width {
			b.WriteByte('\n')
			used = 0
		}
		b.WriteString("  " + Heading(t, label))
		if n+2 > t.Width {
			b.WriteString("\n  ")
			used = 2 + len([]rune(value))
		} else {
			b.WriteByte(' ')
			used += 2 + n
		}
		b.WriteString(tableValue(t, label, value))
	}
	_, err := fmt.Fprintln(t, b.String())
	return err
}
