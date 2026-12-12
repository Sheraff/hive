package reconcile

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
)

// Apply compares the config with the host and, unless previewing, reconciles it.
func Apply(env Env, o Request) int {
	if o.DryRun {
		return preview(env, o)
	}
	summary := applyResult{ApplyTarget: o.Target(), Outcome: "refused", Checks: "skipped"}
	output := env.Stdout
	if o.JSON {
		env.Stdout = io.Discard
	}
	code := applyForReal(env, o, &summary)
	summary.OK = code == exitDone
	if !summary.OK {
		summary.failureAdvice(o)
	}
	if !o.JSON {
		look.PrintSuggestions(env.Stderr, summary.Next)
		return code
	}
	encoder := json.NewEncoder(output)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(summary); err != nil {
		fmt.Fprintln(env.Stderr, err)
		return exitRefused
	}
	return code
}

// Return counts and failure identities, never raw errors or diff.Change values.
// A failed final check is distinct from a failed or partial reconciliation.
type applyResult struct {
	ApplyTarget
	Code        string            `json:"code,omitempty"`
	Error       string            `json:"error,omitempty"`
	Next        []look.Suggestion `json:"next,omitempty"`
	OK          bool              `json:"ok"`
	Outcome     string            `json:"outcome"`
	Config      string            `json:"config,omitempty"`
	Guard       *guard            `json:"guard,omitempty"`
	Planned     int               `json:"planned"`
	Made        int               `json:"made"`
	Failed      int               `json:"failed"`
	Failures    []applyFailure    `json:"failures,omitempty"`
	Unattempted int               `json:"unattempted"`
	Remaining   *int              `json:"remaining,omitempty"`
	Checks      string            `json:"checks"`
	Notes       []string          `json:"notes,omitempty"`
}

// Do not copy the machine's diagnostic string or unit contents into
// the result. Match by identity even when a zone is named "proxy".
type applyFailure struct {
	Kind  diff.Kind `json:"kind"`
	Scope string    `json:"scope"`
	Zone  string    `json:"zone,omitempty"`
	App   string    `json:"app,omitempty"`
}

func failedAction(e execute.Event) applyFailure {
	ch := e.Change
	f := applyFailure{Kind: ch.Kind, Scope: ch.Scope}
	if ch.Zone == nil {
		if ch.Kind == "" && ch.Scope == diff.Proxy {
			f.Kind = "proxy-batch"
		}
		return f
	}
	f.Zone = ch.Zone.Name
	if e.What == execute.NotUp {
		f.Kind = "zone-not-up"
	}
	for i := range ch.Zone.Apps {
		a := &ch.Zone.Apps[i]
		if ch.Unit != "" && ch.Unit == a.Unit || ch.File == &a.Container {
			f.App = a.Name
			break
		}
	}
	return f
}

// ApplyTarget describes what the caller allowed. guard describes what the
// planner found, so it can be absent on early refusals and full applies.
type ApplyTarget struct {
	Scope  string `json:"scope"`
	Target string `json:"target,omitempty"`
}

// Target returns the public selector for a wire request, before any guard runs.
func (o Request) Target() ApplyTarget {
	if share, ok := strings.CutPrefix(o.Scope, "share:"); ok {
		return ApplyTarget{"share", share}
	}
	if o.Scope != "" {
		return ApplyTarget{"app", o.Scope}
	}
	return ApplyTarget{Scope: "all"}
}

func (t ApplyTarget) label() string {
	if t.Scope == "all" {
		return "HOST"
	}
	return t.Scope + " " + t.Target
}

func (o Request) review(why string) look.Suggestion {
	cmd := "hive apply" + o.ScopeFlags() + " --dry-run"
	if o.Config != "" && o.DryRun {
		cmd += " --config '" + strings.ReplaceAll(o.Config, "'", "'\\''") + "'"
	}
	return look.Suggestion{Purpose: why, Command: cmd}
}

func refused(out io.Writer, target ApplyTarget, reasons []string) {
	fmt.Fprintf(out, "REFUSED   %s   Nothing was changed.\n", target.label())
	for _, reason := range reasons {
		fmt.Fprintln(out, reason)
	}
}

// A failed final check does not undo a successful reconciliation. Only
// include the identities of failed actions in JSON, never native errors.
func (s *applyResult) failureAdvice(o Request) {
	switch {
	case s.Checks == "failed" || s.Checks == "unavailable":
		s.Code, s.Error = "verification_failed", "The machine matches the configuration. Hive could not verify all checks."
		s.Next = []look.Suggestion{{Purpose: "Inspect all host checks before making more changes.", Command: "hive check"}}
	case s.Outcome == "refused":
		s.Code, s.Error = "apply_refused", "Hive refused the plan before changing the host."
		if s.Guard != nil && !s.Guard.Allowed && s.Guard.outside() {
			s.Code, s.Error = "outside_target", s.Guard.reason()
		}
		s.Next = []look.Suggestion{o.review("Review the plan with the same safeguards before trying again.")}
	default:
		s.Code, s.Error = "apply_failed", "Some changes may already be live."
		for _, failure := range s.Failures {
			if failure.App != "" {
				s.Next = append(s.Next,
					look.Suggestion{Purpose: "Check whether the failed app is running.", Command: "hive status --app " + failure.App},
					look.Suggestion{Purpose: "Read the last 50 lines for startup errors.", Command: "hive logs --app " + failure.App + " -n 50"})
				break
			}
		}
		if o.NewVolume != "" && s.Guard != nil && s.Guard.VolumeApp != "" {
			s.Next = append(s.Next, look.Suggestion{Purpose: "Check whether this attempt created " + o.NewVolume + " before retrying.", Command: "hive storage --app " + s.Guard.VolumeApp + " --live"})
		}
		s.Next = append(s.Next, o.review("Review the remaining changes before retrying."))
	}
}

// ScopeFlags preserves every safety assertion in preview and retry hints.
func (o Request) ScopeFlags() string {
	if o.Scope == "" {
		return " --all"
	}
	flags := " --app " + o.Scope
	if share, ok := strings.CutPrefix(o.Scope, "share:"); ok {
		flags = " --share " + share
	}
	if o.Refresh {
		flags += " --refresh"
	}
	if o.NewVolume != "" {
		flags += " --require-new-volume " + o.NewVolume
	}
	return flags
}

// mayChange checks what every command that changes the machine needs: no
// --config, and root. The config folder of such a command is the one the
// settings file names, and no other: a folder named on the command line
// must never be applied to the machine by mistake.
func mayChange(env Env, o *Request, verb string) (status int, ok bool) {
	o.changes = true
	if o.Config != "" {
		message := fmt.Sprintf("hive %s takes no --config: it changes this machine, from the config folder that %s names.", verb, env.SettingsPath)
		fmt.Fprintf(env.Stderr, "%s\nSee: hive --help\n", message)
		return exitUsage, false
	}
	if !env.Root {
		command := verb
		if verb == "apply" {
			command += o.ScopeFlags()
		}
		fmt.Fprintf(env.Stderr, "hive %s changes the machine and needs root. Run it with sudo: sudo hive %s\n", verb, command)
		return exitRefused, false
	}
	return exitDone, true
}

// applyForReal makes the machine match the config.
func applyForReal(env Env, o Request, summary *applyResult) int {
	if status, ok := mayChange(env, &o, "apply"); !ok {
		return status
	}
	m, ok := loadForApply(env, o)
	if !ok {
		return exitRefused
	}
	summary.Config = m.Folder
	result, err := diff.Compare(m.Desired, env.State)
	if err != nil {
		unreadable(env, err)
		return exitRefused
	}
	out := env.Stdout
	notes := m.withNotes(result.Notes)
	summary.Notes = notes
	refuse := func(reasons []string) int {
		refused(env.Stderr, summary.ApplyTarget, reasons)
		return exitRefused
	}
	if len(result.Refusals) > 0 {
		summary.Planned = len(result.Changes)
		return refuse(result.Refusals)
	}
	summary.Guard, err = o.guardPlan(m.Desired, result)
	summary.Planned = len(result.Changes)
	if err != nil {
		return refuse([]string{err.Error()})
	}
	if summary.Guard != nil {
		summary.Guard.NewVolume = o.NewVolume
	}
	if summary.Guard != nil && !summary.Guard.Allowed {
		return refuse([]string{summary.Guard.reason()})
	}
	// The machine's own tools read the files before any is installed, and
	// the DNS is asked about the hostnames that are new.
	verdict, err := env.Machine.Check(m.Desired, execute.Options{NoDNSCheck: o.NoDNSCheck})
	if err != nil {
		return refuse([]string{fmt.Sprintf("The files to install could not be checked: %v", err)})
	}
	notes = append(notes, verdict.Notes...)
	summary.Notes = notes
	if len(verdict.Refusals) > 0 {
		return refuse(verdict.Refusals)
	}
	if err := summary.Guard.requireAbsent(env, m.Desired, o.NewVolume); err != nil {
		return refuse([]string{err.Error()})
	}

	if len(result.Changes) == 0 {
		fmt.Fprintf(out, "UNCHANGED   %s   Configuration already installed.\nConfig folder: %s\n", summary.label(), m.Folder)
		fmt.Fprintln(out, "Nothing to change.")
		PrintNotes(out, notes)
		summary.Outcome = "unchanged"
		zero := 0
		summary.Remaining = &zero
		return checksAfter(env, nil, result, summary)
	}

	fmt.Fprintf(out, "APPLYING   %s   Config folder: %s\nMaking %s:\n", summary.label(), m.Folder, count(len(result.Changes), "change"))
	summary.Outcome = "failed"
	outcome := execute.Run(result.Changes, env.Machine, func(e execute.Event) {
		switch e.What {
		case execute.Making:
			fmt.Fprintf(out, "  %s\n", e.Change)
		case execute.Failed, execute.NotUp:
			failure := failedAction(e)
			summary.Failures = append(summary.Failures, failure)
			fmt.Fprintf(env.Stderr, "  FAILED: %s\n    %s\n", e.Change, strings.ReplaceAll(e.Err.Error(), "\n", "\n    "))
		}
	})

	summary.Made, summary.Failed, summary.Unattempted = outcome.Made, len(outcome.Failures), len(outcome.NotMade)
	// Look at the machine again: what is still to change did not work,
	// whatever each step said.
	after, err := diff.Compare(m.Desired, env.State)
	if err != nil {
		unreadable(env, err)
		return exitRefused
	}
	left := after.Changes
	remaining := len(left)
	summary.Remaining = &remaining
	notes = append(m.withNotes(after.Notes), verdict.Notes...)
	summary.Notes = notes

	if len(outcome.Failures) == 0 && len(left) == 0 && len(after.Refusals) == 0 {
		fmt.Fprintf(out, "APPLIED   %s   Made %s. The machine matches the config.\n", summary.label(), count(outcome.Made, "change"))
		PrintNotes(out, notes)
		summary.Outcome = "applied"
		return checksAfter(env, verdict.NewHostnames, after, summary)
	}

	errOut := env.Stderr
	if outcome.Made > 0 {
		summary.Outcome = "partial"
		fmt.Fprintf(errOut, "PARTIAL   %s   Some changes may already be live.\n", summary.label())
	} else {
		fmt.Fprintf(errOut, "FAILED   %s   Check the host before retrying.\n", summary.label())
	}
	if len(outcome.NotMade) > 0 {
		fmt.Fprintf(errOut, "Stopped before attempting %s.\n", count(len(outcome.NotMade), "more change"))
	}
	if len(after.Refusals) > 0 {
		List(errOut, "The machine is now in a state that hive apply refuses, for", "reason", after.Refusals)
	}
	if len(left) > 0 {
		are := "changes are"
		if len(left) == 1 {
			are = "change is"
		}
		fmt.Fprintf(errOut, "The machine still differs from the config. %d %s left:\n", len(left), are)
		for _, change := range left {
			fmt.Fprintf(errOut, "  %s\n", change)
		}
	}
	return exitRefused
}

// checksAfter ends an apply that worked with the checks of "hive check":
// that the machine matches the config does not say that the sites answer.
// When every check holds it says so in one line. fresh names the hostnames
// that the proxy was just given, which get time for their certificate.
// compared is the comparison that the apply ended on, with nothing changed
// since: the checks' own look at the setup reads it.
func checksAfter(env Env, fresh []string, compared *diff.Result, summary *applyResult) int {
	if env.Checks == nil {
		return exitDone
	}
	if len(fresh) > 0 {
		fmt.Fprintf(env.Stdout, "Checking. %s new to the proxy (%s): Caddy gets up to a minute to obtain a certificate.\n", hostnames(len(fresh)), strings.Join(fresh, ", "))
	}
	summary.Checks = "unavailable"
	report, err := env.Checks(fresh, compared)
	if err != nil {
		fmt.Fprintf(env.Stderr, "Could not verify the result of apply. %v\n", err)
		return exitRefused
	}
	if report.OK {
		summary.Checks = "passed"
		fmt.Fprintf(env.Stdout, "Checked: %d checks, all hold.\n", len(report.Checks))
		return exitDone
	}
	summary.Checks = "failed"
	fmt.Fprintln(env.Stderr, "The machine matches the config. Some host checks failed.")
	report.PrintFailures(env.Stderr)
	return exitRefused
}

func hostnames(n int) string {
	if n == 1 {
		return "1 hostname is"
	}
	return fmt.Sprintf("%d hostnames are", n)
}
