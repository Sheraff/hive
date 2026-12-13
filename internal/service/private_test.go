package service

import (
	"maps"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// A config with one private hostname, on a machine whose settings name the
// suffix: the Caddyfile has the snippet and the site of the wildcard name.
var privateConfig = map[string]string{
	"Caddyfile": `{
	order abort first
}

(private) {
	@private_elsewhere not vars {http.request.local.host} 100.64.0.2 fd7a:115c:a1e0::2
	abort @private_elsewhere
}

*.home.example.com {
	tls internal
	abort
}

import sites/*.caddy

http://, https:// {
	respond 403
}
`,
	"zones/home/notes/notes.container": "[Container]\nContainerName=notes\nImage=registry.example/notes:main\nPublishPort=127.0.0.1:20000:8080\n\n[Install]\nWantedBy=default.target\n",
	"zones/home/notes/proxy.caddy":     "notes.home.example.com {\n\timport private\n\treverse_proxy 127.0.0.1:20000\n}\n",
}

// aborted is the proxy's answer to a request that its "abort" ended.
func aborted() (int, string) { return probe.Closed, "the proxy gave no HTTP answer: EOF." }

// startPrivate runs the service on a machine where that config is in place,
// with the two Tailscale addresses of the snippet. The proxy answers the
// private hostname there, and ends the connection on the loopback.
func startPrivate(t *testing.T, config map[string]string) *world {
	t.Helper()
	dir := testkit.Config(t, config)
	d := desired(t, dir)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	w := startIn(t, dir, f, d)
	settings, err := os.ReadFile(w.server.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(w.server.SettingsPath, append(settings, "private = home.example.com\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	w.zones.apps = map[string]fakeApp{"notes": up}
	w.zones.listeners = []look.Listener{listener("127.0.0.1", 20000, 2000), listener("0.0.0.0", 22, 0)}
	w.zones.tailnet = []string{"100.64.0.2", "fd7a:115c:a1e0::2"}
	w.zones.sites["127.0.0.1:443 notes.home.example.com"] = aborted
	goodVerdicts(w.zones, w.desired)
	return w
}

// A private hostname has two checks: it answers on each Tailscale address
// that its site lists, and on the loopback the proxy ends the connection.
// "hive status" marks it.
func TestCheckPrivateHostname(t *testing.T) {
	w := startPrivate(t, privateConfig)
	out, errOut, status := w.hive("check")
	if status != 0 || errOut != "" {
		t.Errorf("status %d, stderr %q", status, errOut)
	}
	testkit.Golden(t, "check-private", out)
	slices.Sort(w.zones.asked)
	testkit.Lines(t, "what the proxy was asked", w.zones.asked, []string{
		"100.64.0.2:443 https notes.home.example.com",
		"127.0.0.1:443 https notes.home.example.com",
		"127.0.0.1:80 http " + unknownHost,
		"[fd7a:115c:a1e0::2]:443 https notes.home.example.com",
	})

	out, _, _ = w.hive("status")
	testkit.Wants(t, "hive status", out, "  20000  notes.home.example.com (private)\n")
	out, _, _ = w.hive("status", "--app", "notes")
	testkit.Wants(t, "hive status --app notes", out, "  hostnames  notes.home.example.com (private)\n")
	out, _, _ = w.hive("status", "--json")
	testkit.Wants(t, "hive status --json", strings.Join(strings.Fields(out), " "), `"hostnames": [ "notes.home.example.com" ], "privateHostnames": [ "notes.home.example.com" ],`)

	const served = "  home/notes: https://notes.home.example.com, a private hostname, answers on this machine's Tailscale addresses (port 443) with a valid certificate for its name"
	const refused = "  home/notes: https://notes.home.example.com is served on no other address: on 127.0.0.1 (port 443), after the TLS handshake, the proxy ends the connection without an HTTP answer\n"
	failing := []struct {
		name   string
		break_ func(w *world)
		says   []string
	}{
		{"Tailscale is down", func(w *world) { w.zones.tailnet = nil },
			[]string{"FAIL" + served + "\n      This machine has none of the addresses that the site lists (100.64.0.2, fd7a:115c:a1e0::2): Tailscale is down, or the snippet that the site begins with names addresses that are not this machine's. See: tailscale ip\n",
				"ok  " + refused}},
		{"one address of the two is not the machine's", func(w *world) { w.zones.tailnet = w.zones.tailnet[:1] },
			[]string{"ok  " + served + " (asked on 100.64.0.2)\n", " checks, all hold.\n"}},
		{"the site does not answer on a Tailscale address", func(w *world) { w.zones.sites["[fd7a:115c:a1e0::2]:443 notes.home.example.com"] = aborted },
			[]string{"FAIL" + served + "\n      On fd7a:115c:a1e0::2: The proxy gave no HTTP answer: EOF.\n", "ok  " + refused}},
		{"the app behind it does not answer", func(w *world) {
			w.zones.sites["100.64.0.2:443 notes.home.example.com"] = func() (int, string) { return 502, "" }
		},
			[]string{"FAIL" + served + "\n      On 100.64.0.2: The proxy answers with status 502: what it passes the requests to does not answer.\n"}},
		{"the site answers on the loopback", func(w *world) { delete(w.zones.sites, "127.0.0.1:443 notes.home.example.com") },
			[]string{"ok  " + served, "FAIL" + refused + "      The proxy answered with status 200: the private site is served on an address that is not a Tailscale address of this machine.\n"}},
		{"the loopback cannot be tried", func(w *world) {
			w.zones.sites["127.0.0.1:443 notes.home.example.com"] = func() (int, string) {
				return 0, "the proxy does not accept a connection on 127.0.0.1:443: connection refused."
			}
		}, []string{"FAIL" + refused + "      It could not be tried: the proxy does not accept a connection on 127.0.0.1:443: connection refused.\n"}},
	}
	for _, tt := range failing {
		t.Run(tt.name, func(t *testing.T) {
			w := startPrivate(t, privateConfig)
			tt.break_(w)
			goodVerdicts(w.zones, w.desired)
			out, _, _ := w.hive("check")
			testkit.Wants(t, "the report", out, tt.says...)
		})
	}
}

// A site under the suffix that does not begin with the snippet fails the
// check of the proxy's files, and is asked like every other site: that is
// how it is served.
func TestCheckPrivateHostnameWithoutTheSnippet(t *testing.T) {
	config := map[string]string{}
	for name, content := range privateConfig {
		config[name] = strings.Replace(content, "\timport private\n", "", 1)
	}
	w := startPrivate(t, config)
	out, _, status := w.hive("check")
	if status != 1 {
		t.Errorf("status %d, want 1", status)
	}
	testkit.Wants(t, "the report", out,
		"FAIL  proxy: Caddy accepts the proxy's files of the config, every hostname has one owner, and a hostname that no site has is refused\n"+
			"      zones/home/notes/proxy.caddy: the hostname notes.home.example.com is private (the settings have private = home.example.com), and its site does not begin by ending every connection that did not arrive on a Tailscale address of this machine: it would be served on every address.\n"+
			"      The block of a private site has the line \"import private\".",
		"  home/notes: https://notes.home.example.com answers on this machine (port 443) with a valid certificate for its name\n")
	out, _, _ = w.hive("status")
	testkit.Wants(t, "hive status", out, "notes.home.example.com (private)\n", "The proxy's files of the config have a problem, so the hostnames may not be right. See: hive check\n")
}

// Only the settings change, so the service must invalidate its cached
// reading of the same files before the next status and check.
func TestPrivateAliasAfterSettingsChange(t *testing.T) {
	const home, lab = "notes.home.example.com", "notes.lab.example.net"
	const site = "zones/home/notes/proxy.caddy"
	cfg := maps.Clone(privateConfig)
	cfg["Caddyfile"] += "\n*.lab.example.net {\n\ttls internal\n\tabort\n}\n"
	cfg[site] = strings.Replace(cfg[site], home, home+", "+lab, 1)
	w := startPrivate(t, cfg)
	w.zones.sites["127.0.0.1:443 "+lab] = aborted

	private := func() []string { return w.statusJSON("--app", "notes").Zones[0].Apps[0].PrivateHostnames }
	testkit.Lines(t, "before", private(), []string{home})
	settings, err := os.ReadFile(w.server.SettingsPath)
	if err != nil {
		t.Fatal(err)
	}
	updated := strings.Replace(string(settings), "private = home.example.com", "private = home.example.com lab.example.net", 1)
	if err := os.WriteFile(w.server.SettingsPath, []byte(updated), 0o644); err != nil {
		t.Fatal(err)
	}
	testkit.Lines(t, "after", private(), []string{home, lab})
	out, stderr, code := w.hive("check")
	if code != 0 || stderr != "" {
		t.Fatal(code, stderr, out)
	}
	for _, host := range []string{home, lab} {
		testkit.Wants(t, "private checks", out, "https://"+host+", a private hostname", "https://"+host+" is served on no other address")
	}
}
