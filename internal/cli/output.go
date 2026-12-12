package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/look"
)

// Explain the question each command will answer. Human and machine readers
// get the same commands, with the selected app and guard already filled in.
type suggestion look.Suggestion

func printSuggestions(w io.Writer, next []suggestion) {
	steps := make([]look.Suggestion, len(next))
	for i, step := range next {
		steps[i] = look.Suggestion(step)
	}
	look.PrintSuggestions(w, steps)
}

// Parsing can fail before output flags are reached. A child's flags after --
// must never change how Hive reports an invocation.
func requests(args []string, flags ...string) bool {
	for _, a := range args {
		if a == "--" {
			break
		}
		if slices.Contains(flags, a) {
			return true
		}
	}
	return false
}

func usageSteps(env Env) []suggestion {
	help := "hive --help"
	if env.command != "" {
		help = "hive " + env.command + " --help"
	}
	return []suggestion{{"Check the accepted arguments.", help}}
}

func jsonUsage(env Env, message string) int {
	// Keep usage errors on a single line even if parsing failed before
	// reaching --watch. A script reading JSON lines can still read it.
	message = strings.TrimSuffix(strings.TrimSpace(message), "\n"+usageHint(env))
	if err := json.NewEncoder(env.Stdout).Encode(map[string]any{
		"ok": false, "outcome": "usage", "code": "invalid_arguments", "error": message, "changed": false,
		"next": usageSteps(env),
	}); err != nil {
		return failed(env, err)
	}
	return exitUsage
}

// cliResult extends the command's own document without rounding counters,
// changing domain fields, or requiring a matching wire format from systemd.
type cliResult map[string]json.RawMessage

func (r cliResult) set(key string, value any) {
	r[key], _ = json.Marshal(value)
}

// Buffer only single-result commands. A broken connection can otherwise
// print half a document, or a successful result without a confirmed exit.
// Never send human progress or raw native diagnostics as part of a result.
func jsonCommand(env Env, o options, verb string, rest []string) int {
	var out, diag bytes.Buffer
	call := env
	call.Stderr = &diag
	watch := verb == "status" && o.watch
	if !watch {
		call.Stdout = &out
	}
	code := dispatch(call, o, verb, rest)
	if code == exitUsage {
		return jsonUsage(env, strings.TrimSpace(diag.String()))
	}
	if watch && code == exitDone {
		return code
	}

	var r cliResult
	switch {
	case out.Len() == 0:
		r = cliResult{}
		if code == exitDone {
			code = exitRefused
			r.set("outcome", "unknown")
			r.set("error", "Hive did not receive a result. Check the current state before retrying.")
		} else {
			outcome := "refused"
			if watch {
				outcome = "unknown"
			}
			r.set("outcome", outcome)
			r.set("error", strings.TrimSpace(diag.String()))
		}
		if o.appName != "" {
			r.set("app", o.appName)
		}
		if o.app.zone != "" {
			r.set("zone", o.app.zone)
		}
	case json.Unmarshal(out.Bytes(), &r) != nil || r == nil:
		r = cliResult{}
		r.set("outcome", "unknown")
		r.set("error", "Incomplete Hive response. Check the current state before retrying.")
		code = exitRefused
	default:
		if diag.Len() > 0 && !o.signal {
			io.Copy(env.Stderr, &diag)
		}
	}
	r.set("ok", code == exitDone)
	if _, ok := r["outcome"]; !ok {
		outcome := "completed"
		switch {
		case code != exitDone && verb == "wait":
			outcome = "timeout"
		case code != exitDone && o.dryRun:
			outcome = "refused"
		case code != exitDone:
			outcome = "failed"
		case o.dryRun:
			outcome = "preview"
		}
		r.set("outcome", outcome)
	}
	if o.signal {
		// The receiver is authorized to learn only this app's outcome.
		r = cliResult{"app": r["app"], "ok": r["ok"], "outcome": r["outcome"]}
		r.set("app", o.appName)
	}
	if watch {
		if err := json.NewEncoder(env.Stdout).Encode(r); err != nil {
			return failed(env, err)
		}
	} else if document(env, r) != exitDone {
		return exitRefused
	}
	return code
}
