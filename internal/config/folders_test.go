package config

import (
	"reflect"
	"strings"
	"testing"
	"testing/fstest"
)

// An app that shares a music library with the machine's owner: the two
// files that say so. tunesFolders is what its hive.conf has under [folders].
const (
	tunesFolders = "# the library\nmusic = /home/ada/Music\n"
	tunes        = `[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music

[Container]
Image=x/tunes:main
User=1000:1000
Volume=tunes-db:/data
Volume=/var/lib/hive/folders/tunes/music:/music
`
)

// sharing returns the small config with the app tunes added to it.
func sharing() fstest.MapFS {
	f := valid()
	f["zones/media/tunes/tunes.container"] = file(tunes)
	f[tunesConf] = folders(tunesFolders)
	return f
}

const tunesConf = "zones/media/tunes/hive.conf"

// folders is a hive.conf with these lines under [folders].
func folders(lines string) *fstest.MapFile {
	return file("[folders]\n" + lines)
}

func TestFolders(t *testing.T) {
	cfg, problems := Load(sharing())
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	app := cfg.Zones[0].Apps[0]
	if app.Name != "tunes" || app.HiveConfPath() != tunesConf {
		t.Fatalf("the app is %s, its file %s", app.Name, app.HiveConfPath())
	}
	want := []Folder{{Name: "music", Path: "/home/ada/Music", Used: true}}
	if !reflect.DeepEqual(app.Folders, want) {
		t.Errorf("folders = %+v, want %+v", app.Folders, want)
	}
	if app.As != (Identity{UID: 1000, GID: 1000}) {
		t.Errorf("the app runs as %v", app.As)
	}
	if got := ViewPath("tunes", "music"); got != "/var/lib/hive/folders/tunes/music" {
		t.Errorf("ViewPath = %s", got)
	}
	// The folder is outside the app's zone, and is said at every apply.
	wantNotes := []string{"zones/media/tunes/hive.conf: tunes reads and writes /home/ada/Music, a folder of this machine outside its zone."}
	if !reflect.DeepEqual(cfg.Warnings, wantNotes) {
		t.Errorf("notes = %q", cfg.Warnings)
	}
}

func TestFoldersAccepted(t *testing.T) {
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		check  func(*testing.T, App, []string)
	}{
		{
			name: "read-only: every line that mounts the view says ro",
			change: func(f fstest.MapFS) {
				f["zones/media/tunes/tunes.container"] = file(strings.ReplaceAll(tunes, ":/music\n", ":/music:ro\n"))
			},
			check: func(t *testing.T, a App, notes []string) {
				if !a.Folders[0].ReadOnly || !a.Folders[0].Used {
					t.Errorf("folder = %+v", a.Folders[0])
				}
				if len(notes) != 1 || !strings.Contains(notes[0], "tunes reads /home/ada/Music, a folder") {
					t.Errorf("notes = %q", notes)
				}
			},
		},
		{
			name: "mounted twice, once for writing: the view can be written",
			change: func(f fstest.MapFS) {
				f["zones/media/tunes/tunes.container"] = file(tunes + "Volume=/var/lib/hive/folders/tunes/music:/library:ro\n")
			},
			check: func(t *testing.T, a App, _ []string) {
				if a.Folders[0].ReadOnly {
					t.Error("the view is read-only")
				}
			},
		},
		{
			name: "a folder that no line mounts: a note, and a view that is read-only",
			change: func(f fstest.MapFS) {
				f[tunesConf] = folders(tunesFolders + "photos = /srv/photos\n")
			},
			check: func(t *testing.T, a App, notes []string) {
				if len(a.Folders) != 2 || a.Folders[1].Used || !a.Folders[1].ReadOnly {
					t.Fatalf("folders = %+v", a.Folders)
				}
				want := "zones/media/tunes/hive.conf: no Volume= line of tunes.container mounts the folder photos (/srv/photos). The zone still gets a read-only view. To revoke access, remove the [folders] entry and any matching AssertPathIsMountPoint=."
				if len(notes) != 2 || notes[1] != want {
					t.Errorf("notes = %q", notes)
				}
			},
		},
		{
			name: "no User= line: root in its container",
			change: func(f fstest.MapFS) {
				f["zones/media/tunes/tunes.container"] = file(strings.Replace(tunes, "User=1000:1000\n", "", 1))
			},
			check: func(t *testing.T, a App, _ []string) {
				if a.As != (Identity{}) {
					t.Errorf("the app runs as %v", a.As)
				}
			},
		},
		{
			name: "the user and the group on two lines",
			change: func(f fstest.MapFS) {
				f["zones/media/tunes/tunes.container"] = file(strings.Replace(tunes, "User=1000:1000\n", "User=1000\nGroup=100\n", 1))
			},
			check: func(t *testing.T, a App, _ []string) {
				if a.As != (Identity{UID: 1000, GID: 100}) {
					t.Errorf("the app runs as %v", a.As)
				}
			},
		},
		{
			name: "a path with a space, and comments and empty lines around it",
			change: func(f fstest.MapFS) {
				f[tunesConf] = file("\n  # by hand\n[folders]\r\n\nmusic=/srv/My Music\r\n\n")
			},
			check: func(t *testing.T, a App, _ []string) {
				if len(a.Folders) != 1 || a.Folders[0].Path != "/srv/My Music" {
					t.Errorf("folders = %+v", a.Folders)
				}
			},
		},
		{
			name: "an app without folders says nothing about its user",
			change: func(f fstest.MapFS) {
				delete(f, tunesConf)
				f["zones/media/tunes/tunes.container"] = file("[Unit]\nAssertPathIsMountPoint=/srv/music\n[Container]\nImage=x\nUser=node\nUserNS=keep-id\nVolume=/srv/music:/music:z\n")
			},
			check: func(t *testing.T, a App, notes []string) {
				if a.Folders != nil || len(notes) != 0 {
					t.Errorf("folders = %+v, notes = %q", a.Folders, notes)
				}
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := sharing()
			tt.change(f)
			cfg, problems := Load(f)
			if len(problems) > 0 {
				t.Fatalf("problems: %v", problems)
			}
			tt.check(t, cfg.Zones[0].Apps[0], cfg.Warnings)
		})
	}
}

func TestFoldersRefused(t *testing.T) {
	// container returns the app's file with one line replaced, or with
	// lines added at its end when old is "".
	container := func(old, new string) func(fstest.MapFS) {
		return func(f fstest.MapFS) {
			content := tunes + new
			if old != "" {
				content = strings.Replace(tunes, old, new, 1)
				if content == tunes {
					panic("the test changes nothing: " + old)
				}
			}
			f["zones/media/tunes/tunes.container"] = file(content)
		}
	}
	lines := func(content string) func(fstest.MapFS) {
		return func(f fstest.MapFS) { f[tunesConf] = folders(content) }
	}
	const (
		where = "zones/media/tunes/tunes.container: "
		list  = "zones/media/tunes/hive.conf, line "
		view  = "Volume=/var/lib/hive/folders/tunes/music:/music"
		why   = "hive shows the owner's files as the files of the app's process, and must know which ID that process has on this machine."
	)
	tests := []struct {
		name   string
		change func(fstest.MapFS)
		want   []string
	}{
		// The lines under [folders]. The section's own line is the first.
		{"a line that is not name = path", lines("music /home/ada/Music\n"),
			[]string{list + `2: write a shared folder as "name = /full/path/of/the/folder", one per line.`}},
		{"a line without a path", lines("music =\n"),
			[]string{list + `2: write a shared folder as "name = /full/path/of/the/folder", one per line.`}},
		{"a name with a capital", lines(tunesFolders + "Photos = /srv/photos\n"),
			[]string{list + `4: "Photos" cannot be a folder's name: a name is made of lowercase letters, digits and dashes, starting with a letter, 27 characters at most.`}},
		{"a name used twice", lines(tunesFolders + "music = /srv/more\n"),
			[]string{list + "4: the name music is used twice. Each folder of an app has a name of its own."}},
		{"a path that is not a full path", lines("music = Music\n"),
			[]string{list + `2: "Music": write the folder's full path: it starts with "/", ends without one, and has no "..", "." or "//" in it.`}},
		{"a path that goes up", lines("music = /home/ada/Music/../.ssh\n"),
			[]string{list + `2: "/home/ada/Music/../.ssh": write the folder's full path`}},
		{"a path that ends with a slash", lines("music = /home/ada/Music/\n"),
			[]string{list + `2: "/home/ada/Music/": write the folder's full path`}},
		{"the whole machine", lines("music = /\n"),
			[]string{list + `2: "/": write the folder's full path`}},
		{"a backslash in the path", lines("music = /home/ada/My\\040Music\n"),
			[]string{list + `2: "/home/ada/My\\040Music": a folder's path holds no backslash and no control character.`}},
		{"a hidden folder", lines("keys = /home/ada/.ssh\n"),
			[]string{list + "2: /home/ada/.ssh: a part of the path starts with a dot (.ssh). hive shares no hidden folder: those hold settings and keys (.ssh, .config), which no app is given."}},
		{"a folder inside a hidden one", lines("data = /home/ada/.local/share/app\n"),
			[]string{list + "2: /home/ada/.local/share/app: a part of the path starts with a dot (.local)."}},
		{"the file is a folder", func(f fstest.MapFS) {
			delete(f, tunesConf)
			f[tunesConf+"/x"] = file("")
		}, []string{"zones/media/tunes/hive.conf: this must be a plain file, not a folder or a link."}},

		// The Volume= lines under the place of the views.
		{"a view that the app does not declare", container("", "Volume=/var/lib/hive/folders/tunes/photos:/photos\n"),
			[]string{where + `Volume=/var/lib/hive/folders/tunes/photos:/photos: the app declares no folder photos. Add a line "photos = /full/path/of/the/folder" under [folders] in the file hive.conf next to this one, or correct this line.`}},
		{"a view without its declaration at all", func(f fstest.MapFS) { delete(f, tunesConf) },
			[]string{where + view + ": the app declares no folder music."}},
		{"the view of another app", container("", "Volume=/var/lib/hive/folders/player/music:/theirs\n"),
			[]string{where + "Volume=/var/lib/hive/folders/player/music:/theirs: this is a view of the app player. An app mounts its own views only: declare the folder under [folders] in this app's hive.conf too, and mount /var/lib/hive/folders/tunes/music."}},
		{"a folder inside a view", container("", "Volume=/var/lib/hive/folders/tunes/music/albums:/albums\n"),
			[]string{where + "Volume=/var/lib/hive/folders/tunes/music/albums:/albums: under /var/lib/hive/folders hive keeps the apps' views of shared folders, one per folder. A container is given a whole view, written as /var/lib/hive/folders/<app>/<name>, and nothing else of that place."}},
		{"every view of the app", container("", "Volume=/var/lib/hive/folders/tunes:/all\n"),
			[]string{where + "Volume=/var/lib/hive/folders/tunes:/all: under /var/lib/hive/folders hive keeps the apps' views"}},
		{"a view written with a detour", container(view+"\n", "Volume=/var/lib/hive/folders/tunes/../tunes/music:/music\n"),
			[]string{where + "Volume=/var/lib/hive/folders/tunes/../tunes/music:/music: under /var/lib/hive/folders hive keeps the apps' views"}},
		{"the place of the views itself", container("", "Volume=/var/lib/hive/folders:/all\n"),
			[]string{where + "Volume=/var/lib/hive/folders:/all: this folder of the machine holds /var/lib/hive/folders, where hive keeps the apps' views of shared folders. A container is given its own views, one line each, and nothing around them."}},
		{"a folder around the place of the views", container("", "Volume=/var/lib:/lib:ro\n"),
			[]string{where + "Volume=/var/lib:/lib:ro: this folder of the machine holds /var/lib/hive/folders"}},
		{"a view through a Mount= line", container("", "Mount=type=bind,source=/var/lib/hive/folders/tunes/music,destination=/m\n"),
			[]string{where + "Mount=type=bind,source=/var/lib/hive/folders/tunes/music,destination=/m: a shared folder is mounted with a line that hive can read: Volume=/var/lib/hive/folders/tunes/<name>:/path/in/the/container"}},
		{"a view through PodmanArgs=", container("", "PodmanArgs=--volume /var/lib/hive/folders/tunes/music:/m\n"),
			[]string{where + "PodmanArgs=--volume /var/lib/hive/folders/tunes/music:/m: a shared folder is mounted with a Volume= line, not through PodmanArgs=: hive would not see it."}},
		{"an option that changes the owner of the files", container(view+"\n", view+":U\n"),
			[]string{where + view + `:U: use :ro for read-only access or :rw for write access. Omitting the suffix also allows writes. "U" is refused because options that relabel files or change ownership (z, Z, U, idmap) would affect the owner's files.`}},
		{"ro with another option", container(view+"\n", view+":ro,z\n"),
			[]string{where + view + `:ro,z: use :ro for read-only access or :rw for write access. Omitting the suffix also allows writes. "ro,z" is refused`}},

		// The app must not start with an empty folder.
		{"an assertion left behind after revoking the last share", func(f fstest.MapFS) {
			delete(f, tunesConf)
			container(view+"\n", "")(f)
		}, []string{where + "AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music: no [folders] entry for music. This assertion can block the next start."}},
		{"an assertion in the wrong section", container("[Unit]", "[Service]"),
			[]string{where + view + `: add "AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music" under [Unit]`}},
		{"an assertion cleared by a later reset", container("[Container]", "AssertPathExists=\n[Container]"),
			[]string{where + view + `: add "AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music" under [Unit]`}},
		{"no line that waits for the view", container("AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music\n", ""),
			[]string{where + view + `: add "AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music" under [Unit]`}},
		{"a line that waits for another view", container("AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music\n", "AssertPathIsMountPoint=/var/lib/hive/folders/tunes/photos\n"),
			[]string{where + view + `: add "AssertPathIsMountPoint=/var/lib/hive/folders/tunes/music" under [Unit]`}},

		// Who the app runs as.
		{"a user by name", container("User=1000:1000\n", "User=node:node\n"),
			[]string{where + "User=node:node: an app with a shared folder names its user and its group by number, from 0 to 65536: User=1000:1000. A name is only known inside the image. " + why}},
		{"a user without a group", container("User=1000:1000\n", "User=1000\n"),
			[]string{where + "User=1000: an app with a shared folder names its group too, in numbers: User=1000:1000, or User=1000 with Group=1000. Without one the image chooses the group. " + why}},
		{"a group without a user", container("User=1000:1000\n", "Group=1000\n"),
			[]string{where + "Group=1000: an app with a shared folder names its user and its group, in numbers: User=1000:1000, or User=1000 with Group=1000. " + why}},
		{"a group by name", container("User=1000:1000\n", "User=1000\nGroup=audio\n"),
			[]string{where + "User=1000 with Group=audio: an app with a shared folder names its user and its group by number"}},
		{"the group twice", container("User=1000:1000\n", "User=1000:1000\nGroup=1000\n"),
			[]string{where + "User=1000:1000 and Group=1000: the group is written twice. Keep one of the two."}},
		{"a number outside a zone's IDs", container("User=1000:1000\n", "User=70000:70000\n"),
			[]string{where + "User=70000:70000: an app with a shared folder names its user and its group by number, from 0 to 65536"}},
		{"a number with a sign", container("User=1000:1000\n", "User=+1000:1000\n"),
			[]string{where + "User=+1000:1000: an app with a shared folder names its user and its group by number"}},
		{"another numbering of the users", container("", "UserNS=keep-id\n"),
			[]string{where + "UserNS=keep-id: an app with a shared folder keeps Podman's own numbering of the users in its container, and this line changes it. " + why + " Remove the line."}},
		{"a map of user IDs", container("", "UIDMap=0:10000:10\n"),
			[]string{where + "UIDMap=0:10000:10: an app with a shared folder keeps Podman's own numbering"}},
		{"the user through PodmanArgs=, in its short form", container("", "PodmanArgs=-u 33:33\n"),
			[]string{where + "PodmanArgs=-u 33:33: an app with a shared folder says its user with User= and Group=, and keeps Podman's own numbering of the users in its container (-u). " + why}},
		{"the user through PodmanArgs=", container("", "PodmanArgs=--memory 1g --userns=keep-id\n"),
			[]string{where + "PodmanArgs=--memory 1g --userns=keep-id: an app with a shared folder says its user with User= and Group=, and keeps Podman's own numbering of the users in its container (--userns=keep-id). " + why}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := sharing()
			tt.change(f)
			cfg, problems := Load(f)
			if cfg != nil {
				t.Fatal("a config was returned")
			}
			if len(problems) != len(tt.want) {
				t.Fatalf("problems:\n  %s\nwant %d:\n  %s", strings.Join(problems, "\n  "), len(tt.want), strings.Join(tt.want, "\n  "))
			}
			for i, want := range tt.want {
				if !strings.HasPrefix(problems[i], want) {
					t.Errorf("problem %d:\n  %s\nwant it to start with:\n  %s", i, problems[i], want)
				}
			}
		})
	}
}

// Rootless Podman numbers the users of a container from the zone's own
// IDs: 0 is the zone's user, and 1 and up its sub-IDs in their order.
func TestIdentityOnMachine(t *testing.T) {
	for _, tt := range []struct {
		as       Identity
		zone     int
		uid, gid int
	}{
		{Identity{0, 0}, 2000, 2000, 2000},
		{Identity{1000, 1000}, 2000, 131072999, 131072999},
		{Identity{1, 0}, 2001, 131137536, 2001},
		{Identity{0, 100}, 2000, 2000, 131072099},
		{Identity{65536, 65536}, 2000, 131137535, 131137535},
	} {
		if uid, gid := tt.as.OnMachine(tt.zone); uid != tt.uid || gid != tt.gid {
			t.Errorf("%v in the zone %d is %d:%d on the machine, want %d:%d", tt.as, tt.zone, uid, gid, tt.uid, tt.gid)
		}
	}
}
