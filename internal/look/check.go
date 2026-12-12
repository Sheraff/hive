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
	if t, ok := w.(Terminal); ok {
		r.terminal(t, all)
		return
	}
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

// Keep the service's order within each group. A long run of passing checks
// should never push the first failure off the screen.
func (r Report) terminal(t Terminal, all bool) {
	n, failed := len(r.Checks), 0
	for _, c := range r.Checks {
		if !c.OK {
			failed++
		}
	}
	switch {
	case n == 0:
		Headline(t, "UNKNOWN", "HOST", "Nothing was checked.")
		return
	case failed > 0:
		Headline(t, "FAILED", "HOST", fmt.Sprintf("%d of %d checks failed.", failed, n))
	case n == 1:
		Headline(t, "OK", "HOST", "One check passed.")
	default:
		Headline(t, "OK", "HOST", fmt.Sprintf("All %d checks passed.", n))
	}
	if failed > 0 || all {
		fmt.Fprintln(t)
	}
	group := func(passed bool, mark string) {
		for _, c := range r.Checks {
			if c.OK != passed {
				continue
			}
			fmt.Fprintf(t, "  %s  %s\n", mark, Prose(t, Bold(t, c.Part)+"  "+c.What, 8))
			if !c.OK {
				// Problems can contain inline commands and multiline diagnostics.
				fmt.Fprintln(t, "        "+Bad(t, strings.ReplaceAll(c.Problem, "\n", "\n        ")))
			}
		}
	}
	if failed > 0 {
		group(false, Bad(t, "FAIL"))
	}
	if all && failed < n {
		if failed > 0 {
			Section(t, "Passed checks", fmt.Sprint(n-failed))
		}
		group(true, Good(t, "ok")+"  ")
		if failed > 0 {
			count := fmt.Sprintf("%d checks", failed)
			if failed == 1 {
				count = "1 check"
			}
			fmt.Fprintln(t, "\n"+Bad(t, Prose(t, count+" failed. See failures above.", 0)))
		}
	}
}
