package config

import (
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/rights"
)

// An app can be given a right on hive itself: its hive.conf says, under
// [rights], what it may ask of hive's service ("may = update"). Such an app
// asks as the hive command does, over the service's socket, and its
// .container file must give its container the way there, with a line that
// the owner writes and can see:
//
//	Volume=/run/hive:/run/hive:ro
//
// The line mounts the folder of the socket, not the socket: the file is
// made again when its unit of systemd is restarted, and a container that
// had the file itself would keep the old one, where nobody answers.
//
// hive knows a caller by its user ID alone, so by its zone: every container
// of a zone is the same caller, and a right that is written for one app is
// its zone's. So the apps of a zone have the same rights, all of them or
// none (sameRights), and the line is refused in an app whose hive.conf has
// no "may" line.

const (
	// SocketDir is the folder of the socket of hive's service, which
	// systemd makes and keeps (hive.socket). It holds the socket and
	// nothing else.
	SocketDir = "/run/hive"

	// SocketLine is the line that gives a container the way to the socket,
	// as the messages show it.
	SocketLine = "Volume=" + SocketDir + ":" + SocketDir + ":ro"
)

// checkSocket checks what an app's .container file mounts of the folder of
// hive's socket. asks says that the app's hive.conf has a "may" line. It
// reports whether the file gives its container the way to the socket.
//
// A file of an app that asks nothing of hive is checked too: it may not
// mount the folder at all. The way to the socket is one line, written one
// way, so that hive reads which containers have it: the zone of such an app
// is given the folder (plan, the settings of its user manager), and no
// other zone has it to mount.
func checkSocket(content []byte, volumes []Volume, asks bool) (socket bool, problems []string) {
	for _, v := range volumes {
		if v.Kind == VolumeMount || v.Kind == VolumeOther {
			if strings.Contains(v.Line, SocketDir) {
				problems = append(problems, fmt.Sprintf(
					"%s: the way to hive's socket is a line that hive can read: %s", v.Line, SocketLine))
			}
			continue
		}
		if v.Kind != VolumeBind {
			continue
		}
		source := path.Clean(v.Source)
		switch {
		case within(source, SocketDir):
			problems = append(problems, fmt.Sprintf(
				"%s: a container is given the folder of hive's socket, never the socket itself: the file is made again when its unit is restarted, and the container would keep the old one, where nobody answers. Write: %s",
				v.Line, SocketLine))
		case source != SocketDir:
		case v.Source != SocketDir:
			problems = append(problems, fmt.Sprintf(
				"%s: write the folder of hive's socket as it is: %s", v.Line, SocketLine))
		case v.Options != "" && v.Options != "ro":
			problems = append(problems, fmt.Sprintf(
				"%s: after the path in the container, the line of hive's socket has \":ro\" or nothing. %q is refused: the options of Podman that relabel files or change their owner (z, Z, U) would act on hive's own folder.",
				v.Line, v.Options))
		case !asks:
			problems = append(problems, fmt.Sprintf(
				"%s: this is the folder of the socket of hive's service, and the app is given no right on hive: its %s has no line \"%s\" under [%s]. Only an app with that line is given the way to the socket. Add it (\"%s = %s\"), or remove this line.",
				v.Line, hiveConfName, mayKey, sectionRights, mayKey, rights.Update))
		default:
			socket = true
		}
	}
	for _, s := range settings(content) {
		if s.Key == "PodmanArgs" && strings.Contains(s.Value, SocketDir) {
			problems = append(problems, fmt.Sprintf(
				"PodmanArgs=%s: the way to hive's socket is a Volume= line, not through PodmanArgs=: hive would not see it. Write: %s", s.Value, SocketLine))
		}
	}
	return socket, problems
}

// sameRights refuses a zone in which one app has a right on hive and
// another does not have it. hive's service knows a caller by the user ID of
// its zone, and every container of a zone has that ID: a right that one app
// is given is used by every app of its zone, whatever their files say. So a
// zone's apps are given the same rights, and an app that must not have one
// is in another zone.
func sameRights(z Zone) (problems []string) {
	// Every right of the zone, with the first app that has it.
	var all []rights.Action
	from := map[rights.Action]string{}
	for _, a := range z.Apps {
		for _, action := range a.May {
			if _, known := from[action]; !known {
				from[action] = a.Name
				all = append(all, action)
			}
		}
	}
	for _, a := range z.Apps {
		for _, action := range all {
			if slices.Contains(a.May, action) {
				continue
			}
			problems = append(problems, fmt.Sprintf(
				"%s: %s is in the zone %s, where %s has the right \"%s\" on hive, and does not have it. A right is its zone's, because hive knows a caller by its zone's user ID alone: give %s the right too (\"%s = %s\" under [%s]), or move it to another zone.",
				a.HiveConfPath(), a.Name, z.Name, from[action], action, a.Name, mayKey, action, sectionRights))
		}
	}
	return problems
}

// doesFor says in words what an action lets an app do, for a note.
func doesFor(a rights.Action) string {
	if a == rights.Update {
		return "check any automatic app on this machine, one app per request"
	}
	return string(a)
}

// rightsNotes is what the owner is told about the rights of one zone, at
// every "hive apply" and every dry run for as long as the lines are in the
// config: like a port that is open to the network, a right on hive must not
// go unseen.
//
// A right is said as the zone's, because that is what the service can
// tell: the user ID of a caller names its zone, and no more.
func rightsNotes(z Zone) []string {
	var may []rights.Action
	for _, a := range z.Apps {
		for _, action := range a.May {
			if !slices.Contains(may, action) {
				may = append(may, action)
			}
		}
	}
	var does []string
	for _, action := range may {
		does = append(does, doesFor(action))
	}
	var notes []string
	for _, a := range z.Apps {
		switch {
		case a.Socket:
			notes = append(notes, fmt.Sprintf("%s: %s reaches hive's socket, and its zone, %s, may ask hive to %s.",
				a.HiveConfPath(), a.Name, z.Name, strings.Join(does, ", to ")))
		case len(a.May) > 0:
			notes = append(notes, fmt.Sprintf(
				"%s: %s is given a right on hive, and its .container file has no line for hive's socket, so its container cannot ask. To use the right: %s",
				a.HiveConfPath(), a.Name, SocketLine))
		}
	}
	return notes
}
