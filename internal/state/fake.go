package state

import (
	"cmp"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"time"
)

// Fake is a machine held in memory, for tests. Its fields are set directly;
// the Put methods are shortcuts.
type Fake struct {
	UserList  []User
	GroupList []Group
	// Nodes is everything on disk, by path. A folder exists only if it has
	// a node of its own.
	Nodes map[string]*Node
	// Units are the machine's systemd units, by name.
	Units map[string]Unit
	// ZoneUnits holds "<uid>/<unit>" for every unit that runs in a zone.
	ZoneUnits map[string]bool
	DNSScopes map[int]map[string]bool
	// Stores are the zones' Podman secret stores: by user ID, then by the
	// secret's name, the labels of the secret.
	Stores map[int]map[string]map[string]string
	// Mounts is what is mounted, by mount point.
	Mounts map[string]Mount
	// Chain is what FirewallChain returns.
	Chain string
	// Denied makes every read of a path below one of these folders fail,
	// like a root-only folder read by another user.
	Denied []string
}

// Node is one file, folder or link of a Fake.
type Node struct {
	Info    Info
	Content []byte
}

// NewFake returns an empty machine.
func NewFake() *Fake {
	return &Fake{Nodes: map[string]*Node{}, Units: map[string]Unit{}, ZoneUnits: map[string]bool{}, Stores: map[int]map[string]map[string]string{}, Mounts: map[string]Mount{}}
}

// PutFile places a plain file.
func (f *Fake) PutFile(path string, mode fs.FileMode, uid, gid int, content []byte) {
	f.Nodes[path] = &Node{Info: Info{Kind: File, Mode: mode, UID: uid, GID: gid}, Content: content}
}

// PutDir places a folder.
func (f *Fake) PutDir(path string, mode fs.FileMode, uid, gid int) {
	f.Nodes[path] = &Node{Info: Info{Kind: Dir, Mode: mode, UID: uid, GID: gid}}
}

// PutLink places a symbolic link.
func (f *Fake) PutLink(path, target string) {
	f.Nodes[path] = &Node{Info: Info{Kind: Link, Mode: 0o777, Target: target}}
}

// Touch sets the time a path was last changed.
func (f *Fake) Touch(path string, when time.Time) {
	f.Nodes[path].Info.ModTime = when
}

// Remove deletes a path and everything below it.
func (f *Fake) Remove(path string) {
	for p := range f.Nodes {
		if p == path || strings.HasPrefix(p, path+"/") {
			delete(f.Nodes, p)
		}
	}
}

// ZoneUnitKey is the key of a unit in ZoneUnits.
func ZoneUnitKey(uid int, unit string) string {
	return fmt.Sprintf("%d/%s", uid, unit)
}

func (f *Fake) denied(path string) error {
	for _, dir := range f.Denied {
		if path == dir || strings.HasPrefix(path, dir+"/") {
			return &fs.PathError{Op: "open", Path: path, Err: fs.ErrPermission}
		}
	}
	return nil
}

func (f *Fake) Users() ([]User, error)   { return f.UserList, nil }
func (f *Fake) Groups() ([]Group, error) { return f.GroupList, nil }

func (f *Fake) Stat(path string) (Info, error) {
	if err := f.denied(path); err != nil {
		return Info{}, err
	}
	if node, ok := f.Nodes[path]; ok {
		info := node.Info
		if info.Kind == File {
			info.Size = int64(len(node.Content))
		}
		return info, nil
	}
	return Info{Kind: Absent}, nil
}

func (f *Fake) ReadFile(path string) ([]byte, error) {
	if err := f.denied(path); err != nil {
		return nil, err
	}
	node, ok := f.Nodes[path]
	if !ok || node.Info.Kind != File {
		return nil, &fs.PathError{Op: "open", Path: path, Err: fs.ErrNotExist}
	}
	return node.Content, nil
}

func (f *Fake) ReadDir(path string) ([]string, error) {
	if err := f.denied(path); err != nil {
		return nil, err
	}
	var names []string
	for p := range f.Nodes {
		rest, below := strings.CutPrefix(p, path+"/")
		if below && !strings.Contains(rest, "/") {
			names = append(names, rest)
		}
	}
	slices.Sort(names)
	return names, nil
}

func (f *Fake) SystemUnit(name string) (Unit, error) {
	return f.Units[name], nil
}

func (f *Fake) ZoneUnitsActive(uid int, units []string) (map[string]bool, error) {
	active := map[string]bool{}
	for _, unit := range units {
		active[unit] = f.ZoneUnits[ZoneUnitKey(uid, unit)]
	}
	return active, nil
}

func (f *Fake) ZoneDNSScopes(uid int) map[string]bool {
	return f.DNSScopes[uid]
}

func (f *Fake) ZoneSecrets(uid int) ([]Secret, error) {
	var secrets []Secret
	for name, labels := range f.Stores[uid] {
		secrets = append(secrets, Secret{Name: name, Labels: labels})
	}
	slices.SortFunc(secrets, func(a, b Secret) int { return cmp.Compare(a.Name, b.Name) })
	return secrets, nil
}

func (f *Fake) Mount(path string) (Mount, error) {
	if err := f.denied(path); err != nil {
		return Mount{}, err
	}
	return f.Mounts[path], nil
}

func (f *Fake) FirewallChain() (string, error) {
	return f.Chain, nil
}
