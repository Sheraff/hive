package look

import (
	"strconv"
	"strings"
)

// UnitProperties is what the service asks systemd about each unit, for
// "systemctl --user show --timestamp=unix --property=".
const UnitProperties = "Id,LoadState,ActiveState,SubState,Result,NRestarts,ActiveEnterTimestamp,ExecMainStartTimestamp,ExecMainStatus,MainPID,TimeoutStartUSec,InvocationID,MemoryPeak"

// Unit is what systemd says about one unit of a zone.
type Unit struct {
	Load   string `json:"load"`   // loaded, not-found, ...
	Active string `json:"active"` // active, activating, inactive, failed, deactivating
	Sub    string `json:"sub"`    // running, start, dead, auto-restart, ...
	Result string `json:"result"` // success, exit-code, timeout, ...
	// Restarts counts the starts that systemd made by itself after a
	// failure, since the unit was last started by hand.
	Restarts int `json:"restarts"`
	// ActiveSince is when the unit became active, StartedAt when its main
	// process was started; seconds since 1970, 0 when not set.
	ActiveSince int64 `json:"activeSince"`
	StartedAt   int64 `json:"startedAt"`
	ExitStatus  int   `json:"exitStatus"`
	MainPID     int   `json:"mainPid"`
	// TimeoutStartSec is how long systemd waits for the unit to start. 0
	// is no limit.
	TimeoutStartSec int64 `json:"timeoutStartSec"`
	// Invocation changes every time the unit is started.
	Invocation string `json:"invocation"`
	// MemoryPeak is the most memory the whole unit used, Podman's helpers
	// included; 0 when systemd does not know.
	MemoryPeak int64 `json:"memoryPeak"`
}

// ParseUnits reads the output of "systemctl show" for several units: blocks
// of "Name=value" lines with an empty line between them. The result is by
// unit name.
func ParseUnits(text string) map[string]Unit {
	units := map[string]Unit{}
	for block := range strings.SplitSeq(text, "\n\n") {
		var u Unit
		id := ""
		for line := range strings.SplitSeq(block, "\n") {
			key, value, found := strings.Cut(line, "=")
			if !found {
				continue
			}
			switch key {
			case "Id":
				id = value
			case "LoadState":
				u.Load = value
			case "ActiveState":
				u.Active = value
			case "SubState":
				u.Sub = value
			case "Result":
				u.Result = value
			case "NRestarts":
				u.Restarts = int(number(value))
			case "ActiveEnterTimestamp":
				u.ActiveSince = unixTime(value)
			case "ExecMainStartTimestamp":
				u.StartedAt = unixTime(value)
			case "ExecMainStatus":
				u.ExitStatus = int(number(value))
			case "MainPID":
				u.MainPID = int(number(value))
			case "TimeoutStartUSec":
				u.TimeoutStartSec = Span(value)
			case "InvocationID":
				u.Invocation = value
			case "MemoryPeak":
				u.MemoryPeak = number(value)
			}
		}
		if id != "" {
			units[id] = u
		}
	}
	return units
}

// number reads a count. What is not one ("[not set]", "") is 0.
func number(value string) int64 {
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// unixTime reads a time as "systemctl --timestamp=unix" prints it: "@" and
// the seconds since 1970. An empty value is 0.
func unixTime(value string) int64 {
	return number(strings.TrimPrefix(value, "@"))
}

// Span reads a length of time as systemd prints it ("1min 30s", "20s",
// "infinity") and returns it in seconds. What it cannot read, and
// "infinity", is 0: no limit. So is a time that systemd would not print:
// one below zero, or of more than a thousand years.
func Span(value string) int64 {
	units := []struct {
		suffix  string
		seconds float64
	}{
		// The longer suffixes first: "ms" before "s", "min" before "m".
		{"month", 2629800}, {"min", 60}, {"ms", 0.001}, {"us", 0.000001},
		{"y", 31557600}, {"w", 604800}, {"d", 86400}, {"h", 3600}, {"s", 1},
	}
	total := 0.0
	for word := range strings.FieldsSeq(value) {
		read := false
		for _, unit := range units {
			digits, found := strings.CutSuffix(word, unit.suffix)
			if !found {
				continue
			}
			n, err := strconv.ParseFloat(digits, 64)
			if err != nil {
				return 0
			}
			total += n * unit.seconds
			read = true
			break
		}
		if !read {
			return 0
		}
	}
	if !(total >= 0 && total <= 1000*31557600) {
		return 0
	}
	return int64(total)
}
