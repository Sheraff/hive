package service

import (
	"bytes"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/reconcile"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// A config with an app that works in the music library of the machine's
// owner, as a user of its own in its container.
const (
	sharedMusic = "/home/ada/Music"
	sharedView  = "/var/lib/hive/folders/tunes/music"
	mediaID     = 2000
)

var sharedConfig = map[string]string{
	"Caddyfile": "(site) {\n\tlog\n}\n\nimport sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n",
	"zones/media/tunes/tunes.container": `[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music

[Container]
ContainerName=tunes
Image=registry.example/tunes:main
User=1000:1000
PublishPort=127.0.0.1:20000:4533
Volume=/var/lib/hive/folders/tunes/music:/music

[Install]
WantedBy=default.target
`,
	"zones/media/tunes/hive.conf": "[folders]\n# The library that the app tags and serves.\nmusic = /home/ada/Music\n",
}

// startShared runs the service on a machine where that config is in place:
// ada has her library, its view is mounted, and the app runs.
func startShared(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	for name, content := range sharedConfig {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ada := state.User{Name: "ada", UID: ownerID, GID: ownerID, Home: "/home/ada", Shell: "/bin/bash"}
	cfg, problems := config.Load(os.DirFS(dir))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	_, d, problems := reconcile.Desired(cfg, dir, []state.User{ada}, nil, []netip.Addr{netip.MustParseAddr("192.0.2.53"), netip.MustParseAddr("2001:db8::53")}, "4G", nil, "ada")
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	// The machine before hive, with ada and her library; then everything
	// of the plan. startIn adds ada itself.
	f := statetest.Debian()
	f.UserList = append(f.UserList, ada)
	statetest.PutFolder(f, ada.Home, ada.UID, ada.GID)
	statetest.PutFolder(f, sharedMusic, ada.UID, ada.GID)
	if err := statetest.Converge(f, d); err != nil {
		t.Fatal(err)
	}
	f.UserList = slices.DeleteFunc(f.UserList, func(u state.User) bool { return u.Name == "ada" })
	w := startIn(t, dir, f, d)
	w.zones.apps = map[string]fakeApp{"tunes": up}
	w.zones.listeners = []look.Listener{listener("127.0.0.1", 20000, mediaID), listener("0.0.0.0", 22, 0)}
	goodVerdicts(w.zones, d)
	return w
}

// "hive status --app APP" says of a shared folder what it is on the machine,
// whose it is, and through which view the app has it.
func TestStatusShowsASharedFolder(t *testing.T) {
	w := startShared(t)
	out, errOut, status := w.hive("status", "--app", "tunes")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Golden(t, "status-one-shared", out)
	testkit.Wants(t, "hive status --app tunes", out,
		"  volumes    /home/ada/Music on this machine, a folder of ada's that the app shares -> /music in the container\n"+
			"               through its view, /var/lib/hive/folders/tunes/music, where ada's user and own group appear as 131072999:131072999, the app's\n"+
			"  config     <config>/zones/media/tunes/tunes.container\n")

	out, _, status = w.hive("status", "--app", "tunes", "--json")
	if status != 0 {
		t.Errorf("status %d", status)
	}
	testkit.Wants(t, "the JSON", strings.Join(strings.Fields(out), " "),
		`"volumes": [ { "kind": "shared", "path": "/home/ada/Music", "target": "/music", "line": "Volume=/var/lib/hive/folders/tunes/music:/music", "view": "/var/lib/hive/folders/tunes/music", "owner": "ada", "as": "131072999:131072999" } ]`)
}

// "hive check" looks at each view on the machine itself: mounted, showing
// the folder that the config names, with the owner's files as the app's.
func TestCheckLooksAtTheViews(t *testing.T) {
	w := startShared(t)
	const what = "media/tunes: its folder music is /home/ada/Music, a folder of ada's: its view is mounted at /var/lib/hive/folders/tunes/music, it reads and writes it, and ada's user and own group appear there as the app's (131072999:131072999)\n"
	out, errOut, status := w.hive("check")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	testkit.Golden(t, "check-shared", out)
	testkit.Wants(t, "the report", out, "ok    "+what)

	broken := func(name, problem string, change func(f *state.Fake)) {
		t.Helper()
		folder, view, mount := *w.state.Nodes[sharedMusic], *w.state.Nodes[sharedView], w.state.Mounts[sharedView]
		change(w.state)
		out, _, status := w.hive("check")
		if want := "FAIL  " + what + "      The view at /var/lib/hive/folders/tunes/music is not that: " + problem + ". Review the host changes with hive apply --all --dry-run.\n"; status != 1 || !strings.Contains(out, want) {
			t.Errorf("%s: status %d, and the report does not say:\n%s\nit says:\n%s", name, status, want, out)
		}
		*w.state.Nodes[sharedMusic], *w.state.Nodes[sharedView], w.state.Mounts[sharedView] = folder, view, mount
	}
	broken("the view was unmounted by hand", "it is not mounted", func(f *state.Fake) {
		delete(f.Mounts, sharedView)
	})
	broken("the library was moved away and made again", "it shows another folder than the one that is at /home/ada/Music now", func(f *state.Fake) {
		f.Nodes[sharedMusic].Info.Ino++
	})
	broken("a plain bind mount in its place", "ada's files appear there as 1001:1001, not as 131072999:131072999", func(f *state.Fake) {
		f.Nodes[sharedView].Info.UID, f.Nodes[sharedView].Info.GID = ownerID, ownerID
	})
	broken("mounted with other options", "it is mounted without noexec", func(f *state.Fake) {
		m := f.Mounts[sharedView]
		m.NoExec = false
		f.Mounts[sharedView] = m
	})
	// The kernel does not say what translation a mount has: a view that
	// was mounted by a unit with other options is known by its unit.
	const unit = "/etc/systemd/system/var-lib-hive-folders-tunes-music.mount"
	written := *w.state.Nodes[unit]
	broken("mounted by a unit that translates the owner's group only", "the unit that mounts it has other options than it must have", func(f *state.Fake) {
		old := regexp.MustCompile(`(X-mount\.idmap=u:\S+)( g:\S+)+`).ReplaceAll(written.Content, []byte("$1 g:1001:131072999:1"))
		if bytes.Equal(old, written.Content) {
			t.Fatalf("the unit has no translation of groups to take away:\n%s", written.Content)
		}
		f.PutFile(unit, 0o644, 0, 0, old)
	})
	*w.state.Nodes[unit] = written
	if out, _, status := w.hive("check"); status != 0 {
		t.Errorf("with the view as it was: status %d\n%s", status, out)
	}
	if len(w.changer.Done) != 0 {
		t.Error("hive check changed the machine")
	}
}

// The dry run of the service names the folder at every run, like a port
// that is open to the network: an app that reaches outside its zone is
// never a thing that only the first apply said.
func TestTheDryRunNamesSharedFolders(t *testing.T) {
	w := startShared(t)
	out, errOut, status := w.hive("apply", "--all", "--dry-run")
	want := `PREVIEW   HOST   No changes made.
Preflight passed for nft, Quadlet and Caddy. DNS and live checks run during apply.
Config folder: <config>
Nothing to change.
Notes
  zones/media/tunes/hive.conf: tunes reads and writes /home/ada/Music, a folder of this machine outside its zone.
`
	if status != 0 || errOut != "" || out != want {
		t.Errorf("status %d, stderr %q, the dry run printed:\n%s\nwant:\n%s", status, errOut, out, want)
	}

	// The owner of the machine is another user now: the folder is not
	// theirs, and nothing is changed.
	w.state.Nodes[sharedMusic].Info.UID = 1002
	_, errOut, status = w.hive("apply", "--all", "--dry-run")
	if status != 1 || !strings.Contains(errOut, "/home/ada/Music") {
		t.Errorf("a folder that is not the owner's: status %d, stderr:\n%s", status, errOut)
	}
}
