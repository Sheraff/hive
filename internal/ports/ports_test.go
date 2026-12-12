package ports

import (
	"bytes"
	"testing"

	"github.com/Sheraff/hive/internal/config"
)

func app(name string, hostPorts ...int) config.App {
	a := config.App{Name: name}
	for _, p := range hostPorts {
		a.Ports = append(a.Ports, config.Port{Address: config.LocalAddress, Host: p, Container: 3000})
	}
	return a
}

func testConfig() *config.Config {
	// graph has two ports, and the second is open to the network.
	graph := app("graph", 20000, 20003)
	graph.Ports[1].Address = config.OpenAddress
	return &config.Config{Zones: []config.Zone{
		{Name: "alpha", Apps: []config.App{app("worker")}},
		{Name: "shared", Apps: []config.App{app("clock", 20001), graph}},
	}}
}

func TestMap(t *testing.T) {
	ids := map[string]int{"alpha": 2001, "shared": 2000, "new": 2002}
	created := map[string]bool{"hive-shared": true}
	zones := Map(testConfig(), ids, created, "new")

	if len(zones) != 3 {
		t.Fatalf("got %d zones", len(zones))
	}
	// In the order of their blocks, not of their names.
	shared, alpha, extra := zones[0], zones[1], zones[2]
	if shared.Name != "shared" || shared.First != 20000 || shared.Last != 20099 || !shared.Created || !shared.HasFolder {
		t.Errorf("shared = %+v", shared)
	}
	want := []Used{{20000, "graph", 3000, false}, {20001, "clock", 3000, false}, {20003, "graph", 3000, true}}
	if len(shared.Used) != 3 || shared.Used[0] != want[0] || shared.Used[1] != want[1] || shared.Used[2] != want[2] {
		t.Errorf("ports of shared = %+v, want %+v", shared.Used, want)
	}
	if alpha.Name != "alpha" || alpha.First != 20100 || alpha.Created || !alpha.HasFolder || len(alpha.Used) != 0 {
		t.Errorf("alpha = %+v", alpha)
	}
	if extra.Name != "new" || extra.User != "hive-new" || extra.UID != 2002 || extra.First != 20200 || extra.HasFolder {
		t.Errorf("new = %+v", extra)
	}
	// A port is taken whatever the address it is published on: the next
	// free one comes after the app's two and its neighbour's one.
	if next, ok := shared.Next(); !ok || next != 20002 {
		t.Errorf("the next free port of shared = %d, %v; want 20002", next, ok)
	}
}

func TestNext(t *testing.T) {
	tests := []struct {
		name string
		used []int
		want int
		ok   bool
	}{
		{"an empty block", nil, 20000, true},
		{"the first ports are taken", []int{20000, 20001}, 20002, true},
		{"a gap is filled first", []int{20000, 20002}, 20001, true},
		{"only the last port is left", allBut(20099), 20099, true},
		{"the block is full", allBut(0), 0, false},
	}
	for _, tt := range tests {
		z := Zone{First: 20000, Last: 20099}
		for _, p := range tt.used {
			z.Used = append(z.Used, Used{Port: p})
		}
		got, ok := z.Next()
		if got != tt.want || ok != tt.ok {
			t.Errorf("%s: Next() = %d, %v; want %d, %v", tt.name, got, ok, tt.want, tt.ok)
		}
	}
}

func allBut(skip int) []int {
	var ports []int
	for p := 20000; p <= 20099; p++ {
		if p != skip {
			ports = append(ports, p)
		}
	}
	return ports
}

func TestWrite(t *testing.T) {
	tests := []struct {
		name string
		zone Zone
		want string
	}{
		{
			name: "a zone that runs",
			zone: Zone{Name: "shared", User: "hive-shared", UID: 2000, First: 20000, Last: 20099, HasFolder: true, Created: true,
				Used: []Used{{20000, "demo-graph", 6000, false}, {20001, "demo-clock", 3000, false}}},
			want: "shared: ports 20000-20099 (user hive-shared, ID 2000)\n" +
				"  20000  demo-graph, port 6000 in its container\n" +
				"  20001  demo-clock, port 3000 in its container\n" +
				"  next free: 20002\n",
		},
		{
			// One app with four ports: its site behind the web proxy, and
			// three that are open to the network. Each line says which.
			name: "an app with ports that are open to the network",
			zone: Zone{Name: "git", User: "hive-git", UID: 2001, First: 20100, Last: 20199, HasFolder: true, Created: true,
				Used: []Used{{20100, "forge", 3000, false}, {20101, "forge", 2222, true}, {20102, "forge", 79, true}, {20104, "forge", 9418, true}}},
			want: "git: ports 20100-20199 (user hive-git, ID 2001)\n" +
				"  20100  forge, port 3000 in its container\n" +
				"  20101  forge, port 2222 in its container, open to the network (0.0.0.0)\n" +
				"  20102  forge, port 79 in its container, open to the network (0.0.0.0)\n" +
				"  20104  forge, port 9418 in its container, open to the network (0.0.0.0)\n" +
				"  next free: 20103\n",
		},
		{
			name: "a zone whose folder is new",
			zone: Zone{Name: "sso", User: "hive-sso", UID: 2001, First: 20100, Last: 20199, HasFolder: true},
			want: "sso: ports 20100-20199 (user hive-sso, ID 2001, not created yet)\n" +
				"  nothing is published\n" +
				"  next free: 20100\n",
		},
		{
			name: "a zone that has no folder yet",
			zone: Zone{Name: "web", User: "hive-web", UID: 2002, First: 20200, Last: 20299},
			want: "web: ports 20200-20299 (no folder zones/web yet; its user hive-web would get ID 2002)\n" +
				"  nothing is published\n" +
				"  next free: 20200\n",
		},
		{
			name: "a zone whose folder is gone and whose user is left",
			zone: Zone{Name: "old", User: "hive-old", UID: 2005, First: 20500, Last: 20599, Created: true},
			want: "old: ports 20500-20599 (no folder zones/old; its user hive-old exists with ID 2005)\n" +
				"  nothing is published\n" +
				"  next free: 20500\n",
		},
	}
	for _, tt := range tests {
		var b bytes.Buffer
		Write(&b, tt.zone)
		if b.String() != tt.want {
			t.Errorf("%s:\n got:\n%s\nwant:\n%s", tt.name, b.String(), tt.want)
		}
	}

	full := Zone{Name: "full", First: 20000, Last: 20099, HasFolder: true, Created: true}
	for _, p := range allBut(0) {
		full.Used = append(full.Used, Used{Port: p, App: "a", Container: 1})
	}
	var b bytes.Buffer
	Write(&b, full)
	if !bytes.HasSuffix(b.Bytes(), []byte("  next free: none, the block is full\n")) {
		t.Errorf("a full block does not say so:\n%s", b.String())
	}
}
