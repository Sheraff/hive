package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestStorage(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile": "import sites/*.caddy\n",
		"zones/media/reader/reader.container": `[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/reader/library
[Container]
Image=x/reader:main
User=1000:1000
Volume=discarded:/old
Volume=
Volume=queue:/socket:ro
Volume=/var/lib/hive/folders/reader/library:/media:ro
Volume=/srv/photos:/photos
Volume=/tmp
Mount=type=volume,source=unparsed,dst=/unknown,volume-opt=password=do-not-print
`,
		"zones/media/reader/hive.conf":        "[folders]\nlibrary = /home/ada/Library\nspare = /home/ada/Spare\n",
		"zones/media/jobs/jobs.container":     "[Container]\nImage=x/jobs:main\nMount=type=volume,src=queue,dst=/jobs\nVolume=/srv/photos-old:/old\n",
		"zones/web/gallery/gallery.container": "[Container]\nImage=x/gallery:main\nVolume=queue:/data\nVolume=/home/ada/Library:/in:ro\nMount=type=bind,source=/srv/photos/new,target=/new,readonly\n",
		"zones/web/empty/empty.container":     "[Container]\nImage=x/empty:main\n",
	})
	env := listEnv(t, statetest.Debian())
	read := func(app string) []look.StorageMount {
		t.Helper()
		args := []string{"storage", "--json", "--config", dir}
		if app != "" {
			args = append(args, "--app", app)
		}
		out, stderr, code := runEnv(t, env, args...)
		var s look.Storage
		if code != 0 || stderr != "" || json.Unmarshal([]byte(out), &s) != nil || s.App != app || s.Source != "declared" || s.Mounts == nil || strings.Contains(out, "do-not-print") || strings.Contains(out, "discarded") {
			t.Fatalf("inventory (%d) %s %s", code, stderr, out)
		}
		return s.Mounts
	}
	if mounts := read(""); len(mounts) != 11 {
		t.Fatalf("whole inventory: %+v", mounts)
	}
	if mounts := read("empty"); len(mounts) != 0 {
		t.Fatalf("empty app: %+v", mounts)
	}
	mounts := read("reader")
	if len(mounts) != 6 {
		t.Fatalf("reader inventory: %+v", mounts)
	}
	if m := mounts[0]; m.Name != "queue" || m.Access != "ro" || !strings.HasSuffix(m.Path, "/volumes/queue/_data") || !slices.Equal(m.AlsoUsedBy, []string{"media/jobs"}) {
		t.Errorf("wrong volume or claims: %+v", m)
	}
	if m := mounts[1]; m.Kind != "shared" || m.Path != "/home/ada/Library" || m.ViewAccess != "ro" || !slices.Equal(m.AlsoUsedBy, []string{"web/gallery"}) {
		t.Errorf("wrong shared folder: %+v", m)
	}
	if m := mounts[2]; m.Access != "rw" || !slices.Equal(m.AlsoUsedBy, []string{"web/gallery"}) {
		t.Errorf("wrong bind or overlapping paths: %+v", m)
	}
	if mounts[3].Kind != "anonymous" || mounts[4].Access != "unknown" || mounts[5].Access != "unused" || mounts[5].ViewAccess != "ro" {
		t.Errorf("other mounts: %+v", mounts[3:])
	}
	out, _, _ := runEnv(t, env, "storage", "--app", "reader", "--config", dir)
	testkit.Wants(t, "inventory", out, "Declared storage only", "hive storage --live", "media/jobs", "/home/ada/Library", "Pruning this zone", "backups")
	for _, test := range []struct {
		args []string
		code int
	}{{[]string{"--app", "missing"}, 1}, {[]string{"a", "b"}, 2}, {[]string{"--dry-run"}, 2}} {
		if _, _, code := runEnv(t, env, append([]string{"storage", "--config", dir}, test.args...)...); code != test.code {
			t.Errorf("%v returned %d", test.args, code)
		}
	}
}

func TestScaffoldVolume(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Caddyfile":                    "import sites/*.caddy\n",
		"zones/shared/db/db.container": "[Container]\nImage=x/db:main\nMount=type=volume,source=used-data,target=/data,ro=true\nMount=type=volume,source=other-data,dst=/more,ro=false\nMount=type=volume,src=opaque-data,target=/db,volume-opt=password=hidden\n",
	})
	env := listEnv(t, statetest.Debian())
	run := func(name, volume string, extra ...string) (string, string, int) {
		args := []string{"new", "--app", name, "--config", dir, "--zone", "shared", "--image", "registry.example/app:main", "--port", "3000", "--volume", volume}
		return runEnv(t, env, append(args, extra...)...)
	}
	for _, bad := range []string{"", "/", "/tmp/../data", "db:/data:rw", "/srv:/data:rw", "/path\nUser=root", "/%h", "relative"} {
		if _, _, code := run("notes", bad); code != 2 {
			t.Errorf("unsafe volume %q returned %d", bad, code)
		}
	}
	out, _, code := runEnv(t, env, "storage", "--app", "db", "--config", dir, "--json")
	var inventory look.Storage
	if code != 0 || json.Unmarshal([]byte(out), &inventory) != nil || len(inventory.Mounts) != 3 || inventory.Mounts[0].Access != "ro" || inventory.Mounts[1].Access != "rw" || inventory.Mounts[2].Access != "unknown" || strings.Contains(out, "hidden") {
		t.Fatal(out)
	}
	for _, name := range []string{"used", "other", "opaque"} {
		if _, err, code := run(name, "/data"); code != 1 || !strings.Contains(err, "already declares") {
			t.Errorf("existing claim: %d %s", code, err)
		}
	}
	for _, bad := range []string{"", "/host", "bad:rw", ".volume", "a.volume", "x\nUser=root", strings.Repeat("x", 64)} {
		if _, _, code := run("notes", "/data", "--volume-name", bad, "--dry-run"); code != 2 {
			t.Errorf("unsafe volume name %q returned %d", bad, code)
		}
	}
	if _, _, code := runEnv(t, env, "new", "--app", "web", "--zone", "shared", "--config", dir, "--image", "registry.example/app:main", "--port", "80", "--volume-name", "orphan"); code != 2 {
		t.Error("accepted --volume-name without --volume")
	}
	if _, err, code := run("notes", "/data", "--volume-name", "used-data"); code != 1 || !strings.Contains(err, "different --volume-name") {
		t.Fatal("explicit name bypassed existing claim", code, err)
	}
	custom, advice, code := run("used", "/books", "--volume-name", "used-books", "--dry-run")
	if code != 0 || !strings.Contains(custom, "Volume=used-books:/books\n") || !strings.Contains(advice, "reuses used-books ") {
		t.Fatal(code, custom, advice)
	}
	out, errout, code := run("notes", "/var/lib/notes", "--dry-run")
	if code != 0 || !strings.Contains(errout, "reuses notes-notes") || !strings.Contains(errout, "--require-new-volume notes-notes") || !strings.Contains(out, "Volume=notes-notes:/var/lib/notes\n+User=1000:1000") {
		t.Fatalf("preview (%d): %s %s", code, errout, out)
	}
	file := filepath.Join(dir, "zones/shared/notes/notes.container")
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatal("preview wrote the app")
	}
	if _, err, code := run("notes", "/var/lib/notes"); code != 0 {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(file); err != nil || !strings.HasSuffix(out, addedLines(b)) {
		t.Fatal("generated file differs from preview")
	}
}

func TestLiveStorageIsOwnerServiceOnly(t *testing.T) {
	for _, args := range [][]string{{"web", "extra", "--live"}, {"web", "--live", "--at", "/docs"}, {"--live", "--config", "/tmp"}, {"--live=true"}, {"--live", "--offline", "--config", "/tmp"}} {
		if _, _, code := run(t, nil, append([]string{"storage"}, args...)...); code != exitUsage {
			t.Errorf("%v returned %d", args, code)
		}
	}
	if _, stderr, code := run(t, nil, "storage", "--live"); code != exitRefused || !strings.Contains(stderr, "service") {
		t.Errorf("%d: %s", code, stderr)
	}
}

func TestOfflineLiveStorageConflict(t *testing.T) {
	for _, args := range [][]string{{"storage", "--live", "--offline"}, {"storage", "--app", "reader", "--live", "--offline", "--config", "draft"}} {
		out, diag, code := runEnv(t, Env{}, args...)
		if code != exitUsage || out != "" || !strings.Contains(diag, "omit both --offline and --config") || strings.Contains(diag, "socket") {
			t.Fatal(code, out, diag)
		}
		out, diag, code = runEnv(t, Env{}, append(args, "--json")...)
		var result struct{ Outcome, Error string }
		if code != exitUsage || diag != "" || json.Unmarshal([]byte(out), &result) != nil || result.Outcome != "usage" ||
			!strings.Contains(result.Error, "omit both --offline and --config") {
			t.Fatal(code, out, diag)
		}
	}
}

func TestDraftLookupKeepsFolder(t *testing.T) {
	dir := testkit.Config(t, map[string]string{
		"Ada's $draft/Caddyfile":                    "import sites/*.caddy\n",
		"Ada's $draft/zones/apps/web/web.container": "[Container]\nImage=registry.example/web:main\n",
	})
	folder := filepath.Join(dir, "Ada's $draft")
	env := listEnv(t, statetest.Debian())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"list", "--zone", "web"}, "hive list --zone apps"},
		{[]string{"storage", "--app", "missing"}, "hive list"},
	} {
		for _, offline := range []bool{false, true} {
			args := append(tc.args, "--config", folder)
			want := tc.want
			if offline {
				args = append(args, "--offline")
				want += " --offline"
			}
			want += " --config '" + dir + "/Ada'\\''s $draft'"
			out, diag, code := runEnv(t, env, args...)
			if code != exitRefused || out != "" || !strings.Contains(diag, "\n  "+want+"\n") {
				t.Fatal(args, code, out, diag)
			}
			out, diag, code = runEnv(t, env, append(args, "--json")...)
			var result struct {
				Outcome, Config, Zone, App string
				Offline                    bool
				Next                       []suggestion
			}
			if code != exitRefused || diag != "" || json.Unmarshal([]byte(out), &result) != nil || result.Outcome != "refused" ||
				result.Config != folder || result.Offline != offline || result.Zone+result.App != args[2] ||
				len(result.Next) != 1 || result.Next[0].Command != want || result.Next[0].Purpose == "" {
				t.Fatal(args, code, out, diag)
			}
		}
	}
}
