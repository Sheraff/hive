//go:build vm

package vm

import (
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/testkit"
)

// The shared folders: the owner has a small music library in their home,
// and apps of three zones work in it, each through a view that hive mounts.
// Every change goes through "hive apply", as the owner's does, and the apps
// of the other tests (testdata/vm) run next to these the whole time.
//
//	alpha/tunes   User=1000:1000, reads and writes the library, watches it
//	alpha/tagger  root in its container, reads and writes the library
//	beta/player   root in its container, only reads it
//	gamma/reader  User=500 with Group=600, only reads it
//
// The library's name has a space and a percent sign: both are in the name
// of what a person keeps, and both mean something to systemd.
//
// Three tests, each a chain on a machine of its own, next to the four of
// vm_test.go and at the same time:
//
//	TestFolders        what is refused, the first apply with shared folders,
//	                   the apps and the owner at work in the library, files
//	                   with other groups and of other users, and at the end
//	                   the removal of a line, an app and a zone
//	TestFoldersChange  declarations that change under running apps, and a
//	                   library that is moved away and put back
//	TestFoldersReboot  a reboot, and a reboot without a folder
//
// The first one looks at how the folders come to a machine that runs, and
// how they leave it. The other two begin with a plain install of the same
// apps and folders (foldersInstalled): they need them, and prove nothing
// about how they came.
//
// One of them alone: go test -tags vm -v -count=1 -run 'TestFolders$' ./test/vm
func TestFolders(t *testing.T) {
	chain(t,
		step{"a machine with its apps, and an owner with a library", foldersMachine},
		step{"what is refused before anything changes", folderRefusals},
		step{"the first apply with shared folders", foldersInstall},
		step{"the app and the owner work on the same files", foldersBothWays},
		step{"what the owner brings is the app's to use", foldersBrought},
		step{"files with other groups, and files of other users", foldersOtherOwners},
		step{"the app sees the owner's changes as they happen", foldersWatched},
		step{"the app has the folder and nothing else of the home", foldersNothingElse},
		step{"an app that only reads", foldersReadOnly},
		step{"the isolation promise still holds", func(t *testing.T, m *machine) { isolation(t, m) }},
		step{"a line, an app and a zone are removed", foldersRemoval},
	)
}

func TestFoldersChange(t *testing.T) {
	chain(t,
		step{"a machine with its apps and their shared folders", func(t *testing.T, m *machine) { foldersInstalled(t, m, library) }},
		step{"a declaration that changes while the app runs", foldersChange},
		step{"a folder that disappears while the app runs", foldersDisappear},
	)
}

// On the machine of TestFoldersReboot the app tagger has a shelf of its own
// as its library: the folder that is taken away for one of the boots.
func TestFoldersReboot(t *testing.T) {
	chain(t,
		step{"a machine with its apps and their shared folders", func(t *testing.T, m *machine) { foldersInstalled(t, m, otherShelf) }},
		step{"reboot", foldersReboot},
		step{"reboot without a folder", foldersRebootWithout},
	)
}

const (
	library    = "/home/owner/My Music 100%"
	otherShelf = "/home/owner/Other Shelf"
	views      = "/var/lib/hive/folders"

	tunesView  = views + "/tunes/library"
	taggerView = views + "/tagger/library"
	spareView  = views + "/tagger/spare-shelf"
	playerView = views + "/player/library"
	readerView = views + "/reader/library"

	// Who the owner's user and own group are shown as: the app's process
	// on the machine. A zone's own ID is root in its containers, and user n
	// of a container is n-1 after the first of the zone's sub-IDs (ID *
	// 65536).
	tunesAs  = "131072999:131072999" // 1000:1000 in the zone 2000
	taggerAs = "2000:2000"
	playerAs = "2001:2001"
	readerAs = "131203571:131203671" // 500:600 in the zone 2002
)

// translated is how a change says the translation of a view.
func translated(as string) string {
	return "owner's user and own group appear there as " + as + ", the app's; every other group is left as it is on the disk"
}

// appFile writes the file of a test app with shared folders: the file of
// the other test apps, with the lines that a shared folder asks for. The
// apps of rights_test.go are written with it too.
type appFile struct {
	name string
	port int
	// image is the app's image; the one of the other test apps if empty.
	image string
	// who is the User= and Group= lines, if any.
	who string
	// mounts are the values of the Volume= lines. Each has a line that
	// keeps the app from starting without its view, unless bare.
	mounts []string
	bare   bool
	// extra is more lines of [Container].
	extra string
	// command is what the container runs; a web server if empty.
	command string
	// capable leaves the container the capabilities that Podman gives one
	// by default (to change owners and modes, and to pass by them, among
	// others), and lets it gain more. The other apps have none.
	capable bool
}

func (a appFile) text() string {
	var asserts, volumes strings.Builder
	for _, mount := range a.mounts {
		view, _, _ := strings.Cut(mount, ":")
		if !a.bare {
			asserts.WriteString("AssertPathIsMountPoint=" + view + "\n")
		}
		volumes.WriteString("Volume=" + mount + "\n")
	}
	command := a.command
	if command == "" {
		command = "httpd -f -p 8080 -h /etc"
	}
	limits := "DropCapability=ALL\nNoNewPrivileges=true\n"
	if a.capable {
		limits = ""
	}
	image := a.image
	if image == "" {
		image = "quay.io/prometheus/busybox:latest"
	}
	return "[Unit]\nDescription=" + a.name + ", a test app\n" + asserts.String() +
		"\n[Container]\nContainerName=" + a.name + "\nImage=" + image + "\n" + a.who + volumes.String() + a.extra +
		"Exec=" + command + "\nPublishPort=127.0.0.1:" + strconv.Itoa(a.port) + ":8080\n\nReadOnly=true\n" + limits + `RunInit=true

HealthCmd=wget -q -O /dev/null http://127.0.0.1:8080/hostname
HealthInterval=30s
HealthTimeout=5s
# While it starts, the same check every two seconds, as the other test apps
# have it (testdata/vm).
HealthStartupCmd=wget -q -O /dev/null http://127.0.0.1:8080/hostname
HealthStartupInterval=2s
HealthStartupTimeout=5s

[Service]
Restart=on-failure
TimeoutStartSec=60
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
` + stayLine(noStay) + `

[Install]
WantedBy=default.target
`
}

// The four apps. tunes runs a watcher next to its server: each change in
// the top of /music is one line of the app's output. tagger is root in its
// container with the capabilities of one: what it cannot do in the library,
// no app can.
var (
	tunes = appFile{name: "tunes", port: 20010, who: "User=1000:1000\n", mounts: []string{tunesView + ":/music"},
		command: "sh -c 'inotifyd /bin/echo /music:ymdn & exec httpd -f -p 8080 -h /etc'"}
	tagger = appFile{name: "tagger", port: 20011, mounts: []string{taggerView + ":/music"}, capable: true}
	player = appFile{name: "player", port: 20110, mounts: []string{playerView + ":/library:ro"}}
	reader = appFile{name: "reader", port: 20200, who: "User=500\nGroup=600\n", mounts: []string{readerView + ":/library:ro"}}
)

// shares is an app's hive.conf that has these lines under [folders].
func shares(lines string) string { return "[folders]\n" + lines }

// put writes a file of the working copy of the config folder, and drop
// removes one, or a folder.
func (m *machine) put(t *testing.T, file, content string) {
	t.Helper()
	path := filepath.Join(m.config, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (m *machine) drop(t *testing.T, file string) {
	t.Helper()
	if err := os.RemoveAll(filepath.Join(m.config, file)); err != nil {
		t.Fatal(err)
	}
}

// carried writes a script so that it reaches a shell of the machine as one
// argument, whatever it holds.
func carried(script string) string {
	return `"$(echo ` + base64.StdEncoding.EncodeToString([]byte(script)) + ` | base64 -d)"`
}

// as runs a script as an ordinary user of the machine, in their home. $L
// is the library.
func (m *machine) as(t *testing.T, user, script string) string {
	t.Helper()
	return m.must(t, `setpriv --reuid `+user+` --regid `+user+` --init-groups env HOME=/home/`+user+` bash -c `+
		carried("set -eu\ncd\nL='"+library+"'\n"+script))
}

const ranWell = "the-script-ran-to-its-end"

// tryInApp runs a script in the container of an app ("zone/name") and says
// whether it ran to its end: it stops at the first command that fails.
func (m *machine) tryInApp(app, script string) (string, bool) {
	zone, name, _ := strings.Cut(app, "/")
	out, _ := m.sh(`in-zone ` + zone + ` podman exec ` + name + ` sh -c ` + carried("set -eu\n"+script+"\necho "+ranWell+"\n") + ` 2>&1`)
	out = strings.TrimSpace(out)
	if rest, ok := strings.CutSuffix(out, ranWell); ok {
		return strings.TrimSpace(rest), true
	}
	return out, false
}

// inApp runs a script in the container of an app, where every command of
// it must succeed.
func (m *machine) inApp(t *testing.T, app, script string) string {
	t.Helper()
	out, ok := m.tryInApp(app, script)
	if !ok {
		t.Fatalf("in the container of %s, this did not run to its end:\n%s\n--- it printed:\n%s", app, script, out)
	}
	return out
}

// refusedInApp runs one command in the container of an app, which must
// fail, and returns what it said.
func (m *machine) refusedInApp(t *testing.T, app, command string) string {
	t.Helper()
	out, ok := m.tryInApp(app, command)
	if ok {
		t.Errorf("in the container of %s, this worked and must not:\n%s\n--- it printed:\n%s", app, command, out)
	}
	return out
}

// tried is one command of eachInApp: whether it succeeded, and what it
// printed.
type tried struct {
	ok  bool
	out string
}

// eachInApp runs commands in the container of an app, one after the other
// in one shell that begins with the lines of in, and returns how each
// ended. A command that fails does not stop the ones after it.
func (m *machine) eachInApp(t *testing.T, app, in string, commands []string) []tried {
	t.Helper()
	const mark = "@tried "
	var script strings.Builder
	script.WriteString(in)
	for _, command := range commands {
		script.WriteString("out=$( ( " + command + " ) 2>&1 ) && status=0 || status=$?\necho \"" + mark + "$status $(printf %s \"$out\" | tr '\\n' ' ')\"\n")
	}
	var results []tried
	for line := range strings.SplitSeq(m.inApp(t, app, script.String()), "\n") {
		if rest, ok := strings.CutPrefix(line, mark); ok {
			status, out, _ := strings.Cut(rest, " ")
			results = append(results, tried{ok: status == "0", out: strings.TrimSpace(out)})
		}
	}
	if len(results) != len(commands) {
		t.Fatalf("in the container of %s: %d answers for %d commands", app, len(results), len(commands))
	}
	return results
}

// refusedEach runs commands in the container of an app, each of which
// must fail, and returns what each said.
func (m *machine) refusedEach(t *testing.T, app, in string, commands []string) []string {
	t.Helper()
	var said []string
	for i, r := range m.eachInApp(t, app, in, commands) {
		if r.ok {
			t.Errorf("in the container of %s, this worked and must not:\n%s\n--- it printed:\n%s", app, commands[i], r.out)
		}
		said = append(said, r.out)
	}
	return said
}

// libraryNow is everything of a folder as root sees it on the disk: every
// name with its kind, mode, owner, group, size and inode, and the content
// of every file. Two equal answers are the same folder, untouched.
func (m *machine) libraryNow(t *testing.T, folder string) string {
	t.Helper()
	return m.must(t, `cd '`+folder+`' && { find . -printf '%p %y %m %U %G %s %i\n' | sort; find . -type f -print0 | sort -z | xargs -0 -r md5sum; }`)
}

// mountOf is the options of what is mounted at a view, as the kernel lists
// them, or "".
func (m *machine) mountOf(t *testing.T, view string) string {
	t.Helper()
	return m.must(t, `findmnt -n -o OPTIONS --mountpoint '`+view+`' || true`)
}

func unitOf(view string) string {
	return `"$(systemd-escape -p --suffix=mount '` + view + `')"`
}

// foldersMachine installs the apps of the other tests, and gives the owner
// a library and the things that the refusals name.
func foldersMachine(t *testing.T, m *machine) {
	installed(t, m)
	// rsync is not on a hive machine: the owner of this one has it.
	m.must(t, `export DEBIAN_FRONTEND=noninteractive; { apt-get install -y -q --no-install-recommends rsync || { apt-get update -q && apt-get install -y -q --no-install-recommends rsync; }; } >/dev/null 2>&1; rsync --version | head -1`)
	ownersLibrary(t, m)
	t.Log("the owner's home is " + m.must(t, `stat -c '%a %U:%G' /home/owner`) + ", and the library:\n" + m.must(t, `cd '`+library+`' && find . -printf '%M %u:%g %p\n' | sort -k3`))
}

// ownersLibrary makes what the owner of a machine has before any app
// shares a folder: the library, another shelf, a file to keep to
// themselves, and the things that the refusals name.
func ownersLibrary(t *testing.T, m *machine) {
	t.Helper()
	// A group that the owner is in, next to their own.
	m.must(t, `groupadd -g 1500 media && usermod -aG media owner && usermod -aG media bob`)

	m.as(t, "owner", `umask 022
mkdir -p "$L/Artist One/First Album" "$L/Artist Two"
for n in 1 2 3; do head -c 3000 /dev/urandom >"$L/Artist One/First Album/0$n track.flac"; done
echo cover >"$L/Artist One/First Album/cover.jpg"
echo notes >"$L/Artist Two/private notes.txt"
chmod 600 "$L/Artist Two/private notes.txt"
mkdir -m 700 "$L/Artist Two/Closed"
echo inside >"$L/Artist Two/Closed/inside.txt"
mkdir "Other Shelf" Spare
echo on-the-other-shelf >"Other Shelf/marker.txt"
echo the-owners-secret >secret.txt
chmod 600 secret.txt

# For the refusals.
touch a-file
ln -s "$L" link-to-music
mkdir -p real/Sub
ln -s real linked
mkdir -p Homely/.ssh
`)
	m.must(t, `mkdir /home/bob/Music && chown bob:bob /home/bob/Music && mkdir /srv/shared && mkdir /home/bob/ForOwner && chown owner:owner /home/bob/ForOwner`)
}

// foldersFiles writes the four apps and their folders into the working
// copy of the config folder. taggerLibrary is the folder that tagger has
// as its library; it declares a second one that its file does not mount.
func (m *machine) foldersFiles(t *testing.T, taggerLibrary string) {
	t.Helper()
	for zone, app := range map[string]appFile{"alpha": tunes, "beta": player, "gamma": reader} {
		m.put(t, "zones/"+zone+"/"+app.name+"/"+app.name+".container", app.text())
		m.put(t, "zones/"+zone+"/"+app.name+"/hive.conf", shares("# The owner's music.\nlibrary = "+library+"\n"))
	}
	m.put(t, "zones/alpha/tagger/tagger.container", tagger.text())
	m.put(t, "zones/alpha/tagger/hive.conf", shares("library = "+taggerLibrary+"\nspare-shelf = /home/owner/Spare\n"))
}

// foldersInstalled gives a machine its apps and their shared folders, for
// the chains that begin there: the owner has a library, and one apply
// installs the apps of the other tests and the four of these, on a machine
// that had nothing. What the first apply with shared folders does is looked
// at once, by foldersInstall, on the machine of TestFolders.
func foldersInstalled(t *testing.T, m *machine, taggerLibrary string) {
	ownersLibrary(t, m)
	m.foldersFiles(t, taggerLibrary)
	m.sendConfig(t)
	m.applyOK(t)
	m.healthy(t, "alpha", "api", "tagger", "tunes", "web")
	m.healthy(t, "beta", "player", "site")
	m.healthy(t, "gamma", "reader")
	raw := m.must(t, asOwner+"owner hive storage --app reader --json")
	testkit.Wants(t, "declared view and other users", raw, library, readerView, `"access": "ro"`, `"viewAccess": "ro"`, "alpha/tunes", "beta/player")
	m.active(t, "after the first hive apply", 0, "alpha/web", "alpha/api", "alpha/tunes", "alpha/tagger", "beta/site", "beta/player", "gamma/reader")
	for _, view := range []string{tunesView, taggerView, spareView, playerView, readerView} {
		if mount := m.mountOf(t, view); !strings.Contains(","+mount+",", ",idmapped,") {
			t.Errorf("the view %s is mounted as %q", view, mount)
		}
	}
	if got, want := m.must(t, `stat -c '%d:%i' '`+taggerView+`'`), m.must(t, `stat -c '%d:%i' '`+taggerLibrary+`'`); got != want {
		t.Errorf("the view of tagger shows the folder %s, and %s is %s", got, taggerLibrary, want)
	}
}

// folderRefusals: each of these configs is refused by "hive apply", with
// the sentence that says why, and the machine is as it was afterwards. What
// hive finds on the machine's disk and among its users is all here; of the
// rules about the files of the config there are one or two of each kind,
// and the unit tests have them all (internal/config).
func folderRefusals(t *testing.T, m *machine) {
	before := m.started(t, "alpha", "web") + m.started(t, "alpha", "api")
	const good = "library = " + library + "\n"
	with := func(change func(a *appFile)) appFile {
		a := tunes
		a.command = ""
		change(&a)
		return a
	}
	plain := with(func(*appFile) {})
	cases := []struct {
		name    string
		folders string
		app     appFile
		want    string
	}{
		// What the lines under [folders] of an app's hive.conf may say.
		{"a hidden folder", "library = /home/owner/.local/share\n", plain,
			"/home/owner/.local/share: a part of the path starts with a dot (.local). hive shares no hidden folder: those hold settings and keys (.ssh, .config), which no app is given."},

		// What the container's file may do with the views.
		{"the view of another app", good, with(func(a *appFile) { a.mounts = []string{views + "/web/library:/music"} }),
			"this is a view of the app web. An app mounts its own views only: declare the folder under [folders] in this app's hive.conf too, and mount " + tunesView + "."},
		{"a view through PodmanArgs=", good, with(func(a *appFile) {
			a.mounts = nil
			a.extra = "PodmanArgs=--volume " + tunesView + ":/music\n"
		}), "a shared folder is mounted with a Volume= line, not through PodmanArgs=: hive would not see it."},

		// Who the app is must be read from its file.
		{"a user by name", good, with(func(a *appFile) { a.who = "User=nobody:nogroup\n" }),
			"User=nobody:nogroup: an app with a shared folder names its user and its group by number, from 0 to 65536: User=1000:1000. A name is only known inside the image."},

		// What the folder is, on this machine.
		{"a folder that is not there", "library = /home/owner/Nothing\n", plain,
			"library = /home/owner/Nothing: there is no such folder on this machine. Make it as owner, or correct the line."},
		{"a folder in one that is not there", "library = /home/owner/Nothing/Sub\n", plain,
			"there is no such folder on this machine: /home/owner/Nothing does not exist."},
		{"a file", "library = /home/owner/a-file\n", plain, "library = /home/owner/a-file: this is not a folder."},
		{"a folder of another user", "library = /home/bob/Music\n", plain,
			"it belongs to bob. An app shares a folder of owner, the owner that hive's settings name, and of nobody else."},
		{"a folder of root", "library = /srv/shared\n", plain, "it belongs to root. An app shares a folder of owner"},
		{"the owner's home", "library = /home/owner\n", plain,
			"this is the home of owner. An app is given a folder inside a home, never a whole home: a home holds the keys and settings of its user."},
		{"a folder that holds homes", "library = /home\n", plain, "this folder holds the home of owner (/home/owner)."},
		{"the config folder", "library = " + configDir + "\n", plain,
			"the config folder is " + configDir + `. No app is given the config folder, a folder inside it or a folder around it: an app that can write there decides what the next "hive apply" does.`},
		{"where hive keeps the secrets", "library = /etc/hive/secrets\n", plain, "/etc/hive is hive's own. No app is given it, a folder inside it or a folder around it."},
		{"a link to a folder", "library = /home/owner/link-to-music\n", plain,
			"this is a link. Write the path of the folder itself: hive follows no link to a shared folder."},
		{"a link on the way to a folder", "library = /home/owner/linked/Sub\n", plain, "/home/owner/linked is a link. Write the path of the folder itself"},
		{"a folder that holds what a home holds", "library = /home/owner/Homely\n", plain,
			"it holds .ssh, as a home does: the keys and settings of a user, which no app is given. Share a folder that holds only what the app works on."},
	}
	for _, c := range cases {
		m.drop(t, "zones/alpha/tunes")
		m.put(t, "zones/alpha/tunes/tunes.container", c.app.text())
		if c.folders != "" {
			m.put(t, "zones/alpha/tunes/hive.conf", shares(c.folders))
		}
		m.sendConfig(t)
		out, status := m.apply()
		if status != 1 || !strings.Contains(out, c.want) || strings.Contains(out, "Making ") {
			t.Errorf("%s: hive apply ended with status %d and does not refuse with:\n%s\n--- it printed:\n%s", c.name, status, c.want, out)
			continue
		}
		t.Logf("%s:\n%s", c.name, strings.TrimSpace(out))
	}
	// The dry run refuses in the same words.
	out, status := m.sh(hive + " apply --all --dry-run")
	if status != 1 || !strings.Contains(out, "REFUSED   HOST   Nothing was changed.") || !strings.Contains(out, "it holds .ssh, as a home does") {
		t.Errorf("the dry run of a refused config: status %d\n%s", status, out)
	}

	// Nothing was changed by any of them: no view, no unit, no folder that
	// systemd or hive made where one was missing, and the apps that ran
	// were not touched.
	left := m.must(t, `ls -d `+views+` /etc/systemd/system/*.mount /home/owner/Nothing /var/lib/hive/zones/alpha/.config/containers/systemd/tunes.container /etc/containers/systemd/users/2000/tunes.container 2>/dev/null || true`)
	if left != "" {
		t.Errorf("after the refusals, the machine has:\n%s", left)
	}
	if now := m.started(t, "alpha", "web") + m.started(t, "alpha", "api"); now != before {
		t.Error("the refused applies restarted the apps of the zone alpha")
	}
	// A folder of the owner's inside another user's home is the owner's
	// folder: it is not refused. (Only the dry run: it is not installed.)
	m.put(t, "zones/alpha/tunes/tunes.container", plain.text())
	m.put(t, "zones/alpha/tunes/hive.conf", shares("library = /home/bob/ForOwner\n"))
	m.sendConfig(t)
	if out, status := m.sh(hive + " apply --all --dry-run"); status != 0 || !strings.Contains(out, "mount /home/bob/ForOwner for tunes at "+tunesView) {
		t.Errorf("the owner's folder in another user's home: status %d\n%s", status, out)
	}
	m.drop(t, "zones/alpha/tunes")
}

// foldersInstall adds the four apps to a machine that runs, with one more
// zone for the fourth.
func foldersInstall(t *testing.T, m *machine) {
	web := m.started(t, "alpha", "web")
	// One app, tagger, declares a second folder that its file does not
	// mount yet.
	m.foldersFiles(t, library)
	m.sendConfig(t)

	const (
		notes = "Notes\n" +
			"  zones/alpha/tagger/hive.conf: tagger reads and writes " + library + ", a folder of this machine outside its zone.\n" +
			"  zones/alpha/tagger/hive.conf: no Volume= line of tagger.container mounts the folder spare-shelf (/home/owner/Spare). The zone still gets a read-only view. To revoke access, remove the [folders] entry and any matching AssertPathIsMountPoint=.\n" +
			"  zones/alpha/tunes/hive.conf: tunes reads and writes " + library + ", a folder of this machine outside its zone.\n" +
			"  zones/beta/player/hive.conf: player reads " + library + ", a folder of this machine outside its zone.\n" +
			"  " + openNote + "\n" +
			"  zones/gamma/reader/hive.conf: reader reads " + library + ", a folder of this machine outside its zone.\n"
	)
	dry, status := m.sh(hive + " apply --all --dry-run")
	if status != 0 {
		t.Fatalf("the dry run: status %d\n%s", status, dry)
	}
	t.Log("hive apply --all --dry-run:\n" + dry)
	changes := []string{
		"zones: create the folder " + views,
		"alpha: create the folder " + views + "/tagger",
		"alpha: install /etc/systemd/system/var-lib-hive-folders-tagger-library.mount",
		"alpha: mount " + library + " for tagger at " + taggerView + " (" + translated(taggerAs) + ")",
		`alpha: install /etc/systemd/system/var-lib-hive-folders-tagger-spare\x2dshelf.mount`,
		"alpha: mount /home/owner/Spare for tagger at " + spareView + " (" + translated(taggerAs) + ", read-only)",
		"alpha: create the folder " + views + "/tunes",
		"alpha: mount " + library + " for tunes at " + tunesView + " (" + translated(tunesAs) + ")",
		"alpha: install /etc/containers/systemd/users/2000/tunes.container",
		"beta: mount " + library + " for player at " + playerView + " (" + translated(playerAs) + ", read-only)",
		"gamma: create the user hive-gamma, ID 2002",
		"gamma: mount " + library + " for reader at " + readerView + " (" + translated(readerAs) + ", read-only)",
		"gamma: start its systemd user manager",
	}
	testkit.Wants(t, "the dry run", dry, append(changes, "PREVIEW   HOST   No changes made.", notes)...)
	// A view is mounted before anything of its zone is started.
	for _, order := range [][2]string{
		{"alpha: mount " + library + " for tunes", "alpha: (re)start tunes.service"},
		{"gamma: mount " + library + " for reader", "gamma: start its systemd user manager"},
	} {
		if first, then := strings.Index(dry, order[0]), strings.Index(dry, order[1]); first < 0 || then < first {
			t.Errorf("the dry run does not have %q before %q", order[0], order[1])
		}
	}
	if left := m.must(t, `ls -d `+views+` /etc/systemd/system/*.mount 2>/dev/null || true`); left != "" {
		t.Errorf("the dry run changed the machine:\n%s", left)
	}

	out := m.applyOK(t)
	t.Log("hive apply:\n" + out)
	testkit.Wants(t, "hive apply", out, append(changes, "The machine matches the config.\n"+notes)...)
	out = m.applyOK(t)
	testkit.Wants(t, "a second hive apply", out, "Nothing to change.\n"+notes)
	wantsNot(t, "a second hive apply", out, "Making ")

	m.healthy(t, "alpha", "api", "tagger", "tunes", "web")
	m.healthy(t, "beta", "player", "site")
	m.healthy(t, "gamma", "reader")
	if now := m.started(t, "alpha", "web"); now != web {
		t.Error("the app web, which shares nothing, was restarted")
	}

	// What is on the machine now: for each view, the mount as the kernel
	// has it, the folder that holds it, and the owner as the view shows it.
	for _, v := range []struct{ view, folder, as, group, mode string }{
		{tunesView, library, tunesAs, "hive-alpha", "rw"},
		{taggerView, library, taggerAs, "hive-alpha", "rw"},
		{spareView, "/home/owner/Spare", taggerAs, "hive-alpha", "ro"},
		{playerView, library, playerAs, "hive-beta", "ro"},
		{readerView, library, readerAs, "hive-gamma", "ro"},
	} {
		mount := m.mountOf(t, v.view)
		for _, option := range []string{v.mode, "nosuid", "nodev", "noexec", "idmapped"} {
			if !strings.Contains(","+mount+",", ","+option+",") {
				t.Errorf("the view %s is mounted as %q, without %s", v.view, mount, option)
			}
		}
		got := m.must(t, `echo "$(stat -c '%u:%g' '`+v.view+`') $(stat -c '%d:%i' '`+v.view+`') $(stat -c '%a %U:%G' "$(dirname '`+v.view+`')") $(systemctl is-enabled `+unitOf(v.view)+`) $(systemctl is-active `+unitOf(v.view)+`)"`)
		want := v.as + " " + m.must(t, `stat -c '%d:%i' '`+v.folder+`'`) + " 750 root:" + v.group + " enabled active"
		if got != want {
			t.Errorf("the view %s: %q, want %q (who the owner appears as, the folder it shows, the folder that holds it, its unit)", v.view, got, want)
		}
	}
	if got := m.must(t, `stat -c '%a %U:%G' `+views); got != "755 root:root" {
		t.Errorf("%s is %s", views, got)
	}
	t.Log("the unit of one view:\n" + m.must(t, `cat /etc/systemd/system/var-lib-hive-folders-tunes-library.mount`))
	t.Log("the views as the kernel lists them:\n" + m.must(t, `findmnt -rn -o TARGET,SOURCE,OPTIONS | grep '^`+views+`'`))

	status1 := m.must(t, `setpriv --reuid owner --regid owner --init-groups `+hive+` status --app tunes`)
	t.Log("hive status --app tunes, as the owner:\n" + status1)
	testkit.Wants(t, "hive status --app tunes", status1,
		library+" on this machine, a folder of owner's that the app shares -> /music in the container\n",
		"through its view, "+tunesView+", where owner's user and own group appear as "+tunesAs+", the app's\n")
	testkit.Wants(t, "hive status --app player", m.must(t, hive+` status --app player`),
		library+" on this machine, a folder of owner's that the app shares -> /library in the container (ro)\n")
	check := m.must(t, hive+` check`)
	t.Log("hive check:\n" + check)
	testkit.Wants(t, "hive check", check,
		"ok    alpha/tunes: its folder library is "+library+", a folder of owner's: its view is mounted at "+tunesView+", it reads and writes it, and owner's user and own group appear there as the app's ("+tunesAs+")\n",
		"ok    alpha/tagger: its folder spare-shelf is /home/owner/Spare, a folder of owner's: its view is mounted at "+spareView+", it only reads it, and owner's user and own group appear there as the app's ("+taggerAs+")\n",
		"ok    beta/player: its folder library is "+library+", a folder of owner's: its view is mounted at "+playerView+", it only reads it, and owner's user and own group appear there as the app's ("+playerAs+")\n",
		"ok    gamma/reader: its folder library is "+library+", a folder of owner's: its view is mounted at "+readerView+", it only reads it, and owner's user and own group appear there as the app's ("+readerAs+")\n")
}

// foldersBothWays: each of the two apps that write creates, renames, edits
// and deletes in the library, as the user it is in its container; on the
// disk all of it is the owner's, who then does the same to what the app
// made. A file is one file on both sides: the same inode, through a rename
// by the app too.
func foldersBothWays(t *testing.T, m *machine) {
	for _, a := range []struct{ app, id, dir string }{{"alpha/tunes", "1000:1000", "From Tunes"}, {"alpha/tagger", "0:0", "From Tagger"}} {
		got := m.inApp(t, a.app, `cd /music
echo "$(id -u):$(id -g)"
stat -c '%u:%g' . 'Artist Two/private notes.txt' 'Artist Two/Closed'
cat 'Artist Two/private notes.txt' 'Artist Two/Closed/inside.txt'
mkdir '`+a.dir+`' '`+a.dir+`/Sub'
echo first >'`+a.dir+`/a.txt'
mv '`+a.dir+`/a.txt' '`+a.dir+`/Sub/b.txt'
echo second >>'`+a.dir+`/Sub/b.txt'
echo more >>'Artist One/First Album/cover.jpg'
echo gone >'`+a.dir+`/gone.txt'
rm '`+a.dir+`/gone.txt'
stat -c '%u:%g %a' '`+a.dir+`/Sub/b.txt'
`)
		want := a.id + "\n" + a.id + "\n" + a.id + "\n" + a.id + "\nnotes\ninside\n" + a.id + " 644"
		if got != want {
			t.Errorf("%s in its container:\n%s\nwant:\n%s", a.app, got, want)
		}
		// On the disk it is the owner's, who goes on with it.
		got = m.as(t, "owner", `stat -c '%U:%G %a %n' "$L/`+a.dir+`" "$L/`+a.dir+`/Sub/b.txt"
cat "$L/`+a.dir+`/Sub/b.txt"
test ! -e "$L/`+a.dir+`/gone.txt"
echo third >>"$L/`+a.dir+`/Sub/b.txt"
mv "$L/`+a.dir+`/Sub/b.txt" "$L/`+a.dir+`/by the owner.txt"
rmdir "$L/`+a.dir+`/Sub"
echo from-the-owner >"$L/`+a.dir+`/new.txt"
`)
		want = "owner:owner 755 " + library + "/" + a.dir + "\nowner:owner 644 " + library + "/" + a.dir + "/Sub/b.txt\nfirst\nsecond"
		if got != want {
			t.Errorf("what %s made, as the owner has it:\n%s\nwant:\n%s", a.app, got, want)
		}
		// And the app sees what the owner did, and removes it all.
		got = m.inApp(t, a.app, `cd /music
cat '`+a.dir+`/by the owner.txt' '`+a.dir+`/new.txt'
test ! -e '`+a.dir+`/Sub'
rm -r '`+a.dir+`'
`)
		if got != "first\nsecond\nthird\nfrom-the-owner" {
			t.Errorf("%s, after the owner worked on its files:\n%s", a.app, got)
		}
		if out := m.must(t, `ls -d '`+library+`/`+a.dir+`' 2>&1 || true`); !strings.Contains(out, "No such file") {
			t.Errorf("the owner still has what %s removed: %s", a.app, out)
		}
	}
	if got := m.as(t, "owner", `tail -n 2 "$L/Artist One/First Album/cover.jpg"`); got != "more\nmore" {
		t.Errorf("the cover that both apps added to: %q", got)
	}

	// One file, one inode, on both sides and through a rename by the app.
	const track = "Artist One/First Album/01 track.flac"
	disk := m.must(t, `stat -c %i '`+library+`/`+track+`'`)
	got := m.inApp(t, "alpha/tunes", `cd /music
stat -c %i '`+track+`'
mv '`+track+`' 'Artist One/First Album/01 renamed.flac'
stat -c %i 'Artist One/First Album/01 renamed.flac'`)
	after := m.must(t, `stat -c %i '`+library+`/Artist One/First Album/01 renamed.flac'`)
	if got != disk+"\n"+disk || after != disk {
		t.Errorf("the inode of a track is %s on the disk, %q in the app before and after it renamed the file, and %s on the disk afterwards", disk, got, after)
	}
	// The same number in the views of the other apps.
	for app, path := range map[string]string{"alpha/tagger": "/music", "beta/player": "/library", "gamma/reader": "/library"} {
		if got := m.inApp(t, app, `stat -c %i '`+path+`/Artist One/First Album/01 renamed.flac'`); got != disk {
			t.Errorf("the inode of the track is %s for %s, and %s on the disk", got, app, disk)
		}
	}
}

// foldersBrought: the owner brings folders into the library in every way
// that a person does. Whatever modes and dates they come with, all of it
// is the owner's on the disk, so all of it is the app's in its view: it
// reads every file, writes in every folder, changes every file, renames
// and removes.
func foldersBrought(t *testing.T, m *machine) {
	// A tar made elsewhere, with the IDs of another machine in it.
	m.must(t, `mkdir -p /tmp/foreign/set && echo from-afar >/tmp/foreign/set/far.txt && tar -C /tmp/foreign --owner=4242 --group=4242 -cf /tmp/foreign.tar set && chmod 644 /tmp/foreign.tar`)
	m.as(t, "owner", `umask 022
mkdir -p Elsewhere/set/deep/deeper
echo one >Elsewhere/set/one.txt
echo two >Elsewhere/set/deep/two.txt
echo three >Elsewhere/set/deep/deeper/three.txt
chmod 600 Elsewhere/set/deep/two.txt
chmod 444 Elsewhere/set/deep/deeper/three.txt
chmod 700 Elsewhere/set/deep
ln -s one.txt Elsewhere/set/link-inside
touch -d '2001-02-03 04:05:06' Elsewhere/set/one.txt

mkdir "$L/by-mkdir"
echo made-here >"$L/by-mkdir/here.txt"
cp -r Elsewhere/set "$L/by-cp-r"
cp -a Elsewhere/set "$L/by-cp-a"
cp -a Elsewhere/set Elsewhere/near
mv Elsewhere/near "$L/by-mv"
cp -a Elsewhere/set /tmp/far-away
mv /tmp/far-away "$L/by-mv-from-another-disk"
rsync -a Elsewhere/set/ "$L/by-rsync/"
mkdir "$L/by-tar" "$L/by-tar-from-afar"
tar -C Elsewhere -cf /tmp/set.tar set
tar -C "$L/by-tar" -xf /tmp/set.tar
tar -C "$L/by-tar-from-afar" -xf /tmp/foreign.tar
`)
	if got := m.must(t, `stat -f -c %T /tmp /home/owner | tr '\n' ' '`); strings.Fields(got)[0] == strings.Fields(got)[1] {
		t.Logf("/tmp and the owner's home are on one kind of disk (%s): the move from another disk was a move on the same one", got)
	}
	if foreign := m.must(t, `find '`+library+`' ! -user owner -o ! -group owner`); foreign != "" {
		t.Fatalf("what the owner brought is not all the owner's on the disk:\n%s", foreign)
	}
	// The dates came with the files, and an app sees them.
	if got := m.inApp(t, "beta/player", `cd /library && date -r by-cp-a/one.txt +%Y && date -r by-rsync/one.txt +%Y && date -r by-tar/set/one.txt +%Y && date -r by-mv-from-another-disk/one.txt +%Y`); got != "2001\n2001\n2001\n2001" {
		t.Errorf("the year of a file from 2001 that cp -a, rsync -a, tar and mv brought, as an app sees it: %q", got)
	}
	got := m.inApp(t, "alpha/tunes", `cd /music
find . -exec stat -c '%u:%g' {} + | sort -u
for d in by-*; do
	find "$d" -type f | while read -r f; do cat "$f" >/dev/null; done
	find "$d" -type d | while read -r x; do echo new >"$x/made by the app"; done
	find "$d" -type f | while read -r f; do chmod u+w "$f"; echo more >>"$f"; done
	mv "$d" "$d, renamed"
done
ls -d by-* | wc -l
cat 'by-cp-a, renamed/deep/deeper/three.txt' 'by-tar-from-afar, renamed/set/far.txt'
stat -c '%y' 'by-cp-a, renamed/link-inside' >/dev/null
`)
	if want := "1000:1000\n8\nthree\nmore\nfrom-afar\nmore"; got != want {
		t.Errorf("tunes, on what the owner brought:\n%s\nwant:\n%s", got, want)
	}
	// The other app that writes removes it all, root in its container.
	m.inApp(t, "alpha/tagger", `cd /music && rm -r by-*`)
	if left := m.must(t, `ls -d '`+library+`'/by-* 2>/dev/null || true`); left != "" {
		t.Errorf("what tagger removed is still on the disk:\n%s", left)
	}
	if foreign := m.must(t, `find '`+library+`' ! -user owner -o ! -group owner`); foreign != "" {
		t.Errorf("after the apps worked on it, this of the library is not the owner's:\n%s", foreign)
	}
}

// foldersOtherOwners: what an app can do with what is in the library and
// is not plainly the owner's. In its view the owner's user is the app's
// user and the owner's own group is the app's group; every other group is
// left as it is on the disk, where the app sees it as "nobody" and cannot
// give it to a file.
//
// So the owner's files are the app's to use whatever their group, a group
// that the owner is in (media) or not (users). What the app creates is the
// owner's, with the owner's own group, or with the group of a setgid folder.
// The app gives a file its own group and no other, and sets no setgid bit
// on a file whose group is not its own. No other user is translated: a
// file of another user is read at most. And the group of the app's zone is
// no group of the view: nothing of the zone, an app or a container started
// by hand, leaves a file with that group on the disk.
//
// Each of the two apps that write has a folder of its own for this, with
// the same things in it. tagger is root in its container, with the
// capabilities of one.
func foldersOtherOwners(t *testing.T, m *machine) {
	m.must(t, `set -eu
for app in tunes tagger; do
	d='`+library+`'/"Groups, $app"
	mkdir "$d" "$d/Media" "$d/Users" "$d/Setgid" "$d/Plain" "$d/Others"
	echo of-media >"$d/media.txt"; echo of-media >"$d/media, replaced.txt"; echo of-media >"$d/media, removed.txt"
	echo of-users >"$d/users.txt"; echo in >"$d/Media/in.txt"; echo in >"$d/Users/in.txt"
	echo own >"$d/own.txt"; echo own >"$d/own, setgid.txt"; echo own >"$d/Plain/in.txt"
	for n in 0 42 100 1000 1500 2000 65534; do echo x >"$d/to $n, from media.txt"; echo x >"$d/to $n, from own.txt"; done
	echo x >"$d/setgid, media.txt"; echo x >"$d/setgid, users.txt"
	chown -R owner:owner "$d"
	chown owner:media "$d"/media*.txt "$d"/*"from media.txt" "$d/setgid, media.txt" "$d/Media" "$d/Media/in.txt" "$d/Setgid"
	chown owner:users "$d" "$d/users.txt" "$d/setgid, users.txt" "$d/Users" "$d/Users/in.txt"
	chmod 700 "$d" "$d/Users"; chmod 600 "$d/users.txt" "$d/Users/in.txt"; chmod 664 "$d"/media*.txt; chmod 775 "$d/Media"; chmod 2775 "$d/Setgid"
	# A group past the last that a view leaves as it is, and the group of
	# the app's zone: neither has a number in the view.
	echo far >"$d/far.txt"; chown owner:70000 "$d/far.txt"; chmod 664 "$d/far.txt"
	echo zone >"$d/zone.txt"; chown owner:hive-alpha "$d/zone.txt"; chmod 664 "$d/zone.txt"
	# Files of other users.
	o="$d/Others"
	echo of-root >"$o/root, 644"; chmod 644 "$o/root, 644"
	echo of-bob >"$o/bob, owner's group, 660"; chown bob:owner "$o/bob, owner's group, 660"; chmod 660 "$o/bob, owner's group, 660"
	echo of-bob >"$o/bob, users, 664"; chown bob:users "$o/bob, users, 664"; chmod 664 "$o/bob, users, 664"
	echo of-bob >"$o/bob, users, 660"; chown bob:users "$o/bob, users, 660"; chmod 660 "$o/bob, users, 660"
done`)
	t.Log("what is in the library and is not plainly the owner's, for one app:\n" + m.must(t, `cd '`+library+`/Groups, tunes' && find . -printf '%M %u:%g %p\n' | sort -k3`))
	// The owner has all of it but what is another user's alone.
	m.as(t, "owner", `d="$L/Groups, tunes"; cat "$d/media.txt" "$d/users.txt" "$d/Users/in.txt" "$d/Others/bob, owner's group, 660" >/dev/null && touch "$d/Setgid/by the owner"`)
	// disk is one line per name: its owner, group and mode on the disk.
	disk := func(dir string, names ...string) string {
		t.Helper()
		return m.must(t, `cd '`+dir+`' && stat -c '%U:%G %a %n' '`+strings.Join(names, `' '`)+`'`)
	}

	for _, a := range []struct{ app, name, id string }{{"alpha/tunes", "tunes", "1000"}, {"alpha/tagger", "tagger", "0"}} {
		dir := library + "/Groups, " + a.name
		in := "cd '/music/Groups, " + a.name + "'\n"
		me, nobody := a.id+":"+a.id, a.id+":65534"

		// What it sees: its own user everywhere, its own group for the
		// owner's own, and "nobody" for every other group and user.
		got := m.inApp(t, a.app, in+`stat -c '%u:%g %a %n' . own.txt media.txt users.txt Media Users Setgid far.txt zone.txt Others/*`)
		want := nobody + " 700 .\n" + me + " 644 own.txt\n" + nobody + " 664 media.txt\n" + nobody + " 600 users.txt\n" +
			nobody + " 775 Media\n" + nobody + " 700 Users\n" + nobody + " 2775 Setgid\n" + nobody + " 664 far.txt\n" + nobody + " 664 zone.txt\n" +
			"65534:" + a.id + " 660 Others/bob, owner's group, 660\n65534:65534 660 Others/bob, users, 660\n65534:65534 664 Others/bob, users, 664\n65534:65534 644 Others/root, 644"
		if got != want {
			t.Errorf("%s, what it sees of files with other groups and of other users:\n%s\nwant:\n%s", a.app, got, want)
		}

		// The owner's files with another group are the app's to use: read,
		// append, replace through a rename, remove; and in a folder with
		// another group it creates, makes folders, and renames in and out.
		got = m.inApp(t, a.app, in+`cat users.txt Users/in.txt
echo more >>media.txt
echo more >>users.txt
echo replaced >'.media, replaced.tmp' && mv '.media, replaced.tmp' 'media, replaced.txt' && cat 'media, replaced.txt'
rm 'media, removed.txt'
echo made >Media/made.txt && mkdir Media/Sub && mv Media/in.txt Media/Sub/in.txt
echo made >Users/made.txt && mkdir Users/Sub
mv Plain/in.txt Users/in-from-plain.txt && mv Users/in.txt Plain/in-from-users.txt
echo made >Setgid/made.txt && mkdir Setgid/Sub && echo made >Setgid/Sub/inner.txt
mv Plain/in-from-users.txt Setgid/moved-in.txt
stat -c '%u:%g %a %n' 'media, replaced.txt' Media/made.txt Media/Sub Users/made.txt Users/Sub Setgid/made.txt Setgid/Sub Setgid/Sub/inner.txt Setgid/moved-in.txt`)
		want = "of-users\nin\nreplaced\n" +
			me + " 644 media, replaced.txt\n" + me + " 644 Media/made.txt\n" + me + " 755 Media/Sub\n" + me + " 644 Users/made.txt\n" + me + " 755 Users/Sub\n" +
			nobody + " 644 Setgid/made.txt\n" + nobody + " 2755 Setgid/Sub\n" + nobody + " 644 Setgid/Sub/inner.txt\n" + nobody + " 600 Setgid/moved-in.txt"
		if got != want {
			t.Errorf("%s, at work on the owner's files with other groups:\n%s\nwant:\n%s", a.app, got, want)
		}
		// On the disk: what it created in a plain folder is owner:owner,
		// whatever the folder's group; in a setgid folder it has the
		// folder's group, as it would for the owner; and what it changed or
		// moved kept its group.
		got = disk(dir, "media.txt", "users.txt", "media, replaced.txt", "Media/made.txt", "Media/Sub", "Media/Sub/in.txt", "Users/made.txt", "Users/Sub",
			"Users/in-from-plain.txt", "Setgid/made.txt", "Setgid/Sub", "Setgid/Sub/inner.txt", "Setgid/moved-in.txt")
		want = "owner:media 664 media.txt\nowner:users 600 users.txt\nowner:owner 644 media, replaced.txt\nowner:owner 644 Media/made.txt\nowner:owner 755 Media/Sub\nowner:media 644 Media/Sub/in.txt\n" +
			"owner:owner 644 Users/made.txt\nowner:owner 755 Users/Sub\nowner:owner 644 Users/in-from-plain.txt\n" +
			"owner:media 644 Setgid/made.txt\nowner:media 2755 Setgid/Sub\nowner:media 644 Setgid/Sub/inner.txt\nowner:users 600 Setgid/moved-in.txt"
		if got != want {
			t.Errorf("what %s made and changed, on the disk:\n%s\nwant:\n%s", a.app, got, want)
		}
		if got := m.must(t, `tail -n 1 '`+dir+`/media.txt' '`+dir+`/users.txt' | grep -c '^more$'; ls '`+dir+`' | grep -c removed || true`); got != "2\n0" {
			t.Errorf("what %s added to and removed, on the disk: %q", a.app, got)
		}

		// chgrp: to its own group, which is the owner's own on the disk,
		// and to no other, whatever the group of the file before.
		type change struct{ group, from, file string }
		var changes []change
		var commands, files []string
		for _, group := range []string{"0", "42", "100", "1000", "1500", "2000", "65534"} {
			for _, from := range []string{"media", "owner"} {
				c := change{group, from, "to " + group + ", from " + map[string]string{"media": "media", "owner": "own"}[from] + ".txt"}
				changes = append(changes, c)
				commands = append(commands, "chgrp "+c.group+" '"+c.file+"'")
				files = append(files, c.file)
			}
		}
		results := m.eachInApp(t, a.app, in, commands)
		on := strings.Split(disk(dir, files...), "\n")
		for i, c := range changes {
			r := results[i]
			switch {
			case c.group == a.id && (!r.ok || on[i] != "owner:owner 644 "+c.file):
				t.Errorf("%s: chgrp %s, its own group, on a file of owner:%s: worked %v (%s), and the file is %q on the disk", a.app, c.group, c.from, r.ok, r.out, on[i])
			case c.group != a.id && (r.ok || on[i] != "owner:"+c.from+" 644 "+c.file):
				t.Errorf("%s: chgrp %s on a file of owner:%s: worked %v (%s), and the file is %q on the disk", a.app, c.group, c.from, r.ok, r.out, on[i])
			case c.group != a.id:
				t.Logf("%s: chgrp %s on a file of owner:%s: %s", a.app, c.group, c.from, r.out)
			}
		}

		// The setgid bit: the app sets none on a file or a folder whose
		// group is not its own. chmod reports no failure, and the bit is
		// not there. On a file of its own group it is, as for any owner of
		// a file.
		m.inApp(t, a.app, in+`chmod g+s 'setgid, media.txt'
chmod 2777 'setgid, users.txt'
chmod g+s Users
chmod g+s 'own, setgid.txt'
mkdir -m 2775 Plain/SetgidByTheApp`)
		got = disk(dir, "setgid, media.txt", "setgid, users.txt", "Users", "own, setgid.txt", "Plain/SetgidByTheApp")
		want = "owner:media 644 setgid, media.txt\nowner:users 777 setgid, users.txt\nowner:users 700 Users\nowner:owner 2644 own, setgid.txt\nowner:owner 2775 Plain/SetgidByTheApp"
		if got != want {
			t.Errorf("the setgid bit as %s set it, on the disk:\n%s\nwant:\n%s", a.app, got, want)
		}

		// A file of the owner's whose group has no number in the view (a
		// group past 65535, the group of the app's zone) is closed for
		// writing until its group is one that has: the app gives it its
		// own, as the owner may.
		commands = nil
		for _, file := range []string{"far.txt", "zone.txt"} {
			commands = append(commands, `echo more >>`+file, `rm `+file, `mv `+file+` renamed.txt`)
		}
		m.inApp(t, a.app, in+`cat far.txt zone.txt >/dev/null`)
		for i, said := range m.refusedEach(t, a.app, in, commands) {
			t.Logf("%s: %s: %s", a.app, commands[i], said)
		}
		m.inApp(t, a.app, in+`for file in far.txt zone.txt; do chgrp `+a.id+` $file && echo more >>$file && mv $file "renamed, $file"; done`)
		if got := disk(dir, "renamed, far.txt", "renamed, zone.txt"); got != "owner:owner 664 renamed, far.txt\nowner:owner 664 renamed, zone.txt" {
			t.Errorf("%s, two files whose group has no number in the view, after the app gave them its own:\n%s", a.app, got)
		}

		// Files of other users: read when their mode lets the app's group
		// or everybody read them, and never written, renamed or removed,
		// although the folder they are in is the app's.
		others := m.libraryNow(t, dir+"/Others")
		if got := m.inApp(t, a.app, in+`cat 'Others/root, 644' "Others/bob, owner's group, 660" 'Others/bob, users, 664'`); got != "of-root\nof-bob\nof-bob" {
			t.Errorf("%s reads of the files of other users: %q", a.app, got)
		}
		commands = []string{`cat 'Others/bob, users, 660'`}
		for _, file := range []string{"root, 644", "bob, owner's group, 660", "bob, users, 664", "bob, users, 660"} {
			commands = append(commands,
				`echo more >>"Others/`+file+`"`,
				`mv "Others/`+file+`" Others/renamed`,
				`rm -f "Others/`+file+`"`,
				`chgrp `+a.id+` "Others/`+file+`"`,
				`chmod 666 "Others/`+file+`"`)
		}
		for i, said := range m.refusedEach(t, a.app, in, commands) {
			if strings.Contains(commands[i], "root, 644") {
				t.Logf("%s: %s: %s", a.app, commands[i], said)
			}
		}
		// Next to them it creates as anywhere else.
		m.inApp(t, a.app, in+`echo x >Others/new.txt && rm Others/new.txt`)
		if now := m.libraryNow(t, dir+"/Others"); now != others {
			t.Errorf("%s changed the files of other users:\n%s\nbefore:\n%s", a.app, now, others)
		}
	}

	// The group of the app's zone, hive-alpha, is group 0 inside every
	// container of the zone. It is no group of the view: a container that
	// somebody starts by hand in the zone, on the view of tunes, with that
	// group as its own, as one more, or with the capabilities to change
	// owners, leaves no file with the zone's group on the disk.
	dir := library + "/Groups, tunes"
	for _, c := range []struct {
		name, options string
		creates       bool
	}{
		{"by-hand-group-add", "--user 1000:1000 --group-add 0 --cap-drop=all --security-opt no-new-privileges", true},
		{"by-hand-capable", "--user 1000:1000 --cap-drop=all --cap-add CHOWN,FOWNER,FSETID", true},
		// With the zone's group as its own it creates nothing at all.
		{"by-hand-group-zero", "--user 1000:0 --cap-drop=all --security-opt no-new-privileges", false},
	} {
		out := m.must(t, `in-zone alpha podman run --rm `+c.options+` -v `+tunesView+`:/music quay.io/prometheus/busybox:latest sh -c `+carried(`cd '/music/Groups, tunes'
echo "$(id -u):$(id -g) groups $(id -G)"
echo x >Plain/`+c.name+`.txt; echo "create: $?"
chgrp 0 Plain/`+c.name+`.txt; echo "chgrp 0 on what it created: $?"
chmod 2775 Plain/`+c.name+`.txt; echo "chmod 2775: $?"
chgrp 0 media.txt; echo "chgrp 0 on a file of owner:media: $?"
chgrp 0 own.txt; echo "chgrp 0 on a file of owner:owner: $?"
mkdir -m 2775 Plain/`+c.name+`; echo "mkdir: $?"
chgrp 0 Plain/`+c.name+`; echo "chgrp 0 on that folder: $?"
`)+` 2>&1`)
		t.Logf("a container of the zone alpha, started by hand with %s:\n%s", c.options, out)
		if got := m.must(t, `find '`+library+`' -group hive-alpha -printf '%M %u:%g %p\n'`); got != "" {
			t.Errorf("a container of the zone, started by hand with %s, left this with the zone's group on the disk:\n%s", c.options, got)
		}
		got := m.must(t, `cd '`+dir+`' && stat -c '%U:%G %n' media.txt own.txt && { stat -c '%U:%G %a %n' Plain/`+c.name+`.txt Plain/`+c.name+` 2>/dev/null || true; }`)
		want := "owner:media media.txt\nowner:owner own.txt"
		if c.creates {
			want += "\nowner:owner 2775 Plain/" + c.name + ".txt\nowner:owner 2775 Plain/" + c.name
		}
		if got != want {
			t.Errorf("after a container of the zone, started by hand with %s, on the disk:\n%s\nwant:\n%s", c.options, got, want)
		}
	}

	// In the whole library, after all of it: no file of the zone's group,
	// no setgid bit on a file but the two that the apps set on files of
	// their own group and the two that the containers by hand set on
	// theirs, and nothing that is another user's but what was.
	if got := m.must(t, `cd '`+library+`' && find . '(' -group hive-alpha -o -type f -perm -2000 ')' -printf '%U:%G %p\n' | LC_ALL=C sort`); got !=
		"1000:1000 ./Groups, tagger/own, setgid.txt\n1000:1000 ./Groups, tunes/Plain/by-hand-capable.txt\n1000:1000 ./Groups, tunes/Plain/by-hand-group-add.txt\n1000:1000 ./Groups, tunes/own, setgid.txt" {
		t.Errorf("files with the zone's group or with the setgid bit, in the library:\n%s", got)
	}
	if got := m.must(t, `cd '`+library+`' && find . ! -user owner | LC_ALL=C sort | wc -l`); got != "8" {
		t.Errorf("%s names of the library are another user's, want the 8 that were made so", got)
	}
	m.must(t, `rm -r '`+library+`/Groups, tunes' '`+library+`/Groups, tagger'`)
}

// foldersWatched: a watcher in the app's container (inotify) is told what
// the owner does in the library, as it happens.
func foldersWatched(t *testing.T, m *machine) {
	m.as(t, "owner", `echo new >"$L/new by the owner.flac"
sleep 0.2
mv "$L/new by the owner.flac" "$L/moved by the owner.flac"
sleep 0.2
mv "$L/moved by the owner.flac" Elsewhere/
sleep 0.2
mv "Elsewhere/moved by the owner.flac" "$L/back again.flac"
sleep 0.2
rm "$L/back again.flac"`)
	// The watcher's lines, once the last of them is there.
	out := m.must(t, `for try in $(seq 25); do
	out=$(in-zone alpha podman logs --tail 40 tunes 2>&1)
	grep -qF 'd /music back again.flac' <<<"$out" && break
	sleep 0.2
done
echo "$out"`)
	t.Log("what the watcher in tunes wrote:\n" + out)
	at := 0
	for _, want := range []string{
		"n /music new by the owner.flac",
		"m /music new by the owner.flac", "y /music moved by the owner.flac",
		"m /music moved by the owner.flac",
		"y /music back again.flac",
		"d /music back again.flac",
	} {
		i := strings.Index(out[at:], want)
		if i < 0 {
			t.Errorf("the watcher did not report %q, in this order", want)
			continue
		}
		at += i
	}
}

// foldersNothingElse: the app has the library and nothing around it. A
// link that leads out of the library leads nowhere in the container, and
// "the folder above" is the container's own. The zone's user has no more
// of the owner's home than before, and no view of another zone.
func foldersNothingElse(t *testing.T, m *machine) {
	m.as(t, "owner", `ln -s /home/owner/secret.txt "$L/link to a full path"
ln -s ../secret.txt "$L/link to the folder above"
ln -s .. "$L/the home"
ln secret.txt "$L/a second name of the secret"`)
	for _, app := range []string{"alpha/tunes", "alpha/tagger"} {
		for _, command := range []string{
			`cat '/music/link to a full path'`,
			`cat '/music/link to the folder above'`,
			`cat '/music/the home/secret.txt'`,
			`cat /music/../secret.txt`,
			`ls /home/owner`,
			`ls '` + library + `'`,
			`ls ` + views,
		} {
			if out := m.refusedInApp(t, app, command); strings.Contains(out, "the-owners-secret") {
				t.Errorf("%s read the owner's secret with: %s", app, command)
			}
		}
		// What the owner gives a second name inside the library is in the
		// library: a hard link is the file itself.
		if got := m.inApp(t, app, `cat '/music/a second name of the secret'`); got != "the-owners-secret" {
			t.Errorf("%s, a file that the owner linked into the library: %q", app, got)
		}
		// The app cannot make such a name itself: it has no path to a file
		// outside its view.
		if got := m.inApp(t, app, `ls -a '/music/the home/' | grep -c secret.txt || true`); got != "0" {
			t.Errorf("%s sees the owner's home through a link in the library: %q", app, got)
		}
	}
	m.as(t, "owner", `rm "$L/link to a full path" "$L/link to the folder above" "$L/the home" "$L/a second name of the secret"`)

	// On the machine, as the zones' users: the owner's home is closed to
	// them as before, and the views of another zone are closed too.
	for _, command := range []string{
		`in-zone alpha cat /home/owner/secret.txt`,
		`in-zone alpha ls '` + library + `'`,
		`in-zone alpha ls ` + playerView,
		`in-zone alpha ls ` + views + `/player`,
		`in-zone beta ls ` + tunesView,
		`in-zone beta cat '` + tunesView + `/Artist One/First Album/cover.jpg'`,
		`in-zone gamma ls ` + taggerView,
		`in-zone beta podman run --rm -v ` + tunesView + `:/x quay.io/prometheus/busybox:latest ls /x`,
		`in-zone beta podman unshare ls ` + tunesView,
	} {
		out, status := m.sh(command + " 2>&1")
		if status == 0 {
			t.Errorf("this worked and must not: %s\n%s", command, out)
		}
		t.Logf("%s: %s", command, strings.TrimSpace(out))
	}
	// A zone has its own views.
	if out := m.must(t, `in-zone alpha ls `+views+`/tunes `+views+`/tagger`); !strings.Contains(out, "library") {
		t.Errorf("the zone alpha does not see its own views: %s", out)
	}
}

// foldersReadOnly: the two apps whose line says ":ro" read everything, the
// owner's private files too, and write nothing. The view itself is
// read-only, so nothing of their zone writes through it, in a container or
// out of one.
func foldersReadOnly(t *testing.T, m *machine) {
	for app, id := range map[string]string{"beta/player": "0:0", "gamma/reader": "500:600"} {
		got := m.inApp(t, app, `cd /library
echo "$(id -u):$(id -g)"
stat -c '%u:%g' . 'Artist Two/private notes.txt'
cat 'Artist Two/private notes.txt' 'Artist Two/Closed/inside.txt'`)
		if want := id + "\n" + id + "\n" + id + "\nnotes\ninside"; got != want {
			t.Errorf("%s in its container:\n%s\nwant:\n%s", app, got, want)
		}
		for _, command := range []string{
			`touch /library/new.txt`,
			`rm '/library/Artist Two/private notes.txt'`,
			`mkdir /library/new`,
			`chmod 777 '/library/Artist Two/Closed'`,
		} {
			if out := m.refusedInApp(t, app, command); !strings.Contains(out, "Read-only file system") {
				t.Errorf("%s: %s: refused, but not for a read-only view: %s", app, command, out)
			}
		}
	}
	for _, command := range []string{
		`in-zone beta podman unshare touch ` + playerView + `/new.txt`,
		`in-zone beta podman run --rm -v ` + playerView + `:/x quay.io/prometheus/busybox:latest touch /x/new.txt`,
		`touch ` + playerView + `/new.txt`,
	} {
		out, status := m.sh(command + " 2>&1")
		if status == 0 || !strings.Contains(out, "Read-only file system") {
			t.Errorf("this must fail for a read-only view: %s (status %d)\n%s", command, status, out)
		}
	}
}

// foldersChange: declarations change under apps that run: the folder, the
// ":ro", the app's user, and the app's group alone. Each view is mounted
// again with its app stopped, and no other app is touched.
func foldersChange(t *testing.T, m *machine) {
	before := map[string]string{}
	for _, app := range []string{"alpha/web", "alpha/tunes", "alpha/tagger", "beta/player", "beta/site", "gamma/reader"} {
		zone, name, _ := strings.Cut(app, "/")
		before[app] = m.started(t, zone, name)
	}
	same := func(when string, apps ...string) {
		t.Helper()
		for _, app := range apps {
			zone, name, _ := strings.Cut(app, "/")
			if m.started(t, zone, name) != before[app] {
				t.Errorf("%s: %s was started again, and nothing of it changed", when, app)
			}
		}
	}

	// Another folder under the same name.
	m.put(t, "zones/alpha/tagger/hive.conf", shares("library = /home/owner/Other Shelf\nspare-shelf = /home/owner/Spare\n"))
	m.sendConfig(t)
	dry := m.must(t, hive+" apply --all --dry-run")
	t.Log("the dry run of a folder that changes:\n" + dry)
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply, another folder for tagger", out,
		"alpha: stop tagger.service: its folder library is mounted again",
		"alpha: unmount "+taggerView+": its unit changes",
		"alpha: replace /etc/systemd/system/var-lib-hive-folders-tagger-library.mount: its content differs",
		"alpha: mount /home/owner/Other Shelf for tagger again at "+taggerView+" ("+translated(taggerAs)+"): it shows another folder than the one that is at /home/owner/Other Shelf now",
		"alpha: (re)start tagger.service with its folder as it is mounted now")
	if got := m.inApp(t, "alpha/tagger", `ls /music && echo written-by-tagger >/music/from-tagger.txt`); got != "marker.txt" {
		t.Errorf("tagger, after its folder changed, has: %q", got)
	}
	if got := m.must(t, `stat -c '%U:%G' '/home/owner/Other Shelf/from-tagger.txt'`); got != "owner:owner" {
		t.Errorf("what tagger wrote in its new folder is %s's", got)
	}
	same("another folder for tagger", "alpha/web", "alpha/tunes", "beta/player", "beta/site", "gamma/reader")

	// The owner renames that folder and corrects the line: it is the same
	// folder, the view shows it already, and the app is left alone.
	tagged := m.started(t, "alpha", "tagger")
	m.as(t, "owner", `mv "Other Shelf" "Shelf, renamed"`)
	if out, status := m.sh(hive + " check"); status != 1 || !strings.Contains(out, "The view at "+taggerView+" is not that: it shows another folder than the one that is at /home/owner/Other Shelf now. Review the host changes with hive apply --all --dry-run.") {
		t.Errorf("hive check, with the folder renamed and the line not: status %d\n%s", status, out)
	}
	if out, status := m.apply(); status != 1 || !strings.Contains(out, "library = /home/owner/Other Shelf: there is no such folder on this machine.") {
		t.Errorf("hive apply, with the folder renamed and the line not: status %d\n%s", status, out)
	}
	m.put(t, "zones/alpha/tagger/hive.conf", shares("library = /home/owner/Shelf, renamed\nspare-shelf = /home/owner/Spare\n"))
	m.sendConfig(t)
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply, the folder renamed", out, "alpha: replace /etc/systemd/system/var-lib-hive-folders-tagger-library.mount: its content differs")
	wantsNot(t, "hive apply, the folder renamed", out, "stop tagger.service", "mount /home/owner", "unmount", "start tagger.service")
	if now := m.started(t, "alpha", "tagger"); now != tagged {
		t.Error("tagger was started again for a folder that was only renamed")
	}
	if got := m.inApp(t, "alpha/tagger", `cat /music/from-tagger.txt`); got != "written-by-tagger" {
		t.Errorf("tagger, after its folder was renamed: %q", got)
	}

	// An app that only read now writes.
	change := player
	change.mounts = []string{playerView + ":/library"}
	m.put(t, "zones/beta/player/player.container", change.text())
	m.sendConfig(t)
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply, player writes", out,
		"beta: stop player.service: its folder library is mounted again",
		"beta: mount "+library+" for player again at "+playerView+" ("+translated(playerAs)+"): it is read-only, and the app writes it",
		"zones/beta/player/hive.conf: player reads and writes "+library+", a folder of this machine outside its zone.")
	m.inApp(t, "beta/player", `echo by-player >/library/by-player.txt`)
	if got := m.must(t, `stat -c '%U:%G' '`+library+`/by-player.txt' && rm '`+library+`/by-player.txt'`); got != "owner:owner" {
		t.Errorf("what player wrote is %s's", got)
	}
	same("player writes", "alpha/web", "alpha/tunes", "beta/site", "gamma/reader")

	// An app that changes its user: the owner's files are shown as the
	// new one.
	change = tunes
	change.who = "User=1234:4321\n"
	m.put(t, "zones/alpha/tunes/tunes.container", change.text())
	m.sendConfig(t)
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply, tunes as another user", out,
		"alpha: stop tunes.service: its folder library is mounted again",
		"alpha: mount "+library+" for tunes again at "+tunesView+" ("+translated("131073233:131076320")+"): owner's files appear there as "+tunesAs+", not as 131073233:131076320")
	got := m.inApp(t, "alpha/tunes", `echo "$(id -u):$(id -g)"; stat -c '%u:%g' '/music/Artist Two/private notes.txt'; cat '/music/Artist Two/private notes.txt'; echo x >/music/as-1234.txt`)
	if got != "1234:4321\n1234:4321\nnotes" {
		t.Errorf("tunes as another user:\n%s", got)
	}
	if got := m.must(t, `stat -c '%U:%G' '`+library+`/as-1234.txt' && rm '`+library+`/as-1234.txt'`); got != "owner:owner" {
		t.Errorf("what tunes wrote as another user is %s's", got)
	}
	same("tunes as another user", "alpha/web", "gamma/reader")

	// An app that changes its group alone, in a library whose own group is
	// not the owner's own: the library then shows the same owner in the
	// view before and after, and nothing that the kernel says of the view
	// differs. The unit that mounted it does: the view is mounted again.
	m.as(t, "owner", `chgrp media "$L"`)
	if out := m.applyOK(t); !strings.Contains(out, "Nothing to change.") {
		t.Errorf("hive apply, after the library got another group:\n%s", out)
	}
	if got := m.must(t, `stat -c '%u:%g' '`+tunesView+`'`); got != "131073233:1500" {
		t.Errorf("the view of tunes shows a library of owner:media as %s", got)
	}
	started := m.started(t, "alpha", "tunes")
	change.who = "User=1234:1000\n"
	m.put(t, "zones/alpha/tunes/tunes.container", change.text())
	m.sendConfig(t)
	if out, status := m.sh(hive + " check"); status != 1 || !strings.Contains(out, "The view at "+tunesView+" is not that: the unit that mounts it has other options than it must have. Review the host changes with hive apply --all --dry-run.") {
		t.Errorf("hive check, with another group for tunes in the config: status %d\n%s", status, out)
	}
	out = m.applyOK(t)
	t.Log("hive apply, tunes with another group:\n" + out)
	testkit.Wants(t, "hive apply, tunes with another group", out,
		"alpha: stop tunes.service: its folder library is mounted again",
		"alpha: unmount "+tunesView+": its unit changes",
		"alpha: replace /etc/systemd/system/var-lib-hive-folders-tunes-library.mount: its content differs",
		"alpha: mount "+library+" for tunes again at "+tunesView+" ("+translated("131073233:131072999")+"): the unit that mounts it has other options than it must have")
	for _, order := range [][2]string{
		{"alpha: stop tunes.service", "alpha: unmount " + tunesView},
		{"alpha: unmount " + tunesView, "alpha: replace /etc/systemd/system/var-lib-hive-folders-tunes-library.mount"},
		{"alpha: replace /etc/systemd/system/var-lib-hive-folders-tunes-library.mount", "alpha: mount " + library + " for tunes again"},
		{"alpha: mount " + library + " for tunes again", "alpha: (re)start tunes.service"},
	} {
		if first, then := strings.Index(out, order[0]), strings.Index(out, order[1]); first < 0 || then < first {
			t.Errorf("hive apply, tunes with another group, does not have %q before %q", order[0], order[1])
		}
	}
	if m.started(t, "alpha", "tunes") == started {
		t.Error("tunes was not started again after its view was mounted again")
	}
	m.healthy(t, "alpha", "api", "tagger", "tunes", "web")
	if got := m.must(t, `grep -c '^Options=.* g:1000:131072999:1 ' /etc/systemd/system/var-lib-hive-folders-tunes-library.mount; findmnt -n -o OPTIONS --mountpoint `+tunesView+` | grep -c idmapped; stat -c '%u:%g' '`+tunesView+`' '`+tunesView+`/Artist Two/private notes.txt'`); got != "1\n1\n131073233:1500\n131073233:131072999" {
		t.Errorf("the unit of the view of tunes, its mount, and the library and a file of owner:owner in it:\n%s", got)
	}
	got = m.inApp(t, "alpha/tunes", `echo "$(id -u):$(id -g)"; stat -c '%u:%g' /music '/music/Artist Two/private notes.txt'; cat '/music/Artist Two/private notes.txt'; echo x >/music/as-group-1000.txt; stat -c '%u:%g' /music/as-group-1000.txt`)
	if got != "1234:1000\n1234:65534\n1234:1000\nnotes\n1234:1000" {
		t.Errorf("tunes with another group:\n%s", got)
	}
	if got := m.must(t, `stat -c '%U:%G' '`+library+`/as-group-1000.txt' && rm '`+library+`/as-group-1000.txt'`); got != "owner:owner" {
		t.Errorf("what tunes wrote with another group is %s's", got)
	}
	if out := m.applyOK(t); !strings.Contains(out, "Nothing to change.") {
		t.Errorf("a second hive apply, tunes with another group:\n%s", out)
	}
	same("tunes with another group", "alpha/web", "beta/site", "gamma/reader")
	m.as(t, "owner", `chgrp owner "$L"`)

	// Back to what the rest of the test knows.
	m.put(t, "zones/alpha/tunes/tunes.container", tunes.text())
	m.put(t, "zones/beta/player/player.container", player.text())
	m.sendConfig(t)
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply, back", out, "): it can be written, and the app only reads it", "owner's files appear there as 131073233:131072999, not as "+tunesAs)
}

// foldersDisappear: the owner moves the library away while the apps run,
// puts an empty folder in its place, and at last puts the library back.
// The apps keep the folder they had until an apply; hive check says so; an
// apply refuses while nothing is at the path, and follows what is there.
func foldersDisappear(t *testing.T, m *machine) {
	before := m.libraryNow(t, library)
	started := m.started(t, "alpha", "tunes")
	m.as(t, "owner", `mv "$L" Away`)

	// The view is of the folder, not of its name: the app still has it.
	if got := m.inApp(t, "alpha/tunes", `cat '/music/Artist One/First Album/cover.jpg' | head -n 1 && echo while-away >/music/while-away.txt`); got != "cover" {
		t.Errorf("tunes, with the library moved away: %q", got)
	}
	if got := m.must(t, `cat /home/owner/Away/while-away.txt && rm /home/owner/Away/while-away.txt`); got != "while-away" {
		t.Errorf("what tunes wrote while the library was moved away: %q", got)
	}
	out, status := m.sh(hive + " check")
	if status != 1 || !strings.Contains(out, "FAIL  alpha/tunes: its folder library is "+library) ||
		!strings.Contains(out, "The view at "+tunesView+" is not that: it shows another folder than the one that is at "+library+" now. Review the host changes with hive apply --all --dry-run.") {
		t.Errorf("hive check, with the library moved away: status %d\n%s", status, out)
	}
	out, status = m.apply()
	if status != 1 || !strings.Contains(out, "zones/alpha/tunes/hive.conf: library = "+library+": there is no such folder on this machine. Make it as owner, or correct the line.") {
		t.Errorf("hive apply, with the library moved away: status %d\n%s", status, out)
	}
	t.Log("hive apply, with the library moved away:\n" + out)
	if m.started(t, "alpha", "tunes") != started {
		t.Error("the refused apply restarted tunes")
	}
	if got := m.must(t, `ls -d '`+library+`' 2>&1 || true`); !strings.Contains(got, "No such file") {
		t.Errorf("something made the folder that was missing: %s", got)
	}

	// An empty folder under the old name is another folder. The apps do
	// not have it until an apply mounts it; then they do, and the library
	// that was moved away is as it was.
	m.as(t, "owner", `mkdir "$L" && echo the-new-one >"$L/new.txt"`)
	if got := m.inApp(t, "alpha/tunes", `ls /music | grep -c new.txt || true`); got != "0" {
		t.Errorf("tunes sees the new folder before an apply: %q", got)
	}
	out = m.applyOK(t)
	t.Log("hive apply, with a new folder where the library was:\n" + out)
	for _, mount := range []string{"alpha: stop tunes.service: its folder library is mounted again", "for tunes again at " + tunesView, "for player again at " + playerView, "for reader again at " + readerView,
		"it shows another folder than the one that is at " + library + " now", "(re)start reader.service with its folder as it is mounted now"} {
		testkit.Wants(t, "hive apply, with a new folder where the library was", out, mount)
	}
	for app, path := range map[string]string{"alpha/tunes": "/music", "beta/player": "/library", "gamma/reader": "/library"} {
		if got := m.inApp(t, app, `ls `+path); got != "new.txt" {
			t.Errorf("%s, after the apply, has: %q", app, got)
		}
	}
	if now := m.libraryNow(t, "/home/owner/Away"); now != before {
		t.Errorf("the library that was moved away changed:\n%s\nbefore:\n%s", now, before)
	}

	// The owner removes the new folder under the running apps, and puts
	// the library back. Until the apply the apps have a folder that is
	// gone: nothing in it, and nothing to write to.
	m.as(t, "owner", `rm -r "$L" && mv Away "$L"`)
	t.Log("tunes, in a folder that was removed: " + m.refusedInApp(t, "alpha/tunes", `ls /music/new.txt`) + "; " + m.refusedInApp(t, "alpha/tunes", `echo x >/music/x.txt`))
	if got := m.must(t, `in-zone alpha podman ps --filter name='^tunes$' --format '{{.Status}}'`); !strings.HasPrefix(got, "Up ") {
		t.Errorf("tunes, in a folder that was removed, is %q", got)
	}
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply, with the library back", out, "for tunes again at "+tunesView, "it shows another folder than the one that is at "+library+" now")
	if got := m.inApp(t, "alpha/tunes", `head -n 1 '/music/Artist One/First Album/cover.jpg'`); got != "cover" {
		t.Errorf("tunes, with the library back: %q", got)
	}
	if now := m.libraryNow(t, library); now != before {
		t.Errorf("the library changed on its way out and back:\n%s\nbefore:\n%s", now, before)
	}
}

// mountTimes prints, for each view, the state of its unit and when it
// became active, and when the user manager of its zone began to start:
// times since boot, in microseconds.
const mountTimes = `
for pair in "$@"; do
	view=${pair%=*}; uid=${pair#*=}
	unit=$(systemd-escape -p --suffix=mount "$view")
	echo "$view $(systemctl show "$unit" --property=ActiveState --value) $(systemctl show "$unit" --property=ActiveEnterTimestampMonotonic --value) $(systemctl show user@$uid.service --property=InactiveExitTimestampMonotonic --value)"
done`

// foldersReboot: after a reboot that nobody logs in after, every view is
// mounted before its zone began to start, the apps run with their folders,
// and hive finds nothing to change.
func foldersReboot(t *testing.T, m *machine) {
	before := m.libraryNow(t, library)
	m.restart(t)
	times := m.must(t, `set -- `+tunesView+`=2000 `+taggerView+`=2000 `+spareView+`=2000 `+playerView+`=2001 `+readerView+`=2002`+mountTimes)
	t.Log("after the reboot, for each view: its unit, active since, and when its zone began to start (microseconds since boot):\n" + times)
	for line := range strings.SplitSeq(times, "\n") {
		fields := strings.Fields(line)
		if len(fields) != 4 {
			t.Errorf("unexpected line: %q", line)
			continue
		}
		mounted, _ := strconv.Atoi(fields[2])
		zone, _ := strconv.Atoi(fields[3])
		if fields[1] != "active" || mounted == 0 || zone == 0 || mounted >= zone {
			t.Errorf("%s is %s since %d, and its zone began to start at %d: want it mounted first", fields[0], fields[1], mounted, zone)
		}
	}
	m.healthy(t, "alpha", "api", "tagger", "tunes", "web")
	m.healthy(t, "beta", "player", "site")
	m.healthy(t, "gamma", "reader")
	m.active(t, "after the reboot", 15*time.Second, "alpha/tunes", "alpha/tagger", "beta/player", "gamma/reader", "alpha/web", "alpha/api", "beta/site")
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply after the reboot", out, "Nothing to change.")
	wantsNot(t, "hive apply after the reboot", out, "Making ")
	if got := m.inApp(t, "alpha/tunes", `head -n 1 '/music/Artist One/First Album/cover.jpg' && echo after-the-reboot >/music/after.txt && rm /music/after.txt`); got != "cover" {
		t.Errorf("tunes after the reboot: %q", got)
	}
	if got := m.inApp(t, "gamma/reader", `cat '/library/Artist Two/private notes.txt'`); got != "notes" {
		t.Errorf("reader after the reboot: %q", got)
	}
	if now := m.libraryNow(t, library); now != before {
		t.Errorf("the library changed over the reboot:\n%s\nbefore:\n%s", now, before)
	}
	t.Run("isolation still holds", func(t *testing.T) { isolation(t, m) })
}

// foldersRebootWithout: the machine boots while the folder of one app is
// not there. Nothing makes one in its place, the app does not start, and
// every other app does. When the folder is back, an apply mounts it and
// starts the app.
func foldersRebootWithout(t *testing.T, m *machine) {
	m.as(t, "owner", `mv "Other Shelf" "Shelf, taken away"`)
	m.restart(t)
	got := m.must(t, `echo "$(systemctl is-active `+unitOf(taggerView)+`) $(systemctl is-active `+unitOf(spareView)+`) $(systemctl is-active user@2000.service)"
ls -d '`+otherShelf+`' 2>&1 || true
findmnt -n `+taggerView+` || echo not-mounted
stat -c '%a %U:%G' `+taggerView)
	t.Log("after a boot without the folder of tagger:\n" + got)
	// (Its unit is not "failed": systemd did not try to start it, for the
	// assertion that the folder is there.)
	testkit.Wants(t, "after a boot without the folder", got, "inactive active active", "No such file", "not-mounted", "0 root:root")
	t.Log("the journal of its unit:\n" + m.must(t, `journalctl -b --no-pager -o cat -u `+unitOf(taggerView)+` | tail -n 5`))

	// The other apps of the zone run. tagger was not started: no
	// container, and a unit that systemd did not start.
	m.healthy(t, "alpha", "api", "tunes", "web")
	m.healthy(t, "beta", "player", "site")
	unit := m.must(t, `in-zone alpha systemctl --user show tagger.service --property=ActiveState,AssertResult --value | tr '\n' ' '`)
	if unit != "inactive no" {
		t.Errorf("tagger.service is %q, want it inactive for an assertion that does not hold", unit)
	}
	out, status := m.sh(hive + " check")
	if status != 1 || !strings.Contains(out, "The view at "+taggerView+" is not that: it is not mounted. Review the host changes with hive apply --all --dry-run.") {
		t.Errorf("hive check, after a boot without the folder: status %d\n%s", status, out)
	}
	t.Log("hive status, after a boot without the folder of tagger:\n" + m.must(t, hive+" status"))
	out, status = m.apply()
	if status != 1 || !strings.Contains(out, "library = "+otherShelf+": there is no such folder on this machine.") {
		t.Errorf("hive apply, without the folder: status %d\n%s", status, out)
	}

	m.as(t, "owner", `mv "Shelf, taken away" "Other Shelf"`)
	out = m.applyOK(t)
	t.Log("hive apply, with the folder back:\n" + out)
	testkit.Wants(t, "hive apply, with the folder back", out,
		"alpha: mount "+otherShelf+" for tagger at "+taggerView+" ("+translated(taggerAs)+")",
		"alpha: (re)start tagger.service with its folder as it is mounted now")
	wantsNot(t, "hive apply, with the folder back", out, "stop tagger.service")
	m.healthy(t, "alpha", "api", "tagger", "tunes", "web")
	if got := m.inApp(t, "alpha/tagger", `cat /music/marker.txt`); got != "on-the-other-shelf" {
		t.Errorf("tagger, with its folder back: %q", got)
	}
}

// foldersRemoval: a line, an app and a zone leave the config. Each view
// goes with what declared it, its app stopped or started without it first,
// and the owner's folders are as they were: nothing of them is removed
// with a view.
func foldersRemoval(t *testing.T, m *machine) {
	before := m.libraryNow(t, library)
	spare := m.libraryNow(t, "/home/owner/Spare")
	gone := func(when string, paths ...string) {
		t.Helper()
		if left := m.must(t, `ls -d `+strings.Join(paths, " ")+` 2>/dev/null || true; findmnt -rn -o TARGET | grep -F -e `+strings.Join(paths, " -e ")+` || true`); left != "" {
			t.Errorf("%s, this is left:\n%s", when, left)
		}
	}

	const allViews = asOwner + "owner hive storage --live"
	const playerViews = asOwner + "owner hive storage --app player --live"
	live := m.must(t, allViews)
	testkit.Wants(t, "mounted views", live, "player/library  host ro  declared ro", "tagger/spare-shelf  host ro  declared ro  no declared Volume=")
	wantsNot(t, "owner paths", live, library, playerView)

	// The line: player keeps running, without the folder.
	change := player
	change.mounts = nil
	m.put(t, "zones/beta/player/player.container", change.text())
	m.drop(t, "zones/beta/player/hive.conf")
	m.sendConfig(t)
	dry := m.must(t, hive+" apply --all --dry-run")
	t.Log("the dry run of a folder that an app gives up:\n" + dry)
	testkit.Wants(t, "removed declaration", m.must(t, playerViews), "player/library  host ro  declared none")
	out := m.applyOK(t)
	testkit.Wants(t, "hive apply, player without its folder", out,
		"beta: (re)start player.service with the new settings",
		"beta: unmount "+playerView+" and remove its unit, var-lib-hive-folders-player-library.mount: no app has this folder in its file any more")
	if app, view := strings.Index(out, "beta: (re)start player.service"), strings.Index(out, "beta: unmount "+playerView); app < 0 || view < app {
		t.Error("the view was unmounted before its app was started without it")
	}
	wantsNot(t, "hive apply, player without its folder", out, "zones/beta/player/hive.conf")
	gone("after the line was removed", views+"/player", "/etc/systemd/system/var-lib-hive-folders-player-library.mount")
	m.healthy(t, "beta", "player", "site")
	m.refusedInApp(t, "beta/player", `ls /library`)
	testkit.Wants(t, "revoked share", m.must(t, playerViews), "No shared folder views mounted")
	wantsNot(t, "full inventory", m.must(t, allViews), "player/library")

	// The app: tagger goes, with both its views.
	m.drop(t, "zones/alpha/tagger")
	m.sendConfig(t)
	out = m.applyOK(t)
	t.Log("hive apply, an app with two views removed:\n" + out)
	testkit.Wants(t, "hive apply, tagger removed", out,
		"alpha: unmount "+taggerView+" and remove its unit, var-lib-hive-folders-tagger-library.mount",
		`alpha: unmount `+spareView+` and remove its unit, var-lib-hive-folders-tagger-spare\x2dshelf.mount`)
	gone("after the app was removed", views+"/tagger", "/etc/systemd/system/var-lib-hive-folders-tagger-library.mount", `'/etc/systemd/system/var-lib-hive-folders-tagger-spare\x2dshelf.mount'`)
	m.healthy(t, "alpha", "api", "tunes", "web")

	// The zone: it is left as it is, its view too, until it is pruned.
	m.drop(t, "zones/gamma")
	m.sendConfig(t)
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply, the zone gamma removed", out, "hive-gamma (ID 2002) has no folder zones/gamma any more. Its containers and ports can remain active. Review hive storage --live and backups. Pruning deletes the entire zone home.",
		`Zone ID 2002 retains the shared view "`+readerView+`". Access may continue.`)
	wantsNot(t, "hive apply, the zone gamma removed", out, "unmount")
	testkit.Wants(t, "retained zone", m.must(t, allViews), "reader/library  host ro  declared none")
	m.healthy(t, "gamma", "reader")
	if got := m.inApp(t, "gamma/reader", `cat '/library/Artist Two/private notes.txt'`); got != "notes" {
		t.Errorf("reader, in a zone that is left as it is: %q", got)
	}
	if out, status := m.sh("echo gamma | " + hive + " prune"); status != 0 || !strings.Contains(out, "Deleted the zone gamma") {
		t.Fatalf("hive prune: status %d\n%s", status, out)
	}
	gone("after hive prune", views+"/reader", "/etc/systemd/system/var-lib-hive-folders-reader-library.mount")
	if out := m.applyOK(t); !strings.Contains(out, "Nothing to change.") {
		t.Errorf("hive apply after the prune:\n%s", out)
	}

	// The last one. What is left is the folder of the views, empty.
	m.drop(t, "zones/alpha/tunes")
	m.sendConfig(t)
	out = m.applyOK(t)
	testkit.Wants(t, "hive apply, tunes removed", out, "alpha: unmount "+tunesView)
	if left := m.must(t, `ls -A `+views+`; ls /etc/systemd/system/*.mount 2>/dev/null || true; findmnt -rn -o TARGET | grep -F `+views+` || true`); left != "" {
		t.Errorf("after every shared folder left the config, this is left:\n%s", left)
	}
	m.healthy(t, "alpha", "api", "web")
	m.healthy(t, "beta", "player", "site")
	wantsNot(t, "hive check at the end", m.must(t, hive+" check"), "its folder ", "its view ")

	if now := m.libraryNow(t, library); now != before {
		t.Errorf("the library changed when its views were removed:\n%s\nbefore:\n%s", now, before)
	}
	if now := m.libraryNow(t, "/home/owner/Spare"); now != spare {
		t.Errorf("the spare shelf changed when its view was removed:\n%s\nbefore:\n%s", now, spare)
	}
	t.Log(fmt.Sprintf("the library at the end, as at the start of this step:\n%s", m.must(t, `cd '`+library+`' && find . -printf '%M %u:%g %p\n' | sort -k3`)))
}
