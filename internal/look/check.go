package look

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// Report is what "hive check" found.
type Report struct {
	Time   time.Time `json:"time"`
	Checks []Check   `json:"checks"`
	// OK says that every check holds.
	OK bool `json:"ok"`
}

// Check is one thing that was checked.
type Check struct {
	// Part is what it is about: "firewall", "config", a zone's name, or
	// "<zone>/<app>".
	Part string `json:"part"`
	// What says what holds when the check passes.
	What string `json:"what"`
	OK   bool   `json:"ok"`
	// Problem says what was found instead, when it does not hold.
	Problem string `json:"problem,omitempty"`
}

// Add appends a check. problem is empty when it holds.
func (r *Report) Add(part, what, problem string) {
	r.Checks = append(r.Checks, Check{Part: part, What: what, OK: problem == "", Problem: problem})
}

// Close works out OK.
func (r *Report) Close() {
	r.OK = true
	for _, c := range r.Checks {
		r.OK = r.OK && c.OK
	}
}

// Print writes the report: one line per check, the problem under a check
// that does not hold, and the count.
func (r Report) Print(w io.Writer) {
	r.print(w, true)
}

// PrintFailures writes the checks that do not hold, and the count: what
// "hive apply" shows of the checks it runs at its end.
func (r Report) PrintFailures(w io.Writer) {
	r.print(w, false)
}

func (r Report) print(w io.Writer, all bool) {
	failed := 0
	for _, c := range r.Checks {
		mark := "ok  "
		if !c.OK {
			mark = "FAIL"
			failed++
		}
		if c.OK && !all {
			continue
		}
		fmt.Fprintf(w, "%s  %s: %s\n", mark, c.Part, c.What)
		if !c.OK {
			fmt.Fprintf(w, "      %s\n", strings.ReplaceAll(c.Problem, "\n", "\n      "))
		}
	}
	switch {
	case len(r.Checks) == 0:
		fmt.Fprintln(w, "Nothing was checked.")
	case failed == 0:
		fmt.Fprintf(w, "%d checks, all hold.\n", len(r.Checks))
	default:
		fmt.Fprintf(w, "%d checks, %d FAILED.\n", len(r.Checks), failed)
	}
}
