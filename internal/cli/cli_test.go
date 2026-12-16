package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

const fixture = "../../testdata/basic"

const publicCaddyfile = "{\n\torder abort first\n}\n" + proxytest.InternalSnippet +
	"import sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n"

// The DNS servers that zones may ask on the machines of these tests: the
// "dns" line of their settings file. The addresses are kept for examples,
// and no machine has them.
const testDNS = "192.0.2.53 2001:db8::53"

func testServers() []netip.Addr {
	return []netip.Addr{netip.MustParseAddr("192.0.2.53"), netip.MustParseAddr("2001:db8::53")}
}

// resolvConf writes a file like /etc/resolv.conf for a test, and returns
// its path. The machine's own file is never read.
func resolvConf(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "resolv.conf")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// run carries out one command line on a fake machine where hive is set up:
// its settings name the DNS servers of the tests, and a config folder that
// no test uses, since each names its own with --config. The config folder's
// full path is replaced by <config> in what was printed, so that the golden
// files do not depend on where the repo is.
func run(t *testing.T, machine state.Reader, args ...string) (stdout, stderr string, status int) {
	t.Helper()
	return runEnv(t, Env{State: machine, SettingsPath: settingsFor(t, t.TempDir())}, args...)
}

// runEnv is run with more of the surroundings chosen by the test.
func runEnv(t *testing.T, env Env, args ...string) (stdout, stderr string, status int) {
	t.Helper()
	var out, errOut bytes.Buffer
	env.Stdout, env.Stderr = &out, &errOut
	if env.Stdin == nil {
		env.Stdin = strings.NewReader("")
	}
	status = Run(args, env)
	// Whatever the test is about: nothing printed holds a secret.
	if shown := statetest.Shown(out.String() + errOut.String()); shown != "" {
		t.Errorf("hive %s printed the content of a secret file (%q):\n%s%s", strings.Join(args, " "), shown, out.String(), errOut.String())
	}
	abs, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	clean := func(s string) string { return strings.ReplaceAll(s, abs, "<config>") }
	return clean(out.String()), clean(errOut.String()), status
}

// settingsFor writes a settings file that names a config folder, as the one
// in /etc/hive does on a machine that hive runs.
func settingsFor(t *testing.T, folder string) string {
	t.Helper()
	abs, err := filepath.Abs(folder)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "hive.conf")
	if err := os.WriteFile(path, []byte("config = "+abs+"\nowner = sam\ndns = "+testDNS+"\nmemory = 4G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// asRoot is the surroundings of "sudo hive apply" on a machine whose
// settings file names the fixture.
func asRoot(t *testing.T, f *state.Fake, folder string) (Env, *statetest.Machine) {
	t.Helper()
	m := statetest.NewMachine(f, nil)
	return Env{State: f, Machine: m, Root: true, SettingsPath: settingsFor(t, folder)}, m
}

func desired(t *testing.T) *plan.Desired {
	t.Helper()
	cfg, problems := config.Load(os.DirFS(fixture))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	d, problems := plan.Build(cfg, map[string]int{"shared": 2000, "sso": 2001}, testServers(), "4G", plan.Sharing{})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	return d
}

func converged(t *testing.T) *state.Fake {
	t.Helper()
	f, err := statetest.Converged(desired(t))
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// fresh is a machine where hive never ran and the owner has placed the
// secrets.
func fresh(t *testing.T) *state.Fake {
	t.Helper()
	f := statetest.Debian()
	statetest.PlaceSecrets(f, desired(t))
	return f
}

func TestStart(t *testing.T) {
	out, diag, rc := run(t, nil)
	if rc != 0 || diag != "" || out != helpStart {
		t.Fatalf("no arguments: status %d, stderr %q, stdout %q", rc, diag, out)
	}
	if strings.Count(out, "\n") > 22 || !strings.HasSuffix(out, "\n") {
		t.Fatal("allow room for the previous command and the next prompt")
	}
	for _, line := range strings.Split(out, "\n") {
		if len(line) > 79 {
			t.Errorf("line can wrap: %q", line)
		}
	}
	for _, s := range []string{"hive --help", "hive COMMAND --help", "hive help rollout", "hive share --help", "hive shell --app APP -- id", "hive apply --app APP --dry-run", "hive release update --app APP --dry-run", "hive release rollback --help"} {
		if !strings.Contains(out, s) {
			t.Errorf("missing %q", s)
		}
	}
}

func TestHelp(t *testing.T) {
	for _, args := range [][]string{{"--help"}, {"-h"}, {"help"}} {
		out, errOut, status := run(t, nil, args...)
		if status != 0 || errOut != "" || out != helpMain {
			t.Errorf("hive %v: status %d, stderr %q, and stdout is not the main help", args, status, errOut)
		}
	}
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"apply", "--help"}, helpApply},
		{[]string{"help", "apply"}, helpApply},
		{[]string{"--help", "apply"}, helpApply},
		{[]string{"ports", "--help"}, helpPorts},
		{[]string{"ports", "--zone", "shared", "-h"}, helpPorts},
		{[]string{"help", "ports"}, helpPorts},
		{[]string{"list", "--help"}, helpList},
		{[]string{"list", "--zone", "shared", "-h"}, helpList},
		{[]string{"help", "list"}, helpList},
		{[]string{"prune", "--help"}, helpPrune},
		{[]string{"help", "prune"}, helpPrune},
		{[]string{"help", "status"}, helpStatus},
		{[]string{"status", "--app", "web", "--help"}, helpStatus},
		{[]string{"logs", "-h"}, helpLogs},
		{[]string{"restart", "--help"}, helpRestart},
		{[]string{"release", "update", "--help"}, helpReleaseUpdate},
		// After the app's name, a word belongs to the command to run.
		{[]string{"--help", "shell", "web"}, helpShell},
		{[]string{"shell", "--help"}, helpShell},
		{[]string{"check", "--help"}, helpCheck},
		{[]string{"setup", "--help"}, helpSetup},
	}
	for _, tt := range tests {
		out, errOut, status := run(t, nil, tt.args...)
		if status != 0 || errOut != "" || out != tt.want {
			t.Errorf("hive %v: status %d, stderr %q, stdout:\n%s", tt.args, status, errOut, out)
		}
	}
}

// The help is what an agent works from: it names every command, and every
// command has its own help.
func TestHelpNamesEveryVerb(t *testing.T) {
	for verb, c := range commands {
		if c.help == "" {
			t.Errorf("%s has no help", verb)
		}
		index, item := helpMain, verb
		if sub, ok := strings.CutPrefix(verb, "release "); ok {
			index, item = helpRelease, sub
		}
		if sub, ok := strings.CutPrefix(verb, "backup "); ok {
			index, item = helpBackup, sub
		}
		if sub, ok := strings.CutPrefix(verb, "recovery "); ok {
			index, item = helpRecovery, sub
		}
		present := strings.Contains(index, "\n  "+item+" ")
		hidden := verb == "serve" || verb == "probe" || verb == "select-release"
		if present == hidden {
			t.Errorf("wrong visibility for %s", verb)
		}
	}
}

// Where hive's service is not set up, the commands that need it say so and
// say how to set it up. They do not look at the machine.
func TestWithoutTheService(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hive.sock")
	for _, args := range [][]string{
		{"wait", "--app", "web", "--revision", "1234567"}, {"status"}, {"status", "--app", "web", "--json"}, {"logs", "--app", "web", "-n", "5", "-f"}, {"restart", "--app", "web"},
		{"release", "update", "--app", "web"}, {"release", "update", "--all"}, {"release", "update", "--zone", "apps"}, {"release", "update", "--signal", "--app", "web"}, {"shell", "--app", "web", "--", "ls", "-l"}, {"check"},
	} {
		out, diag, status := runEnv(t, Env{Socket: socket, SettingsPath: filepath.Join(t.TempDir(), "none")}, args...)
		if status != 1 || !strings.Contains(out+diag, "socket") || !strings.Contains(out+diag, "setup") {
			t.Errorf("%v: %d %q %q", args, status, out, diag)
		}
		if slices.Contains(args, "--json") && !json.Valid([]byte(out)) {
			t.Fatal(out)
		}
	}
}

// A word that cannot be an app's name is a command line that is not
// understood, for every command that takes an app, and the service is not
// asked.
func TestAWordThatCannotBeAnApp(t *testing.T) {
	for _, verb := range []string{"status", "logs", "restart", "shell"} {
		out, errOut, status := runEnv(t, Env{}, verb, "--app", "Not_A_Name")
		if status != 2 || out != "" || !strings.Contains(errOut, "Not_A_Name") || !strings.Contains(errOut, "lowercase") {
			t.Errorf("hive %s Not_A_Name: status %d, stdout %q, stderr %q", verb, status, out, errOut)
		}
	}
}

func TestUpdateRequiresExactlyOneExplicitTarget(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--dry-run"}, {"--json"}, {"--signal", "web", "--dry-run"}, {"--signal", "web", "--app", "web"}, {"web", "api"}, {"--only"}, {"web", "--only"},
		{"--all", "--json", "--json"}, {"--zone", "apps", "--dry-run", "--dry-run"}, {"--all", "--all"}, {"--all=0"}, {"--all", "web"}, {"web", "--zone", "apps"},
		{"--app"}, {"--app="}, {"--app", "BAD"}, {"--app", "--all"}, {"--app", "web", "peer"},
		{"--app=web", "--app", "web"}, {"--app", "web", "--zone", "apps"}, {"--app", "web", "--zone-of", "web"},
		{"--all", "--app", "web"}, {"--app=web", "--all"}, {"--app=web", "--config", "draft"},
		{"--all", "--zone", "apps"}, {"--all", "--zone-of", "web"},
		{"--zone", ""}, {"--zone", "BAD"}, {"--zone=apps", "--zone", "apps"},
		{"--zone", "--all"}, {"--zone", "apps", "--zone-of", "web"},
		{"--zone-of=web", "api"}, {"--zone-of", "--all"}, {"--zone-of="},
		{"--zone-of", "web", "--zone-of", "api"}, {"--all", "--config", "draft"},
		{"--zone=apps", "--config", "draft"}, {"--zone-of=web", "--config", "draft"},
	} {
		out, errOut, status := runEnv(t, Env{}, append([]string{"release", "update"}, args...)...)
		if status != exitUsage || (slices.Contains(args, "--json") && !json.Valid([]byte(out))) || (!slices.Contains(args, "--json") && (out != "" || errOut == "")) {
			t.Errorf("%v: status %d, stdout %q, stderr %q", args, status, out, errOut)
		}
	}
}

// Without the service, a dry run still works, directly, and says on its
// error output that it does.
func TestDryRunWithoutTheService(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "hive.sock")
	out, errOut, status := runEnv(t, Env{State: fresh(t), Socket: socket, SettingsPath: filepath.Join(t.TempDir(), "none")}, "apply", "--all", "--dry-run", "--config", fixture)
	if status != 0 || !strings.Contains(out, "Planned changes (") {
		t.Errorf("status %d, stdout:\n%s", status, out)
	}
	want := "hive's service is not set up on this machine (there is no socket " + socket + "): this command reads the machine directly, which needs root. \"sudo hive setup\" sets the service up.\n"
	if errOut != want {
		t.Errorf("stderr:\n%s\nwant:\n%s", errOut, want)
	}
	// With no settings, it says which DNS servers it assumes for the zones.
	if !strings.Contains(out, "firewall: hive is not set up on this machine, so no setting names the DNS servers that zones may ask.") {
		t.Errorf("the dry run does not say what it assumes for the DNS servers:\n%s", out)
	}
	// What changes the machine says so, and is still root's alone.
	for _, args := range [][]string{{"apply", "--all"}, {"prune"}} {
		out, errOut, status := runEnv(t, Env{State: fresh(t), Socket: socket, SettingsPath: settingsFor(t, fixture)}, args...)
		if status != 1 || out != "" || !strings.Contains(errOut, "this command changes the machine directly, which needs root.") ||
			!strings.Contains(errOut, "hive "+args[0]+" changes the machine and needs root. Run it with sudo") {
			t.Errorf("hive %v: status %d, stdout %q, stderr %q", args, status, out, errOut)
		}
	}
}

func TestUsage(t *testing.T) {
	tests := []struct {
		args []string
		want string
	}{
		{[]string{"--json"}, "Name a command"},
		{[]string{"deploy"}, `There is no command "deploy".`},
		{[]string{"help", "deploy"}, `There is no command "deploy".`},
		{[]string{"apply", "--force"}, "Unknown option --force."},
		{[]string{"apply", "--dry-run", "shared"}, "Choose exactly one target"},
		{[]string{"apply", "--dry-run", "--config"}, "--config needs a folder after it."},
		{[]string{"ports", "a", "b"}, "hive ports --zone ZONE"},
		{[]string{"ports", "--next"}, "--next needs a zone"},
		{[]string{"ports", "--dry-run"}, "hive ports has no option --dry-run"},
		{[]string{"list", "shared", "sso"}, "hive list --zone ZONE"},
		{[]string{"list", "--next"}, "hive list has no option --next"},
		{[]string{"list", "--watch"}, "hive list has no option --watch"},
		{[]string{"apply", "shared"}, "Choose exactly one target"},
		{[]string{"prune", "--dry-run"}, "hive prune has no option --dry-run"},
		// What changes the machine never takes a folder from the command line.
		{[]string{"apply", "--all", "--config", fixture}, "hive apply takes no --config: it changes this machine"},
		{[]string{"prune", "--config", fixture}, "hive prune has no option --config"},
		{[]string{"prune", "old", "--config=" + fixture}, "hive prune has no option --config"},
	}
	for _, tt := range tests {
		out, errOut, status := run(t, nil, tt.args...)
		if status != 2 || !strings.Contains(out+errOut, tt.want) || !strings.Contains(out+errOut, "--help") || (out != "" && !json.Valid([]byte(out))) {
			t.Errorf("hive %v: status %d, stdout %q, stderr %q", tt.args, status, out, errOut)
		}
	}
}

func TestDryRun(t *testing.T) {
	tests := []struct {
		name    string
		machine func(t *testing.T) *state.Fake
		status  int
	}{
		{"dry-run-fresh", fresh, 0},
		{"dry-run-nothing", converged, 0},
		{
			// A machine where everything is in place, and the sites are
			// still in one file.
			name: "dry-run-sites-in-one-file",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.Nodes["/etc/caddy/Caddyfile"].Content = []byte("every site in one file\n")
				f.Remove("/etc/caddy/sites")
				return f
			},
		},
		{
			name: "dry-run-notes",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.UserList = append(f.UserList, state.User{Name: "hive-old", UID: 2005, GID: 2005})
				f.PutFile("/etc/hive/secrets/sso/unused", 0o600, 0, 0, nil)
				f.PutFile("/var/spool/cron/crontabs/hive-shared", 0o600, 2000, 2000, nil)
				return f
			},
		},
		{
			name: "dry-run-refused",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.Remove("/etc/hive/secrets/sso/.env")
				f.Nodes["/etc/subuid"].Content = []byte("hive-shared:100000:65536\nhive-sso:131137536:65536\n")
				return f
			},
			status: 1,
		},
		{
			name: "dry-run-not-root",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.Denied = []string{"/etc/hive/secrets"}
				return f
			},
			status: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			machine := tt.machine(t)
			before := snapshot(machine)
			out, errOut, status := run(t, machine, "apply", "--all", "--dry-run", "--config", fixture)
			if status != tt.status {
				t.Errorf("status %d, want %d", status, tt.status)
			}
			testkit.Golden(t, tt.name, "--- stdout\n"+out+"--- stderr\n"+errOut)
			if after := snapshot(machine); !reflect.DeepEqual(before, after) {
				t.Error("the dry run changed the machine")
			}
		})
	}
}

// snapshot copies everything a fake machine holds.
func snapshot(f *state.Fake) map[string]string {
	snap := map[string]string{
		"users":  fmt.Sprint(f.UserList),
		"groups": fmt.Sprint(f.GroupList),
		"units":  fmt.Sprint(f.Units),
		"zone":   fmt.Sprint(f.ZoneUnits),
		"chain":  f.Chain,
		"stores": fmt.Sprint(f.Stores),
	}
	for path, node := range f.Nodes {
		snap[path] = fmt.Sprintf("%+v %q", node.Info, node.Content)
	}
	return snap
}

func TestDryRunRefusesABrokenConfig(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                     "import sites/*.caddy\n",
		"zones/web/site/site.container": "PublishPort=192.0.2.10:8080:80\n",
		"zones/web/api/api.container":   "PublishPort=127.0.0.1:20000:80\n",
		"zones/Bad/x/x.container":       "",
	})
	// The machine is nil: a config with problems is never compared with it.
	out, errOut, status := run(t, nil, "apply", "--all", "--dry-run", "--config", dir)
	if status != 1 || out != "" {
		t.Errorf("status %d, stdout %q", status, out)
	}
	for _, want := range []string{
		"The config in " + dir + " has 2 problems:\n",
		"  zones/Bad: a zone name is made of",
		"  zones/web/site/site.container: PublishPort=192.0.2.10:8080:80: publish on 127.0.0.1 or on 0.0.0.0, and on no other address: 192.0.2.10 is neither. On 127.0.0.1 only this machine reaches the port, which is where the web proxy finds the app. On 0.0.0.0 the port is open to the network: it answers on every address of the machine, IPv4 and IPv6, without the web proxy in front.\n",
		"Nothing was changed.\n",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr does not say %q:\n%s", want, errOut)
		}
	}
}

// What depends on the machine's users is checked too before anything is
// compared: a zone that exists keeps its ID, and its ports must be in the
// block of that ID.
func TestDryRunRefusesAPortOutsideTheBlock(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                     "import sites/*.caddy\n",
		"zones/web/site/site.container": "PublishPort=127.0.0.1:20000:80\n",
	})
	machine := statetest.Debian()
	// The zone was created when its ports were in the second block.
	machine.UserList = append(machine.UserList, state.User{Name: "hive-web", UID: 2001, GID: 2001})
	_, errOut, status := run(t, machine, "apply", "--all", "--dry-run", "--config", dir)
	want := `zones/web/site/site.container: PublishPort=127.0.0.1:20000:80: port 20000 is outside the block of the zone web, 20100-20199. Its user hive-web exists with ID 2001, and the ID gives the block. Check hive ports --zone web --next against the unchanged target config. Update PublishPort and any corresponding reverse_proxy together.`
	if status != 1 || !strings.Contains(errOut, want) {
		t.Errorf("status %d, stderr:\n%s", status, errOut)
	}

	machine = statetest.Debian()
	machine.UserList = append(machine.UserList, state.User{Name: "hive-web", UID: 999, GID: 999})
	_, errOut, status = run(t, machine, "apply", "--all", "--dry-run", "--config", dir)
	if status != 1 || !strings.Contains(errOut, "The user hive-web exists with ID 999, outside 2000-2999.") {
		t.Errorf("status %d, stderr:\n%s", status, errOut)
	}
}

// An app's file may open a port to the network: "PublishPort=0.0.0.0:...".
// The file is the declaration, and there is no other list. hive's part is
// to say it: one note for each such port at every dry run and at every
// apply, whether anything changes or not, and a mark in the port map.
func TestOpenPorts(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": publicCaddyfile,
		// Its site behind the web proxy, and SSH, finger and git, which
		// the home's router passes on to this machine.
		"zones/code/forge/forge.container": "[Container]\nContainerName=forge\nImage=registry.example/forge:main\n" +
			"PublishPort=127.0.0.1:20000:3000\nPublishPort=0.0.0.0:20001:2222\nPublishPort=0.0.0.0:20002:79\nPublishPort=0.0.0.0:20004:9418\n",
		"zones/code/forge/proxy.caddy":  "forge.example.com {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20000\n}\n",
		"zones/web/blog/blog.container": "[Container]\nContainerName=blog\nImage=registry.example/blog:main\nPublishPort=127.0.0.1:20100:8080\n",
	})
	shown := func(out, errOut string) string {
		return strings.ReplaceAll("--- stdout\n"+out+"--- stderr\n"+errOut, dir, "<config>")
	}
	const notes = `Notes
  zones/code/forge/forge.container: PublishPort=0.0.0.0:20001:2222: forge opens port 20001 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 2222 in its container.
  zones/code/forge/forge.container: PublishPort=0.0.0.0:20002:79: forge opens port 20002 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 79 in its container.
  zones/code/forge/forge.container: PublishPort=0.0.0.0:20004:9418: forge opens port 20004 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 9418 in its container.
`

	// A machine that hive never touched: the dry run, then the apply.
	f := statetest.Debian()
	out, errOut, status := run(t, f, "apply", "--all", "--dry-run", "--config", dir)
	if status != 0 || !strings.Contains(out, notes) || !strings.HasPrefix(out, "PREVIEW   HOST   No changes made.\n") {
		t.Errorf("the dry run: status %d, and it does not end with the notes:\n%s%s", status, out, errOut)
	}
	testkit.Golden(t, "dry-run-open-ports", shown(out, errOut))

	env, _ := asRoot(t, f, dir)
	out, errOut, status = runEnv(t, env, "apply", "--all")
	if status != 0 || !strings.Contains(out, "The machine matches the config.\n"+notes) {
		t.Errorf("the apply: status %d, and it does not say the notes after its changes:\n%s%s", status, out, errOut)
	}
	testkit.Golden(t, "apply-open-ports", shown(out, errOut))

	// The ports are in the config and nothing is new: the notes are there
	// all the same, at the apply and at the dry run.
	for _, args := range [][]string{{"apply", "--all"}, {"apply", "--all", "--dry-run"}} {
		out, errOut, status = runEnv(t, env, args...)
		prefix := "UNCHANGED   HOST   Configuration already installed.\n"
		if slices.Contains(args, "--dry-run") {
			prefix = "PREVIEW   HOST   No changes made.\nPreflight passed for nft, Quadlet and Caddy. DNS and live checks run during apply.\n"
		}
		if want := prefix + "Config folder: " + dir + "\nNothing to change.\n" + notes; status != 0 || errOut != "" || out != want {
			t.Errorf("hive %v with nothing to change: status %d, stderr %q, stdout:\n%s\nwant:\n%s", args, status, errOut, out, want)
		}
	}

	// The port map marks them, and a port is taken whatever its address:
	// the next free one is the gap between them.
	out, errOut, status = run(t, f, "ports", "--config", dir)
	want := "code: ports 20000-20099 (user hive-code, ID 2000)\n" +
		"  20000  forge, port 3000 in its container\n" +
		"  20001  forge, port 2222 in its container, open to the network (0.0.0.0)\n" +
		"  20002  forge, port 79 in its container, open to the network (0.0.0.0)\n" +
		"  20004  forge, port 9418 in its container, open to the network (0.0.0.0)\n" +
		"  next free: 20003\n" +
		"web: ports 20100-20199 (user hive-web, ID 2001)\n" +
		"  20100  blog, port 8080 in its container\n" +
		"  next free: 20101\n"
	if status != 0 || errOut != "" || out != want {
		t.Errorf("hive ports: status %d, stderr %q, stdout:\n%s\nwant:\n%s", status, errOut, out, want)
	}
	if out, _, status = run(t, f, "ports", "--zone", "code", "--next", "--config", dir); status != 0 || out != "20003\n" {
		t.Errorf("hive ports --zone code --next: status %d, stdout %q", status, out)
	}
}

// A port that is open to the network is a port of its zone like the others:
// it must be in the zone's block, and it counts for the zone's ID.
func TestOpenPortsStayInTheBlock(t *testing.T) {
	config := func(ports ...string) string {
		content := ""
		for _, port := range ports {
			content += "PublishPort=" + port + "\n"
		}
		return testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/code/forge/forge.container": content})
	}
	created := func(uid int) *state.Fake {
		f := statetest.Debian()
		f.UserList = append(f.UserList, state.User{Name: "hive-code", UID: uid, GID: uid})
		return f
	}
	refused := []struct {
		name    string
		machine *state.Fake
		dir     string
		want    string
	}{
		{"in another block than the zone's first port", statetest.Debian(), config("127.0.0.1:20000:3000", "0.0.0.0:20100:2222"),
			"zones/code/forge/forge.container: PublishPort=0.0.0.0:20100:2222: port 20100 is outside the block of the zone code, 20000-20099. A zone has one block of 100 ports"},
		{"the port itself, which the router could pass on as it is", statetest.Debian(), config("127.0.0.1:20000:3000", "0.0.0.0:22:2222"),
			"zones/code/forge/forge.container: PublishPort=0.0.0.0:22:2222: port 22 is not a port of the zones, which are 20000-32699."},
		{"outside the block of a zone that exists", created(2001), config("127.0.0.1:20100:3000", "0.0.0.0:20001:2222"),
			"zones/code/forge/forge.container: PublishPort=0.0.0.0:20001:2222: port 20001 is outside the block of the zone code, 20100-20199. Its user hive-code exists with ID 2001, and the ID gives the block."},
	}
	for _, tt := range refused {
		out, errOut, status := run(t, tt.machine, "apply", "--all", "--dry-run", "--config", tt.dir)
		if status != 1 || out != "" || !strings.Contains(errOut, tt.want) || !strings.Contains(errOut, "has 1 problem:") {
			t.Errorf("%s: status %d, stdout %q, stderr:\n%s", tt.name, status, out, errOut)
		}
	}

	// A zone whose only port is open to the network gets its ID from it.
	out, errOut, status := run(t, statetest.Debian(), "apply", "--all", "--dry-run", "--config", config("0.0.0.0:20300:2222"))
	if status != 0 || errOut != "" || !strings.Contains(out, "code: create the user hive-code, ID 2003") {
		t.Errorf("a zone whose only port is open: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
}

// A zone's ports give its ID: the config says which machine is built, not
// the order in which zones were added to it.
func TestTheSameConfigMakesTheSameMachine(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                 "import sites/*.caddy\n",
		"zones/zebra/a/a.container": "PublishPort=127.0.0.1:20000:80\n",
		"zones/apple/b/b.container": "PublishPort=127.0.0.1:20300:80\nPublishPort=127.0.0.1:20301:81\n",
	})
	out, errOut, status := run(t, statetest.Debian(), "apply", "--all", "--dry-run", "--config", dir)
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	for _, want := range []string{"apple: create the user hive-apple, ID 2003", "zebra: create the user hive-zebra, ID 2000"} {
		if !strings.Contains(out, want) {
			t.Errorf("the dry run does not say %q:\n%s", want, out)
		}
	}

	// Ports of two blocks in one zone, and a network that a file chooses.
	bad := testkit.Config(t, map[string]string{
		"Caddyfile":                 "import sites/*.caddy\n",
		"zones/web/a/a.container":   "PublishPort=127.0.0.1:20000:80\n",
		"zones/web/b/b.container":   "PublishPort=127.0.0.1:20100:80\n",
		"zones/host/c/c.container":  "Network=host\n",
		"zones/host/d/d.container":  "PodmanArgs=--network host\n",
		"zones/host/f/f.container":  "Network=pasta:-t,20150\n",
		"zones/host/g/g.container":  "Network=none\n",
		"zones/other/e/e.container": "PublishPort=127.0.0.1:8080:80\n",
	})
	out, errOut, status = run(t, statetest.Debian(), "apply", "--all", "--dry-run", "--config", bad)
	if status != 1 || out != "" {
		t.Errorf("status %d, stdout %q", status, out)
	}
	for _, want := range []string{
		"zones/host/c/c.container: Network=host: a container does not get the machine's own network",
		"zones/host/d/d.container: PodmanArgs=--network host: a container's network is not chosen through PodmanArgs=",
		"zones/host/f/f.container: Network=pasta:-t,20150: only Network=zone.network and Network=none are supported. Other values could join an unmanaged network or open ports that no PublishPort= line names.",
		"Nothing was changed.",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr does not say %q:\n%s", want, errOut)
		}
	}
	// The one Network= line that a file may have is no problem.
	if strings.Contains(errOut, "g.container") {
		t.Errorf("stderr names the file that says Network=none:\n%s", errOut)
	}
	// With the files themselves right, the ports are looked at.
	bad = testkit.Config(t, map[string]string{
		"Caddyfile":                 "import sites/*.caddy\n",
		"zones/web/a/a.container":   "PublishPort=127.0.0.1:20000:80\n",
		"zones/web/b/b.container":   "PublishPort=127.0.0.1:20100:80\n",
		"zones/other/e/e.container": "PublishPort=127.0.0.1:8080:80\n",
	})
	_, errOut, status = run(t, statetest.Debian(), "apply", "--all", "--dry-run", "--config", bad)
	for _, want := range []string{
		"zones/web/b/b.container: PublishPort=127.0.0.1:20100:80: port 20100 is outside the block of the zone web, 20000-20099.",
		"zones/other/e/e.container: PublishPort=127.0.0.1:8080:80: port 8080 is not a port of the zones, which are 20000-32699.",
	} {
		if status != 1 || !strings.Contains(errOut, want) {
			t.Errorf("status %d; stderr does not say %q:\n%s", status, want, errOut)
		}
	}
}

func TestSettingsFile(t *testing.T) {
	abs, err := filepath.Abs(fixture)
	if err != nil {
		t.Fatal(err)
	}
	try := func(content string, args ...string) (string, string, int) {
		var out, errOut bytes.Buffer
		path := filepath.Join(t.TempDir(), "hive.conf")
		if content != "" {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		status := Run(args, Env{Stdout: &out, Stderr: &errOut, SettingsPath: path, State: converged(t)})
		return out.String(), errOut.String(), status
	}

	out, errOut, status := try("config = "+abs+"\nowner = sam\ndns =\nmemory = 4G\n", "ports", "--zone", "shared", "--next")
	if status != 0 || out != "20002\n" || errOut != "" {
		t.Errorf("with a settings file: status %d, stdout %q, stderr %q", status, out, errOut)
	}
	// --config wins over the file, even a broken one.
	out, _, status = try("nonsense\n", "ports", "--zone", "shared", "--next", "--config", fixture)
	if status != 0 || out != "20002\n" {
		t.Errorf("with --config and a broken settings file: status %d, stdout %q", status, out)
	}
	_, errOut, status = try("", "ports")
	if status != 1 || !strings.Contains(errOut, "hive does not know where the config folder is") || !strings.Contains(errOut, "--config <folder>") {
		t.Errorf("without a settings file: status %d, stderr %q", status, errOut)
	}
	_, errOut, status = try("config = relative\n", "apply", "--all", "--dry-run")
	if status != 1 || !strings.Contains(errOut, "The settings of hive have 4 problems:") {
		t.Errorf("with a broken settings file: status %d, stderr %q", status, errOut)
	}
	_, errOut, status = try("config = /no/such/folder\nowner = sam\ndns =\nmemory = 4G\n", "ports")
	if status != 1 || !strings.Contains(errOut, "The config folder /no/such/folder does not exist or is not a folder.") {
		t.Errorf("with a folder that does not exist: status %d, stderr %q", status, errOut)
	}
}

func TestPorts(t *testing.T) {
	tests := []struct {
		name    string
		machine func(t *testing.T) *state.Fake
		args    []string
		want    string
	}{
		{
			name:    "the whole map",
			machine: converged,
			args:    []string{"ports"},
			want: "shared: ports 20000-20099 (user hive-shared, ID 2000)\n" +
				"  20000  demo-graph, port 6000 in its container\n" +
				"  20001  demo-clock, port 3000 in its container\n" +
				"  next free: 20002\n" +
				"sso: ports 20100-20199 (user hive-sso, ID 2001)\n" +
				"  20100  sso, port 4000 in its container\n" +
				"  next free: 20101\n",
		},
		{
			name:    "one zone",
			machine: converged,
			args:    []string{"ports", "--zone", "sso"},
			want: "sso: ports 20100-20199 (user hive-sso, ID 2001)\n" +
				"  20100  sso, port 4000 in its container\n" +
				"  next free: 20101\n",
		},
		{"the next free port", converged, []string{"ports", "--zone", "shared", "--next"}, "20002\n"},
		{"the option before the zone", converged, []string{"ports", "--next", "--zone", "sso"}, "20101\n"},
		{
			name:    "a zone that has no folder yet gets the next free ID",
			machine: converged,
			args:    []string{"ports", "--zone", "web"},
			want: "web: ports 20200-20299 (no folder zones/web yet; its user hive-web would get ID 2002)\n" +
				"  nothing is published\n" +
				"  next free: 20200\n",
		},
		{"the first port of a zone that has no folder yet", converged, []string{"ports", "--zone", "web", "--next"}, "20200\n"},
		{
			name:    "zones whose users are not created yet",
			machine: func(*testing.T) *state.Fake { return statetest.Debian() },
			args:    []string{"ports", "--zone", "sso"},
			want: "sso: ports 20100-20199 (user hive-sso, ID 2001, not created yet)\n" +
				"  20100  sso, port 4000 in its container\n" +
				"  next free: 20101\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errOut, status := run(t, tt.machine(t), append(tt.args, "--config", fixture)...)
			if status != 0 || errOut != "" {
				t.Errorf("status %d, stderr %q", status, errOut)
			}
			if out != tt.want {
				t.Errorf("stdout:\n got:\n%s\nwant:\n%s", out, tt.want)
			}
		})
	}
}

func TestPortsRefuses(t *testing.T) {
	_, errOut, status := run(t, converged(t), "ports", "--zone", "Web", "--config", fixture)
	if status != exitUsage || !strings.Contains(errOut, `Invalid --zone name "Web". Use lowercase letters`) {
		t.Errorf("a name that is no zone name: status %d, stderr %q", status, errOut)
	}

	// A zone whose block is full.
	var container strings.Builder
	for port := 20000; port <= 20099; port++ {
		fmt.Fprintf(&container, "PublishPort=127.0.0.1:%d:80\n", port)
	}
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                      "import sites/*.caddy\n",
		"zones/full/many/many.container": container.String(),
	})
	out, errOut, status := run(t, statetest.Debian(), "ports", "--zone", "full", "--next", "--config", dir)
	if status != 1 || out != "" || !strings.Contains(errOut, "The block of the zone full, 20000-20099, is full.") {
		t.Errorf("a full block: status %d, stdout %q, stderr %q", status, out, errOut)
	}

	// A new zone on a machine where every ID with a block of ports is taken.
	machine := statetest.Debian()
	for id := 2000; id <= 2126; id++ {
		machine.UserList = append(machine.UserList, state.User{Name: fmt.Sprintf("other%d", id), UID: id, GID: id})
	}
	empty := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/.gitkeep": ""})
	_, errOut, status = run(t, machine, "ports", "--zone", "web", "--config", empty)
	if status != 1 || !strings.Contains(errOut, "has no block of ports") {
		t.Errorf("no block left: status %d, stderr %q", status, errOut)
	}

	// A config with problems has no port map.
	bad := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/web/a/a.container": "PublishPort=80\n"})
	out, errOut, status = run(t, nil, "ports", "--config", bad)
	if status != 1 || out != "" || !strings.Contains(errOut, "has 1 problem:") {
		t.Errorf("a broken config: status %d, stdout %q, stderr %q", status, out, errOut)
	}
}

// A zone without a folder is shown the first block that no zone of the
// config and no user of the machine has, whatever its name.
func TestPortsOfANewZone(t *testing.T) {
	out, errOut, status := run(t, statetest.Debian(), "ports", "--zone", "alpha", "--config", fixture)
	wantOut := "alpha: ports 20200-20299 (no folder zones/alpha yet; its user hive-alpha would get ID 2002)\n" +
		"  nothing is published\n" +
		"  next free: 20200\n"
	if status != 0 || errOut != "" || out != wantOut {
		t.Errorf("status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
}

// Only a zone that publishes nothing has an ID that depends on the order of
// the names. A new name that sorts before it would take its ID; the answer
// says so.
func TestPortsOfANewZoneThatMovesAnother(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                        "import sites/*.caddy\n",
		"zones/web/site/site.container":    "PublishPort=127.0.0.1:20000:80\n",
		"zones/worker/work/work.container": "Image=x\n",
	})
	out, errOut, status := run(t, statetest.Debian(), "ports", "--zone", "alpha", "--config", dir)
	if status != 0 {
		t.Errorf("status %d", status)
	}
	wantOut := "alpha: ports 20100-20199 (no folder zones/alpha yet; its user hive-alpha would get ID 2001)\n" +
		"  nothing is published\n" +
		"  next free: 20100\n"
	if out != wantOut {
		t.Errorf("stdout:\n%s", out)
	}
	want := "Careful: the zone worker is not created yet and publishes no port, so its ID is the first free one, in the order of the names. With a folder zones/alpha, worker would get ID 2002 and the ports 20200-20299."
	if !strings.Contains(errOut, want) || strings.Contains(errOut, "the zone web") {
		t.Errorf("stderr does not say %q, or names a zone that cannot move:\n%s", want, errOut)
	}
	// A name that sorts last moves nobody.
	_, errOut, _ = run(t, statetest.Debian(), "ports", "--zone", "zeta", "--config", dir)
	if errOut != "" {
		t.Errorf("stderr for a zone that moves nobody: %q", errOut)
	}
	// Nor does any name once the zone is created.
	machine := statetest.Debian()
	machine.UserList = append(machine.UserList, state.User{Name: "hive-worker", UID: 2001, GID: 2001})
	out, errOut, _ = run(t, machine, "ports", "--zone", "alpha", "--config", dir)
	if errOut != "" || !strings.HasPrefix(out, "alpha: ports 20200-20299 ") {
		t.Errorf("with worker created: stdout %q, stderr %q", out, errOut)
	}
}

func TestPortsWithNoZones(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/.gitkeep": ""})
	out, _, status := run(t, statetest.Debian(), "ports", "--config", dir)
	if status != 0 || out != "There are no zones: "+dir+"/zones is empty.\n" {
		t.Errorf("status %d, stdout %q", status, out)
	}
}

// listEnv is the surroundings of "hive list": a machine to read the users
// of, and something that reads the proxy's files as Caddy would.
func listEnv(t *testing.T, machine state.Reader) Env {
	t.Helper()
	return Env{State: machine, SettingsPath: settingsFor(t, t.TempDir()), Adapt: proxytest.Adapt}
}

// "hive list" shows the zones and apps of the config folder: what the files
// say, whatever the machine has. So the list is the same on a machine where
// everything runs and on one where no zone is created yet.
func TestList(t *testing.T) {
	const whole = "ZONE    APP         IMAGE                             PORT   HOSTNAME\n" +
		"shared  demo-clock  registry.example/demo-clock:main  20001  demo-clock.example.com\n" +
		"shared  demo-graph  registry.example/demo-graph:main  20000  demo-graph.example.com\n" +
		"sso     sso         registry.example/sso:main         20100  sso.example.com\n" +
		"sso     worker      registry.example/worker:main      -      -\n"
	tests := []struct {
		name    string
		machine func(t *testing.T) *state.Fake
		args    []string
		want    string
	}{
		{"every zone", converged, []string{"list"}, whole},
		{"before any zone is created", func(*testing.T) *state.Fake { return statetest.Debian() }, []string{"list"}, whole},
		{
			name:    "one zone",
			machine: converged,
			args:    []string{"list", "--zone", "sso"},
			want: "ZONE  APP     IMAGE                         PORT   HOSTNAME\n" +
				"sso   sso     registry.example/sso:main     20100  sso.example.com\n" +
				"sso   worker  registry.example/worker:main  -      -\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, errOut, status := runEnv(t, listEnv(t, tt.machine(t)), append(tt.args, "--config", fixture)...)
			if status != 0 || errOut != "" {
				t.Errorf("status %d, stderr %q", status, errOut)
			}
			if out != tt.want {
				t.Errorf("stdout:\n got:\n%s\nwant:\n%s", out, tt.want)
			}
		})
	}

	// Without --config, the folder is the one that the settings name.
	env := listEnv(t, converged(t))
	env.SettingsPath = settingsFor(t, fixture)
	if out, errOut, status := runEnv(t, env, "list"); status != 0 || errOut != "" || out != whole {
		t.Errorf("with the folder of the settings: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
}

// Shared fields keep the same names as in "hive status --json".
func TestListJSON(t *testing.T) {
	out, errOut, status := runEnv(t, listEnv(t, converged(t)), "list", "--zone", "sso", "--json", "--config", fixture)
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	const want = `{
  "config": "<config>",
  "hostnamesComplete": true,
  "ok": true,
  "outcome": "completed",
  "portsProvisional": false,
  "source": "declared",
  "zones": [
    {
      "name": "sso",
      "apps": [
        {
          "name": "sso",
          "zone": "sso",
          "image": "registry.example/sso:main",
          "autoUpdate": "",
          "ports": [
            {
              "address": "127.0.0.1",
              "host": 20100,
              "container": 4000
            }
          ],
          "hasProxyFile": true,
          "hostnames": [
            "sso.example.com"
          ]
        },
        {
          "name": "worker",
          "zone": "sso",
          "image": "registry.example/worker:main",
          "autoUpdate": "",
          "ports": [],
          "hasProxyFile": false,
          "hostnames": []
        }
      ]
    }
  ]
}
`
	if out != want {
		t.Errorf("stdout:\n%s\nwant:\n%s", out, want)
	}

	// Coverage and declared update policy belong to the listing alone.
	var listing, picture any
	if err := json.Unmarshal([]byte(out), &listing); err != nil {
		t.Fatal(err)
	}
	shown, err := json.Marshal(look.Status{Zones: []look.Zone{{Apps: []look.App{{Ports: []config.Port{{}}}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(shown, &picture); err != nil {
		t.Fatal(err)
	}
	var same func(where string, listed, shown any)
	same = func(where string, listed, shown any) {
		switch listed := listed.(type) {
		case map[string]any:
			shown, _ := shown.(map[string]any)
			for name, value := range listed {
				switch where + name {
				case "ok", "outcome", "source", "portsProvisional", "hostnamesComplete", "zones.apps.autoUpdate", "zones.apps.hasProxyFile":
					continue
				}
				if _, has := shown[name]; !has {
					t.Errorf("hive list --json has %s%s, which hive status --json does not have", where, name)
				}
				same(where+name+".", value, shown[name])
			}
		case []any:
			if shown, _ := shown.([]any); len(listed) > 0 && len(shown) > 0 {
				same(where, listed[0], shown[0])
			}
		}
	}
	same("", listing, picture)

	// A folder without a zone is a document without a zone, not a sentence.
	empty := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n", "zones/.gitkeep": ""})
	out, _, status = runEnv(t, listEnv(t, statetest.Debian()), "list", "--json", "--config", empty)
	var l look.Listing
	if status != 0 || json.Unmarshal([]byte(out), &l) != nil || l.Config != empty || !l.HostnamesComplete || l.Zones == nil || len(l.Zones) != 0 {
		t.Errorf("an empty folder: status %d, stdout:\n%s", status, out)
	}
}

// What the list says of the ports is what "hive status" says, in the same
// cell: the ports that an app's file opens to the network come after the
// word "open:". An app without a site has "-" for its hostname, a file
// without an Image= line "-" for its image, and a zone without an app is
// one line.
func TestListOpenPortsAndWhatIsMissing(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": publicCaddyfile,
		"zones/code/forge/forge.container": "[Container]\nContainerName=forge\nImage=registry.example/forge:main\n" +
			"PublishPort=127.0.0.1:20100:3000\nPublishPort=0.0.0.0:20101:2222\nPublishPort=0.0.0.0:20102:79\nPublishPort=0.0.0.0:20103:9418\n",
		"zones/code/forge/proxy.caddy": "forge.example.com, git.example.com {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20100\n}\n",
		// Only a port that is open to the network, and no site.
		"zones/code/gate/gate.container": "[Container]\nImage=registry.example/gate@sha256:0123abcd\nPublishPort=0.0.0.0:20104:22\n",
		"zones/later/.gitkeep":           "",
		// No site, and a file that names no image.
		"zones/web/blog/blog.container": "[Container]\nContainerName=blog\nPublishPort=127.0.0.1:20200:8080\n",
	})
	out, errOut, status := runEnv(t, listEnv(t, statetest.Debian()), "list", "--config", dir)
	want := "ZONE   APP    IMAGE                                  PORT                          HOSTNAME\n" +
		"code   forge  registry.example/forge:main            20100 open:20101,20102,20103  forge.example.com,git.example.com\n" +
		"code   gate   registry.example/gate@sha256:0123abcd  open:20104                    -\n" +
		"later  -      -                                      -                             -\n" +
		"web    blog   -                                      20200                         -\n"
	if status != 0 || errOut != "" || out != want {
		t.Errorf("status %d, stderr %q, stdout:\n%s\nwant:\n%s", status, errOut, out, want)
	}
}

// A hostname under the suffix that the settings call private is marked, in
// the table and for programs. Before enabling the suffix, both sites are public.
func TestListMarksPrivateHostnames(t *testing.T) {
	const site = "zones/home/notes/proxy.caddy"
	const routes = "notes.home.example.com {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20000\n}\n" +
		"notes.example.com {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20000\n}\n"
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": "{\n\torder abort first\n}\n" + proxytest.InternalSnippet + "(private) {\n\t@private_elsewhere not vars {http.request.local.host} 100.64.0.2\n\tabort @private_elsewhere\n}\n" +
			"*.home.example.com {\n\ttls internal\n\tabort\n}\nimport sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n",
		"zones/home/notes/notes.container": "[Container]\nContainerName=notes\nImage=registry.example/notes:main\nPublishPort=127.0.0.1:20000:8080\n",
		site:                               routes,
	})
	env := listEnv(t, statetest.Debian())
	const plain = "ZONE  APP    IMAGE                        PORT   HOSTNAME\n" +
		"home  notes  registry.example/notes:main  20000  notes.example.com,notes.home.example.com\n"
	if out, errOut, status := runEnv(t, env, "list", "--config", dir); status != 0 || errOut != "" || out != plain {
		t.Errorf("without the line: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	settings, err := os.ReadFile(env.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(env.SettingsPath, append(settings, "private = home.example.com\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, site), []byte(strings.Replace(routes, "import hive_internal", "import private", 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	out, errOut, status := runEnv(t, env, "list", "--config", dir)
	if want := strings.Replace(plain, "notes.home.example.com\n", "notes.home.example.com (private)\n", 1); status != 0 || errOut != "" || out != want {
		t.Errorf("with the line: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	out, _, _ = runEnv(t, env, "list", "--json", "--config", dir)
	testkit.Wants(t, "hive list --json", strings.Join(strings.Fields(out), " "), `"hostnames": [ "notes.example.com", "notes.home.example.com" ], "privateHostnames": [ "notes.home.example.com" ]`)
}

// A name with no zone of that name is refused with the zones that there
// are, as "hive status" refuses an app that there is not. Nothing is listed.
func TestListRefuses(t *testing.T) {
	out, errOut, status := runEnv(t, listEnv(t, converged(t)), "list", "--zone", "web", "--config", fixture)
	if want := "There is no zone web in <config>. The zones are: shared, sso.\n"; status != 1 || out != "" || errOut != want {
		t.Errorf("a zone that there is not: status %d, stdout %q, stderr %q", status, out, errOut)
	}
	// An app's name is not a zone's.
	if _, errOut, status = runEnv(t, listEnv(t, converged(t)), "list", "--zone", "worker", "--config", fixture); status != 1 || !strings.Contains(errOut, "worker is an app in sso.") {
		t.Errorf("the name of an app: status %d, stderr %q", status, errOut)
	}
	out, errOut, status = runEnv(t, listEnv(t, converged(t)), "list", "--zone", "Web", "--config", fixture)
	if status != exitUsage || out != "" || !strings.Contains(errOut, `Invalid --zone name "Web". Use lowercase letters`) {
		t.Errorf("a name that is no zone name: status %d, stdout %q, stderr %q", status, out, errOut)
	}
	empty := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/.gitkeep": ""})
	if _, errOut, status = runEnv(t, listEnv(t, statetest.Debian()), "list", "--zone", "web", "--config", empty); status != 1 || errOut != "There is no zone web in "+empty+". The config has no zone.\n" {
		t.Errorf("a zone of an empty folder: status %d, stderr %q", status, errOut)
	}

	// A config with problems is not listed, in part or in whole: what
	// "hive ports" says of it is said here too. The machine is nil: such a
	// config is never compared with it.
	bad := testkit.Config(t, map[string]string{
		"Caddyfile":                   "import sites/*.caddy\n",
		"zones/web/a/a.container":     "Image=registry.example/a:main\nPublishPort=80\n",
		"zones/web/b/b.container":     "Image=registry.example/b:main\n",
		"zones/other/c/c.container":   "Image=registry.example/c:main\n",
		"zones/other/c/notes-on-c.md": "",
	})
	for _, args := range [][]string{{"list"}, {"list", "--zone", "other"}, {"list", "--json"}} {
		out, errOut, status = runEnv(t, listEnv(t, nil), append(args, "--config", bad)...)
		_, portsErr, _ := run(t, nil, "ports", "--config", bad)
		if slices.Contains(args, "--json") {
			var reply struct {
				OK             bool
				Outcome, Error string
			}
			if status != exitRefused || errOut != "" || json.Unmarshal([]byte(out), &reply) != nil || reply.OK || reply.Outcome != "refused" || reply.Error != strings.TrimSpace(portsErr) {
				t.Errorf("hive list failure did not preserve the config problems: %d %q %q", status, out, errOut)
			}
			continue
		}
		if status != 1 || out != "" || errOut != portsErr || !strings.Contains(errOut, "The config in "+bad+" has 2 problems:\n") || !strings.HasSuffix(errOut, "Nothing was changed.\n") {
			t.Errorf("hive %v with a broken config: status %d, stdout %q, stderr:\n%s\nand hive ports says:\n%s", args, status, out, errOut, portsErr)
		}
	}
	// So is a config that the machine's users make impossible.
	dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/web/site/site.container": "PublishPort=127.0.0.1:20000:80\n"})
	machine := statetest.Debian()
	machine.UserList = append(machine.UserList, state.User{Name: "hive-web", UID: 2001, GID: 2001})
	if out, errOut, status = runEnv(t, listEnv(t, machine), "list", "--config", dir); status != 1 || out != "" || !strings.Contains(errOut, "port 20000 is outside the block of the zone web, 20100-20199.") {
		t.Errorf("a port outside the block of a zone that exists: status %d, stdout %q, stderr %q", status, out, errOut)
	}
}

func TestListWithNoZones(t *testing.T) {
	dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", "zones/.gitkeep": ""})
	out, errOut, status := runEnv(t, listEnv(t, statetest.Debian()), "list", "--config", dir)
	if status != 0 || errOut != "" || out != "There are no zones: "+dir+"/zones is empty.\n" {
		t.Errorf("status %d, stderr %q, stdout %q", status, errOut, out)
	}
}

// "hive list" asks nobody. Where hive's service is not set up it works and
// says nothing about it; where the service is there, it is not asked: no
// connection is made to its socket.
func TestListDoesNotAskTheService(t *testing.T) {
	want, _, _ := runEnv(t, listEnv(t, converged(t)), "list", "--config", fixture)

	env := listEnv(t, converged(t))
	env.Socket = filepath.Join(t.TempDir(), "hive.sock")
	if out, errOut, status := runEnv(t, env, "list", "--config", fixture); status != 0 || errOut != "" || out != want || !strings.Contains(out, "demo-clock.example.com") {
		t.Errorf("with no socket: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}

	// A socket that listens, as the service's does. A command that asked
	// the service would be waiting in its queue.
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: env.Socket, Net: "unix"})
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	for _, args := range [][]string{{"list"}, {"list", "--zone", "sso"}, {"list", "--json"}} {
		if _, errOut, status := runEnv(t, env, append(args, "--config", fixture)...); status != 0 || errOut != "" {
			t.Errorf("hive %v next to a service: status %d, stderr %q", args, status, errOut)
		}
	}
	// Nor is it asked for what the command refuses.
	if _, errOut, status := runEnv(t, env, "list", "--zone", "web", "--config", fixture); status != 1 || !strings.HasPrefix(errOut, "There is no zone web in ") {
		t.Errorf("hive list web next to a service: status %d, stderr %q", status, errOut)
	}
	listener.SetDeadline(time.Now().Add(100 * time.Millisecond))
	if conn, err := listener.Accept(); err == nil {
		conn.Close()
		t.Error("hive list made a connection to the socket of hive's service")
	}
	// The test would see one: "hive status" asks the service.
	done := make(chan int, 1)
	go func() {
		var out, errOut bytes.Buffer
		done <- Run([]string{"status"}, Env{Stdout: &out, Stderr: &errOut, Socket: env.Socket, SettingsPath: env.SettingsPath})
	}()
	listener.SetDeadline(time.Now().Add(10 * time.Second))
	conn, err := listener.Accept()
	if err != nil {
		t.Fatalf("hive status made no connection to the socket: %v", err)
	}
	conn.Close()
	listener.Close()
	if status := <-done; status != 1 {
		t.Errorf("hive status, whose service hung up: status %d", status)
	}
}

// The hostnames are read by Caddy. Where it cannot be asked, the list is
// shown without them and says so; where it finds a problem in the proxy's
// files, send the reader to validation of the same configuration folder.
func TestListWithoutTheHostnames(t *testing.T) {
	const without = "ZONE    APP         IMAGE                             PORT   HOSTNAME\n" +
		"shared  demo-clock  registry.example/demo-clock:main  20001  ?\n" +
		"shared  demo-graph  registry.example/demo-graph:main  20000  ?\n" +
		"sso     sso         registry.example/sso:main         20100  ?\n" +
		"sso     worker      registry.example/worker:main      -      -\n" +
		"\nThe hostnames are not shown: Caddy could not be asked how it reads the proxy's files: "
	env := listEnv(t, converged(t))
	env.Adapt = func(proxy.Set) ([]byte, error) { return nil, errors.New("could not run /usr/bin/caddy: no such file") }
	if out, errOut, status := runEnv(t, env, "list", "--config", fixture); status != 0 || errOut != "" || out != without+"could not run /usr/bin/caddy: no such file\n" {
		t.Errorf("without Caddy: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	env.Adapt = nil
	if out, errOut, status := runEnv(t, env, "list", "--config", fixture); status != 0 || errOut != "" || out != without+"this hive cannot ask Caddy\n" {
		t.Errorf("with nothing to ask Caddy with: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	out, _, status := runEnv(t, env, "list", "--json", "--config", fixture)
	if status != 0 || !strings.Contains(out, `"hostnamesComplete": false`) || !strings.Contains(out, `"hostnames": []`) || !strings.Contains(out, `"notes": [`+"\n    \"The hostnames are not shown: ") {
		t.Errorf("--json without Caddy: status %d, stdout:\n%s", status, out)
	}

	// Two apps with one hostname: Caddy refuses the files together.
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":               publicCaddyfile,
		"zones/web/a/a.container": "Image=registry.example/a:main\nPublishPort=127.0.0.1:20000:80\n",
		"zones/web/a/proxy.caddy": "one.example.com {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20000\n}\n",
		"zones/web/b/b.container": "Image=registry.example/b:main\nPublishPort=127.0.0.1:20001:80\n",
		"zones/web/b/proxy.caddy": "one.example.com {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20001\n}\n",
	})
	out, errOut, status := runEnv(t, listEnv(t, statetest.Debian()), "list", "--config", dir)
	if status != 0 || errOut != "" || !strings.HasSuffix(out, "To see the route errors, run hive validate --config "+draftArgument(dir)+"\n") || strings.Contains(out, "hive check") {
		t.Errorf("a hostname with two owners: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	out, _, status = runEnv(t, listEnv(t, statetest.Debian()), "list", "--json", "--config", dir)
	if status != 0 || !strings.Contains(out, `"hostnamesComplete": false`) || !strings.Contains(out, `"portsProvisional": false`) || !strings.Contains(out, "hive validate --config "+draftArgument(dir)) || strings.Contains(out, "hive check") {
		t.Errorf("proxy conflicts must affect only route coverage: %d %s", status, out)
	}
}

// "hive apply" for real, on fake machines. What is printed is kept in golden
// files; the machine is looked at afterwards.
func TestApply(t *testing.T) {
	tests := []struct {
		name    string
		machine func(t *testing.T) *state.Fake
		// arrange makes the machine's tools refuse, or changes fail.
		arrange func(m *statetest.Machine)
		status  int
		// changed says whether the machine may differ afterwards.
		changed bool
		// checks stands in for "hive check" at the end of the apply.
		checks func(fresh []string, compared *diff.Result) (look.Report, error)
	}{
		{name: "apply-fresh", machine: fresh, changed: true},
		{name: "apply-nothing", machine: func(t *testing.T) *state.Fake {
			// What a first apply left.
			f := fresh(t)
			env, _ := asRoot(t, f, fixture)
			if _, errOut, status := runEnv(t, env, "apply", "--all"); status != 0 {
				t.Fatalf("the first apply failed: %s", errOut)
			}
			return f
		}},
		{
			// The checks that end an apply: one line when all hold.
			name:    "apply-checked",
			machine: fresh,
			arrange: func(m *statetest.Machine) { m.Fresh = []string{"sso.example.com", "demo-clock.example.com"} },
			checks: func(fresh []string, _ *diff.Result) (look.Report, error) {
				report := look.Report{}
				report.Add("proxy", "caddy.service, the web proxy, is running and enabled", "")
				report.Add("sso/sso", "the hostnames that are new were "+strings.Join(fresh, " and "), "")
				report.Close()
				return report, nil
			},
			changed: true,
		},
		{
			// The machine matches the config, and something does not work:
			// only what does not hold is shown, and the status says it.
			name:    "apply-a-check-fails",
			machine: converged,
			checks: func([]string, *diff.Result) (look.Report, error) {
				report := look.Report{}
				report.Add("firewall", "the zones' table is loaded", "")
				report.Add("proxy", "caddy.service, the web proxy, is running and enabled", "caddy.service is not running: no site is served. hive does not start it. Run: sudo systemctl enable --now caddy")
				report.Add("sso/sso", "https://sso.example.com answers on this machine (port 443) with a valid certificate for its name", "")
				report.Close()
				return report, nil
			},
			status: 1,
		},
		{
			// Caddy takes the files in its check and refuses them when it is
			// told to read them: nothing of the proxy's is changed.
			name: "apply-caddy-refuses-at-the-reload",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.Nodes["/etc/caddy/sites/sso.caddy"].Content = []byte("what an earlier apply installed\n")
				return f
			},
			arrange: func(m *statetest.Machine) {
				m.RefuseReload = "Caddy did not confirm the reload: loading new config: http app module: start: listening on :22: listen tcp :22: bind: address already in use\nThe previous files are back in /etc/caddy. Verify the live routes and check the pending reload."
			},
			checks: func([]string, *diff.Result) (look.Report, error) {
				return look.Report{}, errors.New("the checks were run after an apply that failed")
			},
			status: 1,
		},
		{
			// A hostname that is new and does not resolve: refused before
			// anything changes.
			name:    "apply-refused-for-a-hostname",
			machine: fresh,
			arrange: func(m *statetest.Machine) {
				m.Refusals = []string{"The new hostname sso.example.com does not resolve (no such name). Caddy would ask for its certificate at once, and Let's Encrypt limits failed attempts per hostname. Create its DNS record first. To give it to Caddy all the same: hive apply --no-dns-check"}
			},
			status: 1,
		},
		{
			// A zone whose folder is gone is named and left alone.
			name: "apply-notes",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.UserList = append(f.UserList, state.User{Name: "hive-old", UID: 2005, GID: 2005})
				delete(f.ZoneUnits, state.ZoneUnitKey(2000, "demo-clock.service"))
				return f
			},
			changed: true,
		},
		{
			name: "apply-refused-by-the-machine",
			machine: func(t *testing.T) *state.Fake {
				f := fresh(t)
				f.Remove("/etc/hive/secrets/sso/.env")
				return f
			},
			status: 1,
		},
		{
			name:    "apply-refused-by-a-tool",
			machine: fresh,
			arrange: func(m *statetest.Machine) {
				m.Refusals = []string{"Quadlet refuses a .container file of the zone shared: demo-clock.container: unsupported key 'Imaeg' in group 'Container'"}
			},
			status: 1,
		},
		{
			name:    "apply-a-unit-does-not-start",
			machine: fresh,
			arrange: func(m *statetest.Machine) {
				m.Fail["shared: (re)start demo-clock.service with the new settings"] = "Job for demo-clock.service failed because the control process exited with error code."
			},
			status:  1,
			changed: true,
		},
		{
			name:    "apply-stops-at-a-failure",
			machine: fresh,
			arrange: func(m *statetest.Machine) {
				m.Fail["shared: create the user hive-shared, ID 2000"] = "useradd failed with status 1: useradd: cannot lock /etc/passwd; try again later."
			},
			status:  1,
			changed: true,
		},
		{
			// As after the firewall unit was stopped, and one app is broken.
			name: "apply-a-unit-does-not-come-up",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.Units["user@2001.service"] = state.Unit{}
				delete(f.ZoneUnits, state.ZoneUnitKey(2001, "sso.service"))
				delete(f.ZoneUnits, state.ZoneUnitKey(2001, "worker.service"))
				return f
			},
			arrange: func(m *statetest.Machine) { m.Down[state.ZoneUnitKey(2001, "worker.service")] = true },
			status:  1,
			changed: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.machine(t)
			env, m := asRoot(t, f, fixture)
			if tt.arrange != nil {
				tt.arrange(m)
			}
			env.Checks = tt.checks
			before := snapshot(f)
			out, errOut, status := runEnv(t, env, "apply", "--all")
			if status != tt.status {
				t.Errorf("status %d, want %d", status, tt.status)
			}
			testkit.Golden(t, tt.name, "--- stdout\n"+out+"--- stderr\n"+errOut)
			if after := snapshot(f); !tt.changed && !reflect.DeepEqual(before, after) {
				t.Error("the machine was changed")
			}
		})
	}
}

// The exit code alone cannot say whether the host partly changed or
// already matches the configuration but failed a final health check.
func TestApplyJSONAfterFailure(t *testing.T) {
	for _, step := range []string{"change", "checks"} {
		t.Run(step, func(t *testing.T) {
			env, m := asRoot(t, fresh(t), fixture)
			if step == "change" {
				m.Fail["shared: (re)start demo-clock.service with the new settings"] = "private native diagnostic"
			} else {
				env.Checks = func([]string, *diff.Result) (look.Report, error) {
					return look.Report{}, errors.New("private native diagnostic")
				}
			}
			out, diag, code := runEnv(t, env, "apply", "--all", "--json")
			var r struct {
				OK                           *bool
				Code, Outcome, Scope, Checks string
				Made, Failed                 int
				Next                         []suggestion
			}
			if err := json.Unmarshal([]byte(out), &r); err != nil || code != exitRefused || r.OK == nil || *r.OK ||
				r.Made == 0 || r.Scope != "all" || !strings.Contains(diag, "private native diagnostic") || strings.Contains(out, "private native diagnostic") {
				t.Fatal(err, code, out, diag)
			}
			if step == "change" {
				if r.Outcome != "partial" || r.Code != "apply_failed" || r.Failed != 1 || r.Checks != "skipped" ||
					len(r.Next) != 3 || r.Next[0].Command != "hive status --app demo-clock" ||
					r.Next[1].Command != "hive logs --app demo-clock -n 50" || r.Next[2].Command != "hive apply --all --dry-run" {
					t.Fatal(out)
				}
			} else if r.Outcome != "applied" || r.Code != "verification_failed" || r.Checks != "unavailable" ||
				r.Failed != 0 || len(r.Next) != 1 || r.Next[0].Command != "hive check" {
				t.Fatal(out)
			}
			for _, next := range r.Next {
				if next.Purpose == "" {
					t.Fatal("unexplained next action", next)
				}
			}
		})
	}
}

// The checks that end an apply are given the comparison that the apply
// ended on: the one it began with when there was nothing to change, and the
// one it made after its changes. They do not compare the machine again.
func TestApplyGivesItsChecksItsLastComparison(t *testing.T) {
	for _, tt := range []struct {
		name    string
		machine func(t *testing.T) *state.Fake
	}{
		{"nothing to change", converged},
		{"after its changes", fresh},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env, _ := asRoot(t, tt.machine(t), fixture)
			called := 0
			env.Checks = func(_ []string, compared *diff.Result) (look.Report, error) {
				called++
				switch {
				case compared == nil:
					t.Error("the checks were given no comparison")
				case len(compared.Changes) != 0 || len(compared.Refusals) != 0:
					t.Errorf("the checks were given a comparison with %d changes and %d refusals, want the one of a machine that matches", len(compared.Changes), len(compared.Refusals))
				}
				report := look.Report{}
				report.Close()
				return report, nil
			}
			if _, errOut, status := runEnv(t, env, "apply", "--all"); status != 0 {
				t.Fatalf("status %d: %s", status, errOut)
			}
			if called != 1 {
				t.Errorf("the checks ran %d times, want once", called)
			}
		})
	}
}

// A second apply finds nothing to do and does nothing.
func TestApplyTwice(t *testing.T) {
	f := fresh(t)
	env, m := asRoot(t, f, fixture)
	if _, errOut, status := runEnv(t, env, "apply", "--all"); status != 0 {
		t.Fatalf("the first apply: status %d, stderr:\n%s", status, errOut)
	}
	done := len(m.Done)
	if done == 0 {
		t.Fatal("the first apply did nothing")
	}
	out, errOut, status := runEnv(t, env, "apply", "--all")
	if status != 0 || errOut != "" || !strings.Contains(out, "Nothing to change.\n") {
		t.Errorf("the second apply: status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	if len(m.Done) != done {
		t.Errorf("the second apply carried out %d changes", len(m.Done)-done)
	}
}

// hive reads the owner's secret files and login files, to compare them with
// what the zones have. Nothing of what they hold is ever printed: not in the
// list of changes, not in a refusal, not when storing one fails. (Every
// other test of this package looks at its output the same way: runEnv.)
func TestNothingPrintedHoldsASecret(t *testing.T) {
	const env, login = "/etc/hive/secrets/sso/.env", "/etc/hive/registry/sso.json"
	tests := []struct {
		name    string
		machine func(t *testing.T) *state.Fake
		arrange func(m *statetest.Machine)
		says    string
	}{
		{name: "a first apply", machine: fresh, says: "sso: store the secret sso:.env in the zone's store, from " + env},
		{
			name: "a secret that has changed",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.PutFile(env, 0o600, 0, 0, []byte("PASSWORD="+statetest.SecretContent+"-2\n"))
				return f
			},
			says: "sso: store the secret sso:.env again: " + env + " has changed",
		},
		{
			name:    "storing a secret fails",
			machine: fresh,
			arrange: func(m *statetest.Machine) {
				m.Fail["sso: store the secret sso:.env in the zone's store, from "+env] = "systemd-run failed with status 125: Error: creating secret"
			},
			says: "FAILED: sso: store the secret sso:.env",
		},
		{
			name: "a secret file that is too large",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.PutFile(env, 0o600, 0, 0, []byte(strings.Repeat(statetest.SecretContent+"\n", 20000)))
				return f
			},
			says: "the file " + env + " has 580000 bytes. Podman stores a secret of 1 to 511999 bytes.",
		},
		{
			name: "a login file that is a bare token",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.PutFile(login, 0o600, 0, 0, []byte(statetest.LoginAuth+"\n"))
				return f
			},
			says: login + " is not a login file as Podman writes it",
		},
		{
			name: "a login file that has changed",
			machine: func(t *testing.T) *state.Fake {
				f := converged(t)
				f.PutFile(login, 0o600, 0, 0, []byte(`{"auths":{"other.example":{"auth":"`+statetest.LoginAuth+`"}}}`))
				return f
			},
			says: "sso: replace its login to the registries: " + login + " differs",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := tt.machine(t)
			// runEnv fails the test if a secret is printed.
			out, errOut, _ := run(t, f, "apply", "--all", "--dry-run", "--config", fixture)
			env, m := asRoot(t, f, fixture)
			if tt.arrange != nil {
				tt.arrange(m)
			} else if !strings.Contains(out+errOut, tt.says) {
				t.Errorf("the dry run does not say %q:\n%s%s", tt.says, out, errOut)
			}
			out, errOut, _ = runEnv(t, env, "apply", "--all")
			if !strings.Contains(out+errOut, tt.says) {
				t.Errorf("the apply does not say %q:\n%s%s", tt.says, out, errOut)
			}
		})
	}
}

// --no-dns-check reaches the check of the proxy's files, and only there: a
// dry run does not ask the DNS, and says so.
func TestNoDNSCheck(t *testing.T) {
	f := fresh(t)
	env, m := asRoot(t, f, fixture)
	if _, errOut, status := runEnv(t, env, "apply", "--all"); status != 0 || m.Options.NoDNSCheck {
		t.Fatalf("hive apply: status %d, the DNS left out: %v\n%s", status, m.Options.NoDNSCheck, errOut)
	}
	if _, errOut, status := runEnv(t, env, "apply", "--all", "--no-dns-check"); status != 0 || !m.Options.NoDNSCheck {
		t.Fatalf("hive apply --no-dns-check: status %d, the DNS left out: %v\n%s", status, m.Options.NoDNSCheck, errOut)
	}
	checked := m.Checked
	_, errOut, status := runEnv(t, env, "apply", "--all", "--dry-run", "--no-dns-check")
	if status != 2 || !strings.Contains(errOut, "--no-dns-check goes with a real apply: a dry run does not ask the DNS.") || m.Checked != checked {
		t.Errorf("hive apply --all --dry-run --no-dns-check: status %d\n%s", status, errOut)
	}
	for _, verb := range []string{"prune", "status", "check"} {
		if _, errOut, status := runEnv(t, env, verb, "--no-dns-check"); status != 2 || !strings.Contains(errOut, "hive "+verb+" has no option --no-dns-check") {
			t.Errorf("hive %s --no-dns-check: status %d\n%s", verb, status, errOut)
		}
	}
}

// The firewall table's rules for DNS come from the line "dns" of the
// settings file, which is read by every command: a line edited by hand
// counts from the next command on. The dry run shows the firewall file as
// changed, the apply installs it and loads the table again.
func TestApplyReadsTheDNSServersEachTime(t *testing.T) {
	f := converged(t)
	env, _ := asRoot(t, f, fixture)
	edit := func(dns string) {
		t.Helper()
		content, err := os.ReadFile(env.SettingsPath)
		if err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimSuffix(string(content), "\n"), "\n")
		lines = slices.DeleteFunc(lines, func(line string) bool { return strings.HasPrefix(line, "dns") })
		if dns != "" {
			lines = append(lines, dns)
		}
		if err := os.WriteFile(env.SettingsPath, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	table := func() string { return string(f.Nodes["/etc/hive/zones.nft"].Content) }
	const (
		replace = "  firewall: replace /etc/hive/zones.nft: its content differs\n"
		reload  = "  firewall: load the firewall table of the zones again\n"
		accept  = " meta l4proto { tcp, udp } th dport 53 accept\n"
	)

	out, errOut, status := runEnv(t, env, "apply", "--all", "--dry-run")
	if status != 0 || errOut != "" || !strings.Contains(out, "Nothing to change.") || strings.Contains(out, "\nNotes\n") {
		t.Fatalf("before any edit: status %d\n%s%s", status, out, errOut)
	}
	if !strings.Contains(table(), "\t\tip daddr 192.0.2.53"+accept+"\t\tip6 daddr 2001:db8::53"+accept) {
		t.Fatalf("the machine's table does not have the servers of its settings:\n%s", table())
	}

	// The owner names two other servers, in no order.
	edit("dns = 192.0.2.99 192.0.2.7")
	out, errOut, status = runEnv(t, env, "apply", "--all", "--dry-run")
	if status != 0 || errOut != "" || !strings.Contains(out, "Planned changes (2)\n"+replace+reload) {
		t.Errorf("the dry run after an edit: status %d\n%s%s", status, out, errOut)
	}
	out, errOut, status = runEnv(t, env, "apply", "--all")
	if status != 0 || errOut != "" || !strings.Contains(out, "Making 2 changes:\n"+replace+reload+"APPLIED   HOST   Made 2 changes. The machine matches the config.\n") {
		t.Errorf("the apply after an edit: status %d\n%s%s", status, out, errOut)
	}
	if got := table(); !strings.Contains(got, "\t\tip daddr { 192.0.2.7, 192.0.2.99 }"+accept) || strings.Contains(got, "ip6 daddr 2001:db8::53") || strings.Contains(got, "192.0.2.53") {
		t.Errorf("the installed table does not have the new servers, and only them:\n%s", got)
	}
	// The same servers in another order: the file does not change.
	edit("dns = 192.0.2.7   192.0.2.99")
	if out, _, _ = runEnv(t, env, "apply", "--all", "--dry-run"); !strings.Contains(out, "Nothing to change.") {
		t.Errorf("another order of the same servers changes something:\n%s", out)
	}

	// An empty line: no server, no rule, and nothing to say.
	edit("dns =")
	out, errOut, status = runEnv(t, env, "apply", "--all")
	if status != 0 || errOut != "" || !strings.Contains(out, replace+reload) || strings.Contains(out, "\nNotes\n") {
		t.Errorf("the apply with an empty line: status %d\n%s%s", status, out, errOut)
	}
	if got := table(); strings.Contains(got, "dport 53 accept") || !strings.Contains(got, "\t\t# The setting names no server: zones can ask none, and resolve no name.\n") {
		t.Errorf("the table of a machine without DNS servers:\n%s", got)
	}

	// A line that cannot be read stops the command, and names the line. So
	// does a file without the line.
	before := snapshot(f)
	for line, problem := range map[string]string{
		"dns = 192.0.2.53 router.example": ", line 4: dns: \"router.example\" is not an IP address.",
		"":                                ": the setting \"dns\" is missing.",
	} {
		edit(line)
		for _, args := range [][]string{{"apply", "--all", "--dry-run"}, {"apply", "--all"}, {"apply", "--all", "--dry-run", "--config", fixture}} {
			out, errOut, status = runEnv(t, env, args...)
			if status != 1 || out != "" || !strings.Contains(errOut, "The settings of hive have 1 problem:\n  "+env.SettingsPath+problem) {
				t.Errorf("hive %v with the line %q: status %d\n%s%s", args, line, status, out, errOut)
			}
		}
	}
	if !reflect.DeepEqual(before, snapshot(f)) {
		t.Error("the machine was changed")
	}

	// Back to the first servers: the table comes back as it was.
	edit("dns = 2001:db8::53 192.0.2.53")
	if out, errOut, status = runEnv(t, env, "apply", "--all"); status != 0 || !strings.Contains(out, replace+reload) {
		t.Errorf("the apply with the first servers again: status %d\n%s%s", status, out, errOut)
	}
	if want := string(desired(t).Firewall.Table.Content); table() != want {
		t.Errorf("the table is not the first one again:\n%s", table())
	}
}

// A dry run on a machine where hive is not set up has no settings to read.
// It assumes what "hive setup" would write there, the nameservers of the
// machine's /etc/resolv.conf that a zone can reach, and says so in a note.
// The file is text of the test: this machine's own is not read.
func TestDryRunAssumesTheDNSServersWhereHiveIsNotSetUp(t *testing.T) {
	const assumes = "firewall: hive is not set up on this machine, so no setting names the DNS servers that zones may ask. This dry run assumes what \"hive setup\" would write, the nameservers of <resolv.conf>"
	const assumesMemory = "zones: hive is not set up on this machine, so no setting says how much memory a zone may take. This dry run assumes what \"hive setup\" would write: memory = 4G.\n"
	const replace = "firewall: replace /etc/hive/zones.nft: its content differs"
	tests := []struct {
		name       string
		resolvConf string // "-": there is no such file
		note       string
		same       bool // the table of the machine, made for testDNS, stays
	}{
		{"the servers that the machine's table has", "nameserver 2001:db8::53\nnameserver 192.0.2.53\n", assumes + ": dns = 2001:db8::53 192.0.2.53.\n", true},
		{"another server", "nameserver 192.0.2.1\n", assumes + ": dns = 192.0.2.1.\n", false},
		{"a resolver on the loopback next to the others", "nameserver 127.0.0.53\nnameserver 192.0.2.53\nnameserver 2001:db8::53\n",
			assumes + ": dns = 192.0.2.53 2001:db8::53. Left out: 127.0.0.53 (on the machine's loopback, which no zone can reach).\n", true},
		{"systemd-resolved: nothing is left", "nameserver 127.0.0.53\n",
			assumes + ", and none of them can be used: 127.0.0.53 (on the machine's loopback, which no zone can reach). dns would be empty: zones could resolve no name.\n", false},
		{"a file that names no server", "", assumes + ", and that file names none. dns would be empty: zones could resolve no name.\n", false},
		{"no such file", "-", assumes + ", and that file cannot be read. dns would be empty: zones could resolve no name.\n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			env := Env{State: converged(t), SettingsPath: filepath.Join(dir, "no-such-hive.conf"), ResolvConf: filepath.Join(dir, "resolv.conf")}
			if tt.resolvConf != "-" {
				if err := os.WriteFile(env.ResolvConf, []byte(tt.resolvConf), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			out, errOut, status := runEnv(t, env, "apply", "--all", "--dry-run", "--config", fixture)
			out = strings.ReplaceAll(out, env.ResolvConf, "<resolv.conf>")
			if status != 0 || errOut != "" {
				t.Fatalf("status %d\n%s%s", status, out, errOut)
			}
			if !strings.Contains(out, "Notes\n  "+tt.note+"  "+assumesMemory) {
				t.Errorf("the notes are not %q and %q:\n%s", tt.note, assumesMemory, out)
			}
			if tt.same != strings.Contains(out, "Nothing to change.") || tt.same == strings.Contains(out, replace) {
				t.Errorf("the firewall file: want unchanged %v\n%s", tt.same, out)
			}
		})
	}

	// A machine that is set up is told nothing, and its resolv.conf is not
	// read: the settings say it all, with --config too.
	env := Env{State: converged(t), SettingsPath: settingsFor(t, t.TempDir()), ResolvConf: resolvConf(t, "nameserver 192.0.2.1\n")}
	out, errOut, status := runEnv(t, env, "apply", "--all", "--dry-run", "--config", fixture)
	if status != 0 || errOut != "" || !strings.Contains(out, "Nothing to change.") || strings.Contains(out, "\nNotes\n") {
		t.Errorf("on a machine that is set up: status %d\n%s%s", status, out, errOut)
	}
	// The port map needs no DNS server and says nothing about them.
	env = Env{State: converged(t), SettingsPath: filepath.Join(t.TempDir(), "none"), ResolvConf: resolvConf(t, "nameserver 192.0.2.1\n")}
	if out, errOut, status = runEnv(t, env, "ports", "--config", fixture); status != 0 || errOut != "" || strings.Contains(out, "DNS") {
		t.Errorf("hive ports where hive is not set up: status %d\n%s%s", status, out, errOut)
	}
}

// A real apply never takes its config folder from the command line, and
// never runs without root or without the settings file. On a machine where
// hive is not installed, it can therefore change nothing.
func TestApplyRefusesWhereItIsNotInstalled(t *testing.T) {
	f := fresh(t)
	before := snapshot(f)
	m := statetest.NewMachine(f, nil)
	missing := filepath.Join(t.TempDir(), "no-such-hive.conf")

	check := func(what string, env Env, wantStatus int, wantErr string, args ...string) {
		t.Helper()
		env.State, env.Machine = f, m
		out, errOut, status := runEnv(t, env, args...)
		if status != wantStatus || out != "" || !strings.Contains(errOut, wantErr) {
			t.Errorf("%s: status %d, stdout %q, stderr %q", what, status, out, errOut)
		}
	}
	check("no settings file", Env{Root: true, SettingsPath: missing}, 1,
		"hive does not know where the config folder is: "+missing+" is missing.\nThis command changes the machine, and only from the folder that file names. hive is not set up on this machine until the file is written, and \"hive setup\" writes it:\n    sudo hive setup --owner <your user name> --config <config folder>\n", "apply", "--all")
	check("a folder on the command line", Env{Root: true, SettingsPath: missing}, 2,
		"hive apply takes no --config", "apply", "--all", "--config", fixture)
	check("a folder on the command line, with a settings file", Env{Root: true, SettingsPath: settingsFor(t, fixture)}, 2,
		"hive apply takes no --config", "apply", "--all", "--config", fixture)
	check("quote the entire draft path and preserve both guards", Env{Root: true, SettingsPath: missing}, 2,
		`hive apply --app web --require-new-volume v1 --dry-run --config '/tmp/Ada'\''s $draft'`, "apply", "--config", "/tmp/Ada's $draft", "--app", "web", "--require-new-volume", "v1")
	check("not root", Env{SettingsPath: settingsFor(t, fixture)}, 1,
		"hive apply changes the machine and needs root. Run it with sudo: sudo hive apply", "apply", "--all")
	check("prune without a settings file", Env{Root: true, SettingsPath: missing}, 1,
		"hive does not know where the config folder is", "prune", "--zone", "old")
	check("prune, not root", Env{SettingsPath: settingsFor(t, fixture)}, 1,
		"hive prune changes the machine and needs root", "prune")

	if m.Checked != 0 || len(m.Done) != 0 || len(m.Deleted) != 0 || !reflect.DeepEqual(before, snapshot(f)) {
		t.Error("something was done to the machine")
	}
}

// withOld is a machine that matches the fixture and still has two zones
// whose folders are gone, and a user in the zones' range that is no zone.
func withOld(t *testing.T) *state.Fake {
	f := converged(t)
	for _, u := range []state.User{
		{Name: "hive-old", UID: 2005, GID: 2005, Home: "/var/lib/hive/zones/old", Shell: "/usr/sbin/nologin"},
		{Name: "hive-older", UID: 2003, GID: 2003, Home: "/var/lib/hive/zones/older", Shell: "/usr/sbin/nologin"},
		{Name: "someone", UID: 2010, GID: 2010, Home: "/home/someone"},
	} {
		f.UserList = append(f.UserList, u)
		f.PutDir(u.Home, 0o700, u.UID, u.GID)
	}
	return f
}

func TestPrune(t *testing.T) {
	tests := []struct {
		name    string
		args    []string
		stdin   string
		fail    string // the user whose deletion fails
		status  int
		deleted []string
		out     []string // parts of stdout
		errOut  []string // parts of stderr
	}{
		{
			name:    "a named zone is deleted without a question",
			args:    []string{"prune", "--zone", "old"},
			deleted: []string{"hive-old"},
			out:     []string{"Deleted the zone old: the user hive-old (ID 2005), its containers, its settings and /var/lib/hive/zones/old.\n"},
		},
		{
			name:    "several zones can be named",
			args:    []string{"prune", "--zone", "old", "--zone", "older"},
			deleted: []string{"hive-old", "hive-older"},
		},
		{
			name:   "a repeated zone triggers no deletions",
			args:   []string{"prune", "--zone", "old", "--zone", "older", "--zone", "old"},
			status: exitUsage,
			errOut: []string{`Zone "old" was given twice`},
		},
		{
			name:   "a zone that has its folder is never deleted",
			args:   []string{"prune", "--zone", "old", "--zone", "shared"},
			status: 1,
			errOut: []string{"hive prune refuses, for 1 reason:", "The zone shared has its folder, <config>/zones/shared. Only removed zones can be pruned. Review hive storage --live and backups before removing a zone.", "Nothing was deleted."},
		},
		{
			name:   "a name that is no zone",
			args:   []string{"prune", "--zone", "nothing"},
			status: 1,
			errOut: []string{"There is no zone nothing: no user hive-nothing with an ID from 2000 to 2999.", "Nothing was deleted."},
		},
		{
			name:   "a user that hive did not make cannot be named",
			args:   []string{"prune", "--zone", "someone"},
			status: 1,
			errOut: []string{"There is no zone someone"},
		},
		{
			name:   "a word that cannot be a zone",
			args:   []string{"prune", "--zone", "../etc"},
			status: exitUsage,
			errOut: []string{`Invalid --zone name "../etc"`},
		},
		{
			name:    "without a name, each zone is asked about, lowest ID first",
			args:    []string{"prune"},
			stdin:   "older\n\n",
			deleted: []string{"hive-older"},
			out: []string{
				"hive-older (ID 2003) has no folder zones/older any more.\nDeleting it deletes its containers, images and volumes, and its home, /var/lib/hive/zones/older. This cannot be undone.\nType the zone's name to delete it, or nothing to keep it: ",
				"hive-old (ID 2005) has no folder zones/old any more.",
				"old was kept.\n",
				"Deleted the zone older: ",
			},
		},
		{
			name:  "only the zone's own name deletes it",
			args:  []string{"prune"},
			stdin: "yes\nolder\n",
			out:   []string{"older was kept.\n", "old was kept.\n"},
		},
		{
			name: "no answer keeps the zone, and says how to delete it from a script",
			args: []string{"prune"},
			out:  []string{"No answer: older was kept. Review backups before running sudo hive prune again.\n", "No answer: old was kept."},
		},
		{
			name:    "a deletion that fails is said, and the others go on",
			args:    []string{"prune", "--zone", "older", "--zone", "old"},
			fail:    "hive-older",
			status:  1,
			deleted: []string{"hive-old"},
			errOut:  []string{"FAILED: the zone older was not deleted, or not all of it: userdel said no\nLook at what is left of hive-older, then run \"hive prune --zone older\" again.\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := withOld(t)
			env, m := asRoot(t, f, fixture)
			env.Stdin = strings.NewReader(tt.stdin)
			if tt.fail != "" {
				m.Fail["delete "+tt.fail] = "userdel said no"
			}
			out, errOut, status := runEnv(t, env, tt.args...)
			if status != tt.status {
				t.Errorf("status %d, want %d; stderr:\n%s", status, tt.status, errOut)
			}
			if !reflect.DeepEqual(m.Deleted, tt.deleted) {
				t.Errorf("deleted %v, want %v", m.Deleted, tt.deleted)
			}
			for _, want := range tt.out {
				if !strings.Contains(out, want) {
					t.Errorf("stdout does not say %q:\n%s", want, out)
				}
			}
			for _, want := range tt.errOut {
				if !strings.Contains(errOut, want) {
					t.Errorf("stderr does not say %q:\n%s", want, errOut)
				}
			}
			if len(tt.errOut) == 0 && errOut != "" {
				t.Errorf("stderr: %s", errOut)
			}
			// Whatever happens, the zones of the config and the user that
			// is no zone stay.
			for _, name := range []string{"hive-shared", "hive-sso", "someone"} {
				found := false
				for _, u := range f.UserList {
					found = found || u.Name == name
				}
				if !found {
					t.Errorf("the user %s is gone", name)
				}
			}
		})
	}
}

func TestPruneWithNothingToDelete(t *testing.T) {
	env, m := asRoot(t, converged(t), fixture)
	out, errOut, status := runEnv(t, env, "prune")
	if status != 0 || errOut != "" || out != "Nothing to delete: every zone on this machine has its folder in <config>/zones.\n" {
		t.Errorf("status %d, stdout %q, stderr %q", status, out, errOut)
	}
	if len(m.Deleted) > 0 {
		t.Errorf("deleted %v", m.Deleted)
	}
}

// A zone whose folder is gone can stand in the way of a new zone: its ID is
// the one the new zone's ports give. apply refuses and names the way out,
// and prune must then work, although the config cannot be applied as it is.
func TestPruneFreesAnIDThatAZoneNeeds(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                   "import sites/*.caddy\n",
		"zones/new/app/app.container": "PublishPort=127.0.0.1:20100:80\n",
	})
	f := statetest.Debian()
	f.UserList = append(f.UserList, state.User{Name: "hive-old", UID: 2001, GID: 2001, Home: "/var/lib/hive/zones/old", Shell: "/usr/sbin/nologin"})
	env, m := asRoot(t, f, dir)

	_, errOut, status := runEnv(t, env, "apply", "--all")
	if status != 1 || !strings.Contains(errOut, "the user hive-old has that ID. Zone old has no folder here but may retain data. Keep it and use another block.") {
		t.Fatalf("apply: status %d, stderr:\n%s", status, errOut)
	}
	if _, errOut, status = runEnv(t, env, "prune", "--zone", "old"); status != 0 || !reflect.DeepEqual(m.Deleted, []string{"hive-old"}) {
		t.Fatalf("prune: status %d, deleted %v, stderr:\n%s", status, m.Deleted, errOut)
	}
	out, errOut, status := runEnv(t, env, "apply", "--all")
	if status != 0 || !strings.Contains(out, "new: create the user hive-new, ID 2001") {
		t.Errorf("apply after prune: status %d, stderr:\n%s\nstdout:\n%s", status, errOut, out)
	}
}

// "hive setup" decides what to install before it installs anything. What
// installs is replaced here; the machine it would change is not touched.
func TestSetup(t *testing.T) {
	type installed struct {
		setup execute.Setup
		calls int
	}
	env := func(t *testing.T, content string, root bool) (Env, *installed) {
		path := filepath.Join(t.TempDir(), "hive.conf")
		if content != "" {
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		got := &installed{}
		return Env{SettingsPath: path, Root: root, ResolvConf: resolvConf(t, "nameserver 192.0.2.1\n"), Install: func(s execute.Setup, say func(string)) error {
			got.setup = s
			got.calls++
			say("installed")
			return nil
		}}, got
	}
	dns := func(list ...string) []netip.Addr {
		out := []netip.Addr{}
		for _, a := range list {
			out = append(out, netip.MustParseAddr(a))
		}
		return out
	}
	has := "config = /srv/hive\nowner = ada\ndns = 192.0.2.53 2001:db8::53\nmemory = 4G\n"
	ada := settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns("192.0.2.53", "2001:db8::53"), Memory: "4G"}
	// On a machine without settings, the file of the test's Env names the
	// server that is taken.
	filled := settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns("192.0.2.1"), Memory: "4G"}
	nothing := settings.Settings{}
	tests := []struct {
		name    string
		content string
		root    bool
		args    []string
		status  int
		want    settings.Settings // what is installed; empty when nothing is
		says    string
	}{
		{"the first time", "", true, []string{"--owner", "ada", "--config", "/srv/hive"}, 0, filled, "installed\n"},
		{"the first time, nothing said", "", true, nil, 1, nothing, "This machine has no hive settings yet"},
		{"not root", "", false, []string{"--owner", "ada", "--config", "/srv/hive"}, 1, nothing, "needs root"},
		{"an upgrade", has, true, nil, 0, ada, "installed\n"},
		{"the same answers", has, true, []string{"--config=/srv/hive", "--owner=ada"}, 0, ada, "installed\n"},
		{"another owner", has, true, []string{"--owner", "bob"}, 1, nothing, "hive is already set up on this machine, with other answers"},
		{"another folder", has, true, []string{"--config", "/srv/other"}, 1, nothing, "Nothing was changed."},
		{"another owner, on purpose", has, true, []string{"--owner", "bob", "--change"}, 0, settings.Settings{Config: "/srv/hive", Owner: "bob", DNS: ada.DNS, Memory: "4G"}, "installed\n"},
		{"an owner that is no user name", "", true, []string{"--owner", "Ada L", "--config", "/srv/hive"}, 1, nothing, "owner is the name of a user"},
		{"a settings file with a problem", "config = /srv/hive\n", true, nil, 1, nothing, `the setting "owner" is missing`},
		{"a settings file with a problem, written again", "config = /srv/hive\n", true, []string{"--owner", "ada", "--config", "/srv/hive", "--change"}, 0, filled, "installed\n"},
		{"an argument", has, true, []string{"now"}, 2, nothing, "hive setup takes no argument"},
		{"an option of another command", has, true, []string{"--dry-run"}, 2, nothing, "hive setup has no option --dry-run"},

		// The DNS servers of the zones.
		{"the first time, with DNS servers", "", true, []string{"--owner", "ada", "--config", "/srv/hive", "--dns", "2001:db8::53 192.0.2.53"}, 0,
			settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns("2001:db8::53", "192.0.2.53"), Memory: "4G"}, "installed\n"},
		{"the first time, with no DNS server on purpose", "", true, []string{"--owner", "ada", "--config", "/srv/hive", "--dns="}, 0,
			settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns(), Memory: "4G"}, "installed\n"},
		{"the same DNS servers, in another order", has, true, []string{"--dns", "2001:db8::53 192.0.2.53"}, 0, ada, "installed\n"},
		{"other DNS servers", has, true, []string{"--dns", "192.0.2.54"}, 1, nothing,
			"it has:      config = /srv/hive, owner = ada, dns = 192.0.2.53 2001:db8::53, memory = 4G\n    this asks:   config = /srv/hive, owner = ada, dns = 192.0.2.54, memory = 4G\n"},
		{"other DNS servers, on purpose", has, true, []string{"--dns", "192.0.2.54", "--change"}, 0, settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns("192.0.2.54"), Memory: "4G"}, "installed\n"},
		{"no DNS server any more, on purpose", has, true, []string{"--dns", "", "--change"}, 0, settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns(), Memory: "4G"}, "installed\n"},
		{"a DNS server given by name", has, true, []string{"--dns", "router.example", "--change"}, 1, nothing,
			"hive setup refuses, for 1 reason:\n  --dns: \"router.example\" is not an IP address. Write the addresses of the DNS servers, separated by spaces, for example: dns = 192.0.2.53 2001:db8::53\nNothing was changed.\n"},
		{"a range and a port", has, true, []string{"--dns", "192.0.2.0/24 192.0.2.53:53", "--change"}, 1, nothing,
			"hive setup refuses, for 2 reasons:\n  --dns: \"192.0.2.0/24\" is a range. Write the address of each DNS server.\n  --dns: \"192.0.2.53:53\" has a port."},
		{"--dns with nothing after it", has, true, []string{"--dns"}, 2, nothing, "--dns needs a value after it."},
		// A line that the owner wrote by hand is kept by the next setup,
		// an emptied one included.
		{"a line edited by hand", "config = /srv/hive\n# mine\ndns = 192.0.2.99\nmemory = 4G\nowner = ada\n", true, nil, 0, settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns("192.0.2.99"), Memory: "4G"}, "installed\n"},
		{"a line emptied by hand", "config = /srv/hive\nowner = ada\ndns =\nmemory = 4G\n", true, nil, 0, settings.Settings{Config: "/srv/hive", Owner: "ada", Memory: "4G"}, "installed\n"},
		{"a line that was edited wrongly", "config = /srv/hive\nowner = ada\ndns = 192.0.2.53/32\nmemory = 4G\n", true, nil, 1, nothing,
			"hive.conf, line 3: dns: \"192.0.2.53/32\" is a range. Write the address of each DNS server.\nCorrect the file, or write it again: sudo hive setup --owner <your user name> --config <config folder> --change\n"},
		{"a settings file without the dns line", "config = /srv/hive\nowner = ada\nmemory = 4G\n", true, []string{"--dns", "192.0.2.53"}, 1, nothing,
			"hive.conf: the setting \"dns\" is missing.\nCorrect the file, or write it again: sudo hive setup --owner <your user name> --config <config folder> --change\n"},

		// The memory that a zone may take.
		{"the first time, with an amount of memory", "", true, []string{"--owner", "ada", "--config", "/srv/hive", "--memory", "512M"}, 0,
			settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: dns("192.0.2.1"), Memory: "512M"}, "installed\n"},
		{"the same memory", has, true, []string{"--memory=4G"}, 0, ada, "installed\n"},
		{"another memory", has, true, []string{"--memory", "8G"}, 1, nothing,
			"it has:      config = /srv/hive, owner = ada, dns = 192.0.2.53 2001:db8::53, memory = 4G\n    this asks:   config = /srv/hive, owner = ada, dns = 192.0.2.53 2001:db8::53, memory = 8G\n"},
		{"another memory, on purpose", has, true, []string{"--memory", "8G", "--change"}, 0, settings.Settings{Config: "/srv/hive", Owner: "ada", DNS: ada.DNS, Memory: "8G"}, "installed\n"},
		{"a memory without a unit", has, true, []string{"--memory", "4096", "--change"}, 1, nothing,
			"hive setup refuses, for 1 reason:\n  --memory: \"4096\" is not an amount of memory. Write a whole number and M, G or T, for example: memory = 4G\nNothing was changed.\n"},
		{"no memory, which is not a setting", has, true, []string{"--memory", "", "--change"}, 1, nothing, "--memory: \"\" is not an amount of memory."},
		{"--memory with nothing after it", has, true, []string{"--memory"}, 2, nothing, "--memory needs a value after it."},
		{"a line edited by hand, kept", "config = /srv/hive\nowner = ada\ndns =\nmemory = 6G\n", true, nil, 0, settings.Settings{Config: "/srv/hive", Owner: "ada", Memory: "6G"}, "installed\n"},
		// A file without the line is not given the usual amount: the
		// setup says which line to add.
		{"a settings file without the memory line", "config = /srv/hive\nowner = ada\ndns = 192.0.2.53\n", true, nil, 1, nothing,
			"hive.conf: the setting \"memory\" is missing: the most memory that a zone may take. Add the line, for example: memory = 4G\nCorrect the file, or write it again: sudo hive setup --owner <your user name> --config <config folder> --change\n"},
		{"a settings file without the memory line, and the option", "config = /srv/hive\nowner = ada\ndns = 192.0.2.53\n", true, []string{"--memory", "4G"}, 1, nothing,
			"hive.conf: the setting \"memory\" is missing"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, got := env(t, tt.content, tt.root)
			out, errOut, status := runEnv(t, e, append([]string{"setup"}, tt.args...)...)
			if status != tt.status || !strings.Contains(out+errOut, tt.says) {
				t.Errorf("status %d, stdout %q, stderr %q", status, out, errOut)
			}
			installs := !tt.want.Equal(nothing)
			if !got.setup.Settings.Equal(tt.want) || settings.FormatDNS(got.setup.Settings.DNS) != settings.FormatDNS(tt.want.DNS) || (got.calls == 1) != installs {
				t.Errorf("installed %d times, with %+v", got.calls, got.setup.Settings)
			}
			if got.calls == 1 && got.setup.SettingsPath != e.SettingsPath {
				t.Errorf("the settings would be written to %s", got.setup.SettingsPath)
			}
		})
	}
}

// A machine that is set up for the first time, and is given no DNS server
// for the zones, gets the nameservers of its /etc/resolv.conf, and the setup
// says which it took and how to change them. The file is text of the test.
func TestSetupTakesTheMachinesResolvers(t *testing.T) {
	first := []string{"--owner", "ada", "--config", "/srv/hive"}
	const has = "config = /srv/hive\nowner = ada\nmemory = 6G\n"
	const usual = "No amount of memory was named for the zones, so the usual one is taken: memory = 4G. Everything a zone runs may take that much together, and no swap.\n" +
		"To name another, edit the line \"memory\" of <hive.conf>, or run: sudo hive setup --memory <amount> --change. Changing this limit restarts the zones. Review every proposed change with hive apply --all --dry-run.\ninstalled\n"
	tests := []struct {
		name       string
		content    string // the settings file; "": the first setup
		resolvConf string // "-": there is no such file
		args       []string
		wantDNS    string
		says       []string
		saysNot    []string
	}{
		{
			name: "the first setup", resolvConf: "search lan\nnameserver 192.0.2.53\nnameserver 2001:db8::53\n",
			args: first, wantDNS: "192.0.2.53 2001:db8::53",
			says: []string{"No DNS server was named for the zones, so the nameservers of <resolv.conf> are taken: dns = 192.0.2.53 2001:db8::53. Zones may reach port 53 of each address of that line, and no other port.\n" +
				"To name others, edit the line \"dns\" of <hive.conf>, or run: sudo hive setup --dns \"<addresses>\" --change. Review the host and firewall changes first with hive apply --all --dry-run.\n" + usual},
			saysNot: []string{"Left out"},
		},
		{
			name: "a settings file with a problem, written again", content: has, args: append(first, "--change"), resolvConf: "nameserver 100.100.100.100\n", wantDNS: "100.100.100.100",
			says: []string{"are taken: dns = 100.100.100.100. Zones may reach port 53 of each address"},
		},
		{
			name: "a resolver on the loopback next to a real one", args: first, resolvConf: "nameserver 127.0.0.1\nnameserver 192.0.2.53\n", wantDNS: "192.0.2.53",
			says: []string{"are taken: dns = 192.0.2.53. Left out: 127.0.0.1 (on the machine's loopback, which no zone can reach). Zones may reach port 53 of each address"},
		},
		{
			name: "systemd-resolved: nothing is left", args: first, resolvConf: "nameserver 127.0.0.53\noptions edns0 trust-ad\n", wantDNS: "",
			says: []string{"No DNS server was named for the zones. They would be the nameservers of <resolv.conf>, and none of them can be used: 127.0.0.53 (on the machine's loopback, which no zone can reach). " +
				"dns is written empty: zones resolve no name, and cannot pull an image, until it is set.\n" +
				"To set it, edit the line \"dns\" of <hive.conf>, or run: sudo hive setup --dns \"<addresses>\" --change. Then review the host and firewall changes with hive apply --all --dry-run.\n" + usual},
			saysNot: []string{"are taken"},
		},
		{
			name: "a file that names no server", args: first, resolvConf: "search lan\n", wantDNS: "",
			says: []string{"They would be the nameservers of <resolv.conf>, and that file names none. dns is written empty"},
		},
		{
			name: "no such file", args: first, resolvConf: "-", wantDNS: "",
			says: []string{"They would be the nameservers of <resolv.conf>, and that file cannot be read. dns is written empty"},
		},
		// Whoever names the servers, or has named them, is told nothing.
		{name: "servers given on the command line", resolvConf: "nameserver 192.0.2.1\n", args: append(first, "--dns", "192.0.2.53"), wantDNS: "192.0.2.53", saysNot: []string{"No DNS server was named", "192.0.2.1"}},
		{name: "a file that has the line", content: has + "dns = 192.0.2.53\n", resolvConf: "nameserver 192.0.2.1\n", wantDNS: "192.0.2.53", saysNot: []string{"No DNS server was named", "192.0.2.1"}},
		{name: "a file whose line is empty", content: has + "dns =\n", resolvConf: "nameserver 192.0.2.1\n", wantDNS: "", saysNot: []string{"No DNS server was named", "192.0.2.1", "No amount of memory was named"}},
		{name: "memory given on the command line", resolvConf: "nameserver 192.0.2.1\n", args: append(first, "--memory", "8G"), wantDNS: "192.0.2.1", says: []string{"are taken: dns = 192.0.2.1."}, saysNot: []string{"No amount of memory was named"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			e := Env{SettingsPath: filepath.Join(dir, "hive.conf"), ResolvConf: filepath.Join(dir, "resolv.conf"), Root: true}
			if tt.content != "" {
				if err := os.WriteFile(e.SettingsPath, []byte(tt.content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if tt.resolvConf != "-" {
				if err := os.WriteFile(e.ResolvConf, []byte(tt.resolvConf), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			var got *settings.Settings
			e.Install = func(s execute.Setup, say func(string)) error {
				got = &s.Settings
				say("installed")
				return nil
			}
			out, errOut, status := runEnv(t, e, append([]string{"setup"}, tt.args...)...)
			out = strings.NewReplacer(e.SettingsPath, "<hive.conf>", e.ResolvConf, "<resolv.conf>").Replace(out)
			if status != 0 || errOut != "" || got == nil {
				t.Fatalf("status %d, stdout %q, stderr %q", status, out, errOut)
			}
			if settings.FormatDNS(got.DNS) != tt.wantDNS {
				t.Errorf("installed with dns = %q, want %q", settings.FormatDNS(got.DNS), tt.wantDNS)
			}
			for _, want := range tt.says {
				if !strings.Contains(out, want) {
					t.Errorf("the setup does not say %q:\n%s", want, out)
				}
			}
			for _, not := range tt.saysNot {
				if strings.Contains(out, not) {
					t.Errorf("the setup says %q:\n%s", not, out)
				}
			}
		})
	}
}

// The settings file as the owner edited it by hand survives the next
// "hive setup": the values are kept and the file is written again. Here the
// part of the setup that writes is the real one's line for the settings.
func TestSetupKeepsAHandEditedFile(t *testing.T) {
	dir := t.TempDir()
	e := Env{SettingsPath: filepath.Join(dir, "hive.conf"), ResolvConf: resolvConf(t, "nameserver 192.0.2.1\n"), Root: true}
	e.Install = func(s execute.Setup, say func(string)) error {
		say(s.SettingsPath + " is written: " + s.Settings.Summary() + ".")
		return os.WriteFile(s.SettingsPath, settings.Format(s.Settings), 0o644)
	}
	read := func() string {
		content, err := os.ReadFile(e.SettingsPath)
		if err != nil {
			t.Fatal(err)
		}
		return string(content)
	}
	// The first setup takes the machine's resolver.
	out, errOut, status := runEnv(t, e, "setup", "--owner", "ada", "--config", "/srv/hive")
	if status != 0 || !strings.Contains(out, "is written: config = /srv/hive, owner = ada, dns = 192.0.2.1, memory = 4G.") {
		t.Fatalf("the first setup: status %d\n%s%s", status, out, errOut)
	}
	if got := read(); !strings.HasSuffix(got, "\nconfig = /srv/hive\nowner = ada\ndns = 192.0.2.1\nmemory = 4G\n") {
		t.Fatalf("the first setup wrote:\n%s", got)
	}
	// The owner edits the line, and adds a comment.
	edited := strings.Replace(read(), "dns = 192.0.2.1\nmemory = 4G\n", "# the router and Tailscale\ndns = 192.0.2.254 100.100.100.100 fd7a:115c:a1e0::53\nmemory = 6G\n", 1)
	if err := os.WriteFile(e.SettingsPath, []byte(edited), 0o644); err != nil {
		t.Fatal(err)
	}
	// The second setup, an upgrade, keeps it and takes nothing from the
	// machine's resolvers.
	out, errOut, status = runEnv(t, e, "setup")
	if status != 0 || !strings.Contains(out, "is written: config = /srv/hive, owner = ada, dns = 192.0.2.254 100.100.100.100 fd7a:115c:a1e0::53, memory = 6G.") || strings.Contains(out, "No DNS server was named") {
		t.Fatalf("the second setup: status %d\n%s%s", status, out, errOut)
	}
	got := read()
	if !strings.HasSuffix(got, "\nconfig = /srv/hive\nowner = ada\ndns = 192.0.2.254 100.100.100.100 fd7a:115c:a1e0::53\nmemory = 6G\n") {
		t.Errorf("the second setup wrote:\n%s", got)
	}
	if strings.Contains(got, "the router and Tailscale") || !strings.Contains(got, "any\n# comment but this one is lost") {
		t.Errorf("the owner's comment is still there, or the header does not say that it is lost:\n%s", got)
	}
	// Another server on the command line is a change, and is refused
	// without --change: the file stays as it is.
	_, errOut, status = runEnv(t, e, "setup", "--dns", "192.0.2.1")
	if status != 1 || !strings.Contains(errOut, "it has:      config = /srv/hive, owner = ada, dns = 192.0.2.254 100.100.100.100 fd7a:115c:a1e0::53, memory = 6G\n") || read() != got {
		t.Errorf("a setup with another server: status %d\n%s", status, errOut)
	}
}

// Options are read wherever they stand; after "hive shell <app>" every
// word is the command's.
func TestParse(t *testing.T) {
	tests := []struct {
		args []string
		want options
	}{
		{[]string{"logs", "web", "-n", "5", "-f"}, options{args: []string{"logs", "web"}, lines: "5", follow: true, given: []string{"-n", "-f"}}},
		{[]string{"logs", "-n20", "--since=-1h", "web"}, options{args: []string{"logs", "web"}, lines: "20", since: "-1h", given: []string{"-n", "--since"}}},
		{[]string{"logs", "web", "--since", "-15m", "--follow"}, options{args: []string{"logs", "web"}, since: "-15m", follow: true, given: []string{"--since", "-f"}}},
		{[]string{"status", "-w", "--interval", "0.5", "--json"}, options{args: []string{"status"}, watch: true, interval: "0.5", json: true, given: []string{"--watch", "--interval", "--json"}}},
		{[]string{"shell", "--app", "web", "ls", "-l", "--help", "-n", "3"}, options{appName: "web", given: []string{"--app"}, args: []string{"shell", "ls", "-l", "--help", "-n", "3"}}},
		{[]string{"shell", "--app", "web", "--", "sh", "-c", "exit 3"}, options{appName: "web", given: []string{"--app"}, args: []string{"shell", "sh", "-c", "exit 3"}}},
		{[]string{"--help", "shell", "web"}, options{args: []string{"shell", "web"}, help: true}},
		{[]string{"apply", "--dry-run", "--config", "x"}, options{args: []string{"apply"}, dryRun: true, config: "x", given: []string{"--dry-run", "--config"}}},
	}
	for _, tt := range tests {
		got, err := parse(tt.args)
		if err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("hive %q: %v\n got %+v\nwant %+v", tt.args, err, got, tt.want)
		}
	}
	for _, args := range [][]string{{"logs", "web", "-n"}, {"logs", "web", "--since"}, {"status", "--colour"}, {"setup", "--owner"}, {"setup", "--dns"}} {
		if _, err := parse(args); err == nil {
			t.Errorf("hive %q was read without an error", args)
		}
	}
}

// A config with an app that shares a folder of the machine's owner. The
// dry run on a machine that hive never touched lists the view among the
// zone's changes, before its user manager starts; the note about the
// folder is said every time; and a folder that may not be shared is
// refused before anything changes.
func TestSharedFolders(t *testing.T) {
	const view = "/var/lib/hive/folders/tunes/music"
	files := map[string]string{
		"Caddyfile": "import sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n",
		"zones/media/tunes/tunes.container": "[Unit]\nAssertPathIsMountPoint=" + view + "\n\n[Container]\nContainerName=tunes\nImage=registry.example/tunes:main\n" +
			"User=1000:1000\nPublishPort=127.0.0.1:20000:4533\nVolume=" + view + ":/music\n",
		"zones/media/tunes/hive.conf": "[folders]\nmusic = /home/ada/Music\n",
	}
	dir := testkit.Config(t, files)
	shown := func(out, errOut string) string {
		return strings.ReplaceAll("--- stdout\n"+out+"--- stderr\n"+errOut, dir, "<config>")
	}
	// The settings name ada as the owner of the machine.
	settings := filepath.Join(t.TempDir(), "hive.conf")
	if err := os.WriteFile(settings, []byte("config = "+dir+"\nowner = ada\ndns = "+testDNS+"\nmemory = 4G\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	machine := func() *state.Fake {
		f := statetest.Debian()
		f.UserList = append(f.UserList, state.User{Name: "ada", UID: 1001, GID: 1001, Home: "/home/ada", Shell: "/bin/bash"})
		statetest.PutFolder(f, "/home/ada", 1001, 1001)
		statetest.PutFolder(f, "/home/ada/Music", 1001, 1001)
		return f
	}
	const note = "Notes\n  zones/media/tunes/hive.conf: tunes reads and writes /home/ada/Music, a folder of this machine outside its zone.\n"

	f := machine()
	m := statetest.NewMachine(f, nil)
	env := Env{State: f, Machine: m, Root: true, SettingsPath: settings}
	out, errOut, status := runEnv(t, env, "apply", "--all", "--dry-run")
	if status != 0 || !strings.Contains(out, note) || !strings.HasPrefix(out, "PREVIEW   HOST   No changes made.\n") {
		t.Errorf("the dry run: status %d, and it does not end with the note:\n%s%s", status, out, errOut)
	}
	testkit.Golden(t, "dry-run-shared-folder", shown(out, errOut))
	if len(m.Done) != 0 {
		t.Fatalf("the dry run changed the machine: %q", m.Done)
	}

	out, errOut, status = runEnv(t, env, "apply", "--all")
	if status != 0 || !strings.Contains(out, "The machine matches the config.\n"+note) {
		t.Errorf("the apply: status %d, and it does not say the note after its changes:\n%s%s", status, out, errOut)
	}
	testkit.Golden(t, "apply-shared-folder", shown(out, errOut))
	if mount, _ := f.Mount(view); !mount.Mounted || !mount.IDMapped || !mount.NoExec {
		t.Errorf("after the apply the view is %+v", mount)
	}
	for _, args := range [][]string{{"apply", "--all"}, {"apply", "--all", "--dry-run"}} {
		out, errOut, status = runEnv(t, env, args...)
		prefix := "UNCHANGED   HOST   Configuration already installed.\n"
		if slices.Contains(args, "--dry-run") {
			prefix = "PREVIEW   HOST   No changes made.\nPreflight passed for nft, Quadlet and Caddy. DNS and live checks run during apply.\n"
		}
		if want := prefix + "Config folder: " + dir + "\nNothing to change.\n" + note; status != 0 || errOut != "" || out != want {
			t.Errorf("hive %v with nothing to change: status %d, stderr %q, stdout:\n%s\nwant:\n%s", args, status, errOut, out, want)
		}
	}

	// The line and the volume are taken away: the app is started without
	// its folder first, and then the view goes. The folder itself stays.
	without := testkit.Config(t, map[string]string{
		"Caddyfile":                         files["Caddyfile"],
		"zones/media/tunes/tunes.container": "[Container]\nContainerName=tunes\nImage=registry.example/tunes:main\nUser=1000:1000\nPublishPort=127.0.0.1:20000:4533\n",
	})
	out, errOut, status = runEnv(t, env, "apply", "--all", "--dry-run", "--config", without)
	testkit.Golden(t, "dry-run-shared-folder-removed", strings.ReplaceAll(shown(out, errOut), without, "<config>"))
	if status != 0 || !strings.Contains(out, "unmount "+view) {
		t.Errorf("the dry run without the folder: status %d\n%s%s", status, out, errOut)
	}

	// Refused, and nothing changes: on a machine whose settings name no
	// such owner, and for a folder that is not the owner's.
	refused := func(name string, env Env, want string) {
		t.Helper()
		for _, args := range [][]string{{"apply", "--all", "--dry-run"}, {"apply", "--all"}} {
			out, errOut, status := runEnv(t, env, args...)
			if status != 1 || !strings.Contains(errOut, want) || !strings.Contains(errOut, "Nothing was changed.") {
				t.Errorf("%s, hive %v: status %d, stdout %q, stderr:\n%s\nwant in it:\n%s", name, args, status, out, errOut, want)
			}
		}
	}
	f = machine()
	m = statetest.NewMachine(f, nil)
	f.Nodes["/home/ada/Music"].Info.UID = 1002
	refused("a folder of another user", Env{State: f, Machine: m, Root: true, SettingsPath: settings},
		"zones/media/tunes/hive.conf: music = /home/ada/Music: it belongs to the user ID 1002. An app shares a folder of ada, the owner that hive's settings name, and of nobody else.")
	if len(m.Done) != 0 {
		t.Errorf("a refused apply changed the machine: %q", m.Done)
	}
	f = statetest.Debian()
	m = statetest.NewMachine(f, nil)
	refused("no such owner", Env{State: f, Machine: m, Root: true, SettingsPath: settings},
		"zones/media/tunes/hive.conf: an app shares a folder of this machine's owner, and the owner that hive's settings name, ada, is not a user of this machine. Correct the line \"owner\" of the settings.")
	if len(m.Done) != 0 {
		t.Errorf("a refused apply changed the machine: %q", m.Done)
	}
}

func TestScopedApplyAdvice(t *testing.T) {
	for _, extra := range [][]string{nil, {"--json"}, {"--config", "draft"}} {
		out, diag, code := runEnv(t, Env{}, append([]string{"apply", "--app", "notes"}, extra...)...)
		if code == 0 || !strings.Contains(out+diag, "--app notes") || strings.Contains(diag, "sudo hive apply\n") {
			t.Fatal(code, diag)
		}
	}
}

func TestOptionScope(t *testing.T) {
	// Options with no argument may never consume a value, even if they
	// are spelled twice using different aliases. Named selectors cannot
	// silently replace each other. Command words in shell remain literal.
	for _, args := range [][]string{
		{"--zone", "a", "new", "app", "--zone=b"},
		{"update", "app", "--dry-run=false"},
		{"--config", "--dry-run", "apply"},
		{"new", "web", "--image", "--help"},
		{"status", "--interval", "-h"},
		{"setup", "--dns", "--change"},
		{"setup", "--owner", "--help"},
		{"setup", "--memory=2G", "--memory=4G"},
		{"logs", "web", "--lines=20", "-n30"},
		{"status", "--watch", "-w"},
		{"logs", "web", "-f", "--follow"},
		{"status", "--json=false"},
		{"update", "web", "--only=1"},
		{"rollback", "web", "--retire=yes"},
	} {
		if _, err := parse(args); err == nil {
			t.Errorf("accepted %q", args)
		}
	}
	args := []string{"shell", "--app", "web", "--", "--help", "--json=false", "--config", "--dry-run"}
	if o, err := parse(args); err != nil || !reflect.DeepEqual(o.args, append([]string{"shell"}, args[4:]...)) || len(o.given) != 1 || o.help {
		t.Fatalf("changed shell arguments: %+v %v", o, err)
	}
}

// Check that every option advertised by a command reaches the parser.
// Always use legal values so this catches a missing definition too.
func TestDeclaredOptions(t *testing.T) {
	for verb, command := range commands {
		for _, name := range command.options {
			var ok bool
			for _, args := range [][]string{{name}, {name, "alpha"}, {name, "alpha/books"}} {
				o, err := parse(args)
				if err == nil && len(o.given) == 1 && o.given[0] == name && len(o.args) == 0 {
					ok = true
					break
				}
			}
			if !ok {
				t.Errorf("cannot parse %s for %s", name, verb)
			}
		}
	}
}

func TestDraftAndTopicHints(t *testing.T) {
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"updates"}, "hive help updates"},
		{[]string{"routes", "--help"}, "hive help routes"},
		{[]string{"apply", "--all", "--offline", "--config", "draft"}, "hive validate --offline"},
		{[]string{"--offline", "apply", "--dry-run", "--app", "notes"}, "target state"},
	} {
		out, stderr, code := runEnv(t, Env{}, test.args...)
		if code != exitUsage || out != "" || !strings.Contains(stderr, test.want) {
			t.Errorf("%v: %d %q %q", test.args, code, out, stderr)
		}
	}
}
