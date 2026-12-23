package reconcile

import (
	"bytes"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// NO_COLOR must change only the styling, including where both streams
// report different parts of a plan.
func terminalPair(t *testing.T, status int, run func(Env) int) (string, string) {
	t.Helper()
	var outputs [2][2]bytes.Buffer
	for i := range outputs {
		env := Env{
			Stdout: look.Terminal{Writer: &outputs[i][0], Width: 44, Color: i == 0},
			Stderr: look.Terminal{Writer: &outputs[i][1], Width: 44, Color: i == 0},
		}
		if code := run(env); code != status {
			t.Fatalf("exit %d, want %d\n%s%s", code, status, &outputs[i][0], &outputs[i][1])
		}
	}
	sgr := regexp.MustCompile(`\x1b\[[0-9;]*m`)
	for i := range outputs[0] {
		color, noColor := outputs[0][i].String(), outputs[1][i].String()
		if strings.Contains(noColor, "\x1b") || sgr.ReplaceAllString(color, "") != noColor {
			t.Fatalf("color changes layout: %q, %q", color, noColor)
		}
	}
	return outputs[0][0].String(), outputs[0][1].String()
}

func TestTerminalApply(t *testing.T) {
	folder := testkit.Config(t, map[string]string{
		"Caddyfile":                    "import sites/*.caddy\n",
		"zones/apps/web/web.container": "[Container]\nImage=registry.example/web:main\n",
	})
	set := testkit.Config(t, map[string]string{
		"hive.conf": "owner = sam\nconfig = " + folder + "\ndns = 192.0.2.53\nmemory = 4G\n",
	}) + "/hive.conf"
	const diagnostic = "useradd could not finish\n    a long native diagnostic with /some path/inside it"
	run := func(r Request, preview, fail bool) func(Env) int {
		return func(env Env) int {
			fake := statetest.Debian()
			machine := statetest.NewMachine(fake, nil)
			env.State, env.Machine, env.SettingsPath = fake, machine, set
			if fail {
				machine.Fail["apps: create the user hive-apps, ID 2000"] = diagnostic
			}
			if !preview {
				return Apply(env, r)
			}
			code := Preview(env, r)
			if len(machine.Done) != 0 {
				t.Fatalf("dry run changed the host: %v", machine.Done)
			}
			return code
		}
	}

	out, diag := terminalPair(t, exitDone, run(Request{}, true, false))
	testkit.Wants(t, "preview", out, "36mPREVIEW", folder, "36mPlanned changes", "36mhive apply --all\x1b[0m")
	if diag != "" {
		t.Fatal(diag)
	}
	scope := Request{Scope: "web", NewVolumes: []string{"web-data"}}
	out, diag = terminalPair(t, exitRefused, run(scope, true, false))
	testkit.Wants(t, "unrelated changes", out, "31m[outside]", "33m[shared-reload]", "[target]", "web.container")
	testkit.Wants(t, "refusal", diag, "31mREFUSED", "36mhive apply --app web --require-new-volume web-data --dry-run\x1b[0m")
	testkit.Wants(t, "guard", strings.Join(strings.Fields(diag), " "), "outside app web")
	if strings.Contains(out+diag, "hive apply --all") {
		t.Fatal(out + diag)
	}

	out, diag = terminalPair(t, exitRefused, run(Request{}, false, true))
	testkit.Wants(t, "progress", out, "36mAPPLYING", "36mChanges", "create the user hive-apps")
	testkit.Wants(t, "incomplete apply", diag, "31mFAILED:", "31mPARTIAL", "36mRemaining changes", "36mhive apply --all --dry-run",
		strings.ReplaceAll(diagnostic, "\n", "\n    "))
	if strings.Contains(out, "APPLIED") {
		t.Fatal(out)
	}

	scope.JSON = true
	out, diag = terminalPair(t, exitRefused, run(scope, true, false))
	if !json.Valid([]byte(out)) || strings.Contains(out, "\\u001b") || diag != "" {
		t.Fatal(out, diag)
	}
}

func TestTerminalPrunePrompt(t *testing.T) {
	candidates := []GoneZone{
		{"old", "hive-old", 2000, "/var/lib/hive/zones/old"},
		{"extra", "hive-extra", 2001, "/var/lib/hive/zones/extra"},
		{"last", "hive-last", 2002, "/var/lib/hive/zones/last"},
	}
	out, _ := terminalPair(t, exitDone, func(env Env) int {
		in := strings.NewReader("yes\nextra\n")
		if names := AskWhich(in, env.Stdout, candidates); !slices.Equal(names, []string{"extra"}) {
			t.Fatalf("only the exact typed zone should be selected, got %v", names)
		}
		return exitDone
	})
	testkit.Wants(t, "prompt", out, "1mold", "hive-old (ID 2000)", candidates[0].Home,
		"33m! This removes", "cannot be undone.", "Type the zone's name", "No answer:", "36mhive prune")
}

func TestTerminalPruneRetry(t *testing.T) {
	folder := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/apps/web/web.container": "Image=registry.example/web:main\n"})
	settings := testkit.Config(t, map[string]string{"hive.conf": "owner = sam\nconfig = " + folder + "\ndns = 192.0.2.53\nmemory = 4G\n"}) + "/hive.conf"
	out, diag := terminalPair(t, exitRefused, func(env Env) int {
		fake := statetest.Debian()
		fake.UserList = append(fake.UserList, state.User{Name: "hive-old", UID: 2000, GID: 2000, Home: plan.HomesDir + "/old", Shell: plan.Shell})
		machine := statetest.NewMachine(fake, nil)
		machine.Fail["delete hive-old"] = "userdel failed"
		env.State, env.Machine, env.SettingsPath = fake, machine, settings
		return Prune(env, []string{"old"})
	})
	text := strings.Join(strings.Fields(diag), " ")
	if out != "" || !strings.Contains(text, "retry permanent deletion without a prompt.") ||
		!strings.Contains(diag, "\x1b[36mhive prune --zone old\x1b[0m") || strings.Index(diag, "hive prune") < strings.Index(diag, "prompt.") {
		t.Fatal(out, diag)
	}
}
