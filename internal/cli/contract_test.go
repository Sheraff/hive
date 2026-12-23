package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/wire"
)

// A missing or ambiguous selector must fail before touching a checkout,
// opening the socket or silently falling back to a host-wide operation.
func TestTargetUsage(t *testing.T) {
	for _, line := range []string{
		"apply", "apply --dry-run", "apply --app blue --all",
		"apply --zone", "apply --zone=", "apply --zone blue --zone green", "apply --zone blue --zone blue",
		"apply --zone blue --all", "apply --app blue --zone blue", "apply --share blue/books --zone blue",
		"apply --zone blue --refresh", "apply --zone blue --require-new-volume saved", "apply --zone ../blue",
		"apply --share blue/books --writable", "share --app blue /home/ada/Books --at /books --writable=false",
		"share --app blue /home/ada/Books --at /books --writable --writable",
		"apply --scope blue", "apply --app blue --share blue/books", "apply --share blue",
		"apply --share /books", "apply --share blue/books --all", "apply --all --refresh",
		"apply --all --require-new-volume saved", "apply --app --dry-run",
		"release update", "release update blue", "release update --app blue --zone blue",
		"release update --signal blue", "release update --signal --all",
		"release update --signal --zone blue", "release update --signal --app blue --dry-run",
		"release retry --all", "release replace blue", "release rollback --zone blue",
		"status blue", "status --app blue --app green", "status --watch --interval bad",
		"list blue", "list --zone blue --zone green", "prune --zone blue --zone blue",
		"new --app bad.name", "share blue /path --at /books", "logs blue", "update --app blue",
		"help absent", "release absent --help",
	} {
		t.Run(line, func(t *testing.T) {
			args := strings.Fields(line)
			out, diag, code := runEnv(t, Env{}, args...)
			if code != exitUsage || out != "" || diag == "" {
				t.Fatalf("exit %d, out %q, err %q", code, out, diag)
			}
			// A parse failure before --json still needs a machine-readable answer.
			for _, argv := range [][]string{append(slices.Clone(args), "--json"), append([]string{"--json"}, args...)} {
				out, diag, code = runEnv(t, Env{}, argv...)
				var r struct {
					OK, Changed          *bool
					Outcome, Code, Error string
					Next                 []suggestion
				}
				if err := json.Unmarshal([]byte(out), &r); err != nil || code != exitUsage || diag != "" ||
					strings.Count(out, "\n") != 1 || r.OK == nil || *r.OK || r.Changed == nil || *r.Changed ||
					r.Outcome != "usage" || r.Code != "invalid_arguments" || r.Error == "" ||
					len(r.Next) != 1 || r.Next[0].Purpose == "" || !strings.HasSuffix(r.Next[0].Command, "--help") {
					t.Fatalf("%v: %v, exit %d, out %q, err %q", argv, err, code, out, diag)
				}
				if strings.Contains(line, "--signal") && r.Next[0].Command != "hive release update --signal --help" {
					t.Fatalf("receiver sent to owner help: %s", out)
				}
			}
		})
	}
}

func TestInspectionTargets(t *testing.T) {
	// Even when a zone has the same name as an app, a mixed request
	// must never silently select one or expand to the whole machine.
	for _, verb := range []string{"status", "storage", "ports", "list", "logs", "history", "wait", "diagnose", "release status"} {
		for _, flags := range []string{"--app shared --zone shared", "--zone shared --app shared"} {
			out, diag, code := runEnv(t, Env{}, strings.Fields(verb+" "+flags)...)
			if code != exitUsage || out != "" || !strings.Contains(diag, "--app APP") || !strings.Contains(diag, "--zone ZONE") {
				t.Errorf("%s %s: %d %q %q", verb, flags, code, out, diag)
			}
		}
	}
}

func TestVolumeNameOrder(t *testing.T) {
	for _, args := range []string{
		"--volume-name data --volume /state",
		"--volume /state --volume-name=data",
		"--volume /state --env TZ=UTC --volume-name data",
	} {
		o, err := parse(strings.Fields("new " + args))
		if err != nil || len(o.app.volumes) != 1 || o.app.volumes[0].Name != "data" || o.app.volumes[0].Target != "/state" {
			t.Errorf("%s: %v %v", args, o.app.volumes, err)
		}
	}
	for _, args := range []string{
		"--volume-name data --volume /state --volume /assets",
		"--volume /state --volume /assets --volume-name data --volume-name art",
		"--volume /state --volume-name data --volume /assets --volume-name --dry-run",
	} {
		out, diag, code := runEnv(t, Env{}, strings.Fields("new --app reader --zone shared --image registry.test/reader:main --port 8080 "+args)...)
		if code != exitUsage || out != "" || !strings.Contains(diag, "--volume-name") {
			t.Errorf("%s: %d %s %s", args, code, out, diag)
		}
	}
}

func TestSeparateOwnerHelp(t *testing.T) {
	for _, page := range []string{helpStart, helpMain, helpRelease, helpReleaseUpdate, helpNew, helpApply, helpValidate} {
		for _, hidden := range []string{"--offline", "--signal", "hive serve", "select-release", "hive probe"} {
			if strings.Contains(page, hidden) {
				t.Errorf("owner help mentions %q in %s", hidden, strings.SplitN(page, "\n", 2)[0])
			}
		}
	}
	for line, page := range map[string]string{
		"--help": helpMain, "help release rollback": helpReleaseRollback, "release --help": helpRelease,
		"--offline --help": helpOffline, "release update --signal --help": guides["rights"],
	} {
		out, diag, code := runEnv(t, Env{}, append(strings.Fields(line), "--json")...)
		var r struct {
			OK            bool
			Outcome, Help string
		}
		if err := json.Unmarshal([]byte(out), &r); err != nil || code != exitDone || diag != "" || !r.OK || r.Outcome != "help" || r.Help != page {
			t.Errorf("%s: %v, exit %d, out %q, err %q", line, err, code, out, diag)
		}
	}
}

// Each command sends exactly the target that its options name. Words
// beside the options reach only the command of a shell.
func TestSelectorsReachTheService(t *testing.T) {
	for _, tc := range []struct {
		args string
		path string
		want url.Values
	}{
		{"restart --app web", wire.Restart, url.Values{"app": {"web"}}},
		{"restart --zone apps", wire.Restart, url.Values{"zone": {"apps"}}},
		{"--zone apps restart --json", wire.RestartResult, url.Values{"zone": {"apps"}}},
		{"--app web restart", wire.Restart, url.Values{"app": {"web"}}},
		{"release status --app web", wire.Recovery, url.Values{"app": {"web"}}},
		{"release status --zone apps", wire.Recovery, url.Values{"zone": {"apps"}}},
		{"release hold --app web", wire.Recovery, url.Values{"app": {"web"}, "action": {"hold"}}},
		{"release update --app web", wire.UpdateOnly, url.Values{"app": {"web"}}},
		{"release update --zone apps", wire.UpdateZone, url.Values{"zone": {"apps"}}},
		{"release update --all", wire.UpdateAll, url.Values{}},
		{"diagnose --app web", wire.Status, url.Values{"app": {"web"}, "stats": {"0"}, "recent": {"0"}}},
		{"wait --app web --revision 1234567", wire.Status, url.Values{"app": {"web"}, "stats": {"0"}, "recent": {"0"}, "watch": {"1"}, "interval": {"1"}}},
		{"diagnose --zone apps", wire.Status, url.Values{"zone": {"apps"}, "details": {"1"}}},
		{"prune --zone old --zone older", wire.Prune, url.Values{"zone": {"old", "older"}}},
		{"shell --app web", wire.Shell, url.Values{"app": {"web"}}},
		{"shell --app web ls --app other", wire.Shell, url.Values{"app": {"web"}, "arg": {"ls", "--app", "other"}}},
		{"shell --app web -- --zone apps -- x", wire.Shell, url.Values{"app": {"web"}, "arg": {"--zone", "apps", "--", "x"}}},
	} {
		socket := filepath.Join(t.TempDir(), "hive.sock")
		ln, err := net.Listen("unix", socket)
		if err != nil {
			t.Fatal(err)
		}
		requests := make(chan *url.URL, 10)
		server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests <- r.URL
			w.WriteHeader(http.StatusConflict)
			json.NewEncoder(w).Encode(wire.Error{Error: "stop here"})
		})}
		go server.Serve(ln)
		out, diag, code := runEnv(t, Env{Socket: socket}, strings.Fields(tc.args)...)
		server.Close()
		if code != exitRefused || !strings.Contains(out+diag, "stop here") || len(requests) != 1 {
			t.Errorf("hive %s: %d requests, status %d, %q %q", tc.args, len(requests), code, out, diag)
			continue
		}
		if got := <-requests; got.Path != tc.path || !reflect.DeepEqual(got.Query(), tc.want) {
			t.Errorf("hive %s asked %s", tc.args, got)
		}
	}
	for _, args := range []string{"restart web", "restart --app web api", "diagnose --app web api", "release hold --app web api", "release update --app web api",
		"restart", "restart --zone apps web", "restart --app web --zone apps", "restart --all", "restart --zone apps --zone second", "restart --zone bad/name",
		"release status --app web --zone apps", "new --app web api", "prune old", "shell -- ls", "share --app web --at /music", "share --app web /a /b --at /music"} {
		if out, diag, code := runEnv(t, Env{}, strings.Fields(args)...); code != exitUsage || out != "" || diag == "" {
			t.Errorf("hive %s: status %d, %q %q", args, code, out, diag)
		}
	}
}

func TestShellPreservesFlags(t *testing.T) {
	child := []string{"tool", "--app", "blue", "--json", "--dry-run", "--", "--help"}
	for _, separator := range [][]string{nil, {"--"}} {
		args := append([]string{"shell", "--app", "green"}, separator...)
		o, err := parse(append(args, child...))
		if err != nil || o.appName != "green" || o.json || o.dryRun || o.help ||
			!slices.Equal(o.args, append([]string{"shell"}, child...)) {
			t.Fatalf("lost command or intercepted flag: %v, %+v", err, o)
		}
	}
}
