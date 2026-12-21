package plan

import (
	"bytes"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/assets"
	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/inzone"
	"github.com/Sheraff/hive/internal/testkit"
	"github.com/Sheraff/hive/internal/zone"
)

// go test ./internal/plan -update rewrites the golden files. Read the diff
// before committing it: these are the files hive installs as root.
const fixture = "../../testdata/basic"

func load(t *testing.T) *config.Config {
	t.Helper()
	cfg, problems := config.Load(os.DirFS(fixture))
	if len(problems) > 0 {
		t.Fatalf("the fixture has problems: %v", problems)
	}
	return cfg
}

// addrs reads addresses that a test wrote.
func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, len(list))
	for i, a := range list {
		out[i] = netip.MustParseAddr(a)
	}
	return out
}

// dns is the "dns" setting of the machine that the golden files are for:
// two IPv4 servers and an IPv6 one, not in their sorted order. They are
// addresses kept for examples; no machine has them.
var dns = addrs("2001:db8::53", "192.0.2.54", "192.0.2.53")

func build(t *testing.T) *Desired {
	t.Helper()
	d, problems := Build(load(t), map[string]int{"shared": 2000, "sso": 2001}, dns, "4G", Sharing{})
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	return d
}

// An override changes only the amount in the manager's drop-in. A zone
// without an override must keep its exact bytes to avoid a restart.
func TestZoneMemory(t *testing.T) {
	base := build(t)
	for _, tt := range []struct{ host, override, want string }{
		{"4G", "8G", "8G"},
		{"4G", "2G", "2G"},
		{"4G", "4G", "4G"},
		{"6G", "", "6G"},
		{"", "8G", "8G"}, // offline plan with no machine settings
	} {
		cfg := load(t)
		cfg.Zones[1].Memory = tt.override
		d, problems := Build(cfg, map[string]int{"shared": 2000, "sso": 2001}, dns, tt.host, Sharing{})
		if len(problems) != 0 {
			t.Fatal(problems)
		}
		for i, want := range []string{tt.host, tt.want} {
			z := d.Zones[i]
			// The template names the value in its header and MemoryMax line.
			unit := strings.ReplaceAll(string(base.Zones[i].DropIn.Content), "4G", want)
			if z.Memory != want || string(z.DropIn.Content) != unit {
				t.Errorf("host %q, override %q: %s has memory %q, want %q and matching unit:\n%s", tt.host, tt.override, z.Name, z.Memory, want, z.DropIn.Content)
			}
		}
	}
}

// files lists every file of the plan.
func files(d *Desired) []File {
	all := []File{d.Rights, d.Firewall.Table, d.Firewall.Unit, d.Shared.Hosts, d.Shared.Containers}
	for _, z := range d.Zones {
		all = append(all, z.DropIn)
		if z.Network != nil {
			all = append(all, *z.Network)
		}
		for _, a := range z.Apps {
			all = append(all, a.Container)
		}
	}
	all = append(all, d.Proxy.Caddyfile)
	for _, site := range d.Proxy.Sites {
		all = append(all, site.File)
	}
	return all
}

// manifest writes everything the plan holds except the content of files:
// one line per folder, file, link, zone, app and secret.
func manifest(d *Desired) string {
	var b strings.Builder
	dir := func(x Dir) { fmt.Fprintf(&b, "dir   %04o %d:%d %s\n", x.Mode, x.UID, x.GID, x.Path) }
	dir(d.Shared.UnitsDir)
	dir(d.HomesDir)
	dir(d.Proxy.SitesDir)
	for _, z := range d.Zones {
		dir(z.Home)
		dir(z.DropInDir)
		dir(z.QuadletDir)
	}
	for _, f := range files(d) {
		fmt.Fprintf(&b, "file  %04o %d:%d %s\n", f.Mode, f.UID, f.GID, f.Path)
	}
	for _, l := range d.Shared.UnitLinks {
		fmt.Fprintf(&b, "link  %s -> %s\n", l.Path, l.Target)
	}
	fmt.Fprintf(&b, "firewall ids %s\n", d.Firewall.IDs)
	for _, z := range d.Zones {
		fmt.Fprintf(&b, "zone  %s user=%s uid=%d comment=%q subids=%d-%d ports=%d-%d manager=%s linger=%s registry=%s login=%s\n",
			z.Name, z.User, z.UID, z.Comment, z.SubIDFirst, z.SubIDLast, z.PortFirst, z.PortLast, z.Manager, z.Linger, z.RegistryFile, z.RegistryFor)
		for _, a := range z.Apps {
			fmt.Fprintf(&b, "app   %s/%s unit=%s source=%s", z.Name, a.Name, a.Unit, a.Source)
			for _, p := range a.Ports {
				fmt.Fprintf(&b, " port=%d->%d", p.Host, p.Container)
			}
			b.WriteString("\n")
			for _, s := range a.Secrets {
				fmt.Fprintf(&b, "secret %s %s\n", s.Name, s.Path)
			}
		}
	}
	return b.String()
}

// Every file hive would install is compared, byte for byte, with a copy
// under testdata/golden. A change to an installed file shows up in review
// as a change to its copy.
func TestGolden(t *testing.T) {
	d := build(t)
	golden := "testdata/golden"
	want := map[string][]byte{"MANIFEST": []byte(manifest(d))}
	for _, f := range files(d) {
		want["files"+f.Path] = f.Content
	}

	if *testkit.Update {
		if err := os.RemoveAll(golden); err != nil {
			t.Fatal(err)
		}
		for name, content := range want {
			path := filepath.Join(golden, name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, content, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}

	for name, content := range want {
		got, err := os.ReadFile(filepath.Join(golden, name))
		if err != nil {
			t.Errorf("%s: %v (run the test with -update)", name, err)
		} else if !bytes.Equal(got, content) {
			t.Errorf("%s differs from what the plan holds (run the test with -update and read the diff)", name)
		}
	}
	// A golden file that no longer stands for anything is a mistake too.
	err := filepath.WalkDir(golden, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(golden, path)
		if _, ok := want[rel]; !ok {
			t.Errorf("%s is under testdata/golden but not in the plan", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestEveryPathIsPlannedOnce(t *testing.T) {
	d := build(t)
	seen := map[string]bool{}
	for _, f := range files(d) {
		if seen[f.Path] {
			t.Errorf("%s is planned twice", f.Path)
		}
		seen[f.Path] = true
		if !strings.HasPrefix(f.Path, "/") {
			t.Errorf("%s is not a full path", f.Path)
		}
		if f.Mode != 0o644 || f.UID != 0 || f.GID != 0 {
			t.Errorf("%s: mode %o, owner %d:%d; every installed file is root's and 644", f.Path, f.Mode, f.UID, f.GID)
		}
	}
}

func TestDropIn(t *testing.T) {
	for _, uid := range []int{2000, 2001, 2126} {
		text := string(dropIn(uid, "6G", false))
		for _, want := range []string{fmt.Sprintf("\nBindPaths=/run/user/%d\n", uid), "\nMemoryMax=6G\nMemorySwapMax=0\n"} {
			if !strings.Contains(text, want) {
				t.Errorf("the drop-in of %d does not hold %q", uid, want)
			}
		}
		for _, blank := range []string{"@UID@", "@MEMORY@", "@IMAGE_SCRATCH@"} {
			if strings.Contains(text, blank) {
				t.Errorf("the drop-in of %d still has the blank %s", uid, blank)
			}
		}
		if !strings.HasSuffix(text, "\n") || strings.HasSuffix(text, "\n\n") {
			t.Errorf("the drop-in of %d does not end with exactly one line break", uid)
		}
	}
}

// The scratch space for image exports is mounted once, by the line of
// package zone, in [Service], after the empty /run and the zone's runtime
// directory that it is mounted in. With the socket, the same.
func TestDropInImageScratch(t *testing.T) {
	for _, uid := range []int{2000, 2001, 2126} {
		for _, socket := range []bool{false, true} {
			text := string(dropIn(uid, "6G", socket))
			line := zone.ImageScratchSetting(uid)
			if n := strings.Count(text, "\n"+line+"\n"); n != 1 {
				t.Errorf("socket %v: the drop-in of %d holds the line of the scratch space %d times:\n%s", socket, uid, n, text)
				continue
			}
			if n := strings.Count(text, "TemporaryFileSystem="+zone.ImageScratchPath(uid)); n != 1 {
				t.Errorf("socket %v: the drop-in of %d mounts the scratch space %d times", socket, uid, n)
			}
			settings := inzone.Settings([]byte(text))
			at := slices.Index(settings, line)
			run := slices.Index(settings, "TemporaryFileSystem=/run:ro")
			runtime := slices.Index(settings, fmt.Sprintf("BindPaths=/run/user/%d", uid))
			if at < 0 || run < 0 || runtime < 0 || at < run || at < runtime {
				t.Errorf("socket %v: the settings of %d, in order: %q", socket, uid, settings)
			}
			if !strings.HasPrefix(zone.ImageScratchPath(uid), fmt.Sprintf("/run/user/%d/", uid)) {
				t.Errorf("the scratch space of %d is not in its runtime directory: %s", uid, zone.ImageScratchPath(uid))
			}
		}
	}
	// A zone with the socket has the drop-in of a zone without, and more.
	plain := dropIn(2000, "6G", false)
	if !bytes.HasPrefix(dropIn(2000, "6G", true), plain) {
		t.Error("the drop-in with the socket does not start with the one without")
	}
}

// The firewall table is the embedded file with the rules for the DNS servers
// of the settings written in: one for IPv4, one for IPv6, each only when it
// has an address. Nothing else of the file depends on the machine.
func TestFirewallTable(t *testing.T) {
	const accept = " meta l4proto { tcp, udp } th dport 53 accept\n"
	const header = "\t\t# DNS, for every zone: the servers of the setting \"dns\", port 53 only.\n"
	tests := []struct {
		name string
		dns  []netip.Addr
		want string // what stands where the embedded file has its blank
	}{
		{"both families", addrs("192.0.2.53", "2001:db8::53"), "\t\tip daddr 192.0.2.53" + accept + "\t\tip6 daddr 2001:db8::53" + accept},
		{"several of each, sorted", addrs("2001:db8::54", "192.0.2.54", "2001:db8::53", "192.0.2.53"),
			"\t\tip daddr { 192.0.2.53, 192.0.2.54 }" + accept + "\t\tip6 daddr { 2001:db8::53, 2001:db8::54 }" + accept},
		{"sorted by number, not by text", addrs("192.0.2.100", "192.0.2.53", "100.100.100.100"), "\t\tip daddr { 100.100.100.100, 192.0.2.53, 192.0.2.100 }" + accept},
		{"IPv4 only", addrs("192.0.2.53"), "\t\tip daddr 192.0.2.53" + accept},
		{"IPv6 only", addrs("fd7a:115c:a1e0::53"), "\t\tip6 daddr fd7a:115c:a1e0::53" + accept},
		{"none", nil, "\t\t# The setting names no server: zones can ask none, and resolve no name.\n"},
		{"none, as an empty list", []netip.Addr{}, "\t\t# The setting names no server: zones can ask none, and resolve no name.\n"},
	}
	embedded := string(assets.Read(assets.FirewallTable))
	before, after, found := strings.Cut(embedded, dnsRules)
	if !found || !strings.HasSuffix(before, header) {
		t.Fatalf("the embedded table does not have its blank for the DNS rules under its comment")
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := string(FirewallTable(tt.dns))
			if got != before+tt.want+after {
				_, rest, _ := strings.Cut(got, header)
				rules, _, _ := strings.Cut(rest, "\n\n")
				t.Errorf("the rules are:\n%s\nwant:\n%s", rules, tt.want)
			}
			if strings.Contains(got, "@DNS") {
				t.Error("the table still has a blank")
			}
			if n := strings.Count(got, "dport 53 accept"); n != strings.Count(tt.want, "accept") {
				t.Errorf("the table accepts port 53 in %d rules", n)
			}
		})
	}

	// The order of the setting changes nothing in the file.
	if a, b := FirewallTable(addrs("192.0.2.53", "2001:db8::53", "192.0.2.54")), FirewallTable(addrs("192.0.2.54", "192.0.2.53", "2001:db8::53")); !bytes.Equal(a, b) {
		t.Error("the table depends on the order of the DNS servers")
	}
	// Port 53 is the only thing that the rules for DNS open, and they
	// stand before every rule that refuses.
	table := string(FirewallTable(dns))
	rule, refusals := strings.Index(table, "ip daddr { 192.0.2.53, 192.0.2.54 }"+accept), strings.Index(table, "oifname \"lo\" counter jump zone_reject")
	if rule < 0 || refusals < 0 || rule > refusals {
		t.Errorf("the rules for DNS are not above the refusals")
	}
	// What the program installs names no machine: the only addresses of
	// the file are the ranges that zones never reach, and the settings'.
	if machine := regexp.MustCompile(`192\.168\.\d+\.\d+[^/\d]|100\.100\.100\.100|fd7a:115c:a1e0::53`).FindString(embedded); machine != "" {
		t.Errorf("the embedded table names an address of one machine: %s", machine)
	}
}

// The ranges that zones never reach are part of the program, and the same on
// every machine, whatever its settings say.
func TestFirewallTableKeepsItsRanges(t *testing.T) {
	for _, servers := range [][]netip.Addr{nil, dns} {
		table := string(FirewallTable(servers))
		for _, want := range []string{
			"0.0.0.0/8,", "10.0.0.0/8,", "100.64.0.0/10,", "127.0.0.0/8,", "169.254.0.0/16,", "172.16.0.0/12,", "192.168.0.0/16,", "224.0.0.0/4,", "240.0.0.0/4,",
			"::1,", "fc00::/7,", "fe80::/10,", "ff00::/8,",
			"meta skuid { 2000-2999, 131072000-196607999 } ct state new jump zones",
			"meta skuid { 2000-2999, 131072000-196607999 } ct direction reply jump answers",
			"2000 . 20000-20099, 131072000-131137535 . 20000-20099,", "2126 . 32600-32699, 139329536-139395071 . 32600-32699,",
			"ip daddr @zone_blocked4 counter jump zone_reject", "ip6 daddr @zone_blocked6 counter jump zone_reject",
		} {
			if !strings.Contains(table, want) {
				t.Errorf("the table does not hold %q", want)
			}
		}
	}
}

// The files that hive installs name each other by path. If a path changes
// here and not in the file that names it, the zones lose a setting silently.
func TestInstalledFilesAgreeOnPaths(t *testing.T) {
	d := build(t)
	unit := string(d.Firewall.Unit.Content)
	for _, want := range []string{
		"ExecStart=/usr/sbin/nft -f " + d.Firewall.Table.Path + "\n",
		"ExecReload=/usr/sbin/nft -f " + d.Firewall.Table.Path + "\n",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("%s does not hold %q", d.Firewall.Unit.Path, want)
		}
	}
	if got := filepath.Base(d.Firewall.Unit.Path); got != FirewallUnit {
		t.Errorf("the firewall unit is installed as %s, want %s", got, FirewallUnit)
	}
	dropIn := string(d.Zones[0].DropIn.Content)
	for _, want := range []string{
		"Requires=" + FirewallUnit + "\n",
		"After=" + FirewallUnit + "\n",
		"BindReadOnlyPaths=" + d.Shared.UnitsDir.Path + ":/run/systemd/user\n",
		"BindReadOnlyPaths=" + d.Shared.Hosts.Path + ":/etc/hosts\n",
		"Environment=CONTAINERS_CONF_OVERRIDE=" + d.Shared.Containers.Path + "\n",
	} {
		if !strings.Contains(dropIn, want) {
			t.Errorf("the drop-in does not hold %q", want)
		}
	}
}

func TestZones(t *testing.T) {
	d := build(t)
	if len(d.Zones) != 2 {
		t.Fatalf("got %d zones", len(d.Zones))
	}
	sso := d.Zones[1]
	if sso.User != "hive-sso" || sso.UID != 2001 || sso.PortFirst != 20100 || sso.PortLast != 20199 {
		t.Errorf("sso = %+v", sso)
	}
	if sso.Home != (Dir{Path: "/var/lib/hive/zones/sso", Mode: 0o700, UID: 2001, GID: 2001}) {
		t.Errorf("home of sso = %+v", sso.Home)
	}
	if sso.DropIn.Path != "/etc/systemd/system/user@2001.service.d/hive-zone.conf" {
		t.Errorf("drop-in of sso = %s", sso.DropIn.Path)
	}
	if got := sso.Apps[0].Container.Path; got != "/etc/containers/systemd/users/2001/sso.container" {
		t.Errorf("container file of sso = %s", got)
	}
	want := []Secret{
		{App: "sso", File: ".env", Name: "sso:.env", Path: "/etc/hive/secrets/sso/.env"},
		{App: "sso", File: "signing.key", Name: "sso:signing.key", Path: "/etc/hive/secrets/sso/signing.key"},
	}
	if fmt.Sprint(sso.Apps[0].Secrets) != fmt.Sprint(want) {
		t.Errorf("secrets of sso = %+v", sso.Apps[0].Secrets)
	}
}

// An installed .container file and proxy block are the files the owner
// wrote, byte for byte.
func TestConfigFilesAreInstalledAsWritten(t *testing.T) {
	d := build(t)
	pairs := map[string]string{
		"/etc/caddy/Caddyfile":                                    "Caddyfile",
		"/etc/caddy/sites/demo-clock.caddy":                       "zones/shared/demo-clock/proxy.caddy",
		"/etc/caddy/sites/sso.caddy":                              "zones/sso/sso/proxy.caddy",
		"/etc/containers/systemd/users/2000/demo-graph.container": "zones/shared/demo-graph/demo-graph.container",
		"/etc/containers/systemd/users/2001/worker.container":     "zones/sso/worker/worker.container",
	}
	planned := map[string][]byte{}
	for _, f := range files(d) {
		planned[f.Path] = f.Content
	}
	for installed, source := range pairs {
		want, err := os.ReadFile(filepath.Join(fixture, source))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(planned[installed], want) {
			t.Errorf("%s is not %s byte for byte", installed, source)
		}
	}
	// worker has no proxy.caddy: no site.
	var sites []string
	for _, s := range d.Proxy.Sites {
		sites = append(sites, filepath.Base(s.Path))
	}
	slices.Sort(sites)
	if got := strings.Join(sites, " "); got != "demo-clock.caddy demo-graph.caddy sso.caddy" {
		t.Errorf("sites = %s", got)
	}
}

func TestBuildRefuses(t *testing.T) {
	tests := []struct {
		name string
		ids  map[string]int
		want []string
	}{
		{
			name: "a port outside the block of its zone",
			// The fixture's ports are written for 2000 and 2001.
			ids: map[string]int{"shared": 2001, "sso": 2000},
			want: []string{
				"zones/shared/demo-clock/demo-clock.container: PublishPort=127.0.0.1:20001:3000: port 20001 is outside the block of the zone shared, 20100-20199.",
				"zones/shared/demo-graph/demo-graph.container: PublishPort=127.0.0.1:20000:6000/tcp: port 20000 is outside the block of the zone shared, 20100-20199.",
				"zones/sso/sso/sso.container: PublishPort=127.0.0.1:20100:4000: port 20100 is outside the block of the zone sso, 20000-20099.",
			},
		},
		{
			name: "a zone whose ID is past the last block of ports",
			ids:  map[string]int{"shared": 2000, "sso": 2127},
			want: []string{"zones/sso: its user ID, 2127, has no block of ports. The blocks end at 32699 (ID 2126)."},
		},
		{
			name: "a zone without an ID",
			ids:  map[string]int{"shared": 2000},
			want: []string{"zones/sso: no user ID was worked out for this zone."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, problems := Build(load(t), tt.ids, dns, "4G", Sharing{})
			if d != nil {
				t.Error("a plan was returned together with problems")
			}
			if len(problems) != len(tt.want) {
				t.Fatalf("got %d problems, want %d:\n%s", len(problems), len(tt.want), strings.Join(problems, "\n"))
			}
			for i, want := range tt.want {
				if !strings.Contains(problems[i], want) {
					t.Errorf("problem %d:\n got: %s\nwant: %s", i, problems[i], want)
				}
			}
		})
	}
}

// The block of its zone holds every port of an app, those that its file
// opens to the network like the others; inside the block, such a port is
// planned as it is written.
func TestOpenPortsAreInTheBlock(t *testing.T) {
	cfg, problems := config.Load(fstest.MapFS{
		"Caddyfile":                        {Data: []byte("import sites/*.caddy\n")},
		"zones/code/forge/forge.container": {Data: []byte("PublishPort=127.0.0.1:20000:3000\nPublishPort=0.0.0.0:20001:2222\n")},
	})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	d, problems := Build(cfg, map[string]int{"code": 2000}, dns, "4G", Sharing{})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	ports := d.Zones[0].Apps[0].Ports
	if len(ports) != 2 || ports[0].Open() || !ports[1].Open() || ports[1].Host != 20001 {
		t.Errorf("the ports of the app, as planned: %+v", ports)
	}
	d, problems = Build(cfg, map[string]int{"code": 2001}, dns, "4G", Sharing{})
	want := `zones/code/forge/forge.container: PublishPort=0.0.0.0:20001:2222: port 20001 is outside the block of the zone code, 20100-20199. "hive ports --zone code --next" gives a free port.`
	if d != nil || len(problems) != 2 || problems[1] != want {
		t.Errorf("with the ID of another block: %q", problems)
	}
}
