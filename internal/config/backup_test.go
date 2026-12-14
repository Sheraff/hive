package config

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
)

func TestBackupPolicyAccepted(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		want          map[string]string
	}{
		{"no section, no policy", "[folders]\nmusic = /srv/music\n", nil},
		{"an empty section", "[backup]\n", map[string]string{}},
		{"every kind of key and class", `[backup]
# The database is exported by backup.sh.
db-data = script
web_data.1 = files
folder:music = files
bind:/var/cache/app = disposable
`, map[string]string{"db-data": "script", "web_data.1": "files", "folder:music": "files", "bind:/var/cache/app": "disposable"}},
		{"spaces and line ends of another system", "  [backup]  \r\n  data=files  \r\n", map[string]string{"data": "files"}},
		// Under [backup] a hidden folder in the container is only a path.
		{"a bind under a hidden folder", "[backup]\nbind:/root/.cache = disposable\n", map[string]string{"bind:/root/.cache": "disposable"}},
		{"with the other sections", "[rights]\nmay = update\n[backup]\nv = files\n[updates]\npolicy = manual\n", map[string]string{"v": "files"}},
	} {
		conf, problems := parseHiveConf([]byte(tt.content))
		if len(problems) > 0 || !reflect.DeepEqual(conf.Backup, tt.want) {
			t.Errorf("%s: got %#v with the problems %q, want %#v", tt.name, conf.Backup, problems, tt.want)
		}
	}
}

func TestBackupPolicyRefused(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		want          []string
	}{
		{"no class", "[backup]\ndata\n", []string{`line 2: write a backup policy as "name = files"`}},
		{"an empty class", "[backup]\ndata =\n", []string{`line 2: write a backup policy as`}},
		{"an empty key", "[backup]\n= files\n", []string{`line 2: write a backup policy as`}},
		{"an unknown class", "[backup]\ndata = restic\n", []string{`line 2: "restic" is no backup policy.`}},
		{"a class with a capital", "[backup]\ndata = Files\n", []string{`line 2: "Files" is no backup policy.`}},
		{"two classes", "[backup]\ndata = files script\n", []string{`line 2: "files script" is no backup policy.`}},
		{"a path to a hook", "[backup]\ndata = /home/ada/dump.sh\n", []string{`line 2: "/home/ada/dump.sh" is no backup policy.`}},
		{"a command", "[backup]\ndata = script pg_dump\n", []string{`line 2: "script pg_dump" is no backup policy.`}},
		{"a key twice", "[backup]\ndata = files\ndata = disposable\n", []string{"line 3: data is there twice."}},
		{"a bind twice", "[backup]\nbind:/a = files\nbind:/a = files\n", []string{"line 3: bind:/a is there twice."}},
		{"a section twice", "[backup]\na = files\n[backup]\nb = files\n", []string{"line 3: the section [backup] is there twice."}},
		{"a volume name with a space", "[backup]\nmy data = files\n", []string{`line 2: "my data": a named volume is written by its exact name`}},
		{"a volume name with a dot first", "[backup]\n.data = files\n", []string{`line 2: ".data": a named volume`}},
		{"an unknown prefix", "[backup]\nvolume:data = files\n", []string{`line 2: "volume:data": a named volume`}},
		{"a host path as key", "[backup]\n/srv/data = files\n", []string{`line 2: "/srv/data": a named volume`}},
		{"a folder without a name", "[backup]\nfolder: = files\n", []string{`line 2: "folder:": write a shared folder as folder:NAME`}},
		{"a folder name with a capital", "[backup]\nfolder:Music = files\n", []string{`line 2: "folder:Music": write a shared folder`}},
		{"a folder path", "[backup]\nfolder:/home/ada/Music = files\n", []string{`line 2: "folder:/home/ada/Music": write a shared folder`}},
		{"a relative bind", "[backup]\nbind:data = files\n", []string{`line 2: "bind:data": write a bind mount as bind:/path/in/the/container`}},
		{"an empty bind", "[backup]\nbind: = files\n", []string{`line 2: "bind:": write a bind mount`}},
		{"the root as bind", "[backup]\nbind:/ = files\n", []string{`line 2: "bind:/": write a bind mount`}},
		{"a bind with a final slash", "[backup]\nbind:/data/ = files\n", []string{`line 2: "bind:/data/": write a bind mount`}},
		{"a bind with ..", "[backup]\nbind:/data/../etc = files\n", []string{`line 2: "bind:/data/../etc": write a bind mount`}},
		{"a bind with //", "[backup]\nbind://data = files\n", []string{`line 2: "bind://data": write a bind mount`}},
		{"a bind with options", "[backup]\nbind:/data:ro = files\n", []string{`line 2: "bind:/data:ro": write a bind mount`}},
		{"a bind with a backslash", "[backup]\nbind:/da\\ta = files\n", []string{`line 2: "bind:/da\\ta": write a bind mount`}},
		{"a bind with a control character", "[backup]\nbind:/da\tta = files\n", []string{`line 2: "bind:/da\tta": write a bind mount`}},
		// One bad line does not hide the next, nor another section's.
		{"several problems", "[backup]\na = b\nc\n[rights]\nmay = all\n",
			[]string{`line 2: "b" is no backup policy.`, "line 3: write a backup policy", `line 5: "all" cannot be given to an app.`}},
	} {
		_, problems := parseHiveConf([]byte(tt.content))
		if len(problems) != len(tt.want) {
			t.Errorf("%s: problems:\n  %s\nwant %d:\n  %s", tt.name, strings.Join(problems, "\n  "), len(tt.want), strings.Join(tt.want, "\n  "))
			continue
		}
		for i, want := range tt.want {
			if !strings.HasPrefix(problems[i], want) {
				t.Errorf("%s: problem %d:\n  %s\nwant it to start with:\n  %s", tt.name, i, problems[i], want)
			}
		}
	}
}

func TestBackupConf(t *testing.T) {
	retained, problems := parseBackupConf([]byte("# Old data, kept on purpose.\n[retained]\nold-data = files\ncache.v1 = disposable\n"))
	if len(problems) > 0 || !reflect.DeepEqual(retained, map[string]string{"old-data": "files", "cache.v1": "disposable"}) {
		t.Errorf("got %v with %q", retained, problems)
	}
	if retained, problems := parseBackupConf([]byte("# nothing yet\n")); retained != nil || len(problems) > 0 {
		t.Errorf("a file without a section: got %v with %q", retained, problems)
	}
	if retained, problems := parseBackupConf([]byte("[retained]\n")); retained == nil || len(retained) > 0 || len(problems) > 0 {
		t.Errorf("an empty section: got %#v with %q", retained, problems)
	}

	for _, tt := range []struct {
		name, content string
		want          []string
	}{
		{"a line before the section", "old = files\n", []string{"line 1: this line is in no section. A backup.conf has its lines under [retained]."}},
		{"another section", "[backup]\nold = files\n", []string{"line 1: there is no section [backup]. The one section of a backup.conf is [retained]."}},
		{"a section of zone.conf", "[firewall]\n", []string{"line 1: there is no section [firewall]."}},
		{"the section twice", "[retained]\na = files\n[retained]\nb = files\n", []string{"line 3: the section [retained] is there twice."}},
		{"script is for apps", "[retained]\nold = script\n", []string{`line 2: "script": a retained volume is files`}},
		{"an unknown class", "[retained]\nold = keep\n", []string{`line 2: "keep": a retained volume`}},
		{"no class", "[retained]\nold\n", []string{`line 2: write a retained volume as "name = files"`}},
		{"a folder", "[retained]\nfolder:music = files\n", []string{`line 2: "folder:music" cannot be a named volume's name.`}},
		{"a bind", "[retained]\nbind:/data = files\n", []string{`line 2: "bind:/data" cannot be a named volume's name.`}},
		{"a path", "[retained]\n/srv/old = files\n", []string{`line 2: "/srv/old" cannot be`}},
		{"a volume twice", "[retained]\nold = files\nold = disposable\n", []string{"line 3: old is there twice."}},
	} {
		_, problems := parseBackupConf([]byte(tt.content))
		if len(problems) != len(tt.want) {
			t.Errorf("%s: problems:\n  %s\nwant %d:\n  %s", tt.name, strings.Join(problems, "\n  "), len(tt.want), strings.Join(tt.want, "\n  "))
			continue
		}
		for i, want := range tt.want {
			if !strings.HasPrefix(problems[i], want) {
				t.Errorf("%s: problem %d:\n  %s\nwant it to start with:\n  %s", tt.name, i, problems[i], want)
			}
		}
	}
}

// A config without any backup file is loaded as before, with nothing set.
func TestLoadWithoutBackup(t *testing.T) {
	cfg, problems := Load(valid())
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	z := cfg.Zones[0]
	if z.Retained != nil || z.Hooks.Prepare != nil || z.Hooks.Verify != nil {
		t.Errorf("zone: %+v", z)
	}
	for _, a := range z.Apps {
		if a.Backup != nil || a.Hooks.Prepare != nil || a.Hooks.Verify != nil {
			t.Errorf("%s: backup %v, hooks %+v", a.Name, a.Backup, a.Hooks)
		}
	}
}

func TestLoadBackup(t *testing.T) {
	f := valid()
	f["zones/shared/demo-clock/hive.conf"] = file("[backup]\nclock-data = script\nbind:/cache = disposable\n")
	f["zones/shared/demo-clock/backup.sh"] = file("pg_dump > \"$HIVE_BACKUP_DIR/db.sql\"\n")
	f["zones/shared/demo-clock/verify.sh"] = file("")
	f["zones/shared/backup.conf"] = file("[retained]\nold-data = files\n")
	f["zones/shared/backup.sh"] = file("#!/bin/sh\nexit 0\n")
	cfg, problems := Load(f)
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	z := cfg.Zones[0]
	if !reflect.DeepEqual(z.Retained, map[string]string{"old-data": "files"}) {
		t.Errorf("retained = %v", z.Retained)
	}
	if string(z.Hooks.Prepare) != "#!/bin/sh\nexit 0\n" || z.Hooks.Verify != nil {
		t.Errorf("zone hooks = %+v", z.Hooks)
	}
	c, g := z.Apps[0], z.Apps[1]
	if !reflect.DeepEqual(c.Backup, map[string]string{"clock-data": "script", "bind:/cache": "disposable"}) {
		t.Errorf("backup = %v", c.Backup)
	}
	// An empty verify.sh is there: whether it does anything is for the plan.
	if string(c.Hooks.Prepare) != "pg_dump > \"$HIVE_BACKUP_DIR/db.sql\"\n" || c.Hooks.Verify == nil || len(c.Hooks.Verify) != 0 {
		t.Errorf("demo-clock hooks = %+v", c.Hooks)
	}
	if g.Backup != nil || g.Hooks.Prepare != nil {
		t.Errorf("demo-graph: %v %+v", g.Backup, g.Hooks)
	}
	if c.BackupScriptPath() != "zones/shared/demo-clock/backup.sh" || z.VerifyScriptPath() != "zones/shared/verify.sh" || z.BackupConfPath() != "zones/shared/backup.conf" {
		t.Error("paths", c.BackupScriptPath(), z.VerifyScriptPath(), z.BackupConfPath())
	}
}

// Coverage is the plan's question: a policy that names no mount of the app,
// a script without a policy and a verify.sh alone leave the app deployable.
func TestLoadLeavesCoverageToThePlan(t *testing.T) {
	f := valid()
	f["zones/shared/demo-clock/hive.conf"] = file("[backup]\nno-such-volume = files\nfolder:undeclared = files\nbind:/nowhere = script\n")
	f["zones/shared/demo-graph/verify.sh"] = file("true\n")
	f["zones/shared/verify.sh"] = file("true\n")
	f["zones/shared/backup.conf"] = file("[retained]\nclock-data = files\n")
	if _, problems := Load(f); len(problems) > 0 {
		t.Error(problems)
	}
}

func TestLoadBackupRefused(t *testing.T) {
	big := strings.Repeat("#", maxBackupFile+1)
	for _, tt := range []struct {
		name   string
		change func(fstest.MapFS)
		want   string
	}{
		{"a bad [backup] line", func(f fstest.MapFS) { f["zones/shared/demo-clock/hive.conf"] = file("[backup]\ndata = keep\n") },
			`zones/shared/demo-clock/hive.conf, line 2: "keep" is no backup policy.`},
		{"a bad backup.conf", func(f fstest.MapFS) { f["zones/shared/backup.conf"] = file("[retained]\ndata = script\n") },
			`zones/shared/backup.conf, line 2: "script": a retained volume`},
		{"a backup.sh folder in an app", func(f fstest.MapFS) {
			f["zones/shared/demo-clock/backup.sh/x"] = file("")
		}, "zones/shared/demo-clock/backup.sh: this must be a plain file, not a folder or a link."},
		{"a verify.sh folder in a zone", func(f fstest.MapFS) { f["zones/shared/verify.sh/x"] = file("") },
			"zones/shared/verify.sh: this must be a plain file"},
		{"a backup.conf folder", func(f fstest.MapFS) { f["zones/shared/backup.conf/x"] = file("") },
			"zones/shared/backup.conf: this must be a plain file"},
		{"a world-writable app script", func(f fstest.MapFS) {
			f["zones/shared/demo-clock/backup.sh"] = &fstest.MapFile{Data: []byte("true\n"), Mode: 0o777}
		}, "zones/shared/demo-clock/backup.sh: every user of the machine may write to this file. Run chmod o-w on it."},
		{"a world-writable zone backup.conf", func(f fstest.MapFS) {
			f["zones/shared/backup.conf"] = &fstest.MapFile{Data: []byte("[retained]\n"), Mode: 0o666}
		}, "zones/shared/backup.conf: every user of the machine may write"},
		{"a script too large", func(f fstest.MapFS) { f["zones/shared/backup.sh"] = file(big) },
			"zones/shared/backup.sh: this file is larger than 1048576 bytes."},
		{"a backup.conf too large", func(f fstest.MapFS) { f["zones/shared/backup.conf"] = file(big) },
			"zones/shared/backup.conf: this file is larger than"},
		// Only the two fixed names are hooks: anything else is refused as before.
		{"another script in an app", func(f fstest.MapFS) { f["zones/shared/demo-clock/restore.sh"] = file("true\n") },
			"zones/shared/demo-clock/restore.sh: hive does not read this file"},
		{"another script in a zone", func(f fstest.MapFS) { f["zones/shared/dump.sh"] = file("true\n") },
			"zones/shared/dump.sh: only folders belong in a zone's folder"},
		{"a hook at the top", func(f fstest.MapFS) { f["zones/backup.sh"] = file("true\n") },
			"zones/backup.sh: only folders belong in zones/"},
	} {
		f := valid()
		tt.change(f)
		cfg, problems := Load(f)
		if cfg != nil || len(problems) != 1 || !strings.HasPrefix(problems[0], tt.want) {
			t.Errorf("%s: got %q, want one problem starting with %q", tt.name, problems, tt.want)
		}
	}
}

// Group-writable files are common with a group per user: they are not
// refused, as the other files of the config folder are not.
func TestLoadBackupGroupWritable(t *testing.T) {
	f := valid()
	f["zones/shared/backup.sh"] = &fstest.MapFile{Data: []byte("true\n"), Mode: 0o775}
	if _, problems := Load(f); len(problems) > 0 {
		t.Error(problems)
	}
}

// On a real folder: hooks that are links are refused, and Load reads hooks
// without running them.
func TestLoadBackupOnDisk(t *testing.T) {
	write := func(t *testing.T, path, content string, mode os.FileMode) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), mode); err != nil {
			t.Fatal(err)
		}
	}
	base := func(t *testing.T) string {
		dir := t.TempDir()
		write(t, dir+"/Caddyfile", caddyfile, 0o644)
		write(t, dir+"/zones/shared/demo-clock/demo-clock.container", clock, 0o644)
		write(t, dir+"/elsewhere/script", "true\n", 0o755)
		return dir
	}

	t.Run("not run", func(t *testing.T) {
		dir := base(t)
		ran := filepath.Join(t.TempDir(), "ran")
		hook := "#!/bin/sh\ntouch '" + ran + "'\n"
		write(t, dir+"/zones/shared/backup.sh", hook, 0o755)
		write(t, dir+"/zones/shared/verify.sh", hook, 0o755)
		write(t, dir+"/zones/shared/demo-clock/backup.sh", hook, 0o755)
		write(t, dir+"/zones/shared/demo-clock/verify.sh", hook, 0o755)
		cfg, problems := Load(os.DirFS(dir))
		if len(problems) > 0 {
			t.Fatal(problems)
		}
		if string(cfg.Zones[0].Apps[0].Hooks.Verify) != hook || string(cfg.Zones[0].Hooks.Prepare) != hook {
			t.Errorf("hooks: %+v %+v", cfg.Zones[0].Hooks, cfg.Zones[0].Apps[0].Hooks)
		}
		if _, err := os.Stat(ran); !os.IsNotExist(err) {
			t.Errorf("a hook was run: %v", err)
		}
	})

	for _, link := range []string{"zones/shared/backup.sh", "zones/shared/verify.sh", "zones/shared/backup.conf", "zones/shared/demo-clock/backup.sh", "zones/shared/demo-clock/verify.sh"} {
		t.Run("a link at "+link, func(t *testing.T) {
			dir := base(t)
			if err := os.Symlink(filepath.Join(dir, "elsewhere/script"), filepath.Join(dir, link)); err != nil {
				t.Fatal(err)
			}
			want := link + ": this must be a plain file, not a folder or a link."
			if _, problems := Load(os.DirFS(dir)); len(problems) != 1 || problems[0] != want {
				t.Errorf("got %q, want %q", problems, want)
			}
		})
	}
}

func TestBackupHooksNotInJSON(t *testing.T) {
	data, err := json.Marshal(BackupHooks{Prepare: []byte("secret-ish"), Verify: []byte("x")})
	if err != nil || string(data) != "{}" {
		t.Errorf("got %s, %v", data, err)
	}
}

func TestBackupDigest(t *testing.T) {
	full := func() fstest.MapFS {
		f := valid()
		f["zones/shared/demo-clock/hive.conf"] = file("[backup]\nclock-data = script\n")
		f["zones/shared/demo-clock/backup.sh"] = file("dump\n")
		f["zones/shared/demo-clock/verify.sh"] = file("check\n")
		f["zones/shared/backup.conf"] = file("[retained]\nold = files\n")
		f["zones/shared/backup.sh"] = file("zone dump\n")
		f["zones/shared/verify.sh"] = file("zone check\n")
		return f
	}
	digest := func(t *testing.T, f fstest.MapFS) string {
		t.Helper()
		cfg, problems := Load(f)
		if len(problems) > 0 {
			t.Fatal(problems)
		}
		return cfg.BackupDigest()
	}
	base := digest(t, full())
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(base) {
		t.Fatalf("digest %q is not lowercase hex SHA-256", base)
	}
	if again := digest(t, full()); again != base {
		t.Errorf("not deterministic: %s then %s", base, again)
	}
	if digest(t, valid()) == base {
		t.Error("the backup files change nothing")
	}

	seen := map[string]string{base: "the base"}
	for _, tt := range []struct {
		name   string
		change func(fstest.MapFS)
	}{
		{"Caddyfile", func(f fstest.MapFS) { f["Caddyfile"] = file(caddyfile + "# x\n") }},
		{".container", func(f fstest.MapFS) { f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "# x\n") }},
		{"proxy.caddy", func(f fstest.MapFS) {
			f["zones/shared/demo-clock/proxy.caddy"] = file("demo-clock.example.com {\n}\n# x\n")
		}},
		{"an empty proxy.caddy added", func(f fstest.MapFS) { f["zones/shared/demo-graph/proxy.caddy"] = file("") }},
		{"hive.conf", func(f fstest.MapFS) { f["zones/shared/demo-clock/hive.conf"] = file("[backup]\nclock-data = files\n") }},
		{"an empty hive.conf added", func(f fstest.MapFS) { f["zones/shared/demo-graph/hive.conf"] = file("") }},
		{"app backup.sh", func(f fstest.MapFS) { f["zones/shared/demo-clock/backup.sh"] = file("dump \n") }},
		{"app verify.sh", func(f fstest.MapFS) { f["zones/shared/demo-clock/verify.sh"] = file("check \n") }},
		{"app verify.sh removed", func(f fstest.MapFS) { delete(f, "zones/shared/demo-clock/verify.sh") }},
		{"app verify.sh emptied", func(f fstest.MapFS) { f["zones/shared/demo-clock/verify.sh"] = file("") }},
		{"zone backup.sh", func(f fstest.MapFS) { f["zones/shared/backup.sh"] = file("zone dump \n") }},
		{"zone verify.sh", func(f fstest.MapFS) { f["zones/shared/verify.sh"] = file("zone check \n") }},
		{"backup.conf", func(f fstest.MapFS) { f["zones/shared/backup.conf"] = file("[retained]\nold = disposable\n") }},
		{"zone.network", func(f fstest.MapFS) {
			f["zones/shared/zone.network"] = file("[Network]\n")
			f["zones/shared/demo-graph/demo-graph.container"] = file(graph + "ContainerName=demo-graph\nNetwork=zone.network\n")
		}},
		// The same bytes under other names are another config.
		{"scripts swapped", func(f fstest.MapFS) {
			f["zones/shared/demo-clock/backup.sh"] = file("check\n")
			f["zones/shared/demo-clock/verify.sh"] = file("dump\n")
		}},
		{"app and zone scripts swapped", func(f fstest.MapFS) {
			f["zones/shared/demo-clock/backup.sh"] = file("zone dump\n")
			f["zones/shared/backup.sh"] = file("dump\n")
		}},
		{"bytes moved across a file boundary", func(f fstest.MapFS) {
			f["zones/shared/demo-clock/backup.sh"] = file("dump\nzone dump\n")
			delete(f, "zones/shared/backup.sh")
		}},
		{"a zone renamed", func(f fstest.MapFS) {
			for path, data := range f {
				if renamed, ok := strings.CutPrefix(path, "zones/shared/"); ok {
					delete(f, path)
					f["zones/other/"+renamed] = data
				}
			}
		}},
	} {
		f := full()
		tt.change(f)
		got := digest(t, f)
		if other, dup := seen[got]; dup {
			t.Errorf("%s: same digest as %s", tt.name, other)
		}
		seen[got] = tt.name
	}

	// Files that hive does not read are not part of it.
	f := full()
	f["README.md"] = file("notes")
	f["zones/.git/config"] = file("x")
	f["zones/shared/zone.conf"] = file("x")
	if got := digest(t, f); got != base {
		t.Error("an unread file changed the digest")
	}
}

func TestContainerUser(t *testing.T) {
	for _, tt := range []struct {
		content, user, group string
		ok                   bool
	}{
		{"[Container]\nImage=x\n", "", "", true},
		{"[Container]\nUser=postgres\n", "postgres", "", true},
		{"[Container]\nUser=1000\nGroup=100\n", "1000", "100", true},
		{"[Service]\nUser=nobody\n[Container]\nImage=x\n", "", "", true},
		{"[Container]\nUser=1000\nPodmanArgs=--user 0\n", "", "", false},
		{"[Container]\nPodmanArgs=--memory 1g \\\n  -u 0\n", "", "", false},
	} {
		user, group, ok := App{Container: []byte(tt.content)}.ContainerUser()
		if user != tt.user || group != tt.group || ok != tt.ok {
			t.Errorf("%q: got %q %q %v", tt.content, user, group, ok)
		}
	}
}
