package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestTransferPrivateSite(t *testing.T) {
	// Neither account nor port block is visible in the offline draft.
	fixture := func() string {
		return testkit.Config(t, map[string]string{
			"Caddyfile":             "import sites/*.caddy\n",
			"zones/shared/.gitkeep": "",
		})
	}
	draft, target := fixture(), fixture()
	machine := statetest.Debian()
	machine.UserList = append(machine.UserList, state.User{Name: "hive-shared", UID: 2004, GID: 2004})
	env := Env{State: machine, SettingsPath: settingsFor(t, target)}
	data, err := os.ReadFile(env.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.SettingsPath, append(data, "private = home.example.org\n"...), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"new", "--app", "notes", "--image", "registry.example/team/notes:main", "--port", "3100", "--health", "/ready", "--zone", "shared", "--host", "notes.home.example.org", "--private", "--volume", "/data", "--updates", "automatic"}
	if out, diag, status := runEnv(t, env, append(args, "--config", draft, "--offline")...); status != 0 {
		t.Fatal(out, diag)
	}
	if out, diag, status := runEnv(t, env, "ports", "--zone", "shared", "--next"); status != 0 || out != "20400\n" {
		t.Fatal(out, diag)
	}
	if out, diag, status := runEnv(t, env, args...); status != 0 {
		t.Fatal(out, diag)
	}
	read := func(root, file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(root, "zones/shared/notes", file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	for _, file := range []string{"notes.container", "proxy.caddy", "hive.conf"} {
		before, after := read(draft, file), read(target, file)
		if strings.Replace(before, "127.0.0.1:20000", "127.0.0.1:20400", 1) != after {
			t.Fatalf("unexpected change in %s", file)
		}
	}

	// Always pair the offline proxy with a given unit and a later-sorted
	// sibling. Only the zone, port and version of the unit vary.
	check := func(unitRoot, siblingZone, port string) (string, string, int) {
		dir := testkit.Config(t, map[string]string{
			"Caddyfile":                                   "import sites/*.caddy\n",
			"zones/shared/notes/notes.container":          read(unitRoot, "notes.container"),
			"zones/shared/notes/proxy.caddy":              read(draft, "proxy.caddy"),
			"zones/shared/notes/hive.conf":                read(draft, "hive.conf"),
			"zones/" + siblingZone + "/web/web.container": "[Container]\nImage=registry.example/web:main\nPublishPort=127.0.0.1:" + port + ":9090\n",
		})
		return runEnv(t, env, "validate", "--config", dir, "--offline", "--json")
	}
	// Editing only the publication leaves a structurally valid folder
	// with a literal upstream pointing to an app in another zone.
	out, diag, status := check(target, "visitor", "20000")
	var v validation
	if status != 0 || diag != "" || json.Unmarshal([]byte(out), &v) != nil || !v.Valid {
		t.Fatal(out, diag)
	}
	testkit.Wants(t, "wrong backend", strings.Join(v.Notes, "\n"), "zones/shared/notes/proxy.caddy", "127.0.0.1:20000", "zones/visitor/web/web.container", "reverse_proxy 127.0.0.1:20400", "PublishPort", "notes.container")

	// Copying both original files can put a diagnostic on the existing
	// app. Don't tell the owner to move that app.
	out, diag, status = check(draft, "visitor", "20000")
	if status != 1 || strings.Contains(out+diag, "hive ports --zone visitor --next") {
		t.Fatal(out, diag)
	}
	testkit.Wants(t, "duplicate", out+diag, "already published", "unchanged target", "reverse_proxy")
	out, diag, status = check(draft, "shared", "20400")
	if status != 1 {
		t.Fatal(out, diag)
	}
	testkit.Wants(t, "mixed blocks", out+diag, "first declaration", "hive ports --zone shared --next", "unchanged target", "reverse_proxy")
}
