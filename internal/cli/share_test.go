package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestSharePreview(t *testing.T) {
	const unit = "zones/media/reader/reader.container"
	const conf = "zones/media/reader/hive.conf"
	const original = "[Unit]\nDescription=demo\n[Container]\nImage=example.org/app:main\nUser=500\nGroup=600\nVolume=data:/data\nEnvironment=TOKEN=do-not-print\n"
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": "import sites/*.caddy\n", unit: original,
		"zones/media/worker/worker.container": "[Container]\nImage=example.org/worker:main\n",
	})
	args := []string{"share", "--app", "reader", "/home/ada/My Library", "--config", dir, "--at", "/music", "--dry-run"}
	// No settings, host accounts, Caddy adapter or service available.
	run := func(extra ...string) string {
		t.Helper()
		out, stderr, code := runEnv(t, Env{SettingsPath: t.TempDir()}, append(args, extra...)...)
		if code != 0 || stderr != "" || strings.Contains(out, "do-not-print") {
			t.Fatal(out, stderr, code)
		}
		return out
	}
	const view = "/var/lib/hive/folders/reader/music"
	want := []config.ShareEdit{
		{File: conf, Section: "folders", Line: "music = /home/ada/My Library"},
		{File: unit, Section: "Unit", Line: "AssertPathIsMountPoint=" + view},
		{File: unit, Section: "Container", Line: "Volume=" + view + ":/music:ro"},
	}
	const access = "The whole zone media may read this view. Declared apps are reader, worker."
	text := run()
	testkit.Wants(t, "human preview", text, access, "No files changed", "hive apply --share reader/music --dry-run", "separately", "--require-new-volume")
	testkit.Wants(t, "edits", text,
		"--- /dev/null\n+++ b/"+conf+"\n@@ -0,0 +1,2 @@\n+[folders]\n+"+want[0].Line+"\n",
		"--- a/"+unit+"\n+++ b/"+unit+"\n@@ -1,0 +2,1 @@\n+"+want[1].Line+"\n@@ -3,0 +5,1 @@\n+"+want[2].Line+"\n")
	var result struct {
		Outcome, Access, Zone, InputProblem string
		ZoneApps                            []string
		Offline                             bool
		Edits                               []config.ShareEdit
	}
	out := run("--json", "--offline")
	testkit.Wants(t, "preview notes", out, access, "source directory was not checked")
	if err := os.Chmod(filepath.Join(dir, unit), 0400); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Zone != "media" || !slices.Equal(result.ZoneApps, []string{"reader", "worker"}) || result.InputProblem != "" {
		t.Fatal(err, out)
	}
	for _, extra := range [][]string{nil, {"--json"}} {
		response, diag, code := runEnv(t, Env{}, append(slices.Clone(args), extra...)...)
		if code != exitRefused || diag != "" || strings.Contains(response, "Omit --dry-run") ||
			strings.Contains(response, "hive apply") || strings.Contains(response, "do-not-print") {
			t.Fatal(code, response, diag)
		}
		testkit.Wants(t, "read-only checkout", response, unit+" is read-only for its owner", want[0].Line)
		if extra != nil {
			if err := json.Unmarshal([]byte(response), &result); err != nil ||
				result.Outcome != "refused" || !strings.Contains(result.InputProblem, "read-only") {
				t.Fatal(err, response)
			}
			testkit.Wants(t, "write blocked", response, `"ok": false`, `"code": "write_blocked"`, `"changed": false`)
		}
	}
	if _, diag, code := runEnv(t, Env{}, args[:len(args)-1]...); code == 0 || !strings.Contains(diag, unit+" is read-only for its owner") {
		t.Fatal(code, diag)
	}
	write, stderr, code := runEnv(t, Env{}, append(slices.Clone(args[:len(args)-1]), "--json")...)
	var failure struct {
		OK, Changed          *bool
		Outcome, Code, Error string
		Next                 []suggestion
	}
	if err := json.Unmarshal([]byte(write), &failure); err != nil || code != exitRefused || stderr != "" ||
		failure.OK == nil || *failure.OK || failure.Changed != nil || failure.Code != "write_failed" ||
		failure.Outcome != "failed" || !strings.Contains(failure.Error, "read-only") ||
		len(failure.Next) != 1 || failure.Next[0].Command != "hive validate --config "+draftArgument(dir) ||
		strings.Contains(write, "do-not-print") {
		t.Fatal(err, code, stderr, write)
	}
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Outcome != "preview" || result.Access != "ro" || !result.Offline || !slices.Equal(result.Edits, want) {
		t.Fatal(err, out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, unit)); err != nil || string(b) != original {
		t.Fatal("unit changed", err)
	}
	if _, err := os.Stat(filepath.Join(dir, conf)); !os.IsNotExist(err) {
		t.Fatal("hive.conf was created", err)
	}
	for _, bad := range [][]string{
		args[:5], args[2:], append(args, "--at", "/other"), append(args, "/home/ada/Other"),
		{"share", "--app", "reader", "/home/ada/Library", "--at", "/music"},
	} {
		out, err, code := runEnv(t, Env{}, bad...)
		if code == 0 || out != "" || err == "" {
			t.Fatal(bad, code, out, err)
		}
	}
}

func TestSharePreviewRefusals(t *testing.T) {
	const user = "User=1000:1000\n"
	const source = "/home/ada/Library"
	for _, tc := range []struct{ source, target, lines, folder, want string }{
		{"/home/ada", "/music", user, "", "below /home"},
		{"/home/ada/Library\n[folders]", "/music", user, "", "simple folder"},
		{"/home/ada/.ssh", "/music", user, "", "hidden"},
		{"/home/ada/../Library", "/music", user, "", "full path"},
		{source, "/music:rw", user, "", "--at"},
		{source, "/proc", user, "", "system directory"},
		{source, "/music", "", "", "numeric"},
		{source, "/music", "User=1000", "", "numeric"},
		{source, "/music", user + "UserNS=keep-id", "", "numeric"},
		{source, "/music", user + "[Container]", "", "repeated"},
		{source, "/music", user + "# text\r", "", "line endings"},
		{source, "/music", user + "PodmanArgs=--label=do-not-print", "", "PodmanArgs"},
		{source, "/music", user + "Secret=reader:do-not-print,target=/music/token", "", "Secret="},
		{source, "/music", user + "Tmpfs=/music", "", "Tmpfs="},
		{source, "/music", user + "Volume=queue:/music/queue", "", "overlaps"},
		{source, "/music", user + "Volume=", "", "Volume="},
		{source, "/music", user + "Mount=type=bind,src=/home/ada,dst=/library", "", "bind mount"},
		{source, "/music", user + "Mount=type=volume,source=other,dst=/storage,volume-opt=password=do-not-print", "", "cannot verify"},
		{source, "/music", user + "[Unit]\nAssertPathIsMountPoint=", "", "AssertPathIsMountPoint"},
		{source, "/music", user + "[Unit]\nAssertPathExists=", "", "AssertPathExists"},
		{source, "/music", user, "music = /home/ada/Other", "already declared"},
		{source, "/music", user, "files = /home/ada/Library/Files", "overlaps a share"},
	} {
		dir := testkit.Config(t, map[string]string{
			"Caddyfile":                           "import sites/*.caddy\n",
			"zones/media/reader/reader.container": "[Container]\nImage=example.org/app:main\n" + tc.lines + "\n",
			"zones/media/reader/hive.conf":        "[folders]\n" + tc.folder + "\n",
		})
		args := []string{"share", "--app", "reader", tc.source, "--config", dir, "--at", tc.target}
		for _, cmd := range [][]string{args, append(args, "--writable")} {
			out, stderr, code := runEnv(t, Env{}, cmd...)
			if code == 0 || out != "" || !strings.Contains(stderr, tc.want) || strings.Contains(stderr, "do-not-print") {
				t.Errorf("%+v %v => %d %q %q", tc, cmd, code, out, stderr)
			}
		}
	}
}

func TestWritableShare(t *testing.T) {
	const base = "zones/notes/mirror/"
	const unit = base + "mirror.container"
	const original = "[Container]\nUser=1000:1000\nVolume=state:/data\nEnvironment=TOKEN=do-not-print\n"
	const source = "/home/ada/Field Notes"
	const view = "/var/lib/hive/folders/mirror/vault"
	const mount = "Volume=" + view + ":/vault:rw"
	const preview = "hive apply --zone notes --dry-run"
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": "import sites/*.caddy\n", unit: original,
		"zones/notes/db/db.container": "[Container]\nImage=example.org/db:main\n",
	})
	args := []string{"share", "--app", "mirror", source, "--at", "/vault", "--writable", "--config", dir}
	run := func(extra ...string) string {
		t.Helper()
		out, diag, code := runEnv(t, Env{}, append(args, extra...)...)
		if code != 0 || diag != "" || strings.Contains(out, "do-not-print") ||
			strings.Contains(out, "apply --share") || strings.Contains(out, "--require-new-volume") {
			t.Fatal(code, out, diag)
		}
		testkit.Wants(t, "writable", out, "change or delete the owner's files in "+source,
			"every app in zone notes with write access", "db, mirror", "all changes in this zone", preview, mount)
		return out
	}
	testkit.Wants(t, "proposed edits", run("--dry-run"), "No files changed.", "+++ b/"+unit,
		"+++ b/"+base+"hive.conf", "+vault = "+source, "+AssertPathIsMountPoint="+view, "+"+mount)
	tty, diag, code := runTerminal(t, 72, "", append(args, "--dry-run")...)
	if code != 0 || diag != "" || strings.Contains(tty, "do-not-print") {
		t.Fatal(code, tty, diag)
	}
	testkit.Wants(t, "interactive", tty, "32m+"+mount, "33m! Proceed only if", "36m"+preview)
	var result struct {
		Access, Outcome string
		Changed         bool
		ZoneApps        []string
		Next            []suggestion
	}
	out := run("--dry-run", "--json")
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Access != "rw" || result.Changed ||
		result.Outcome != "preview" || !slices.Equal(result.ZoneApps, []string{"db", "mirror"}) ||
		len(result.Next) != 1 || result.Next[0].Command != preview {
		t.Fatal(err, out)
	}
	if b, err := os.ReadFile(filepath.Join(dir, unit)); err != nil || string(b) != original {
		t.Fatal("preview edited the container", err)
	}
	if _, err := os.Stat(filepath.Join(dir, base+"hive.conf")); !os.IsNotExist(err) {
		t.Fatal("preview created hive.conf", err)
	}
	out = run("--json")
	if err := json.Unmarshal([]byte(out), &result); err != nil || result.Access != "rw" || !result.Changed ||
		result.Outcome != "written" || len(result.Next) != 3 || result.Next[2].Command != preview {
		t.Fatal(err, out)
	}
	data, err := os.ReadFile(filepath.Join(dir, unit))
	if err != nil {
		t.Fatal(err)
	}
	testkit.Wants(t, "saved edits", string(data), mount, "AssertPathIsMountPoint="+view, "Volume=state:/data", "Environment=TOKEN=do-not-print")
	out, diag, code = runEnv(t, Env{}, "storage", "--app", "mirror", "--config", dir, "--offline", "--json")
	if code != 0 {
		t.Fatal(out, diag)
	}
	testkit.Wants(t, "writable host view", out, `"viewAccess": "rw"`, source)
}

func TestShareWritesOnlyDraft(t *testing.T) {
	const base = "zones/media/reader/"
	const unit = base + "reader.container"
	const conf = base + "hive.conf"
	const original = "[Container]\nImage=example.org/app:main\nUser=500:600\nVolume=data:/data\nEnvironment=TOKEN=do-not-print"
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": "import sites/*.caddy\n", unit: original, base + ".keep": "unchanged",
	})
	if err := os.Chmod(filepath.Join(dir, unit), 0600); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	run := func(source, at string, want int) string {
		t.Helper()
		out, diag, code := runEnv(t, Env{}, "share", "--app", "reader", source, "--at", at, "--config", dir, "--json", "--offline")
		if code != want || strings.Contains(out+diag, "do-not-print") {
			t.Fatalf("%d: %s %s", code, out, diag)
		}
		return out + diag
	}
	out := run("/home/ada/My Library", "/books", 0)
	testkit.Wants(t, "record of draft additions", out, `"outcome": "written"`, `"access": "ro"`)
	firstUnit, firstConf := read(unit), read(conf)
	testkit.Wants(t, "preserved settings", firstUnit, "Environment=TOKEN=do-not-print\n", "Volume=data:/data", "[Unit]\nAssertPathIsMountPoint=/var/lib/hive/folders/reader/books")
	testkit.Wants(t, "new section", firstConf, "[folders]\nbooks = /home/ada/My Library\n")
	testkit.Wants(t, "existing share", run("/home/ada/My Library", "/books", 1), "hive storage --app reader", "hive share --help")
	if read(unit) != firstUnit || read(conf) != firstConf {
		t.Fatal("failed edit changed draft")
	}
	if err := os.WriteFile(filepath.Join(dir, conf), []byte("# keep this\n"+firstConf+"[rights]\n# no rights\n"), 0600); err != nil {
		t.Fatal(err)
	}
	run("/home/ada/Films", "/films", 0)
	got := read(conf)
	testkit.Wants(t, "merged sections", got, "# keep this\n[folders]\nfilms = /home/ada/Films", "books = /home/ada/My Library", "[rights]\n# no rights")
	if strings.Count(got, "[folders]") != 1 || strings.Count(read(unit), "[Unit]") != 1 || read(base+".keep") != "unchanged" {
		t.Fatal("lost file or duplicated section")
	}
	for _, name := range []string{unit, conf} {
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || info.Mode() != 0600 {
			t.Fatal(name, info, err)
		}
	}
	if out, diag, code := runEnv(t, Env{}, "validate", "--config", dir, "--offline"); code != 0 {
		t.Fatal(out, diag)
	}
}

func TestShareDefaultsToConfiguredCheckout(t *testing.T) {
	const unit = "zones/media/reader/reader.container"
	const original = "[Container]\nImage=example.org/app:main\nUser=1000:1000\nEnvironment=TOKEN=do-not-print"
	dir := testkit.Config(t, map[string]string{"Caddyfile": "import sites/*.caddy\n", unit: original})
	env := Env{SettingsPath: settingsFor(t, dir)}
	read := func() string {
		b, err := os.ReadFile(filepath.Join(dir, unit))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	args := []string{"share", "--app", "reader", "/home/ada/Field Notes", "--at", "/books"}
	if out, diag, code := runEnv(t, env, append(args, "--dry-run")...); code != 0 || read() != original || !strings.Contains(out, "hive apply --share reader/books --dry-run") {
		t.Fatal(code, out, diag)
	}
	if out, diag, code := runEnv(t, env, append(args, "--offline")...); code != exitUsage || read() != original {
		t.Fatal(code, out, diag)
	}
	if out, diag, code := runEnv(t, env, args...); code != 0 || !strings.Contains(read(), ":/books:ro") || !strings.Contains(out, "hive validate") || !strings.Contains(out, "hive storage --app reader") || strings.Contains(out, "--offline") {
		t.Fatal(code, out, diag)
	} else {
		testkit.Wants(t, "written edits", out, "UPDATED   media/reader", "+++ b/"+unit,
			"@@ -1,0 +2,1 @@\n+Volume=/var/lib/hive/folders/reader/books:/books:ro",
			"@@ -4,0 +6,3 @@\n+\n+[Unit]\n+AssertPathIsMountPoint=", "final line")
		if strings.Contains(out, "do-not-print") {
			t.Fatal("wrote an old line to stdout")
		}
	}
}
