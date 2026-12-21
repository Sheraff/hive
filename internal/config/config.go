// Package config reads a config folder and checks it. It reads files and
// nothing else: it does not look at the machine.
//
//	<config folder>/
//	  Caddyfile                 settings every site shares; pulls in each app's block
//	  zones/
//	    <zone>/                 one folder per zone
//	      zone.network          optional: the network that apps of this zone may join
//	      zone.conf             optional: the owner's settings for this zone (zoneconf.go)
//	      backup.conf           optional: retained volumes that no app mounts (backup.go)
//	      <app>/                one folder per app
//	        <app>.container     what Podman runs
//	        proxy.caddy         optional: the app's hostname block
//	        hive.conf           optional: shared folders, updates, rights and backup policy
//
// Whether a published port is inside the block of its zone depends on the
// zone's user ID, which only the machine knows: package plan checks that.
package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/zone"
)

// The line that the Caddyfile must have: without it no app's block is read.
const ImportLine = "import sites/*.caddy"

const (
	caddyfileName = "Caddyfile"
	zonesDir      = "zones"
	proxyName     = "proxy.caddy"
)

// Config is a config folder that passed every check.
type Config struct {
	Caddyfile []byte
	Zones     []Zone // sorted by name
	// Warnings are what the owner should know about the folder and that
	// changes nothing: "hive apply" and its dry run print them each time.
	Warnings []string
}

// Zone is one folder under zones/.
type Zone struct {
	Name    string
	Apps    []App  // sorted by name
	Network []byte // zone.network, byte for byte; nil when the zone has none
	// Retained is the [retained] section of backup.conf: named volumes that
	// the zone keeps without an app, by name. Nil without the section.
	Retained map[string]string
	// Memory overrides the host default. Empty means inherit.
	Memory     string
	backupConf []byte // backup.conf, byte for byte; nil when absent
	zoneConf   []byte // zone.conf, byte for byte; nil when absent
}

// App is one folder under zones/<zone>/.
type App struct {
	Policy         recovery.Policy // Hive retains and selects the last verified boot image.
	Name           string
	Zone           string
	Container      []byte   // the .container file, byte for byte
	hiveConf       []byte   // original hive.conf for draft edits, nil if absent
	Proxy          []byte   // proxy.caddy, byte for byte; nil when the app has none
	Image          string   // its Image= line, as written; "" when the file has none
	Ports          []Port   // its PublishPort= lines
	Secrets        []string // the files its Secret= lines name
	Volumes        []Volume // its Volume= lines, then its Mount= lines
	Start          Start    // when its unit counts as started
	Network        string   // "", "none" or NetworkFile
	NetworkAliases []string // additional names on this zone's network
	// Folders are the lines under [folders] of its hive.conf: the folders
	// of the machine's owner that it shares. As is the user its process
	// runs as in its container, which only an app with folders must say in
	// numbers.
	Folders []Folder
	As      Identity
	// May is what its hive.conf lets it ask of hive's service (the line
	// "may" under [rights]). Socket says that its .container file gives
	// its container the way to the service's socket (socket.go).
	May    []rights.Action
	Socket bool
	// Backup is the [backup] section of its hive.conf: a class for each
	// named volume, folder:NAME or bind:/target. Nil without the section:
	// its named volumes are then cold, and any other mount unclassified.
	Backup map[string]string
}

// ContainerPath is where the app's .container file is in the config folder.
func (a App) ContainerPath() string {
	return fmt.Sprintf("%s/%s/%s/%s.container", zonesDir, a.Zone, a.Name, a.Name)
}

// ProxyPath is where the app's block for the proxy is in the config folder.
func (a App) ProxyPath() string {
	return fmt.Sprintf("%s/%s/%s/%s", zonesDir, a.Zone, a.Name, proxyName)
}

// ZoneNames lists the zones in the order they are applied.
func (c *Config) ZoneNames() []string {
	names := make([]string, len(c.Zones))
	for i, z := range c.Zones {
		names[i] = z.Name
	}
	return names
}

// Wants lists the zones with the ports they publish: what a zone's user ID
// is worked out from (zone.AssignIDs).
func (c *Config) Wants() []zone.Want {
	out := make([]zone.Want, len(c.Zones))
	for i, z := range c.Zones {
		out[i].Name = z.Name
		for _, a := range z.Apps {
			for _, p := range a.Ports {
				out[i].Ports = append(out[i].Ports, zone.Published{Port: p.Host, Where: a.ContainerPath() + ": PublishPort=" + p.Value})
			}
		}
	}
	return out
}

// loader collects what is wrong in a folder, so that one run names every
// problem and not only the first.
type loader struct {
	fsys     fs.FS
	problems []string
	warnings []string
}

func (l *loader) problem(where, format string, args ...any) {
	l.problems = append(l.problems, where+": "+fmt.Sprintf(format, args...))
}

// Load reads the config folder fsys. It returns the config, or what is wrong
// with the folder, one sentence per problem. With problems there is no config.
func Load(fsys fs.FS) (*Config, []string) {
	l := &loader{fsys: fsys}
	cfg := &Config{}
	cfg.Caddyfile = l.caddyfile()
	cfg.Zones = l.zones()
	l.uniqueApps(cfg.Zones)
	l.uniquePorts(cfg.Zones)
	if len(l.problems) > 0 {
		return nil, l.problems
	}
	cfg.Warnings = l.warnings
	return cfg, nil
}

func (l *loader) caddyfile() []byte {
	data, ok := l.readPlain(caddyfileName)
	if !ok {
		return nil
	}
	for line := range strings.Lines(string(data)) {
		if strings.TrimSpace(line) == ImportLine {
			return data
		}
	}
	l.problem(caddyfileName, "the line %q is missing. Without it Caddy reads no app's proxy.caddy. Add it on a line of its own, outside every block.", ImportLine)
	return nil
}

func (l *loader) zones() []Zone {
	entries, err := fs.ReadDir(l.fsys, zonesDir)
	if errors.Is(err, fs.ErrNotExist) {
		l.problem(zonesDir, "this folder is missing. A config folder has a folder zones/ with one folder per zone. Is this the config folder?")
		return nil
	}
	if err != nil {
		l.problem(zonesDir, "cannot be read: %v", err)
		return nil
	}
	var zones []Zone
	for _, entry := range visible(entries) {
		path := zonesDir + "/" + entry.Name()
		switch {
		case !entry.IsDir():
			l.problem(path, "only folders belong in zones/, one per zone. Move or delete it.")
		case !zone.ValidName(entry.Name()):
			l.problem(path, "a zone name is made of %s. Rename the folder.", zone.NameRule)
		default:
			zones = append(zones, l.zone(entry.Name()))
		}
	}
	return zones
}

func (l *loader) zone(name string) Zone {
	z := Zone{Name: name}
	before := len(l.problems)
	dir := zonesDir + "/" + name
	entries, err := fs.ReadDir(l.fsys, dir)
	if err != nil {
		l.problem(dir, "cannot be read: %v", err)
		return z
	}
	for _, entry := range visible(entries) {
		path := dir + "/" + entry.Name()
		switch {
		case entry.Name() == NetworkFile:
			if data, ok := l.readPlain(path); ok {
				z.Network = data
				l.networkFile(path, data)
			}
		case entry.Name() == backupConfName:
			l.backupConf(&z, path)
		case entry.Name() == backupScriptName || entry.Name() == verifyScriptName:
			l.problem(path, noScripts)
		case entry.Name() == zoneConfName:
			l.zoneConf(&z, path)
		case strings.HasSuffix(entry.Name(), ".container") && !entry.IsDir():
			app := strings.TrimSuffix(entry.Name(), ".container")
			l.problem(path, "an app has a folder of its own. Move this file to %s/%s/%s.", dir, app, entry.Name())
		case !entry.IsDir():
			l.problem(path, "only folders belong in a zone's folder, one per app, apart from zone.network, zone.conf and %s. Move or delete it.", backupConfName)
		case !zone.ValidName(entry.Name()):
			l.problem(path, "an app name is made of %s. Rename the folder.", zone.NameRule)
		default:
			if app, ok := l.app(name, entry.Name()); ok {
				z.Apps = append(z.Apps, app)
			}
		}
	}
	members := l.networks(&z, dir)
	if z.Network != nil && members == 0 && len(l.problems) == before {
		l.problem(dir+"/"+NetworkFile, "no app joins this network. Write Network=zone.network under [Container] in a member's .container file, or remove %s.", NetworkFile)
	}
	l.releaseZone(z)
	l.problems = append(l.problems, sameRights(z)...)
	l.warnings = append(l.warnings, rightsNotes(z)...)
	return z
}

func (l *loader) app(zoneName, name string) (App, bool) {
	a := App{Name: name, Zone: zoneName}
	dir := zonesDir + "/" + zoneName + "/" + name
	containerName := name + ".container"
	entries, err := fs.ReadDir(l.fsys, dir)
	if err != nil {
		l.problem(dir, "cannot be read: %v", err)
		return a, false
	}
	before := len(l.problems)
	var lines []setting // of the .container file, for the checks below
	hasContainer, readContainer, badConf := false, false, false
	for _, entry := range visible(entries) {
		path := dir + "/" + entry.Name()
		switch entry.Name() {
		case containerName:
			hasContainer = true
			if data, ok := l.readPlain(path); ok {
				a.Container = data
				lines = settings(data)
				l.container(&a, path, lines)
				readContainer = true
			}
		case proxyName:
			if data, ok := l.readPlain(path); ok {
				// Not nil, so that an empty file still counts as a block.
				a.Proxy = append([]byte{}, data...)
			}
		case hiveConfName:
			data, ok := l.readPlain(path)
			a.hiveConf = append([]byte{}, data...)
			conf, problems := parseHiveConf(data)
			for _, p := range problems {
				l.problems = append(l.problems, path+", "+p)
			}
			a.Folders, a.May, a.Policy, a.Backup = conf.Folders, conf.May, conf.Policy, conf.Backup
			badConf = !ok || len(problems) > 0
		case backupScriptName, verifyScriptName:
			l.problem(path, noScripts)
		default:
			l.problem(path, "hive does not read this file, so nothing would be installed for it. An app's folder holds %s, for a site %s, and for what the app asks of hive (shared folders, rights, backup policy) %s. Move or delete it.", containerName, proxyName, hiveConfName)
		}
	}
	// A hive.conf with a problem says nothing sure about which folders and
	// rights the app has: its .container file is checked against it once
	// it is right.
	if readContainer && !badConf {
		l.folders(&a, dir, lines)
		l.socket(&a, dir, lines)
	}
	if !hasContainer {
		l.problem(dir, "the file %s is missing. An app's folder holds the .container file that Podman runs, named after the folder.", containerName)
	}
	return a, len(l.problems) == before
}

// container checks the app's .container file by itself and fills in what it
// says. lines are the file's settings.
func (l *loader) container(a *App, path string, lines []setting) {
	ports, secrets, volumes, problems := checkContainer(a.Name, lines)
	for _, p := range problems {
		l.problems = append(l.problems, path+": "+p)
	}
	a.Image = image(lines)
	a.Ports = ports
	a.Secrets = secrets
	a.Volumes = volumes
	if hint := healthPortHint(lines, ports); hint != "" {
		l.warnings = append(l.warnings, path+": "+hint)
	}
	for _, p := range ports {
		if p.Open() {
			l.warnings = append(l.warnings, path+": "+openNote(a.Name, p))
		}
	}
	start, warnings, problems := checkStart(a.Name, lines)
	for _, p := range problems {
		l.problems = append(l.problems, path+": "+p)
	}
	for _, w := range warnings {
		l.warnings = append(l.warnings, path+": "+w)
	}
	a.Start = start
}

// folders checks the app's .container file against the [folders] of its
// hive.conf, in both directions.
func (l *loader) folders(a *App, dir string, lines []setting) {
	as, warnings, problems := checkFolders(a.Name, lines, a.Folders, a.Volumes)
	for _, p := range problems {
		l.problems = append(l.problems, dir+"/"+a.Name+".container: "+p)
	}
	for _, w := range warnings {
		l.warnings = append(l.warnings, dir+"/"+w)
	}
	a.As = as
}

// socket checks what the app's .container file mounts of the folder of
// hive's socket against the [rights] of its hive.conf.
func (l *loader) socket(a *App, dir string, lines []setting) {
	socket, problems := checkSocket(lines, a.Volumes, len(a.May) > 0)
	for _, p := range problems {
		l.problems = append(l.problems, dir+"/"+a.Name+".container: "+p)
	}
	a.Socket = socket
}

// openNote is what the owner is told about a port that is open to the
// network, at every "hive apply" and every dry run for as long as the line
// is in the config: nothing else lists such ports, so the file's own line
// must not go unseen.
func openNote(app string, p Port) string {
	return fmt.Sprintf("PublishPort=%s: %s opens port %d of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on %s alone, and leads to port %d in its container.",
		p.Value, app, p.Host, LocalAddress, p.Container)
}

// uniqueApps refuses an app name used twice. The name is the app's unit in
// its zone, its secrets folder and its file for the proxy: on the whole
// machine it means one app.
func (l *loader) uniqueApps(zones []Zone) {
	first := map[string]string{}
	for _, z := range zones {
		for _, a := range z.Apps {
			dir := zonesDir + "/" + z.Name + "/" + a.Name
			if other, taken := first[a.Name]; taken {
				l.problem(dir, "the app name %s is already used by %s. App names are unique on the machine. Rename one of the two.", a.Name, other)
				continue
			}
			first[a.Name] = dir
		}
	}
}

// uniquePorts refuses a port published twice, whatever the zone or the
// protocol.
func (l *loader) uniquePorts(zones []Zone) {
	first := map[int]string{}
	for _, z := range zones {
		for _, a := range z.Apps {
			for _, p := range a.Ports {
				if other, taken := first[p.Host]; taken {
					l.problem(a.ContainerPath(), "PublishPort=%s: port %d is already published by %s. For a new app, run hive ports on the unchanged target to find the next free port in its zone. Update its PublishPort and any corresponding reverse_proxy together.", p.Value, p.Host, other)
					continue
				}
				first[p.Host] = a.ContainerPath()
			}
		}
	}
	// The old port may now belong to a later app in the list.
	for _, z := range zones {
		for _, a := range z.Apps {
			if hint := a.proxyPortHint(first); hint != "" {
				l.warnings = append(l.warnings, hint)
			}
		}
	}
}

// plain checks the file type before opening it. A link could make the
// service install a file from outside the config folder.
func (l *loader) plain(path string) fs.FileInfo {
	info, err := fs.Lstat(l.fsys, path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		l.problem(path, "this file is missing.")
		return nil
	case err != nil:
		l.problem(path, "cannot be read: %v", err)
		return nil
	case !info.Mode().IsRegular():
		l.problem(path, "this must be a plain file, not a folder or a link.")
		return nil
	}
	return info
}

func (l *loader) readPlain(path string) ([]byte, bool) {
	if l.plain(path) == nil {
		return nil, false
	}
	data, err := fs.ReadFile(l.fsys, path)
	if err != nil {
		l.problem(path, "cannot be read: %v", err)
		return nil, false
	}
	return data, true
}

const maxZoneFile = 1 << 20

// readZoneFile bounds zone.conf and backup.conf. These files control the
// zone's resources and retained volumes, so refuse world-writable files.
func (l *loader) readZoneFile(path string) ([]byte, bool) {
	info := l.plain(path)
	switch {
	case info == nil:
		return nil, false
	case info.Mode().Perm()&0o002 != 0:
		l.problem(path, "every user of the machine may write to this file. Run chmod o-w on it.")
		return nil, false
	case info.Size() > maxZoneFile:
		l.problem(path, "this file is larger than %d bytes. Keep it short: hive reads it whole.", maxZoneFile)
		return nil, false
	}
	f, err := l.fsys.Open(path)
	if err != nil {
		l.problem(path, "cannot be read: %v", err)
		return nil, false
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxZoneFile+1))
	switch {
	case err != nil:
		l.problem(path, "cannot be read: %v", err)
		return nil, false
	case len(data) > maxZoneFile:
		l.problem(path, "this file is larger than %d bytes. Keep it short: hive reads it whole.", maxZoneFile)
		return nil, false
	case len(data) == 0:
		// BackupDigest distinguishes a present but empty file from an absent one.
		return []byte{}, true
	}
	return data, true
}

// visible drops the entries whose name starts with a dot (.git, .gitkeep,
// .DS_Store). The rest stays in the order of the listing, which is by name.
func visible(entries []fs.DirEntry) []fs.DirEntry {
	return slices.DeleteFunc(entries, func(entry fs.DirEntry) bool { return strings.HasPrefix(entry.Name(), ".") })
}
