package config

import (
	"slices"
	"strings"
	"testing"
)

const (
	networkPath = "zones/shared/zone.network"
	clockPath   = "zones/shared/demo-clock/demo-clock.container"
	graphPath   = "zones/shared/demo-graph/demo-graph.container"
	clockMember = clock + "ContainerName=demo-clock\nNetwork=zone.network\n"
	graphMember = graph + "ContainerName=demo-graph\nNetwork=zone.network\n"
)

func TestLoadZoneNetworks(t *testing.T) {
	f := valid()
	const content = "# shared by clock and graph\n[Network]\n; the default\nDriver = bridge\n"
	f[networkPath] = file(content)
	f[clockPath] = file(clockMember + "NetworkAlias=api\nNetworkAlias=api-2\n")
	f[graphPath] = file(graphMember)
	f["zones/shared/worker/worker.container"] = file("[Container]\nImage=x\n")
	f["zones/shared/store/store.container"] = file("[Container]\nImage=x\nNetwork=none\n")
	// The same alias belongs to a different container in another zone.
	f["zones/web/zone.network"] = file("[Network]\n")
	f["zones/web/site/site.container"] = file("[Container]\nImage=x\nContainerName=site\nNetwork=zone.network\nNetworkAlias=api\n")
	cfg, problems := Load(f)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	z := cfg.Zones[0]
	if string(z.Network) != content {
		t.Errorf("zone.network = %q, want the file as written", z.Network)
	}
	for i, network := range []string{NetworkFile, NetworkFile, "none", ""} {
		a := z.Apps[i]
		if a.Network != network {
			t.Errorf("%s: network = %q, want %q", a.Name, a.Network, network)
		}
	}
	if got := z.Apps[0].NetworkAliases; !slices.Equal(got, []string{"api", "api-2"}) {
		t.Errorf("demo-clock: aliases = %q", got)
	}
}

func TestRefuseZoneNetworkFile(t *testing.T) {
	for _, content := range []string{
		"", "# only a comment", "Driver=bridge\n[Network]", "[Network]\n[Network]",
		"[Network]\nDriver=bridge\nDriver=bridge", "[Network]\nDriver=macvlan",
		"[Network]\nDisableDNS=true", "[Network]\nNetworkName=elsewhere",
		"[Network]\nPodmanArgs=--internal", "[Network]\n[Service]\nExecStartPost=a",
	} {
		f := valid()
		f[networkPath], f[clockPath] = file(content), file(clockMember)
		if _, p := Load(f); len(p) != 1 || !strings.HasPrefix(p[0], networkPath+":") {
			t.Errorf("%q: want one problem in %s, got %v", content, networkPath, p)
		}
	}
}

func TestRefuseZoneMembership(t *testing.T) {
	for _, tt := range []struct {
		name, container, want string
	}{
		{"no member", clock, "no app joins"},
		{"missing name", clock + "Network=zone.network\n", "ContainerName=demo-clock"},
		{"wrong name", clockMember + "ContainerName=elsewhere", "ContainerName=demo-clock"},
		{"wrong section", clock + "ContainerName=demo-clock\n[Service]\nNetwork=zone.network", "belongs under [Container]"},
		{"override", clockMember + "PodmanArgs=--name=elsewhere", "remove --name"},
		{"hidden alias", clockMember + "PodmanArgs=--network-alias alias", "remove --network-alias"},
		{"other network", clockMember + "Network=other.network", "Network=other.network"},
		{"also offline", clockMember + "Network=none", "only one Network="},
		{"repeated", clockMember + "Network=zone.network", "only one Network="},
		{"alias without network", clock + "NetworkAlias=alice", "NetworkAlias= needs"},
		{"alias offline", clock + "Network=none\nNetworkAlias=alice", "NetworkAlias= needs"},
		{"same name", clockMember + "NetworkAlias=demo-clock", "already used"},
		{"same alias", clockMember + "NetworkAlias=api\nNetworkAlias=api", "already used"},
		{"unit name conflict", clockMember + "ServiceName=zone-network", "zone-network.service"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := valid()
			f[networkPath], f[clockPath] = file("[Network]"), file(tt.container)
			if _, p := Load(f); len(p) != 1 || !strings.Contains(p[0], tt.want) {
				t.Errorf("want one problem containing %q, got %v", tt.want, p)
			}
		})
	}
	for _, alias := range []string{"", "a,b", "a b", "a.b", "a_", "ABC", "-a", "a-", strings.Repeat("a", 64)} {
		f := valid()
		f[networkPath], f[clockPath] = file("[Network]"), file(clockMember+"NetworkAlias="+alias)
		if _, p := Load(f); len(p) != 1 || !strings.Contains(p[0], "DNS label") {
			t.Errorf("alias %q: want one DNS label problem, got %v", alias, p)
		}
	}
}

func TestNetworkNeedsZoneFile(t *testing.T) {
	f := valid()
	f[clockPath] = file(clockMember)
	if _, p := Load(f); len(p) != 1 || !strings.Contains(p[0], "needs "+networkPath) {
		t.Errorf("missing zone file: %v", p)
	}
	f[networkPath] = file("[Network]\n")
	f["zones/shared/zone-network/zone-network.container"] = file("[Container]\nImage=x\n")
	if _, p := Load(f); len(p) != 1 || !strings.Contains(p[0], "zone-network.service") {
		t.Errorf("conflicting unit: %v", p)
	}
}

func TestZoneNetworkNameClashes(t *testing.T) {
	for _, alias := range []string{"api", "demo-graph"} {
		f := valid()
		f[networkPath] = file("[Network]")
		f[clockPath] = file(clockMember + "NetworkAlias=" + alias)
		f[graphPath] = file(graphMember + "NetworkAlias=api")
		if _, p := Load(f); len(p) != 1 || !strings.Contains(p[0], clockPath) || !strings.Contains(p[0], graphPath) {
			t.Errorf("alias %q: want a clash naming both apps, got %v", alias, p)
		}
	}
}
