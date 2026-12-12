package execute

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/proxy"
)

// These tests carry out the proxy's changes in a folder of the test's own,
// with a stand-in for Caddy: what is installed and what is put back are real
// files.

// installed makes a folder as /etc/caddy is after an apply, and the way to
// change it.
func installed(t *testing.T) (dir string, files proxyFiles, caddy *fakeCaddy) {
	t.Helper()
	dir = t.TempDir()
	for name, content := range map[string]string{
		"Caddyfile":       "import sites/*.caddy\n",
		"sites/web.caddy": "web.example.com {\n}\n",
		"sites/old.caddy": "old.example.com {\n}\n",
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	caddy = &fakeCaddy{}
	files = proxyFiles{
		dir: dir, of: plan.CaddyDir, pending: filepath.Join(t.TempDir(), "caddy-reload.pending"),
		write: func(path string, content []byte, mode fs.FileMode, uid, gid int) error {
			return os.WriteFile(path, content, mode)
		},
		own:      func(string, int, int) error { return nil },
		validate: caddy.validate,
		reload:   caddy.reload,
	}
	return dir, files, caddy
}

type fakeCaddy struct {
	validated      []proxy.Set
	reloads        int
	refuseValidate string
	refuseReload   string
}

func (c *fakeCaddy) validate(set proxy.Set) error {
	c.validated = append(c.validated, set)
	if c.refuseValidate != "" {
		return &proxy.Refused{Message: c.refuseValidate}
	}
	return nil
}

func (c *fakeCaddy) reload() error {
	c.reloads++
	if c.refuseReload != "" {
		return errors.New(c.refuseReload)
	}
	return nil
}

// read lists a folder's files with their content.
func read(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		rel, _ := filepath.Rel(dir, path)
		files[rel] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func same(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	var lines []string
	for name := range want {
		if got[name] != want[name] {
			lines = append(lines, name+": "+got[name])
		}
	}
	for name := range got {
		if _, wanted := want[name]; !wanted {
			lines = append(lines, name+": is there")
		}
	}
	slices.Sort(lines)
	if len(lines) > 0 {
		t.Errorf("%s:\n  %s", what, strings.Join(lines, "\n  "))
	}
}

func file(path, content string) *plan.File {
	return &plan.File{Path: path, Mode: 0o644, Content: []byte(content)}
}

// One run that changes a file, adds one and removes one.
func threeChanges() []diff.Change {
	return []diff.Change{
		{Kind: diff.InstallFile, Scope: diff.Proxy, File: file("/etc/caddy/Caddyfile", "import sites/*.caddy\n# changed\n")},
		{Kind: diff.InstallFile, Scope: diff.Proxy, File: file("/etc/caddy/sites/new.caddy", "new.example.com {\n}\n")},
		{Kind: diff.Remove, Scope: diff.Proxy, Path: "/etc/caddy/sites/old.caddy"},
		{Kind: diff.ReloadUnit, Scope: diff.Proxy, Unit: plan.ProxyUnit},
	}
}

func TestTheProxyFilesAreInstalledAndCaddyReloaded(t *testing.T) {
	dir, files, caddy := installed(t)
	if err := files.run(threeChanges()); err != nil {
		t.Fatal(err)
	}
	same(t, "the installed files", read(t, dir), map[string]string{
		"Caddyfile":       "import sites/*.caddy\n# changed\n",
		"sites/web.caddy": "web.example.com {\n}\n",
		"sites/new.caddy": "new.example.com {\n}\n",
	})
	if caddy.reloads != 1 {
		t.Errorf("Caddy was reloaded %d times, want once", caddy.reloads)
	}
	// What Caddy was asked about first is the set as it would be.
	if len(caddy.validated) != 1 {
		t.Fatalf("Caddy was asked %d times whether it would run the files", len(caddy.validated))
	}
	set := caddy.validated[0]
	var apps []string
	for _, site := range set.Sites {
		apps = append(apps, site.App)
	}
	if string(set.Caddyfile) != "import sites/*.caddy\n# changed\n" || strings.Join(apps, " ") != "new web" {
		t.Errorf("Caddy was asked about the Caddyfile %q and the files of %v", set.Caddyfile, apps)
	}
}

// A set that Caddy would not run is not installed.
func TestASetThatCaddyRefusesIsNotInstalled(t *testing.T) {
	dir, files, caddy := installed(t)
	before := read(t, dir)
	caddy.refuseValidate = "loading certificates: open /etc/ssl/missing.pem: no such file or directory"
	err := files.run(threeChanges())
	if err == nil || !strings.Contains(err.Error(), "Caddy would not run the proxy's files as this step leaves them: loading certificates: open /etc/ssl/missing.pem: no such file or directory\nNothing was installed") {
		t.Errorf("the error is %v", err)
	}
	same(t, "the installed files", read(t, dir), before)
	if caddy.reloads != 0 {
		t.Error("Caddy was reloaded")
	}
}

// A set can pass that check and still be refused when the running Caddy is
// told to read it. Caddy then goes on with what it ran, so the files it ran
// are put back, each as it was: what is installed is what runs.
func TestWhenCaddyRefusesTheReloadThePreviousFilesAreBack(t *testing.T) {
	dir, files, caddy := installed(t)
	if err := os.Chmod(filepath.Join(dir, "sites/old.caddy"), 0o640); err != nil {
		t.Fatal(err)
	}
	before := read(t, dir)
	caddy.refuseReload = "loading new config: http app module: start: listening on :22: listen tcp :22: bind: address already in use"
	err := files.run(threeChanges())
	const want = "Caddy did not confirm the reload: loading new config: http app module: start: listening on :22: listen tcp :22: bind: address already in use\nThe previous files are back in /etc/caddy. Verify the live routes and check the pending reload."
	if err == nil || err.Error() != want {
		t.Errorf("the error is:\n%v\nwant:\n%s", err, want)
	}
	same(t, "the installed files", read(t, dir), before)
	if info, err := os.Stat(filepath.Join(dir, "sites/old.caddy")); err != nil || info.Mode().Perm() != 0o640 {
		t.Errorf("the file that was removed is back with another mode: %v %v", info, err)
	}

	// The same run again fails the same way, and leaves the same files.
	if err := files.run(threeChanges()); err == nil || err.Error() != want {
		t.Errorf("the second run: %v", err)
	}
	same(t, "the installed files after the second run", read(t, dir), before)
	// Once the cause is gone, it goes through.
	caddy.refuseReload = ""
	if err := files.run(threeChanges()); err != nil {
		t.Fatal(err)
	}
	if _, there := read(t, dir)["sites/new.caddy"]; !there {
		t.Error("the new file was not installed")
	}
}

// Without a change that says so, Caddy is not told anything: a Caddy that
// does not run gets its files, and is left stopped.
func TestWithoutAReloadCaddyIsNotAsked(t *testing.T) {
	dir, files, caddy := installed(t)
	changes := threeChanges()
	if err := files.run(changes[:3]); err != nil {
		t.Fatal(err)
	}
	if caddy.reloads != 0 {
		t.Errorf("Caddy was reloaded %d times", caddy.reloads)
	}
	if _, there := read(t, dir)["sites/new.caddy"]; !there {
		t.Error("the new file was not installed")
	}
}

// hive owns the folder of the apps' files and nothing else of Caddy's.
func TestOnlyTheAppsFilesAreRemoved(t *testing.T) {
	dir, files, _ := installed(t)
	before := read(t, dir)
	for _, path := range []string{"/etc/caddy/Caddyfile", "/etc/caddy/sites", "/etc/caddy", "/etc/passwd", "/etc/caddy/sites/../Caddyfile"} {
		err := files.run([]diff.Change{{Kind: diff.Remove, Scope: diff.Proxy, Path: path}})
		if err == nil {
			t.Errorf("%s was removed", path)
		}
		same(t, "the installed files after "+path, read(t, dir), before)
	}
}

// What Caddy prints is one line of JSON per message. hive shows the error
// among them, with the names of the config folder.
func TestWhatCaddySaid(t *testing.T) {
	set := proxy.Set{Sites: []proxy.File{{App: "web", Source: "zones/main/web/proxy.caddy"}}}
	tests := []struct {
		name, output, want string
	}{
		{
			name: "a file that cannot be read as a Caddyfile",
			output: `{"level":"info","ts":1796900000.1,"msg":"maxprocs: Leaving GOMAXPROCS=2: CPU quota undefined"}
{"level":"info","ts":1796900000.2,"msg":"using config from file","file":"/tmp/hive-caddy-1/caddy/Caddyfile"}
Error: adapting config using caddyfile: /tmp/hive-caddy-1/caddy/sites/web.caddy:2: unrecognized directive: no_such_directive
`,
			want: "adapting config using caddyfile: zones/main/web/proxy.caddy:2: unrecognized directive: no_such_directive",
		},
		{
			name: "the running Caddy refuses the files at a reload",
			output: `{"level":"info","ts":1796900000.1,"msg":"using config from file","file":"/etc/caddy/Caddyfile"}
{"level":"info","ts":1796900000.2,"msg":"adapted config to JSON","adapter":"caddyfile"}
Error: sending configuration to instance: caddy responded with error: HTTP 400: {"error":"loading config: loading new config: http app module: start: listening on :22: listen tcp :22: bind: address already in use"}
`,
			want: "loading config: loading new config: http app module: start: listening on :22: listen tcp :22: bind: address already in use",
		},
		{
			name: "Caddy does not run",
			output: `{"level":"info","ts":1796900000.1,"msg":"using config from file","file":"/etc/caddy/Caddyfile"}
Error: sending configuration to instance: performing request: Post "http://localhost:2019/load": dial tcp [::1]:2019: connect: connection refused
`,
			want: `sending configuration to instance: performing request: Post "http://localhost:2019/load": dial tcp [::1]:2019: connect: connection refused`,
		},
		{
			name:   "an error as a line of JSON",
			output: `{"level":"error","ts":1796900000.1,"msg":"loading certificates: open /tmp/hive-caddy-1/caddy/cert.pem: no such file or directory"}` + "\n",
			want:   "loading certificates: open cert.pem: no such file or directory",
		},
		{name: "something else", output: "caddy: command not understood\n", want: "caddy: command not understood"},
	}
	for _, tt := range tests {
		if got := caddySaid(tt.output, "/tmp/hive-caddy-1/caddy/", set); got != tt.want {
			t.Errorf("%s:\n got: %s\nwant: %s", tt.name, got, tt.want)
		}
	}
}

// A secret never leaves in an error: a message that holds one of its lines
// is dropped.
func TestAnErrorNeverHoldsTheSecret(t *testing.T) {
	content := []byte("GREETING=hello\nPASSWORD=hunter2-hunter2\n")
	harmless := errors.New("systemd-run failed with status 125: Error: secret data must be larger than 0 and less than 512000 bytes")
	if got := withheld(harmless, content); got != harmless {
		t.Errorf("a message without the secret was changed: %v", got)
	}
	if withheld(nil, content) != nil {
		t.Error("no error became one")
	}
	for _, message := range []string{
		"sh: 1: PASSWORD=hunter2-hunter2: not found",
		"Error: reading secret: unexpected data \"GREETING=hello\\nPASSWORD=hunter2-hunter2\\n\"",
	} {
		got := withheld(errors.New(message), content)
		if got == nil || strings.Contains(got.Error(), "hunter2") || strings.Contains(got.Error(), "hello") {
			t.Errorf("the secret is in the error: %v", got)
		}
		if !strings.Contains(got.Error(), "its message is withheld") {
			t.Errorf("the error does not say that its message is withheld: %v", got)
		}
	}
}

// A hostname whose DNS is not as it must be is a reason to refuse, unless
// the owner said to go ahead: then it is a note, and nothing is refused.
func TestHostnameVerdict(t *testing.T) {
	problems := []string{"The new hostname new.example.com does not resolve (no such name)."}
	var v Verdict
	hostnameVerdict(&v, problems, Options{})
	if len(v.Refusals) != 1 || len(v.Notes) != 0 || v.Refusals[0] != problems[0]+" Verify DNS separately before using --no-dns-check. Keep the same apply target." {
		t.Errorf("without the option: %+v", v)
	}
	v = Verdict{}
	hostnameVerdict(&v, problems, Options{NoDNSCheck: true})
	if len(v.Refusals) != 0 || len(v.Notes) != 1 || v.Notes[0] != "proxy: given to Caddy all the same, as asked (--no-dns-check): "+problems[0] {
		t.Errorf("with the option: %+v", v)
	}
	v = Verdict{}
	hostnameVerdict(&v, nil, Options{})
	if len(v.Refusals)+len(v.Notes) != 0 {
		t.Errorf("with nothing wrong: %+v", v)
	}
}

func TestPendingBeforeWritesUntilAcknowledged(t *testing.T) {
	for _, removal := range []bool{false, true} {
		_, p, _ := installed(t)
		changes := threeChanges()
		phase := plan.CaddyInstalling
		if removal {
			changes = changes[2:]
			phase = plan.CaddyRemoving
		} else {
			changes = append(changes[:2], changes[3])
		}
		pending := func() {
			t.Helper()
			if got, err := os.ReadFile(p.pending); err != nil || string(got) != phase {
				t.Fatalf("marker %q, want %q: %v", got, phase, err)
			}
		}
		write := p.write
		p.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
			if path != p.pending {
				pending()
			}
			return write(path, data, mode, uid, gid)
		}
		p.reload = func() error { pending(); return errors.New("reply lost") }
		if err := p.run(changes); err == nil {
			t.Fatal("lost reply reported as success")
		}
		pending()
		p.reload = func() error { pending(); return nil }
		if err := p.run(changes); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(p.pending); !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

func TestMarkerFailureDoesNotInstallSites(t *testing.T) {
	dir, p, caddy := installed(t)
	before := read(t, dir)
	p.write = func(path string, data []byte, mode fs.FileMode, uid, gid int) error {
		if path != p.pending {
			t.Fatalf("installed %s without recording the reload", path)
		}
		return errors.New("read only")
	}
	if err := p.run(threeChanges()); err == nil || caddy.reloads != 0 {
		t.Fatal(err, caddy.reloads)
	}
	same(t, "untouched site files", read(t, dir), before)
}
