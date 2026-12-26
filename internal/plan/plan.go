// Package plan works out the desired state of the machine from a config:
// every zone with its user, IDs and ports, every file to install with its
// path, owner, mode and exact content, and the units that must run.
//
// It only computes. Package diff compares the result with the machine.
package plan

import (
	"cmp"
	"fmt"
	"io/fs"
	"net/netip"
	"path"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/assets"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/recovery"
	"github.com/Sheraff/hive/internal/rights"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/zone"
)

// Where things are on the machine.
const (
	EtcDir         = "/etc/hive"
	SecretsDir     = "/etc/hive/secrets"  // root only; the owner fills it by hand
	RegistryDir    = "/etc/hive/registry" // root only; one login file per zone, made by the owner
	HomesDir       = "/var/lib/hive/zones"
	SystemUnitsDir = "/etc/systemd/system"
	QuadletsDir    = "/etc/containers/systemd/users"
	LingerDir      = "/var/lib/systemd/linger"
	CrontabsDir    = "/var/spool/cron/crontabs"
	CronDeny       = "/etc/cron.deny"
	SubUIDFile     = "/etc/subuid"
	SubGIDFile     = "/etc/subgid"
	CaddyDir       = "/etc/caddy"

	// A reload interrupted while retiring a site must be completed
	// before stopping its app. New sites come after their apps.
	CaddyPending    = EtcDir + "/caddy-reload.pending"
	CaddyRemoving   = "remove\n"
	CaddyInstalling = "install\n"

	// RightsFile is the table of what each zone may ask of hive's service.
	// "hive apply" writes it from the config, and the service reads it.
	RightsFile = EtcDir + "/zone-rights"

	// This marker lives beside the installed containers. Quadlet ignores it.
	RootOnlyShellFile = "hive-shell-root-only"

	// The program of the web proxy.
	Caddy = "/usr/bin/caddy"

	// Quadlet turns zone.network into this unit and this Podman network.
	// Each belongs to the zone user, so every zone uses the same names.
	NetworkFile = config.NetworkFile
	NetworkUnit = "zone-network.service"
	NetworkName = "systemd-zone"

	FirewallUnit = "hive-zones-firewall.service"
	ProxyUnit    = "caddy.service"

	// The machine's timer, which has hive's service update every zone,
	// every half hour, and the unit that it starts. "hive setup" installs
	// them, and "hive check" says whether the timer runs.
	UpdateTimer = "hive-update.timer"
	UpdateUnit  = "hive-update.service"

	// A zone user cannot log in.
	Shell = "/usr/sbin/nologin"
)

// File is a plain file to install.
type File struct {
	Path     string
	Mode     fs.FileMode
	UID, GID int
	Content  []byte
}

// Dir is a folder that must exist.
type Dir struct {
	Path     string
	Mode     fs.FileMode
	UID, GID int
}

// Link is a symbolic link to install.
type Link struct {
	Path, Target string
}

// Desired is the state the machine must have, in the order it is applied.
type Desired struct {
	// Rights is the table of what each zone may ask of hive's service
	// (rights.FormatTable). It is installed before anything else: a right
	// that left the config is gone when the rest of the run begins.
	Rights   File
	Firewall Firewall
	Shared   Shared
	HomesDir Dir // the folder that holds every zone's home
	// FoldersDir holds the apps' views of shared folders. It is made only
	// on a machine whose config shares a folder. Sharing says whose
	// folders those may be.
	FoldersDir Dir
	Sharing    Sharing
	Zones      []Zone
	Proxy      Proxy
}

// Firewall is the table that keeps zones off the home network, and the unit
// that loads it at boot. It is the only firewall table hive owns.
type Firewall struct {
	Table File
	Unit  File
	// IDs is how the loaded table names the zones (zone.FirewallIDs).
	IDs string
}

// Shared is what the user manager of every zone is given to read.
type Shared struct {
	Hosts      File // what a zone reads as /etc/hosts
	Containers File // Podman settings for every zone
	// UnitsDir is a folder of units that exist for zones only: links that
	// switch units off. hive owns the whole folder: what is in it and not
	// listed here is removed.
	UnitsDir  Dir
	UnitLinks []Link
}

// Zone is one zone: a Linux user that runs containers.
type Zone struct {
	// LocalOwnerUID identifies the rootless store for local image imports.
	// Zero means the configured owner could not be resolved.
	LocalOwnerUID int
	Name          string
	User          string
	UID           int // also the ID of its group
	// Comment is what the user list says about the user.
	Comment string
	Home    Dir // private: the zone user's, and nobody else's

	SubIDFirst, SubIDLast int
	PortFirst, PortLast   int

	// May is what the zone may ask of hive's service: every action that
	// the hive.conf of one of its apps names. Socket says that one of its
	// apps mounts the folder of the service's socket: the zone's user
	// manager is then given that folder, which no other zone sees.
	May    []rights.Action
	Socket bool

	// Memory is the effective zone limit. Both the user manager and
	// "hive check" use this value.
	Memory        string
	DropInDir     Dir
	DropIn        File   // the settings of its systemd user manager
	Manager       string // the unit of that manager
	Linger        string // the file that says its manager runs with nobody logged in
	QuadletDir    Dir    // hive owns the whole folder, like Shared's units
	RootOnlyShell *File  // if present, only root may use hive shell
	Network       *File  // zone.network, if any
	Apps          []App
	// RegistryFile is the zone's login to its registries, for private
	// images: a file that "podman login --authfile" writes, placed by the
	// owner. RegistryFor is where Podman reads it in the zone.
	RegistryFile string
	RegistryFor  string
}

// VolumePath is where the files of a named volume of the zone are on the
// machine: in the zone's home, where rootless Podman keeps its volumes.
// hive gives a zone no other place for its storage, so the path is worked
// out and Podman is not asked: it holds for a zone that is stopped, and
// for a volume that Podman has not made yet.
func (z *Zone) VolumePath(name string) string {
	return z.Home.Path + "/.local/share/containers/storage/volumes/" + name + "/_data"
}

// Secrets lists the secrets of every app of the zone: what its store must
// hold, and nothing else.
func (z *Zone) Secrets() []Secret {
	var all []Secret
	for _, a := range z.Apps {
		all = append(all, a.Secrets...)
	}
	return all
}

// App is one app of a zone.
type App struct {
	RecoveryPin    string // approved shape of an immutable opt-out
	ReleaseSource  string // managed upstream tag, empty otherwise
	Policy         recovery.Policy
	Name           string
	Unit           string // its unit in the zone's user manager
	Source         string // its .container file in the config folder, for messages
	Container      File
	Network        string
	NetworkAliases []string
	Ports          []config.Port
	Secrets        []Secret
	Volumes        []config.Volume // what its file mounts; hive only shows them
	Start          config.Start    // when its unit counts as started, as its file says
	// Folders are the folders of the machine's owner that it shares.
	Folders []Folder
}

// Secret is one file of an app's secrets folder that a container is given.
// Only names are held here: hive never reads the content into a plan.
type Secret struct {
	App  string
	File string
	Name string // the Podman secret in the zone's store: <app>:<file>
	Path string // the file the owner placed
}

// Proxy is the web proxy's config.
type Proxy struct {
	Caddyfile File
	SitesDir  Dir    // hive owns the whole folder
	Sites     []Site // one per app that has a proxy.caddy, sorted by path
	// Private lists the private suffixes from the machine's settings.
	// Build writes no file from them. The caller supplies them for the
	// checks of Caddy's reading of the files (package proxy).
	Private settings.PrivateDomains
}

// Site is one app's block for the proxy.
type Site struct {
	File
	App    string
	Source string // its proxy.caddy in the config folder, for messages
}

// Set is the proxy's files as Caddy is asked about them.
func (p *Proxy) Set() proxy.Set {
	set := proxy.Set{Caddyfile: p.Caddyfile.Content, Private: p.Private}
	for _, site := range p.Sites {
		set.Sites = append(set.Sites, proxy.File{App: site.App, Source: site.Source, Content: site.Content})
	}
	return set
}

// rootFile is a file as "install -m 644" by root leaves it.
func rootFile(path string, content []byte) File {
	return File{Path: path, Mode: 0o644, Content: content}
}

func rootDir(path string) Dir {
	return Dir{Path: path, Mode: 0o755}
}

// Build plans the config with the assigned zone IDs, permitted DNS
// servers, default memory limit and folder sharing policy for this host.
// If the config cannot run here, it returns the problems without a plan.
func Build(cfg *config.Config, ids map[string]int, dns []netip.Addr, defaultMemory string, sharing Sharing) (*Desired, []string) {
	var problems []string
	var grants []rights.Grant
	d := &Desired{
		Firewall:   firewall(dns),
		Shared:     shared(),
		HomesDir:   rootDir(HomesDir),
		FoldersDir: rootDir(FoldersDir),
		Sharing:    sharing,
		Proxy:      Proxy{Caddyfile: rootFile(CaddyDir+"/Caddyfile", cfg.Caddyfile), SitesDir: rootDir(CaddyDir + "/sites")},
	}
	for _, zc := range cfg.Zones {
		uid, ok := ids[zc.Name]
		if !ok {
			problems = append(problems, fmt.Sprintf("zones/%s: no user ID was worked out for this zone.", zc.Name))
			continue
		}
		z, zoneProblems := buildZone(zc, uid, defaultMemory, sharing)
		problems = append(problems, zoneProblems...)
		d.Zones = append(d.Zones, z)
		if len(z.May) > 0 {
			grant := rights.Grant{Zone: z.Name, May: z.May}
			for _, a := range zc.Apps {
				if len(a.May) > 0 {
					grant.Apps = append(grant.Apps, a.Name)
				}
			}
			grants = append(grants, grant)
		}
		for _, a := range zc.Apps {
			if a.Proxy != nil {
				d.Proxy.Sites = append(d.Proxy.Sites, Site{
					File:   rootFile(d.Proxy.SitesDir.Path+"/"+a.Name+".caddy", a.Proxy),
					App:    a.Name,
					Source: a.ProxyPath(),
				})
			}
		}
	}
	if len(problems) > 0 {
		return nil, problems
	}
	d.Rights = rootFile(RightsFile, rights.FormatTable(grants))
	slices.SortFunc(d.Proxy.Sites, func(a, b Site) int { return cmp.Compare(a.Path, b.Path) })
	return d, nil
}

func firewall(dns []netip.Addr) Firewall {
	return Firewall{
		Table: rootFile(EtcDir+"/zones.nft", FirewallTable(dns)),
		Unit:  rootFile(SystemUnitsDir+"/"+FirewallUnit, assets.Read(assets.FirewallUnit)),
		IDs:   zone.FirewallIDs(),
	}
}

// dnsRules is the line of the embedded firewall table that stands for the
// rules of the DNS servers.
const dnsRules = "\t\t@DNS@\n"

// FirewallTable is the zones' firewall table for a machine whose zones may
// ask these DNS servers: the embedded file, with one rule for the IPv4
// addresses and one for the IPv6 addresses, each only when there is one.
// The addresses are written sorted, so the file does not depend on their
// order in the settings.
func FirewallTable(dns []netip.Addr) []byte {
	var v4, v6 []string
	sorted := slices.Clone(dns)
	slices.SortFunc(sorted, netip.Addr.Compare)
	for _, addr := range slices.Compact(sorted) {
		if addr.Is4() {
			v4 = append(v4, addr.String())
		} else {
			v6 = append(v6, addr.String())
		}
	}
	rules := ""
	for _, family := range []struct {
		match     string
		addresses []string
	}{{"ip daddr", v4}, {"ip6 daddr", v6}} {
		switch len(family.addresses) {
		case 0:
			continue
		case 1:
			rules += fmt.Sprintf("\t\t%s %s", family.match, family.addresses[0])
		default:
			rules += fmt.Sprintf("\t\t%s { %s }", family.match, strings.Join(family.addresses, ", "))
		}
		rules += " meta l4proto { tcp, udp } th dport 53 accept\n"
	}
	if rules == "" {
		rules = "\t\t# The setting names no server: zones can ask none, and resolve no name.\n"
	}
	table := string(assets.Read(assets.FirewallTable))
	if strings.Count(table, dnsRules) != 1 {
		panic("hive: the embedded firewall table does not have its one line for the DNS rules")
	}
	return []byte(strings.Replace(table, dnsRules, rules, 1))
}

func shared() Shared {
	root := EtcDir + "/zone-units"
	s := Shared{
		Hosts:      rootFile(EtcDir+"/zone-hosts", assets.Read(assets.ZoneHosts)),
		Containers: rootFile(EtcDir+"/zone-containers.conf", assets.Read(assets.ZoneContainers)),
		UnitsDir:   rootDir(root),
	}
	for name, target := range assets.ZoneUnitLinks {
		s.UnitLinks = append(s.UnitLinks, Link{Path: root + "/" + name, Target: target})
	}
	slices.SortFunc(s.UnitLinks, func(a, b Link) int { return cmp.Compare(a.Path, b.Path) })
	return s
}

func buildZone(zc config.Zone, uid int, defaultMemory string, sharing Sharing) (Zone, []string) {
	var problems []string
	user := zone.User(zc.Name)
	z := Zone{
		Name:         zc.Name,
		User:         user,
		UID:          uid,
		Comment:      "hive zone " + zc.Name,
		Home:         Dir{Path: HomesDir + "/" + zc.Name, Mode: 0o700, UID: uid, GID: uid},
		Manager:      zone.Manager(uid),
		Linger:       LingerDir + "/" + user,
		QuadletDir:   rootDir(fmt.Sprintf("%s/%d", QuadletsDir, uid)),
		RegistryFile: RegistryDir + "/" + zc.Name + ".json",
		Memory:       cmp.Or(zc.Memory, defaultMemory),
	}
	if sharing.Owner.Found {
		z.LocalOwnerUID = sharing.Owner.UID
	}
	if zc.RootOnlyShell {
		policy := rootFile(z.QuadletDir.Path+"/"+RootOnlyShellFile, []byte("shell = root-only\n"))
		z.RootOnlyShell = &policy
	}
	if zc.Network != nil {
		network := rootFile(z.QuadletDir.Path+"/"+NetworkFile, zc.Network)
		z.Network = &network
	}
	z.RegistryFor = z.Home.Path + "/.config/containers/auth.json"
	z.SubIDFirst, z.SubIDLast = zone.SubIDs(uid)
	first, last, ok := zone.Ports(uid)
	if !ok {
		return z, []string{fmt.Sprintf(
			"zones/%s: its user ID, %d, has no block of ports. The blocks end at %d (ID %d). Review account assignments and retained data. Pruning a zone deletes its home and volumes.",
			zc.Name, uid, zone.PortLast, zone.LastUIDWithPorts())}
	}
	z.PortFirst, z.PortLast = first, last
	for _, ac := range zc.Apps {
		z.Socket = z.Socket || ac.Socket
		for _, action := range ac.May {
			if !slices.Contains(z.May, action) {
				z.May = append(z.May, action)
			}
		}
	}
	z.DropIn = rootFile(zone.DropIn(uid), dropIn(uid, z.Memory, z.Socket))
	z.DropInDir = rootDir(path.Dir(z.DropIn.Path))

	for _, ac := range zc.Apps {
		for _, p := range ac.Ports {
			if p.Host < first || p.Host > last {
				problems = append(problems, fmt.Sprintf(
					"%s: PublishPort=%s: port %d is outside the block of the zone %s, %d-%d. \"hive ports --zone %s --next\" gives a free port.",
					ac.ContainerPath(), p.Value, p.Host, zc.Name, first, last, zc.Name))
			}
		}
		app := buildApp(ac, z.QuadletDir.Path)
		app.Folders = buildFolders(ac, &z, sharing)
		z.Apps = append(z.Apps, app)
	}
	return z, problems
}

func buildApp(ac config.App, dir string) App {
	a := App{
		Name:           ac.Name,
		Unit:           ac.Name + ".service",
		Source:         ac.ContainerPath(),
		Container:      rootFile(dir+"/"+ac.Name+".container", ac.InstalledContainer()),
		Network:        ac.Network,
		NetworkAliases: ac.NetworkAliases,
		Ports:          ac.Ports,
		Volumes:        ac.Volumes,
		Start:          ac.Start,
	}
	a.RecoveryPin = ac.RecoveryPin()
	if ac.Policy.Valid() {
		a.ReleaseSource, a.Policy = ac.Image, ac.Policy
	}
	for _, file := range ac.Secrets {
		a.Secrets = append(a.Secrets, Secret{
			App:  ac.Name,
			File: file,
			Name: ac.Name + ":" + file,
			Path: SecretsDir + "/" + ac.Name + "/" + file,
		})
	}
	return a
}

// dropIn fills in the settings of one zone's user manager. The result ends
// with exactly one line break.
//
// Render the effective limit only. Changing a comment, even to name the
// source of that limit, would restart a zone whose limit hasn't changed.
//
// With socket, the zone is one whose app asks hive's service: its settings
// end with a few lines more, which give it the folder of the service's
// socket. The settings of every other zone are the same, byte for byte,
// as without this: no zone is restarted for a right that another one has.
func dropIn(uid int, memory string, socket bool) []byte {
	filled := strings.NewReplacer("@UID@", fmt.Sprint(uid), "@MEMORY@", memory).Replace(string(assets.Read(assets.UserManager)))
	filled = strings.TrimRight(filled, "\n") + "\n"
	if socket {
		filled += "\n" + strings.TrimRight(string(assets.Read(assets.UserManagerSocket)), "\n") + "\n"
	}
	return []byte(filled)
}
