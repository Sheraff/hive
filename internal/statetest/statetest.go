// Package statetest is for tests only. It builds fake machines and carries
// out a list of changes on them, as the executor will on a real one.
//
// Carrying changes out on a fake is what lets a test say "after these
// changes, nothing is left to change": every change must be recognised as
// done by the comparison that asked for it.
package statetest

import (
	"fmt"
	"path"
	"strings"

	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/secret"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/zone"
)

// Login is the login file that the owner of a fake machine made for every
// zone, and SecretContent what every secret file holds.
const (
	Login         = `{"auths":{"registry.example":{"auth":"aGl2ZTp0b2tlbg=="}}}`
	SecretContent = "the-content-of-a-secret-file"
)

// LoginAuth is the part of Login that is the secret.
const LoginAuth = "aGl2ZTp0b2tlbg=="

// Shown returns the content of a secret that a text holds, or "": what the
// files of a fake machine's owner hold must never be in anything hive
// prints, logs or answers. The tests of the command and of the service look
// at every output with it.
func Shown(text string) string {
	for _, content := range []string{SecretContent, LoginAuth} {
		if strings.Contains(text, content) {
			return content
		}
	}
	return ""
}

// Debian returns a machine as it is before hive ever ran: a root user, an
// owner, Caddy running, and nothing of hive's.
func Debian() *state.Fake {
	f := state.NewFake()
	f.UserList = []state.User{
		{Name: "root", UID: 0, GID: 0, Home: "/root", Shell: "/bin/bash"},
		{Name: "sam", UID: 1000, GID: 1000, Home: "/home/sam", Shell: "/bin/bash"},
	}
	f.GroupList = []state.Group{{Name: "root", GID: 0}, {Name: "sam", GID: 1000}}
	f.PutFile(plan.SubUIDFile, 0o644, 0, 0, []byte("sam:100000:65536\n"))
	f.PutFile(plan.SubGIDFile, 0o644, 0, 0, []byte("sam:100000:65536\n"))
	f.Units[plan.ProxyUnit] = state.Unit{Enabled: true, Active: true}
	return f
}

// PlaceSecrets puts, as the owner would by hand, every secret file that the
// plan names and a login file for every zone.
func PlaceSecrets(f *state.Fake, d *plan.Desired) {
	f.PutDir(plan.SecretsDir, 0o700, 0, 0)
	f.PutDir(plan.RegistryDir, 0o700, 0, 0)
	for _, z := range d.Zones {
		f.PutFile(z.RegistryFile, 0o600, 0, 0, []byte(Login))
		for _, a := range z.Apps {
			for _, s := range a.Secrets {
				f.PutDir(plan.SecretsDir+"/"+s.App, 0o700, 0, 0)
				f.PutFile(s.Path, 0o600, 0, 0, []byte(SecretContent))
			}
		}
	}
}

// Converged returns a machine on which everything of the plan is in place:
// Debian, the owner's secrets, and every change carried out.
func Converged(d *plan.Desired) (*state.Fake, error) {
	f := Debian()
	return f, Converge(f, d)
}

// Converge carries out on f every change that the desired state asks of
// it. A test that needs more on the machine than Debian has (a user and
// their folder) puts it there first.
func Converge(f *state.Fake, d *plan.Desired) error {
	PlaceSecrets(f, d)
	result, err := diff.Compare(d, f)
	if err != nil {
		return err
	}
	if len(result.Refusals) > 0 {
		return fmt.Errorf("refused: %v", result.Refusals)
	}
	for _, change := range result.Changes {
		Apply(f, d, change)
	}
	return nil
}

// PutFolder puts a folder of a user on a fake machine, as one of the disk
// is: with the folders that lead to it, and with a place on the disk (its
// device and inode) that no other folder has.
func PutFolder(f *state.Fake, path string, uid, gid int) {
	for i := 1; i < len(path); i++ {
		if path[i] == '/' {
			if _, there := f.Nodes[path[:i]]; !there {
				f.PutDir(path[:i], 0o755, 0, 0)
			}
		}
	}
	f.PutDir(path, 0o700, uid, gid)
	f.Nodes[path].Info.Dev, f.Nodes[path].Info.Ino = 2049, uint64(len(f.Nodes)+1000)
}

// Apply carries out one change on a fake machine.
func Apply(f *state.Fake, d *plan.Desired, c diff.Change) {
	switch c.Kind {
	case diff.InstallFile:
		f.PutFile(c.File.Path, c.File.Mode, c.File.UID, c.File.GID, c.File.Content)
	case diff.CreateDir, diff.SetOwnerMode:
		f.PutDir(c.Dir.Path, c.Dir.Mode, c.Dir.UID, c.Dir.GID)
	case diff.MakeLink:
		f.PutLink(c.Link.Path, c.Link.Target)
	case diff.Remove:
		f.Remove(c.Path)
	case diff.CreateUser:
		z := c.Zone
		f.UserList = append(f.UserList, state.User{Name: z.User, UID: z.UID, GID: z.UID, Home: z.Home.Path, Shell: plan.Shell})
		f.GroupList = append(f.GroupList, state.Group{Name: z.User, GID: z.UID})
	case diff.AddSubIDs:
		line := fmt.Sprintf("%s:%d:%d\n", c.Zone.User, c.Zone.SubIDFirst, zone.SubIDCount)
		appendLine(f, plan.SubUIDFile, line)
		appendLine(f, plan.SubGIDFile, line)
	case diff.DenyCron:
		appendLine(f, plan.CronDeny, c.Zone.User+"\n")
	case diff.EnableLinger:
		f.PutFile(c.Zone.Linger, 0o644, 0, 0, nil)
	case diff.EnableUnit:
		unit := f.Units[c.Unit]
		unit.Enabled = true
		f.Units[c.Unit] = unit
	case diff.StartUnit, diff.RestartUnit:
		start(f, d, c)
	case diff.ReloadUnit:
		if c.Unit == plan.ProxyUnit {
			f.Remove(plan.CaddyPending)
		}
		if c.Unit == plan.FirewallUnit {
			f.Chain = Chain(firewallIDs(d))
		}
	case diff.RegistryLogin:
		login, _ := f.ReadFile(c.Zone.RegistryFile)
		f.PutFile(c.Zone.RegistryFor, 0o600, c.Zone.UID, c.Zone.UID, login)
	case diff.StoreSecret:
		// As the executor does: the label is made from the file as it is
		// now, and the content goes nowhere a reader can see.
		content, _ := f.ReadFile(c.Secret.Path)
		if f.Stores[c.Zone.UID] == nil {
			f.Stores[c.Zone.UID] = map[string]map[string]string{}
		}
		f.Stores[c.Zone.UID][c.Secret.Name] = map[string]string{secret.LabelKey: secret.Label([]byte("salt"), content)}
	case diff.RemoveSecret:
		delete(f.Stores[c.Zone.UID], c.Secret.Name)
	case diff.ZoneStart, diff.ZoneRestart:
		f.ZoneUnits[state.ZoneUnitKey(c.Zone.UID, c.Unit)] = true
	case diff.RemoveNetwork:
		delete(f.ZoneUnits, state.ZoneUnitKey(c.Zone.UID, plan.NetworkUnit))
	case diff.ZoneStop:
		delete(f.ZoneUnits, state.ZoneUnitKey(c.Zone.UID, c.Unit))
	case diff.MountFolder:
		// The view shows the folder itself, with the owner's files as the
		// app's, and its unit is enabled and active.
		folder := c.Folder
		info, _ := f.Stat(folder.Path)
		f.PutDir(folder.View, info.Mode, folder.AsUID, folder.GroupInView(info.GID))
		f.Nodes[folder.View].Info.Dev, f.Nodes[folder.View].Info.Ino = info.Dev, info.Ino
		f.Mounts[folder.View] = state.Mount{Mounted: true, ReadOnly: folder.ReadOnly, NoSuid: true, NoDev: true, NoExec: true, IDMapped: true}
		f.Units[folder.UnitName] = state.Unit{Enabled: true, Active: true}
	case diff.UnmountFolder:
		// What is left is the folder that the view was mounted on.
		delete(f.Mounts, c.Path)
		f.PutDir(c.Path, 0, 0, 0)
		f.Units[c.Unit] = state.Unit{Enabled: f.Units[c.Unit].Enabled}
	case diff.RemoveFolder:
		delete(f.Mounts, c.Path)
		delete(f.Units, c.Unit)
		f.Remove(c.Path)
		f.Remove(plan.SystemUnitsDir + "/" + c.Unit)
		// The folder of the app's views goes with its last view.
		dir := path.Dir(c.Path)
		if names, _ := f.ReadDir(dir); len(names) == 0 {
			f.Remove(dir)
		}
	case diff.ReloadSystemd, diff.ZoneReload:
		// Nothing a reader can see.
	default:
		panic("statetest: no way to carry out " + string(c.Kind))
	}
}

func start(f *state.Fake, d *plan.Desired, c diff.Change) {
	unit := f.Units[c.Unit]
	unit.Active = true
	f.Units[c.Unit] = unit
	if c.Unit == plan.FirewallUnit {
		f.Chain = Chain(firewallIDs(d))
	}
	if c.Zone == nil {
		return
	}
	// A user manager starts the units whose files are installed.
	for _, a := range c.Zone.Apps {
		if info, _ := f.Stat(a.Container.Path); info.Kind == state.File {
			f.ZoneUnits[state.ZoneUnitKey(c.Zone.UID, a.Unit)] = true
		}
	}
}

// firewallIDs is how the table that gets loaded names the zones.
func firewallIDs(d *plan.Desired) string {
	if d == nil {
		return zone.FirewallIDs()
	}
	return d.Firewall.IDs
}

func appendLine(f *state.Fake, path, line string) {
	var content []byte
	if node, ok := f.Nodes[path]; ok {
		content = node.Content
	}
	f.PutFile(path, 0o644, 0, 0, append(append([]byte{}, content...), line...))
}

// Chain is what nft prints for the chain that names the zones, once the
// table is loaded.
func Chain(ids string) string {
	return "table inet hive_zones {\n\tchain output {\n\t\ttype filter hook output priority filter; policy accept;\n\t\tmeta skuid { " + ids + " } ct state new jump zones\n\t}\n}\n"
}
