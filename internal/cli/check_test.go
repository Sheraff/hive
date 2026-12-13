package cli

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
)

func TestCheckFailures(t *testing.T) {
	for _, broken := range []bool{false, true} {
		var report look.Report
		report.Add("proxy", "All routes match.", "")
		if broken {
			report.Add("apps/web", "The container is healthy.", "Unexpected result.\nCheck /ready.")
			report.Add("apps/db", "The service is active.", "Service is stopped.")
		}
		report.Close()
		body, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		env := getReply(t, wire.Check, 200, string(body))
		wantExit, failures := exitDone, 0
		if broken {
			wantExit, failures = exitRefused, 2
		}
		for _, filtered := range []bool{false, true} {
			args := []string{"check"}
			if filtered {
				args = append(args, "--failures")
			}
			out, diag, code := runEnv(t, env, args...)
			if code != wantExit || diag != "" || strings.Contains(out, "All routes match.") == filtered ||
				strings.Contains(out, "Unexpected result.\n      Check /ready.") != broken ||
				strings.Contains(out, "Service is stopped.") != broken ||
				!broken && filtered && out != "1 checks, all hold.\n" {
				t.Fatal(args, code, out, diag)
			}
			out, diag, code = runEnv(t, env, append(args, "--json")...)
			var got struct {
				look.Report
				Total, Failed *int
				Outcome       string
			}
			if code != wantExit || diag != "" || json.Unmarshal([]byte(out), &got) != nil ||
				got.OK != report.OK || got.Outcome == "" || got.Checks == nil ||
				!filtered && (got.Total != nil || got.Failed != nil || len(got.Checks) != len(report.Checks)) ||
				filtered && (got.Total == nil || *got.Total != len(report.Checks) || got.Failed == nil || *got.Failed != failures || len(got.Checks) != failures) {
				t.Fatal(args, code, out, diag)
			}
			if broken && got.Checks[len(got.Checks)-2].Problem != report.Checks[1].Problem {
				t.Fatal("lost the diagnostic", out)
			}
		}

		writer, text := testOutput(t, 80)
		var diag bytes.Buffer
		env.Stdout, env.Stderr = writer, &diag
		env.Getenv = func(key string) string {
			if key == "TERM" {
				return "xterm"
			}
			return ""
		}
		code := Run([]string{"check", "--failures"}, env)
		out := text()
		if code != wantExit || diag.Len() != 0 || strings.Contains(out, "All routes match.") ||
			strings.Contains(out, "2 of 3 checks failed.") != broken || strings.Contains(out, "One check passed.") == broken ||
			strings.Contains(out, "Check /ready.") != broken {
			t.Fatal(code, out, diag.String())
		}
	}
}
