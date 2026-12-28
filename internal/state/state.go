// Package state reads the actual state of a machine. Everything hive learns
// about the machine goes through Reader, so tests use Fake and only Real
// touches the system.
//
// There is no way to write here, on purpose: a dry run cannot change the
// machine because nothing it holds can. Package execute is where the
// machine is changed.
package state

import (
	"cmp"
	"encoding/json"
	"fmt"
	"io/fs"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Reader is what hive may ask a machine.
type Reader interface {
	// Users and Groups list every account of the machine.
	Users() ([]User, error)
	Groups() ([]Group, error)

	// Stat describes what is at path, without following a link. Nothing
	// there is not an error: the Kind is Absent.
	Stat(path string) (Info, error)
	// ReadFile returns the content of a plain file.
	ReadFile(path string) ([]byte, error)
	// ReadDir returns the names in a folder, sorted. A folder that is
	// absent has no names and is not an error.
	ReadDir(path string) ([]string, error)

	// SystemUnit asks the machine's systemd about one unit.
	SystemUnit(name string) (Unit, error)
	// ZoneUnitsActive reports, for each of the units, whether it runs in
	// the user manager of the zone user uid: one question to the zone for
	// all of them.
	ZoneUnitsActive(uid int, units []string) (map[string]bool, error)

	// ZoneDNSScopes identifies the transient scopes running Podman's DNS
	// helper. An unknown scope is listed in the warning about user units.
	ZoneDNSScopes(uid int) map[string]bool

	// ZoneSecrets lists what the Podman secret store of the zone user uid
	// holds: names and labels, never a secret's content. A zone that does
	// not run cannot be asked: it has no secrets to list.
	ZoneSecrets(uid int) ([]Secret, error)

	// Mount describes what is mounted at exactly this path. Nothing mounted
	// there is not an error.
	Mount(path string) (Mount, error)

	// ViewMounts lists mounted Hive folder views, including those no
	// longer in the config. It never follows a path into the data.
	ViewMounts() (ViewMounts, error)

	// FirewallChain returns the chain of the loaded firewall table that
	// names the zones, as nft prints it. It is empty when the table is not
	// loaded.
	FirewallChain() (string, error)
}

// User is one line of the user list.
type User struct {
	Name     string
	UID, GID int
	Home     string
	Shell    string
}

// Group is one line of the group list.
type Group struct {
	Name string
	GID  int
}

// Kind is what a path holds.
type Kind int

const (
	Absent Kind = iota
	File
	Dir
	Link
	Other // a socket, a device, ...
)

// Info describes what is at a path.
type Info struct {
	Kind     Kind
	Mode     fs.FileMode // permission bits only
	UID, GID int
	Target   string // for a Link
	ModTime  time.Time
	// Dev and Ino name the file itself, whatever path leads to it: two
	// paths with the same pair are the same file or folder, as a folder
	// and a second mount of it are.
	Dev, Ino uint64
	// HiveCall marks a transient service file for a live Hive request.
	HiveCall bool
}

// Mount is what is mounted at a path, as the kernel lists it.
type Mount struct {
	Mounted bool
	// The options of the mount itself.
	ReadOnly, NoSuid, NoDev, NoExec bool
	// IDMapped says that the mount translates the owners of files.
	IDMapped bool
}

// ParseMount finds the mount at path in the kernel's list of mounts
// (/proc/self/mountinfo). When several are mounted over each other, the
// last one counts: it is the one a path leads to.
func ParseMount(mountinfo, path string) Mount {
	var m Mount
	for line := range strings.SplitSeq(mountinfo, "\n") {
		// ID, parent, device, root, mount point, options, ...
		f := strings.Fields(line)
		if len(f) < 6 || unescapeMount(f[4]) != path {
			continue
		}
		m = mountOptions(f[5])
	}
	return m
}

func mountOptions(options string) Mount {
	m := Mount{Mounted: true}
	for option := range strings.SplitSeq(options, ",") {
		switch option {
		case "ro":
			m.ReadOnly = true
		case "nosuid":
			m.NoSuid = true
		case "nodev":
			m.NoDev = true
		case "noexec":
			m.NoExec = true
		case "idmapped":
			m.IDMapped = true
		}
	}
	return m
}

// unescapeMount reads a path as the kernel writes it in its list of mounts:
// a space, a tab, a line break and a backslash are \040, \011, \012, \134.
func unescapeMount(s string) string {
	if !strings.Contains(s, "\\") {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Unit is the state of a systemd unit.
type Unit struct {
	Enabled bool
	Active  bool
}

// Secret is one entry of a zone's Podman secret store, without its content.
type Secret struct {
	Name string
	// Labels are what whoever stored the secret wrote next to it.
	Labels map[string]string
}

// ParseSecrets reads what "podman secret inspect" prints for a list of
// secrets, and returns them sorted by name.
func ParseSecrets(text string) ([]Secret, error) {
	var entries []struct {
		Spec struct {
			Name   string
			Labels map[string]string
		}
	}
	if err := json.Unmarshal([]byte(text), &entries); err != nil {
		return nil, fmt.Errorf("Podman's list of secrets cannot be read: %w", err)
	}
	var secrets []Secret
	for _, e := range entries {
		secrets = append(secrets, Secret{Name: e.Spec.Name, Labels: e.Spec.Labels})
	}
	// Stable, for a list that names a secret twice. Podman's own never does.
	slices.SortStableFunc(secrets, func(a, b Secret) int { return cmp.Compare(a.Name, b.Name) })
	return secrets, nil
}

// ParseUsers reads the output of "getent passwd". Lines it cannot read are
// skipped.
func ParseUsers(text string) []User {
	var users []User
	for line := range strings.SplitSeq(text, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 7 {
			continue
		}
		uid, err1 := strconv.Atoi(f[2])
		gid, err2 := strconv.Atoi(f[3])
		if err1 != nil || err2 != nil {
			continue
		}
		users = append(users, User{Name: f[0], UID: uid, GID: gid, Home: f[5], Shell: f[6]})
	}
	return users
}

// ParseGroups reads the output of "getent group".
func ParseGroups(text string) []Group {
	var groups []Group
	for line := range strings.SplitSeq(text, "\n") {
		f := strings.Split(line, ":")
		if len(f) < 3 {
			continue
		}
		gid, err := strconv.Atoi(f[2])
		if err != nil {
			continue
		}
		groups = append(groups, Group{Name: f[0], GID: gid})
	}
	return groups
}

// SubIDLines returns the lines of /etc/subuid or /etc/subgid that belong to
// user, as written.
func SubIDLines(content []byte, user string) []string {
	var lines []string
	for line := range strings.SplitSeq(string(content), "\n") {
		if strings.HasPrefix(line, user+":") {
			lines = append(lines, line)
		}
	}
	return lines
}

// HasLine reports whether content has a line that is exactly line.
func HasLine(content []byte, line string) bool {
	return slices.Contains(strings.Split(string(content), "\n"), line)
}
