package diff_test

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// The machine of these tests has an owner, ada, with a music library in her
// home. Two apps of two zones share it: tunes works in it as a user of its
// own, and player, which is root in its container, only reads it.
const (
	music      = "/home/ada/Music"
	tunesView  = "/var/lib/hive/folders/tunes/music"
	tunesUnit  = "var-lib-hive-folders-tunes-music.mount"
	playerView = "/var/lib/hive/folders/player/music"
	playerUnit = "var-lib-hive-folders-player-music.mount"
	// tunes runs as 1000:1000 in a container of the zone 2000.
	tunesAs = "131072999:131072999"
)

var ada = state.User{Name: "ada", UID: 1001, GID: 1001, Home: "/home/ada", Shell: "/bin/bash"}

func sharingOf(owner state.User) plan.Sharing {
	return plan.Sharing{Config: "/srv/hive", Owner: plan.Owner{Name: owner.Name, Found: true, UID: owner.UID, GID: owner.GID, Home: owner.Home}}
}

func tunesContainer(user, options string) string {
	return "[Unit]\nAssertPathIsMountPoint=" + tunesView + "\n\n[Container]\nImage=x/tunes:main\n" + user +
		"PublishPort=127.0.0.1:20000:3000\nVolume=" + tunesView + ":/music" + options + "\n"
}

// sharingFiles is the config folder of these tests. A test changes it.
func sharingFiles() fstest.MapFS {
	return fstest.MapFS{
		"Caddyfile":                         {Data: []byte("import sites/*.caddy\n")},
		"zones/media/tunes/tunes.container": {Data: []byte(tunesContainer("User=1000:1000\n", ""))},
		"zones/media/tunes/hive.conf":       {Data: []byte("[folders]\nmusic = " + music + "\n")},
		"zones/web/player/player.container": {Data: []byte("[Unit]\nAssertPathIsMountPoint=" + playerView + "\n\n[Container]\nImage=x/player:main\nPublishPort=127.0.0.1:20100:3000\nVolume=" + playerView + ":/library:ro\n")},
		"zones/web/player/hive.conf":        {Data: []byte("[folders]\nmusic = " + music + "\n")},
	}
}

func sharingPlan(t *testing.T, files fstest.MapFS, sharing plan.Sharing) *plan.Desired {
	t.Helper()
	cfg, problems := config.Load(files)
	if len(problems) > 0 {
		t.Fatalf("the config has problems: %v", problems)
	}
	ids := map[string]int{}
	for _, z := range cfg.Zones {
		ids[z.Name] = map[string]int{"media": 2000, "web": 2001}[z.Name]
	}
	d, problems := plan.Build(cfg, ids, nil, "4G", sharing)
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	return d
}

// adasMachine is a machine before hive, with ada and her library.
func adasMachine() *state.Fake {
	f := statetest.Debian()
	f.UserList = append(f.UserList, ada)
	f.GroupList = append(f.GroupList, state.Group{Name: "ada", GID: ada.GID})
	statetest.PutFolder(f, ada.Home, ada.UID, ada.GID)
	statetest.PutFolder(f, music, ada.UID, ada.GID)
	return f
}

// sharingMachine is ada's machine with every change of the plan carried out.
func sharingMachine(t *testing.T, d *plan.Desired) *state.Fake {
	t.Helper()
	f := adasMachine()
	statetest.PlaceSecrets(f, d)
	result := compare(t, d, f)
	if len(result.Refusals) > 0 {
		t.Fatalf("refused: %v", result.Refusals)
	}
	for _, c := range result.Changes {
		statetest.Apply(f, d, c)
	}
	testkit.Lines(t, "changes left on the machine that matches", lines(compare(t, d, f).Changes), nil)
	return f
}

// On a machine where hive never ran, a view is mounted before the user
// manager of its zone is started: the manager starts the app that mounts
// it. Carried out, the changes leave nothing to do.
func TestFoldersOnAFreshMachine(t *testing.T) {
	d := sharingPlan(t, sharingFiles(), sharingOf(ada))
	f := adasMachine()
	result := compare(t, d, f)
	testkit.Lines(t, "refusals", result.Refusals, nil)
	var got []string
	for _, line := range lines(result.Changes) {
		if strings.Contains(line, "/var/lib/hive/") || strings.Contains(line, ".service.d") || strings.Contains(line, ".mount") || strings.Contains(line, "user manager") || strings.Contains(line, "systemd/users") || strings.Contains(line, "tunes.service") {
			got = append(got, line)
		}
	}
	testkit.Lines(t, "the changes about folders, and what they come before", got, []string{
		"zones: create the folder /var/lib/hive/zones",
		"zones: create the folder /var/lib/hive/folders",
		"media: create the folder /var/lib/hive/zones/media",
		"media: create the folder /etc/systemd/system/user@2000.service.d",
		"media: install /etc/systemd/system/user@2000.service.d/hive-zone.conf",
		"media: create the folder /var/lib/hive/folders/tunes",
		"media: install /etc/systemd/system/" + tunesUnit,
		"media: mount " + music + " for tunes at " + tunesView + " (ada's user and own group appear there as " + tunesAs + ", the app's; every other group is left as it is on the disk)",
		"media: start its systemd user manager",
		"media: create the folder /etc/containers/systemd/users/2000",
		"media: install /etc/containers/systemd/users/2000/tunes.container",
		"media: (re)start tunes.service with the new settings",
		"web: create the folder /var/lib/hive/zones/web",
		"web: create the folder /etc/systemd/system/user@2001.service.d",
		"web: install /etc/systemd/system/user@2001.service.d/hive-zone.conf",
		"web: create the folder /var/lib/hive/folders/player",
		"web: install /etc/systemd/system/" + playerUnit,
		"web: mount " + music + " for player at " + playerView + " (ada's user and own group appear there as 2001:2001, the app's; every other group is left as it is on the disk, read-only)",
		"web: start its systemd user manager",
		"web: create the folder /etc/containers/systemd/users/2001",
		"web: install /etc/containers/systemd/users/2001/player.container",
	})
	for _, c := range result.Changes {
		if c.Kind == diff.MountFolder && (c.Folder == nil || c.Zone == nil) {
			t.Errorf("%q does not carry its folder and its zone", c)
		}
	}
	sharingMachine(t, d)

	// Only the zone of the app can enter the folder of its views, and
	// nothing was changed in the owner's folder.
	m := sharingMachine(t, d)
	if info, _ := m.Stat("/var/lib/hive/folders/tunes"); info.Mode != 0o750 || info.UID != 0 || info.GID != 2000 {
		t.Errorf("the folder of the views of tunes: %+v", info)
	}
	if info, _ := m.Stat(music); info.UID != ada.UID || info.Mode != 0o700 {
		t.Errorf("ada's folder: %+v", info)
	}
}

// The units of a zone's views are all written before systemd reads its
// units again, once, and the views are mounted after that, in the order of
// their units.
func TestTheViewsOfAZoneAreMountedAfterOneReload(t *testing.T) {
	const (
		films     = "/home/ada/Films"
		filmsView = "/var/lib/hive/folders/tunes/films"
		filmsUnit = "var-lib-hive-folders-tunes-films.mount"
		as        = " (ada's user and own group appear there as " + tunesAs + ", the app's; every other group is left as it is on the disk)"
	)
	files := sharingFiles()
	files["zones/media/tunes/hive.conf"] = &fstest.MapFile{Data: []byte("[folders]\nmusic = " + music + "\nfilms = " + films + "\n")}
	files["zones/media/tunes/tunes.container"] = &fstest.MapFile{Data: []byte(strings.Replace(tunesContainer("User=1000:1000\n", ""), "\n\n[Container]", "\nAssertPathIsMountPoint="+filmsView+"\n\n[Container]", 1) + "Volume=" + filmsView + ":/films\n")}
	d := sharingPlan(t, files, sharingOf(ada))
	f := adasMachine()
	statetest.PutFolder(f, films, ada.UID, ada.GID)
	result := compare(t, d, f)
	testkit.Lines(t, "refusals", result.Refusals, nil)
	// From the first unit of a view on: no reload between the units, one
	// before the first mount.
	var got []string
	for _, c := range result.Changes {
		unit := c.Kind == diff.InstallFile && strings.HasSuffix(c.File.Path, ".mount")
		if c.Scope == "media" && (unit || c.Kind == diff.MountFolder || c.Kind == diff.ReloadSystemd && len(got) > 0) {
			got = append(got, c.String())
		}
	}
	testkit.Lines(t, "the units and the mounts of the zone's views", got, []string{
		"media: install /etc/systemd/system/" + tunesUnit,
		"media: install /etc/systemd/system/" + filmsUnit,
		"media: make systemd read its units again",
		"media: mount " + music + " for tunes at " + tunesView + as,
		"media: mount " + films + " for tunes at " + filmsView + as,
	})
}

func TestFolderChanges(t *testing.T) {
	const (
		reload     = "media: make systemd read its units again"
		restart    = "media: (re)start tunes.service with its folder as it is mounted now"
		stop       = "media: stop tunes.service: its folder music is mounted again"
		mount      = "media: mount " + music + " for tunes at " + tunesView + " (ada's user and own group appear there as " + tunesAs + ", the app's; every other group is left as it is on the disk)"
		again      = "media: mount " + music + " for tunes again at " + tunesView + " (ada's user and own group appear there as " + tunesAs + ", the app's; every other group is left as it is on the disk): "
		newFile    = "media: replace /etc/containers/systemd/users/2000/tunes.container: its content differs"
		newUnit    = "media: replace /etc/systemd/system/" + tunesUnit + ": its content differs"
		zoneReload = "media: make the zone's systemd read its units again"
		changed    = "media: (re)start tunes.service with the new settings"
		unmount    = "unmount " + tunesView + " and remove its unit, " + tunesUnit
		before     = "media: unmount " + tunesView + ": its unit changes"
		otherUnit  = again + "the unit that mounts it has other options than it must have"
	)
	tests := []struct {
		name string
		// config changes the config folder after the machine was made to
		// match it, and machine changes the machine.
		config  func(fstest.MapFS)
		machine func(*state.Fake)
		want    []string
	}{
		{
			name: "the view is not mounted: it is mounted, and the app, which could not start without it, is started",
			machine: func(f *state.Fake) {
				delete(f.Mounts, tunesView)
				f.PutDir(tunesView, 0, 0, 0)
				delete(f.ZoneUnits, state.ZoneUnitKey(2000, "tunes.service"))
			},
			want: []string{mount, restart},
		},
		{
			name: "the folder was moved away and made again: the view still shows the first one",
			machine: func(f *state.Fake) {
				f.Nodes[music].Info.Ino++
			},
			want: []string{stop, again + "it shows another folder than the one that is at " + music + " now", restart},
		},
		{
			name: "the line names another folder",
			config: func(files fstest.MapFS) {
				files["zones/media/tunes/hive.conf"] = &fstest.MapFile{Data: []byte("[folders]\nmusic = /srv/music\n")}
			},
			machine: func(f *state.Fake) { statetest.PutFolder(f, "/srv/music", ada.UID, ada.GID) },
			want: []string{stop, before, newUnit, reload,
				"media: mount /srv/music for tunes again at " + tunesView + " (ada's user and own group appear there as " + tunesAs + ", the app's; every other group is left as it is on the disk): it shows another folder than the one that is at /srv/music now",
				restart},
		},
		{
			name: "the folder was renamed, and the line with it: the view shows it still, and only the unit is written again",
			config: func(files fstest.MapFS) {
				files["zones/media/tunes/hive.conf"] = &fstest.MapFile{Data: []byte("[folders]\nmusic = /home/ada/Musique\n")}
			},
			machine: func(f *state.Fake) {
				f.Nodes["/home/ada/Musique"] = f.Nodes[music]
				delete(f.Nodes, music)
			},
			want: []string{newUnit, reload},
		},
		{
			name: "the app runs as another user: its file changes, and the view with it",
			config: func(files fstest.MapFS) {
				files["zones/media/tunes/tunes.container"] = &fstest.MapFile{Data: []byte(tunesContainer("", ""))}
			},
			want: []string{stop, before, newUnit, reload,
				"media: mount " + music + " for tunes again at " + tunesView + " (ada's user and own group appear there as 2000:2000, the app's; every other group is left as it is on the disk): ada's files appear there as " + tunesAs + ", not as 2000:2000",
				newFile, zoneReload, changed},
		},
		{
			name: "the app only reads the folder from now on",
			config: func(files fstest.MapFS) {
				files["zones/media/tunes/tunes.container"] = &fstest.MapFile{Data: []byte(tunesContainer("User=1000:1000\n", ":ro"))}
			},
			want: []string{stop, before, newUnit, reload,
				"media: mount " + music + " for tunes again at " + tunesView + " (ada's user and own group appear there as " + tunesAs + ", the app's; every other group is left as it is on the disk, read-only): it can be written, and the app only reads it",
				newFile, zoneReload, changed},
		},
		{
			name: "the app's group changes, in a folder that has another group: the folder shows no difference, the unit does",
			config: func(files fstest.MapFS) {
				files["zones/media/tunes/tunes.container"] = &fstest.MapFile{Data: []byte(tunesContainer("User=1000:2000\n", ""))}
			},
			machine: func(f *state.Fake) {
				f.Nodes[music].Info.GID = 50
				f.Nodes[tunesView].Info.GID = 50
			},
			want: []string{stop, before, newUnit, reload,
				"media: mount " + music + " for tunes again at " + tunesView + " (ada's user and own group appear there as 131072999:131073999, the app's; every other group is left as it is on the disk): the unit that mounts it has other options than it must have",
				newFile, zoneReload, changed},
		},
		{
			name: "the unit was removed by hand under a view that is mounted: nothing says how it was mounted",
			machine: func(f *state.Fake) {
				f.Remove("/etc/systemd/system/" + tunesUnit)
			},
			want: []string{stop, before, "media: install /etc/systemd/system/" + tunesUnit, reload,
				again + "the unit that mounts it is not there, so nothing says how it was mounted", restart},
		},
		{
			name: "an apply ended after it unmounted the view and before it wrote the unit: the next one goes on from there",
			machine: func(f *state.Fake) {
				unit := "/etc/systemd/system/" + tunesUnit
				f.Nodes[unit].Content = []byte(strings.Replace(string(f.Nodes[unit].Content), " g:0:0:1001 ", " g:0:0:1000 ", 1))
				delete(f.Mounts, tunesView)
				f.PutDir(tunesView, 0, 0, 0)
				delete(f.ZoneUnits, state.ZoneUnitKey(2000, "tunes.service"))
			},
			want: []string{newUnit, reload, mount, restart},
		},
		{
			name: "somebody mounted the view again by hand, without its options",
			machine: func(f *state.Fake) {
				f.Mounts[tunesView] = state.Mount{Mounted: true, NoSuid: true, IDMapped: true}
			},
			want: []string{stop, again + "it is mounted without nodev, noexec", restart},
		},
		{
			name: "a plain mount of the folder in the view's place, without the translation",
			machine: func(f *state.Fake) {
				f.Mounts[tunesView] = state.Mount{Mounted: true, NoSuid: true, NoDev: true, NoExec: true}
				f.Nodes[tunesView].Info.UID, f.Nodes[tunesView].Info.GID = ada.UID, ada.GID
			},
			want: []string{stop, again + "ada's files appear there as 1001:1001, not as " + tunesAs, restart},
		},
		{
			name:    "the unit is not enabled: the view would be missing after a boot",
			machine: func(f *state.Fake) { setUnit(f, tunesUnit, false, true) },
			want:    []string{"media: enable " + tunesUnit + ", which mounts " + music + " for tunes at boot"},
		},
		{
			name: "the app is stopped: nothing is stopped before the view is mounted again",
			machine: func(f *state.Fake) {
				f.Nodes[music].Info.Ino++
				delete(f.ZoneUnits, state.ZoneUnitKey(2000, "tunes.service"))
			},
			want: []string{again + "it shows another folder than the one that is at " + music + " now", restart},
		},
		{
			name: "the zone is stopped: the view is mounted, and the manager starts the app",
			machine: func(f *state.Fake) {
				delete(f.Mounts, tunesView)
				setUnit(f, "user@2000.service", false, false)
				delete(f.ZoneUnits, state.ZoneUnitKey(2000, "tunes.service"))
			},
			want: []string{mount, "media: start its systemd user manager"},
		},
		{
			name: "the app no longer shares the folder: it is started again without it, then the view goes",
			config: func(files fstest.MapFS) {
				delete(files, "zones/media/tunes/hive.conf")
				files["zones/media/tunes/tunes.container"] = &fstest.MapFile{Data: []byte("[Container]\nImage=x/tunes:main\nPublishPort=127.0.0.1:20000:3000\n")}
			},
			want: []string{newFile, zoneReload, changed,
				"media: " + unmount + ": no app has this folder in its file any more", reload},
		},
		{
			name: "the app is gone: it is stopped, then its view goes",
			config: func(files fstest.MapFS) {
				delete(files, "zones/media/tunes/hive.conf")
				delete(files, "zones/media/tunes/tunes.container")
				files["zones/media/other/other.container"] = &fstest.MapFile{Data: []byte("[Container]\nImage=x\nPublishPort=127.0.0.1:20001:3000\n")}
			},
			want: []string{
				"media: stop tunes.service",
				"media: remove /etc/containers/systemd/users/2000/tunes.container: the config has no such file",
				"media: install /etc/containers/systemd/users/2000/other.container",
				zoneReload,
				"media: (re)start other.service with the new settings",
				"media: " + unmount + ": no app has this folder in its file any more", reload},
		},
		{
			name: "a view of no zone, left by a zone that was deleted by hand",
			machine: func(f *state.Fake) {
				f.PutDir("/var/lib/hive/folders/old", 0o750, 0, 2500)
				f.PutDir("/var/lib/hive/folders/old/photos", 0, 0, 0)
				f.PutFile("/etc/systemd/system/var-lib-hive-folders-gone-data.mount", 0o644, 0, 0, []byte("[Mount]\n"))
				// Not a view's unit: it is not hive's, and stays.
				f.PutFile("/etc/systemd/system/var-lib-hive-folders.mount", 0o644, 0, 0, []byte("[Mount]\n"))
				f.PutFile("/etc/systemd/system/home-ada-Music.mount", 0o644, 0, 0, []byte("[Mount]\n"))
			},
			want: []string{
				"zones: unmount /var/lib/hive/folders/gone/data and remove its unit, var-lib-hive-folders-gone-data.mount: no zone has this folder",
				"zones: unmount /var/lib/hive/folders/old/photos and remove its unit, var-lib-hive-folders-old-photos.mount: no zone has this folder",
				"zones: make systemd read its units again"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// One app, so that each difference shows alone.
			files := sharingFiles()
			delete(files, "zones/web/player/hive.conf")
			delete(files, "zones/web/player/player.container")
			f := sharingMachine(t, sharingPlan(t, files, sharingOf(ada)))
			if tt.config != nil {
				tt.config(files)
			}
			if tt.machine != nil {
				tt.machine(f)
			}
			d := sharingPlan(t, files, sharingOf(ada))
			result := compare(t, d, f)
			testkit.Lines(t, "refusals", result.Refusals, nil)
			testkit.Lines(t, "changes", lines(result.Changes), tt.want)
			// Carried out, they leave nothing to do, and ada's folders are
			// as they were.
			before := map[string]state.Info{}
			for path, node := range f.Nodes {
				if !strings.HasPrefix(path, "/var/lib/hive/") && node.Info.UID == ada.UID {
					before[path] = node.Info
				}
			}
			for _, c := range result.Changes {
				if c.Kind == diff.UnmountFolder && (c.Zone != &d.Zones[0] || c.Folder != d.Zones[0].Apps[0].Folder(c.Path)) {
					t.Errorf("unmount lost its zone or view: %+v", c)
				}
				statetest.Apply(f, d, c)
			}
			testkit.Lines(t, "changes left", lines(compare(t, d, f).Changes), nil)
			for path, info := range before {
				if node := f.Nodes[path]; node == nil || node.Info != info {
					t.Errorf("the owner's folder %s changed: %+v, was %+v", path, node, info)
				}
			}
		})
	}
}

// The views of a zone whose folder is gone stay with the zone, until "hive
// prune" deletes both: its apps still run with them.
func TestFoldersOfAZoneThatIsLeft(t *testing.T) {
	files := sharingFiles()
	f := sharingMachine(t, sharingPlan(t, files, sharingOf(ada)))
	for path := range files {
		if strings.HasPrefix(path, "zones/web/") {
			delete(files, path)
		}
	}
	result := compare(t, sharingPlan(t, files, sharingOf(ada)), f)
	testkit.Lines(t, "refusals", result.Refusals, nil)
	testkit.Lines(t, "changes", lines(result.Changes), nil)
	testkit.Lines(t, "notes", result.Notes, []string{
		"/etc/hive/registry/web.json: no zone has this login file. Nothing uses it. (A zone's file is /etc/hive/registry/<zone>.json.)",
		`Zone ID 2001 retains the shared view "` + playerView + `". Access may continue. To revoke it, restore the zone config and remove the share before applying. See hive share --help.`,
		"hive-web (ID 2001) has no folder zones/web any more. Its containers and ports can remain active. Review hive storage --live and backups. Pruning deletes the entire zone home.",
	})
	if mount, _ := f.Mount(playerView); !mount.Mounted {
		t.Error("the view of the zone that is left is gone")
	}
}

func TestFolderRefusals(t *testing.T) {
	const where = "zones/media/tunes/hive.conf: music = "
	bob := state.User{Name: "bob", UID: 1002, GID: 1002, Home: "/home/bob"}
	tests := []struct {
		name    string
		path    string
		sharing func(*plan.Sharing)
		machine func(*state.Fake)
		want    string
	}{
		{name: "a folder that does not exist", path: "/home/ada/Musik",
			want: "there is no such folder on this machine. Make it as ada, or correct the line."},
		{name: "a folder in a folder that does not exist", path: "/home/ada/Media/Music",
			want: "there is no such folder on this machine: /home/ada/Media does not exist."},
		{name: "a file", path: "/home/ada/notes.txt",
			machine: func(f *state.Fake) { f.PutFile("/home/ada/notes.txt", 0o644, ada.UID, ada.GID, nil) },
			want:    "this is not a folder."},
		{name: "a link", path: "/home/ada/Library",
			machine: func(f *state.Fake) { f.PutLink("/home/ada/Library", "/etc") },
			want:    "this is a link. Write the path of the folder itself: hive follows no link to a shared folder."},
		{name: "a folder behind a link", path: "/home/ada/Library/music",
			machine: func(f *state.Fake) { f.PutLink("/home/ada/Library", "/srv") },
			want:    "/home/ada/Library is a link. Write the path of the folder itself: hive follows no link to a shared folder."},
		{name: "a folder of root's", path: "/srv/backups",
			machine: func(f *state.Fake) { statetest.PutFolder(f, "/srv/backups", 0, 0) },
			want:    "it belongs to root. An app shares a folder of ada, the owner that hive's settings name, and of nobody else."},
		{name: "a folder of another user's", path: "/home/bob/Music",
			machine: func(f *state.Fake) { statetest.PutFolder(f, "/home/bob/Music", bob.UID, bob.GID) },
			want:    "it belongs to bob. An app shares a folder of ada, the owner that hive's settings name, and of nobody else."},
		{name: "a folder of a user that the machine does not name", path: "/srv/old",
			machine: func(f *state.Fake) { statetest.PutFolder(f, "/srv/old", 1234, 1234) },
			want:    "it belongs to the user ID 1234. An app shares a folder of ada"},
		{name: "the owner's home", path: "/home/ada",
			want: "this is the home of ada. An app is given a folder inside a home, never a whole home: a home holds the keys and settings of its user."},
		{name: "a folder that holds homes", path: "/home",
			want: "this folder holds the home of sam (/home/sam)."},
		{name: "a folder that holds a home", path: "/srv/people",
			machine: func(f *state.Fake) {
				statetest.PutFolder(f, "/srv/people", ada.UID, ada.GID)
				f.UserList = append(f.UserList, state.User{Name: "carol", UID: 1003, GID: 1003, Home: "/srv/people/carol"})
			},
			want: "this folder holds the home of carol (/srv/people/carol). An app is given a folder inside a home, never a whole home"},
		{name: "the config folder", path: "/srv/hive",
			machine: func(f *state.Fake) { statetest.PutFolder(f, "/srv/hive", ada.UID, ada.GID) },
			want:    "the config folder is /srv/hive. No app is given the config folder, a folder inside it or a folder around it: an app that can write there decides what the next \"hive apply\" does."},
		{name: "a folder of the config folder", path: "/srv/hive/zones/media",
			machine: func(f *state.Fake) { statetest.PutFolder(f, "/srv/hive/zones/media", ada.UID, ada.GID) },
			want:    "the config folder is /srv/hive."},
		{name: "a folder around the config folder", path: "/home/ada/things",
			sharing: func(s *plan.Sharing) { s.Config = "/home/ada/things/hive" },
			machine: func(f *state.Fake) { statetest.PutFolder(f, "/home/ada/things", ada.UID, ada.GID) },
			want:    "the config folder is /home/ada/things/hive."},
		{name: "hive's secrets", path: "/etc/hive/secrets",
			want: "/etc/hive is hive's own. No app is given it, a folder inside it or a folder around it."},
		{name: "a zone's home", path: "/var/lib/hive/zones/web",
			want: "/var/lib/hive is hive's own."},
		{name: "another app's view", path: "/var/lib/hive/folders/player/music",
			want: "/var/lib/hive is hive's own."},
		{name: "a folder around hive's", path: "/var/lib",
			want: "/var/lib/hive is hive's own."},
		{name: "a copy of a home", path: "/srv/old-home",
			machine: func(f *state.Fake) {
				statetest.PutFolder(f, "/srv/old-home", ada.UID, ada.GID)
				statetest.PutFolder(f, "/srv/old-home/.ssh", ada.UID, ada.GID)
			},
			want: "it holds .ssh, as a home does: the keys and settings of a user, which no app is given. Share a folder that holds only what the app works on."},
		{name: "a machine without settings: nobody is the owner", path: music,
			sharing: func(s *plan.Sharing) { s.Owner = plan.Owner{} },
			want:    "zones/media/tunes/hive.conf: an app shares a folder of this machine's owner, and no setting names an owner: hive is not set up on this machine. Set it up first: sudo hive setup --owner <your user name> --config <config folder>"},
		{name: "an owner that is not a user of the machine", path: music,
			sharing: func(s *plan.Sharing) { s.Owner = plan.Owner{Name: "dana"} },
			want:    "zones/media/tunes/hive.conf: an app shares a folder of this machine's owner, and the owner that hive's settings name, dana, is not a user of this machine. Correct the line \"owner\" of the settings."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := sharingFiles()
			delete(files, "zones/web/player/hive.conf")
			delete(files, "zones/web/player/player.container")
			files["zones/media/tunes/hive.conf"] = &fstest.MapFile{Data: []byte("[folders]\nmusic = " + tt.path + "\n")}
			sharing := sharingOf(ada)
			if tt.sharing != nil {
				tt.sharing(&sharing)
			}
			f := adasMachine()
			f.UserList = append(f.UserList, bob)
			if tt.machine != nil {
				tt.machine(f)
			}
			result := compare(t, sharingPlan(t, files, sharing), f)
			want := tt.want
			if !strings.HasPrefix(want, "zones/") {
				want = where + tt.path + ": " + want
			}
			if len(result.Refusals) != 1 || !strings.HasPrefix(result.Refusals[0], want) {
				t.Errorf("refusals:\n  %s\nwant one that starts with:\n  %s", strings.Join(result.Refusals, "\n  "), want)
			}
		})
	}

	// What is not refused: a folder of the owner's outside every home, one
	// with a space in its name, and one whose group is another group.
	for _, path := range []string{"/srv/music", "/home/ada/My Music", "/mnt/disk/library"} {
		files := sharingFiles()
		files["zones/media/tunes/hive.conf"] = &fstest.MapFile{Data: []byte("[folders]\nmusic = " + path + "\n")}
		f := adasMachine()
		statetest.PutFolder(f, path, ada.UID, 50)
		testkit.Lines(t, "refusals for "+path, compare(t, sharingPlan(t, files, sharingOf(ada)), f).Refusals, nil)
	}
}

// What "hive check" says about a view, in a few words.
func TestViewProblem(t *testing.T) {
	d := sharingPlan(t, sharingFiles(), sharingOf(ada))
	folders := d.Folders()
	tunes, player := folders[0], folders[1]
	tests := []struct {
		name    string
		folder  *plan.Folder
		machine func(*state.Fake)
		want    string
	}{
		{"as the plan has it", tunes, func(*state.Fake) {}, ""},
		{"read-only, as the plan has it", player, func(*state.Fake) {}, ""},
		{"not mounted", tunes, func(f *state.Fake) { delete(f.Mounts, tunesView) }, "it is not mounted"},
		{"the folder is gone", tunes, func(f *state.Fake) { f.Remove(music) },
			"it shows another folder than the one that is at " + music + " now"},
		{"the folder is another one", player, func(f *state.Fake) { f.Nodes[music].Info.Dev++ },
			"it shows another folder than the one that is at " + music + " now"},
		{"a read-only view that can be written, without two options", player,
			func(f *state.Fake) { f.Mounts[playerView] = state.Mount{Mounted: true, NoSuid: true, IDMapped: true} },
			"it can be written, and the app only reads it; it is mounted without nodev, noexec"},
		{"a view that cannot be written", tunes,
			func(f *state.Fake) {
				m := f.Mounts[tunesView]
				m.ReadOnly = true
				f.Mounts[tunesView] = m
			},
			"it is read-only, and the app writes it"},
		{"the files appear as another user's", tunes,
			func(f *state.Fake) { f.Nodes[tunesView].Info.UID = 2000 },
			"ada's files appear there as 2000:131072999, not as " + tunesAs},
		{"a folder with another group, which is left as it is", tunes,
			func(f *state.Fake) {
				f.Nodes[music].Info.GID = 50
				f.Nodes[tunesView].Info.GID = 50
			}, ""},
		{"a folder with another group, in a view that leaves no group as it is", tunes,
			func(f *state.Fake) {
				f.Nodes[music].Info.GID = 50
				f.Nodes[tunesView].Info.GID = 65534
			}, "ada's files appear there as 131072999:65534, not as 131072999:50"},
		{"a folder with the group of the app's zone, which no view has", tunes,
			func(f *state.Fake) {
				f.Nodes[music].Info.GID = 2000
				f.Nodes[tunesView].Info.GID = 65534
			}, ""},
		{"a folder with a group past the last that is left as it is", tunes,
			func(f *state.Fake) {
				f.Nodes[music].Info.GID = 70000
				f.Nodes[tunesView].Info.GID = 65534
			}, ""},
		{"the unit has other options, and the folder shows nothing of it", tunes,
			func(f *state.Fake) {
				unit := "/etc/systemd/system/" + tunesUnit
				f.Nodes[unit].Content = []byte(strings.Replace(string(f.Nodes[unit].Content), "Options=", "Options=nofail,", 1))
			}, "the unit that mounts it has other options than it must have"},
		{"the unit has no options at all", tunes,
			func(f *state.Fake) {
				f.PutFile("/etc/systemd/system/"+tunesUnit, 0o644, 0, 0, []byte("[Mount]\n"))
			}, "the unit that mounts it has other options than it must have"},
		{"the unit is missing", tunes,
			func(f *state.Fake) { f.Remove("/etc/systemd/system/" + tunesUnit) },
			"the unit that mounts it is not there, so nothing says how it was mounted"},
		{"the unit has other options and the view is read-only: the second says it", tunes,
			func(f *state.Fake) {
				unit := "/etc/systemd/system/" + tunesUnit
				f.Nodes[unit].Content = []byte(strings.Replace(string(f.Nodes[unit].Content), "Options=bind,rw,", "Options=bind,ro,", 1))
				m := f.Mounts[tunesView]
				m.ReadOnly = true
				f.Mounts[tunesView] = m
			}, "it is read-only, and the app writes it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := sharingMachine(t, d)
			tt.machine(f)
			got, err := diff.ViewProblem(f, tt.folder)
			if err != nil || got != tt.want {
				t.Errorf("ViewProblem = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
