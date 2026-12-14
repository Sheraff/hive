package service

import (
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// A config with an app that has four ports: its site behind the web proxy,
// and three ports that its file opens to the network (SSH, finger, git).
// Next to it, in a zone of its own, an app as every other: one port, on the
// machine itself.
var openConfig = map[string]string{
	"Caddyfile": proxytest.InternalSnippet + "(site) {\n\timport hive_internal\n\tlog\n}\n\nimport sites/*.caddy\n\nhttp://, https:// {\n\trespond 403\n}\n",
	"zones/code/forge/forge.container": `[Container]
ContainerName=forge
Image=registry.example/forge:main
PublishPort=127.0.0.1:20000:3000
PublishPort=0.0.0.0:20001:2222
PublishPort=0.0.0.0:20002:79
PublishPort=0.0.0.0:20003:9418

[Install]
WantedBy=default.target
`,
	"zones/code/forge/proxy.caddy":  "forge.example.com {\n\timport site\n\treverse_proxy 127.0.0.1:20000\n}\n",
	"zones/web/blog/blog.container": "[Container]\nContainerName=blog\nImage=registry.example/blog:main\nPublishPort=127.0.0.1:20100:8080\n\n[Install]\nWantedBy=default.target\n",
	"zones/web/blog/proxy.caddy":    "blog.example.com {\n\timport site\n\treverse_proxy 127.0.0.1:20100\n}\n",
}

// The zones of that config: their ports give them these IDs.
const (
	codeID = 2000
	webID  = 2001
)

// startOpen runs the service on a machine where that config is in place and
// both apps run. Every port listens where its file says: 20000 and 20100 on
// the loopback, and the three open ports on every address, in the two ways
// the kernel can list that.
func startOpen(t *testing.T) *world {
	t.Helper()
	dir := t.TempDir()
	for name, content := range openConfig {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	w.zones.apps = map[string]fakeApp{"forge": up, "blog": up}
	w.zones.listeners = []look.Listener{
		listener("127.0.0.1", 20000, codeID),
		listener("0.0.0.0", 20001, codeID), listener("0.0.0.0", 20002, codeID),
		// As Podman's helper opens such a port on a real machine: one
		// socket for IPv4 and IPv6 together, which the kernel lists as "::".
		{Address: netip.MustParseAddr("::"), Port: 20003, UID: codeID},
		listener("127.0.0.1", 20100, webID),
		listener("0.0.0.0", 22, 0),
	}
	goodVerdicts(w.zones, w.desired)
	return w
}

// without drops the listeners of one port.
func without(listeners []look.Listener, port int) []look.Listener {
	var out []look.Listener
	for _, l := range listeners {
		if l.Port != port {
			out = append(out, l)
		}
	}
	return out
}

// "hive status" names the open ports in the app's own row, and "hive status
// --app APP" says of each port where it is open. The row of the app next to it
// is the row of every app with one port on the machine itself.
func TestStatusShowsOpenPorts(t *testing.T) {
	w := startOpen(t)
	out, errOut, status := w.hive("status")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Golden(t, "status-open", out)
	testkit.Wants(t, "the table", out,
		"  20000 open:20001,20002,20003  forge.example.com\n",
		"  20100                         blog.example.com\n")

	out, errOut, status = w.hive("status", "--app", "forge")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	testkit.Golden(t, "status-one-open", out)
	// The machine of the tests has less memory than a zone may take, and
	// the app's line says the machine's. With a zone that may take less,
	// it says the zone's.
	testkit.Wants(t, "hive status --app forge", out, "  memory     23.4 MiB now, of 1.9 GiB allowed; ")
	w.zones.memory[2000] = "314572800 0"
	capped, _, _ := w.hive("status", "--app", "forge")
	testkit.Wants(t, "hive status --app forge, in a zone that may take 300M", capped, "  memory     23.4 MiB now; everything its zone runs may take 300.0 MiB together; the unit's peak, Podman's helpers included: 39.6 MiB\n")
	delete(w.zones.memory, 2000)
	testkit.Wants(t, "hive status --app forge", out,
		"  ports      127.0.0.1:20000 on this machine -> 3000 in the container\n",
		"             0.0.0.0:20001 on this machine -> 2222 in the container, declared open on all IPv4 and IPv6 addresses\n",
		"             0.0.0.0:20002 on this machine -> 79 in the container, declared open on all IPv4 and IPv6 addresses\n",
		"             0.0.0.0:20003 on this machine -> 9418 in the container, declared open on all IPv4 and IPv6 addresses\n")

	// For programs, the address of each port says it.
	out, _, status = w.hive("status", "--app", "forge", "--json")
	if status != 0 {
		t.Errorf("status %d", status)
	}
	compact := strings.Join(strings.Fields(out), " ")
	testkit.Wants(t, "the JSON", compact,
		`{ "address": "127.0.0.1", "host": 20000, "container": 3000 }`,
		`{ "address": "0.0.0.0", "host": 20001, "container": 2222 }`,
		`{ "address": "0.0.0.0", "host": 20003, "container": 9418 }`)
}

// The dry run says each open port, every time: here nothing is to change,
// and the notes are there all the same.
func TestTheDryRunNamesOpenPorts(t *testing.T) {
	w := startOpen(t)
	out, errOut, status := w.hive("apply", "--all", "--dry-run")
	if status != 0 || errOut != "" {
		t.Fatalf("status %d, stderr %q", status, errOut)
	}
	want := `PREVIEW   HOST   No changes made.
Preflight passed for nft, Quadlet and Caddy. DNS and live checks run during apply.
Config folder: <config>
Nothing to change.
Notes
  zones/code/forge/forge.container: PublishPort=0.0.0.0:20001:2222: forge opens port 20001 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 2222 in its container.
  zones/code/forge/forge.container: PublishPort=0.0.0.0:20002:79: forge opens port 20002 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 79 in its container.
  zones/code/forge/forge.container: PublishPort=0.0.0.0:20003:9418: forge opens port 20003 of this machine to the network: the port answers on every address of the machine, IPv4 and IPv6, not on 127.0.0.1 alone, and leads to port 9418 in its container.
`
	if out != want {
		t.Errorf("the dry run printed:\n%s\nwant:\n%s", out, want)
	}
}

// "hive check" with ports that are open to the network. Each must listen as
// its file says, the zone may listen on the network for exactly those, and
// everything that no file names fails as it always did.
func TestCheckWithOpenPorts(t *testing.T) {
	w := startOpen(t)
	out, errOut, status := w.hive("check")
	if status != 0 || errOut != "" {
		t.Errorf("status %d, stderr %q, stdout:\n%s", status, errOut, out)
	}
	testkit.Golden(t, "check-open", out)
	testkit.Wants(t, "the report", out,
		"ok    code/forge: its port 20000 answers on this machine itself (127.0.0.1) and on no other address\n",
		"ok    code/forge: its port 20001 is open to the network, as its file says (0.0.0.0): it answers on every address of this machine\n",
		"ok    code: nothing of the zone listens on an address that the home network can reach, apart from what its apps' files open to the network (port 20001 of forge, port 20002 of forge, port 20003 of forge)\n",
		// A zone that opens nothing is checked in the words it always was.
		"ok    web: nothing of the zone listens on an address that the home network can reach\n")

	// Inside the zone, every port is tried on the loopback, and each open
	// port on the machine's own address too, where it does listen: the
	// zone reaches none of them.
	testkit.Wants(t, "what ran in the zones", strings.Join(w.zones.commands(), "\n"),
		"2000: /usr/local/bin/hive probe tcp/127.0.0.1/22 tcp/127.0.0.1/20000 tcp/127.0.0.1/20001 tcp/127.0.0.1/20002 tcp/127.0.0.1/20003 udp/::1/22 tcp/192.0.2.15/22 tcp/192.0.2.15/20001 tcp/192.0.2.15/20002 tcp/192.0.2.15/20003 udp/2001:db8::15/22 tcp/192.168.7.1/80 path//run/hive dns/",
		"2001: /usr/local/bin/hive probe tcp/127.0.0.1/22 tcp/127.0.0.1/20100 udp/::1/22 tcp/192.0.2.15/22 udp/2001:db8::15/22 tcp/192.168.7.1/80 path//run/hive dns/")

	const (
		openPort   = "FAIL  code/forge: its port 20002 is open to the network, as its file says (0.0.0.0): it answers on every address of this machine\n"
		zoneOfOpen = "FAIL  code: nothing of the zone listens on an address that the home network can reach, apart from what its apps' files open to the network (port 20001 of forge, port 20002 of forge, port 20003 of forge)\n"
	)
	const nothing = "      Nothing listens on every address of this machine (0.0.0.0, or :: for IPv4 and IPv6 together) on port 20002: the port is not open to the network, and its file says that it is.\n"
	failing := []struct {
		name   string
		break_ func(w *world)
		says   []string
		not    []string
	}{
		{
			name:   "a port that its file opens does not listen",
			break_: func(w *world) { w.zones.listeners = without(w.zones.listeners, 20002) },
			says:   []string{openPort + nothing},
			not:    []string{"FAIL  code: nothing of the zone", "FAIL  web"},
		},
		{
			name: "a port that its file opens listens on the machine itself only",
			break_: func(w *world) {
				w.zones.listeners = append(without(w.zones.listeners, 20002), listener("127.0.0.1", 20002, codeID))
			},
			says: []string{openPort + nothing + "      The port has a socket of its own on 127.0.0.1: its file publishes it once, on every address.\n"},
			not:  []string{"FAIL  code: nothing of the zone"},
		},
		{
			name:   "a port that its file opens listens, and a connection to the machine's address is not accepted",
			break_: func(w *world) { w.zones.dials["192.0.2.15:20002"] = probe.Timeout },
			says:   []string{openPort + "      A connection to 192.0.2.15 port 20002 was not accepted: timeout.\n"},
		},
		{
			name: "a second socket on a port that its file opens, on one address of the network",
			break_: func(w *world) {
				w.zones.listeners = append(w.zones.listeners, look.Listener{Address: netip.MustParseAddr("2001:db8::15"), Port: 20002, UID: codeID})
			},
			says: []string{openPort + "      The port has a socket of its own on 2001:db8::15: its file publishes it once, on every address.\n",
				zoneOfOpen + "      The zone listens where the home network can reach it: TCP port 20002 on 2001:db8::15.\n"},
		},
		{
			name: "the number of an open port, over UDP",
			break_: func(w *world) {
				w.zones.listeners = append(w.zones.listeners, look.Listener{Address: netip.MustParseAddr("0.0.0.0"), Port: 20002, UID: codeID, UDP: true})
			},
			says: []string{zoneOfOpen + "      The zone listens where the home network can reach it: UDP port 20002 on 0.0.0.0.\n"},
			not:  []string{"FAIL  code/forge"},
		},
		{
			name:   "a port that no file opens listens on every address, next to those that a file opens",
			break_: func(w *world) { w.zones.listeners = append(w.zones.listeners, listener("0.0.0.0", 20004, codeID)) },
			says:   []string{zoneOfOpen + "      The zone listens where the home network can reach it: TCP port 20004 on 0.0.0.0.\n"},
			not:    []string{"FAIL  code/forge"},
		},
		{
			name: "a process in a container of the zone listens on the machine's address",
			break_: func(w *world) {
				w.zones.listeners = append(w.zones.listeners, listener("192.0.2.15", 9000, codeID*65536+1000))
			},
			says: []string{zoneOfOpen + "      The zone listens where the home network can reach it: TCP port 9000 on 192.0.2.15.\n"},
		},
		{
			// The app's other port, the one behind the web proxy: its file
			// says 127.0.0.1, and the app's open ports excuse nothing.
			name: "the port behind the web proxy listens on every address",
			break_: func(w *world) {
				w.zones.listeners = append(without(w.zones.listeners, 20000), listener("0.0.0.0", 20000, codeID))
			},
			says: []string{
				"FAIL  code/forge: its port 20000 answers on this machine itself (127.0.0.1) and on no other address\n      Nothing listens on 127.0.0.1 port 20000.\n      The port also listens on 0.0.0.0: the home network can reach the app without the web proxy, and its file does not say so. (A port that is meant to be open to the network is published on 0.0.0.0.)\n      A connection to 192.0.2.15 port 20000 was accepted: the port is open to the network.\n",
				zoneOfOpen + "      The zone listens where the home network can reach it: TCP port 20000 on 0.0.0.0.\n"},
		},
		{
			// A zone whose files open nothing: as before, in the same words.
			name:   "the app of the other zone listens on every address",
			break_: func(w *world) { w.zones.listeners = append(w.zones.listeners, listener("0.0.0.0", 20100, webID)) },
			says: []string{
				"FAIL  web/blog: its port 20100 answers on this machine itself (127.0.0.1) and on no other address\n",
				"FAIL  web: nothing of the zone listens on an address that the home network can reach\n      The zone listens where the home network can reach it: TCP port 20100 on 0.0.0.0.\n"},
			not: []string{"FAIL  code"},
		},
		{
			// What one zone's file opens is open for that zone alone.
			name:   "another zone listens on a port that this zone's file opens",
			break_: func(w *world) { w.zones.listeners = append(w.zones.listeners, listener("0.0.0.0", 20001, webID)) },
			says:   []string{"FAIL  web: nothing of the zone listens on an address that the home network can reach\n      The zone listens where the home network can reach it: TCP port 20001 on 0.0.0.0.\n"},
			not:    []string{"FAIL  code"},
		},
		{
			// Open to the network, not to the zones.
			name:   "the zone reaches its own open port on the machine's address",
			break_: func(w *world) { w.zones.verdicts["tcp/192.0.2.15/20001"] = probe.Open },
			says: []string{"FAIL  code: as the zone's user, this machine, the home network and hive's socket cannot be reached",
				"NOT REFUSED AS EXPECTED:\n        tcp/192.0.2.15/20001: open, want prohibited"},
			not: []string{"FAIL  web"},
		},
	}
	for _, tt := range failing {
		t.Run(tt.name, func(t *testing.T) {
			w := startOpen(t)
			tt.break_(w)
			out, _, status := w.hive("check")
			if status != 1 {
				t.Errorf("status %d, want 1", status)
			}
			testkit.Wants(t, "the report", out, tt.says...)
			testkit.Wants(t, "the report", out, " FAILED.\n")
			for _, not := range tt.not {
				if strings.Contains(out, not) {
					t.Errorf("the report says %q:\n%s", not, out)
				}
			}
		})
	}
}
