package look

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"
)

// Limit journalctl --output-fields to the information we display. A full
// entry also carries the command line of the process that wrote it.
const (
	outputFields      = "MESSAGE,PRIORITY,CONTAINER_ID"
	JournalFields     = outputFields + ",SYSLOG_IDENTIFIER"
	ZoneJournalFields = outputFields + ",CONTAINER_NAME"
)

// LogLine is one entry of the journal.
type LogLine struct {
	Time int64  `json:"time"` // microseconds since 1970
	Text string `json:"text"`
	// Only zone logs request CONTAINER_NAME to distinguish apps.
	App string `json:"-"`
	// Err says that the app wrote the line to its error output.
	Err bool `json:"err,omitempty"`
	// Container is the short ID of the container that wrote it; empty for
	// a line that systemd or Podman wrote about the unit.
	Container string `json:"container,omitempty"`
	// By is who wrote a line that is not the app's: "systemd", "podman".
	By string `json:"by,omitempty"`
}

// ParseLogLine reads one line of "journalctl -o json".
func ParseLogLine(line string) (LogLine, error) {
	var raw struct {
		Message   json.RawMessage `json:"MESSAGE"`
		Priority  string          `json:"PRIORITY"`
		App       string          `json:"CONTAINER_NAME"`
		Container string          `json:"CONTAINER_ID"`
		By        string          `json:"SYSLOG_IDENTIFIER"`
		Time      string          `json:"__REALTIME_TIMESTAMP"`
	}
	if err := json.Unmarshal([]byte(line), &raw); err != nil {
		return LogLine{}, fmt.Errorf("an entry of the journal cannot be read: %w", err)
	}
	out := LogLine{App: raw.App, Container: raw.Container}
	out.Time, _ = strconv.ParseInt(raw.Time, 10, 64)
	// The journal gives a message as text, or as a list of bytes when it
	// is not valid UTF-8.
	var text string
	var bytes []byte
	switch {
	case json.Unmarshal(raw.Message, &text) == nil:
	case json.Unmarshal(raw.Message, &bytesOf{&bytes}) == nil:
		text = strings.ToValidUTF8(string(bytes), "�")
	}
	out.Text = strings.TrimRight(text, "\n")
	if out.Container == "" {
		out.By = raw.By
	} else {
		// Podman gives what a container writes to its error output the
		// priority 3, and everything else 6.
		out.Err = raw.Priority == "3"
	}
	return out, nil
}

// bytesOf reads a JSON list of numbers into bytes.
type bytesOf struct{ to *[]byte }

func (b *bytesOf) UnmarshalJSON(data []byte) error {
	var numbers []int
	if err := json.Unmarshal(data, &numbers); err != nil {
		return err
	}
	for _, n := range numbers {
		*b.to = append(*b.to, byte(n))
	}
	return nil
}

// Format is the line as "hive logs" prints it: the time on this machine,
// then the text. A text of several lines keeps them, each after the first
// moved in under the text.
func (l LogLine) Format(where *time.Location) string {
	return l.format(nil, where)
}

func (l LogLine) format(w io.Writer, where *time.Location) string {
	when := time.UnixMicro(l.Time).In(where).Format("2006-01-02 15:04:05")
	label, text := "", l.Text
	if l.App != "" {
		label = "[" + l.App + "] "
	} else if l.By != "" {
		text = "[" + l.By + "] " + text
	}
	return Muted(w, when) + " " + label + strings.ReplaceAll(text, "\n", "\n                    "+label)
}

// LostReady reports whether the end of a unit's journal shows Podman's
// "ready" message getting lost, for an app whose file has Notify=healthy:
// Podman printed the container's ID, which it then does once the container
// is healthy, and systemd still ran out of time waiting for the unit to
// start. (Of an app without that line the ID is no sign of health, and this
// must not be asked.)
func LostReady(recent []LogLine) bool {
	healthy := false
	for _, line := range recent {
		switch {
		case line.By == "systemd" && strings.Contains(line.Text, "start operation timed out"):
			if healthy {
				return true
			}
		case line.By == "systemd" && (strings.HasPrefix(line.Text, "Starting ") || strings.HasPrefix(line.Text, "Started ")):
			healthy = false
		case line.By != "systemd" && line.Container == "" && isContainerID(line.Text):
			healthy = true
		}
	}
	return false
}

func isContainerID(text string) bool {
	if len(text) != 64 {
		return false
	}
	for _, r := range text {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f') {
			return false
		}
	}
	return true
}
