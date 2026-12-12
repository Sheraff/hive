package cli

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestValidateNext(t *testing.T) {
	files := testkit.Config(t, map[string]string{
		"Caddyfile":                          "import sites/*.caddy\nhttp://, https:// {\n    respond 403\n}\n",
		"zones/apps/.gitkeep":                "",
		"owner's $DRAFT/Caddyfile":           "import sites/*.caddy\nhttp://, https:// {\n    respond 403\n}\n",
		"owner's $DRAFT/zones/apps/.gitkeep": "",
	})
	env := listEnv(t, statetest.Debian())
	env.SettingsPath = settingsFor(t, files)
	draft := filepath.Join(files, "owner's $DRAFT")
	for _, tc := range []struct {
		args                    []string
		claim, purpose, command string
	}{
		{nil, "No running services or installed files were checked.", "Choose what you expect to change", "hive apply --help"},
		{[]string{"--config", draft}, "Configuration and Caddy routes passed local checks.", "Keep --config " + draftArgument(draft), "hive apply --help"},
		{[]string{"--offline", "--config", draft}, "passed offline checks", "On the target host", "hive validate --config " + draftArgument(draft)},
	} {
		args := append([]string{"validate"}, tc.args...)
		out, diag, code := runEnv(t, env, args...)
		if code != exitDone || diag != "" || !strings.Contains(out, "VALID   ") || !strings.Contains(out, tc.claim) ||
			!strings.Contains(out, tc.purpose) || !strings.HasSuffix(out, "\n  "+tc.command+"\n") {
			t.Fatalf("%v returned %d, %q, %q", args, code, out, diag)
		}
		out, diag, code = runEnv(t, env, append(args, "--json")...)
		var result validation
		if code != exitDone || diag != "" || json.Unmarshal([]byte(out), &result) != nil || !result.Valid || len(result.Next) != 1 ||
			!strings.Contains(result.Next[0].Purpose, tc.purpose) || result.Next[0].Command != tc.command {
			t.Fatalf("%v --json returned %d, %q, %q", args, code, out, diag)
		}
	}
}

func TestValidateNoPreviewAfterFailure(t *testing.T) {
	env := listEnv(t, statetest.Debian())
	for _, args := range [][]string{{"validate"}, {"validate", "--json"}} {
		out, diag, code := runEnv(t, env, args...)
		if code != exitRefused || strings.Contains(out+diag, "hive apply") || strings.Contains(out, "VALID   ") {
			t.Fatal(code, out, diag)
		}
	}
}
