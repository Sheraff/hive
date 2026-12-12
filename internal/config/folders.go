package config

import (
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/zone"
)

// A shared folder is a folder of the machine's owner that an app works in
// while the owner keeps using it by hand: a music library, a folder of
// photos. The app's hive.conf names them under [folders], one per line:
//
//	[folders]
//	music = /home/ada/Music
//
// hive gives the app a view of each: the same files, mounted a second time
// at ViewPath, where the owner's files appear as the app's own and what the
// app creates is stored as the owner's. The app's .container file uses the
// view with an ordinary line, Volume=/var/lib/hive/folders/<app>/<name>:/music.
//
// This file holds what can be said about such a folder from the config
// alone. Whether the folder exists and whose it is, only the machine knows:
// package diff checks that.

const (
	// FoldersDir holds every app's views, as FoldersDir/<app>/<name>. It is
	// not in a zone's home, which "hive prune" deletes with all it holds.
	FoldersDir = "/var/lib/hive/folders"

	// The line of [Unit] that keeps an app from starting without its view.
	assertKey = "AssertPathIsMountPoint"

	// The users of a container are numbered from 0 to this: a zone has
	// that many IDs for them (its own, and its sub-IDs).
	lastContainerID = zone.SubIDCount
)

// Folder is one line under [folders] of an app's hive.conf.
type Folder struct {
	Name string // the name of the view
	Path string // the folder on the machine, as written
	// Used says that a Volume= line of the app's file mounts the view.
	Used bool
	// ReadOnly says that no Volume= line mounts the view for writing: each
	// one ends in ":ro", or there is none. The view itself is then mounted
	// read-only, so that it holds for the whole zone and not only for the
	// container that Podman starts.
	ReadOnly bool
}

// ViewPath is where the view of an app's folder is mounted.
func ViewPath(app, name string) string {
	return FoldersDir + "/" + app + "/" + name
}

// Identity is the user and group that an app's process runs as inside its
// container, in numbers. An app with a shared folder says them in its file
// (User=1000:1000, or User=1000 with Group=1000), or says neither and runs
// as root there (0:0), which Podman gives a container whose image names no
// user either.
type Identity struct {
	UID, GID int
}

// OnMachine gives the IDs that the identity has on the machine, for a
// container of the zone user zoneUID. Rootless Podman numbers the users of
// a container so: 0 is the zone's user itself, and 1 and up are the zone's
// sub-IDs in their order. Groups are numbered the same way: a zone's group
// has its user's number, and its sub-IDs for groups are the same block.
func (id Identity) OnMachine(zoneUID int) (uid, gid int) {
	first, _ := zone.SubIDs(zoneUID)
	on := func(inside int) int {
		if inside == 0 {
			return zoneUID
		}
		return first + inside - 1
	}
	return on(id.UID), on(id.GID)
}

// String is the identity as a User= line writes it.
func (id Identity) String() string {
	return fmt.Sprintf("%d:%d", id.UID, id.GID)
}

// parseFolder reads one line under [folders]: "name = /full/path". seen
// holds the names of the lines before it. It returns what it refuses in the
// line, or "".
func parseFolder(line string, seen map[string]bool) (Folder, string) {
	name, folder, found := strings.Cut(line, "=")
	name, folder = strings.TrimSpace(name), strings.TrimSpace(folder)
	switch {
	case !found || name == "" || folder == "":
		return Folder{}, "write a shared folder as \"name = /full/path/of/the/folder\", one per line."
	case !zone.ValidName(name):
		return Folder{}, fmt.Sprintf("%q cannot be a folder's name: a name is made of %s.", name, zone.NameRule)
	case seen[name]:
		return Folder{}, fmt.Sprintf("the name %s is used twice. Each folder of an app has a name of its own.", name)
	}
	seen[name] = true
	if wrong := folderPathProblem(folder); wrong != "" {
		return Folder{}, wrong
	}
	return Folder{Name: name, Path: folder, ReadOnly: true}, ""
}

// folderPathProblem returns what hive refuses in the path of a shared
// folder as it is written, or "".
func folderPathProblem(folder string) string {
	for _, r := range folder {
		// The path is written into a unit of systemd, on one line.
		if r < 0x20 || r == 0x7f || r == '\\' {
			return fmt.Sprintf("%q: a folder's path holds no backslash and no control character.", folder)
		}
	}
	if !strings.HasPrefix(folder, "/") || path.Clean(folder) != folder || folder == "/" {
		return fmt.Sprintf("%q: write the folder's full path: it starts with \"/\", ends without one, and has no \"..\", \".\" or \"//\" in it.", folder)
	}
	for part := range strings.SplitSeq(folder[1:], "/") {
		if strings.HasPrefix(part, ".") {
			return fmt.Sprintf("%s: a part of the path starts with a dot (%s). hive shares no hidden folder: those hold settings and keys (.ssh, .config), which no app is given.", folder, part)
		}
	}
	return ""
}

// An empty Assert*= assignment under [Unit] clears the assertion list,
// even if the earlier assertions used a different key.
func resetsAssertions(s setting) bool {
	return s.Section == "[Unit]" && strings.HasPrefix(s.Key, "Assert") && s.Value == ""
}

// checkFolders checks an app's .container file against the [folders] of its
// hive.conf:
// every Volume= line under FoldersDir must be the view of a folder that
// this app declares, the app must not start without the view, and hive
// must be able to tell which user the app's process is. It fills in Used
// and ReadOnly of each folder.
//
// A file of an app without folders is checked too: it may not reach into
// FoldersDir at all.
func checkFolders(app string, content []byte, folders []Folder, volumes []Volume) (id Identity, warnings, problems []string) {
	byName := map[string]*Folder{}
	for i := range folders {
		byName[folders[i].Name] = &folders[i]
	}
	var asserted []string
	lines := settings(content)
	for _, s := range lines {
		if resetsAssertions(s) {
			asserted = nil
		} else if s.Section == "[Unit]" && s.Key == assertKey {
			asserted = append(asserted, s.Value)
		}
	}

	for _, v := range volumes {
		if v.Kind == VolumeMount || v.Kind == VolumeOther {
			if strings.Contains(v.Line, FoldersDir) {
				problems = append(problems, fmt.Sprintf(
					"%s: a shared folder is mounted with a line that hive can read: Volume=%s/%s/<name>:/path/in/the/container",
					v.Line, FoldersDir, app))
			}
			continue
		}
		if v.Kind != VolumeBind {
			continue
		}
		source := path.Clean(v.Source)
		if source == FoldersDir || within(FoldersDir, source) {
			problems = append(problems, fmt.Sprintf(
				"%s: this folder of the machine holds %s, where hive keeps the apps' views of shared folders. A container is given its own views, one line each, and nothing around them.",
				v.Line, FoldersDir))
			continue
		}
		if !within(source, FoldersDir) {
			continue
		}
		owner, name, isView := strings.Cut(strings.TrimPrefix(source, FoldersDir+"/"), "/")
		folder := byName[name]
		switch {
		case !isView || strings.Contains(name, "/") || source != v.Source:
			problems = append(problems, fmt.Sprintf(
				"%s: under %s hive keeps the apps' views of shared folders, one per folder. A container is given a whole view, written as %s/<app>/<name>, and nothing else of that place.",
				v.Line, FoldersDir, FoldersDir))
			continue
		case owner != app:
			problems = append(problems, fmt.Sprintf(
				"%s: this is a view of the app %s. An app mounts its own views only: declare the folder under [%s] in this app's %s too, and mount %s.",
				v.Line, owner, sectionFolders, hiveConfName, ViewPath(app, name)))
			continue
		case folder == nil:
			problems = append(problems, fmt.Sprintf(
				"%s: the app declares no folder %s. Add a line \"%s = /full/path/of/the/folder\" under [%s] in the file %s next to this one, or correct this line.",
				v.Line, name, name, sectionFolders, hiveConfName))
			continue
		}
		folder.Used = true
		switch v.Options {
		case "ro":
		case "", "rw":
			folder.ReadOnly = false
		default:
			problems = append(problems, fmt.Sprintf(
				"%s: after the path in the container, the line of a shared folder has \":ro\" or nothing. %q is refused: the options of Podman that relabel files or change their owner (z, Z, U, idmap) would act on the owner's own files.",
				v.Line, v.Options))
		}
		if !slices.Contains(asserted, v.Source) {
			problems = append(problems, fmt.Sprintf(
				"%s: add \"%s=%s\" under [Unit] after any assertion resets. Otherwise the app can start with an empty folder when the view is missing.",
				v.Line, assertKey, v.Source))
		}
	}
	for _, s := range lines {
		if s.Key == "PodmanArgs" && strings.Contains(s.Value, FoldersDir) {
			problems = append(problems, fmt.Sprintf(
				"PodmanArgs=%s: a shared folder is mounted with a Volume= line, not through PodmanArgs=: hive would not see it.", s.Value))
		}
	}
	// A restart during removal can pass while the old mount still
	// exists, leaving the next start dependent on a retired view.
	if len(problems) == 0 {
		for _, view := range asserted {
			if name, own := strings.CutPrefix(view, ViewPath(app, "")); own && zone.ValidName(name) && byName[name] == nil {
				problems = append(problems, fmt.Sprintf(
					"%s=%s: no [folders] entry for %s. This assertion can block the next start. Remove it too when revoking access.", assertKey, view, name))
			}
		}
	}
	if len(folders) == 0 {
		return id, nil, problems
	}

	id, wrong := identity(lines)
	problems = append(problems, wrong...)
	for _, f := range folders {
		if !f.Used {
			warnings = append(warnings, fmt.Sprintf(
				"%s: no Volume= line of %s.container mounts the folder %s (%s). The zone still gets a read-only view. To revoke access, remove the [folders] entry and any matching AssertPathIsMountPoint=.",
				hiveConfName, app, f.Name, f.Path))
			continue
		}
		does := "reads and writes"
		if f.ReadOnly {
			does = "reads"
		}
		warnings = append(warnings, fmt.Sprintf(
			"%s: %s %s %s, a folder of this machine outside its zone.", hiveConfName, app, does, f.Path))
	}
	return id, warnings, problems
}

// whyNumbers says what hive needs the numbers for. Every refusal about the user
// of an app with a shared folder ends with it.
const whyNumbers = "hive shows the owner's files as the files of the app's process, and must know which ID that process has on this machine."

// identity reads who an app with a shared folder runs as, from the lines
// of its file, and returns what it refuses in them.
//
// The user must be told in numbers, user and group: a name is resolved
// inside the image, which hive does not read, and a user without a group
// gets the group that the image has for it. And the numbering of users
// must be Podman's own for a zone (Identity.OnMachine): a line that
// changes it would make the view show the files as somebody else's.
func identity(lines []setting) (id Identity, problems []string) {
	user, group := "", ""
	hasUser, hasGroup := false, false
	for _, s := range lines {
		switch s.Key {
		case "User":
			user, hasUser = s.Value, s.Value != ""
		case "Group":
			group, hasGroup = s.Value, s.Value != ""
		case "UserNS", "UIDMap", "GIDMap", "SubUIDMap", "SubGIDMap", "RemapUid", "RemapGid", "RemapUsers", "RemapUidSize":
			problems = append(problems, fmt.Sprintf(
				"%s=%s: an app with a shared folder keeps Podman's own numbering of the users in its container, and this line changes it. %s Remove the line.",
				s.Key, s.Value, whyNumbers))
		case "PodmanArgs":
			if word := option(s.Value, "--user", "-u", "--userns", "--uidmap", "--gidmap", "--subuidname", "--subgidname"); word != "" {
				problems = append(problems, fmt.Sprintf(
					"PodmanArgs=%s: an app with a shared folder says its user with User= and Group=, and keeps Podman's own numbering of the users in its container (%s). %s",
					s.Value, word, whyNumbers))
			}
		}
	}
	if !hasUser && !hasGroup {
		return Identity{}, problems // root in its container
	}
	written := "User=" + user
	if hasGroup && strings.Contains(user, ":") {
		problems = append(problems, fmt.Sprintf("User=%s and Group=%s: the group is written twice. Keep one of the two.", user, group))
		return id, problems
	}
	if hasGroup {
		written += " with Group=" + group
	} else {
		var found bool
		if user, group, found = strings.Cut(user, ":"); !found {
			problems = append(problems, fmt.Sprintf(
				"User=%s: an app with a shared folder names its group too, in numbers: User=1000:1000, or User=1000 with Group=1000. Without one the image chooses the group. %s",
				user, whyNumbers))
			return id, problems
		}
	}
	if !hasUser {
		problems = append(problems, fmt.Sprintf(
			"Group=%s: an app with a shared folder names its user and its group, in numbers: User=1000:1000, or User=1000 with Group=1000. %s",
			group, whyNumbers))
		return id, problems
	}
	uid, okUser := containerID(user)
	gid, okGroup := containerID(group)
	if !okUser || !okGroup {
		problems = append(problems, fmt.Sprintf(
			"%s: an app with a shared folder names its user and its group by number, from 0 to %d: User=1000:1000. A name is only known inside the image. %s",
			written, lastContainerID, whyNumbers))
		return id, problems
	}
	return Identity{UID: uid, GID: gid}, problems
}

// containerID reads the number of a user or a group of a container.
func containerID(text string) (int, bool) {
	n, err := strconv.Atoi(text)
	if err != nil || n < 0 || n > lastContainerID || strconv.Itoa(n) != text {
		return 0, false
	}
	return n, true
}

// within reports whether path is below dir: not dir itself.
func within(path, dir string) bool {
	return strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}
