//go:build vm

package vm

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/testkit"
)

func TestPrivateSuffixes(t *testing.T) {
	chain(t, step{"a machine with its apps", installed},
		step{"one private suffix", privateNames},
		step{"two private suffixes for one app", privateSuffixes})
}

// What the owner of a machine with private hostnames has in the Caddyfile,
// before the import line: the snippet with the machine's Tailscale
// addresses, and the site of the wildcard name, which has the one
// certificate of the private names (here from Caddy's own authority).
const privateBlocks = `(private) {
	@private_elsewhere not vars {http.request.local.host} 100.64.0.2 fd7a:115c:a1e0::2
	abort @private_elsewhere
}

*.home.example.com {
	tls internal
	abort
}

`

// A private hostname of the app site. Its block has no "tls internal" of
// its own: the certificate is the wildcard site's. It leads to the app's
// second server, which writes every request it gets to the app's output.
const privateSite = `
site.home.example.com {
	import private
	reverse_proxy 127.0.0.1:20101
}
`

// Private hostnames: the settings name a suffix, and a site under it is
// served on the machine's Tailscale addresses only. A network device with
// two addresses of Tailscale's ranges stands for Tailscale.
//
// What is shown: "hive apply" takes the new name without asking the DNS
// about it (it resolves nowhere here), "hive check" asks it both ways, and
// Caddy really ends a connection that arrived on any other address, the
// loopback, the machine's own and the one a visitor reaches, before the
// app sees a request. Then the same site without the snippet is refused.
func privateNames(t *testing.T, m *machine) {
	const site = "zones/beta/site/proxy.caddy"
	m.must(t, `ip link add tailscale0 type dummy && ip link set tailscale0 up
ip addr add 100.64.0.2/32 dev tailscale0 && ip -6 addr add fd7a:115c:a1e0::2/128 dev tailscale0 nodad
echo 'private = home.example.com' >>/etc/hive/hive.conf`)
	m.edit(t, "Caddyfile", func(s string) string {
		s = strings.Replace(s, "\tacme_ca https://127.0.0.1:1/directory\n", "\tacme_ca https://127.0.0.1:1/directory\n\torder abort first\n", 1)
		return strings.Replace(s, "import sites/*.caddy\n", privateBlocks+"import sites/*.caddy\n", 1)
	})
	m.edit(t, site, func(s string) string { return s + privateSite })
	m.sendConfig(t)
	began := time.Now()
	out := m.applyOK(t)
	t.Logf("hive apply with a private hostname (%.1f s, its checks included):\n%s", time.Since(began).Seconds(), out)
	testkit.Wants(t, "hive apply with a private hostname", out,
		"proxy: replace /etc/caddy/Caddyfile: its content differs",
		"proxy: replace /etc/caddy/sites/site.caddy: its content differs",
		"Checking. 2 hostnames are new to the proxy (*.home.example.com, site.home.example.com): Caddy gets up to a minute to obtain a certificate.")
	wantsNot(t, "hive apply with a private hostname", out, "alpha: ", "beta: ", "--no-dns-check")

	out, status := m.sh(asOwner + `owner hive check; owner hive list --zone beta`)
	if status != 0 {
		t.Errorf("hive check with a private hostname: status %d\n%s", status, out)
	}
	testkit.Wants(t, "hive check and hive list", out,
		"ok    beta/site: https://site.home.example.com, a private hostname, answers on this machine's Tailscale addresses (port 443) with a valid certificate for its name (asked on 100.64.0.2, fd7a:115c:a1e0::2)\n",
		"ok    beta/site: https://site.home.example.com is served on no other address: on 127.0.0.1 (port 443), after the TLS handshake, the proxy ends the connection without an HTTP answer\n",
		"ok    beta/site: https://site.hive.test answers on this machine (port 443) with a valid certificate for its name\n",
		"site.hive.test,site.home.example.com (private),www.site.hive.test\n")

	// The same request on five addresses, each for a path of its own. curl
	// says the status of the answer, or 000 and why it has none: 52 is "the
	// server ended the connection without an answer", after the handshake.
	nonce := time.Now().UnixNano()
	out = m.must(t, asOwner+visitor+fmt.Sprintf(`
ask() {
	local address=$1 from=$2; shift 2
	echo "$from $("$@" curl -s -m 5 --http1.1 -o /dev/null -w '%%{http_code} %%{exitcode}' --resolve "site.home.example.com:443:$address" https://site.home.example.com/seen-%[1]d-$from)"
}
ask 100.64.0.2 tailnet
ask '[fd7a:115c:a1e0::2]' tailnet6
ask 127.0.0.1 loopback
ask %[2]s own-address
ask %[3]s.1 visitor ip netns exec visitor
for try in $(seq 1 25); do
	lines=$(owner hive logs --app site -n 200 2>&1 | grep -F "GET /seen-%[1]d-")
	[ "$(echo "$lines" | grep -c .)" -ge 2 ] && break
	sleep 0.2
done
echo "$lines"
`, nonce, m.address, visitorNet))
	t.Log("the private hostname, asked on five addresses, and what the app saw:\n" + out)
	// The app answers 404: it has no such file, and wrote the request down.
	testkit.Wants(t, "the private hostname on the Tailscale addresses", out, "tailnet 404 0\n", "tailnet6 404 0\n",
		fmt.Sprintf("GET /seen-%d-tailnet\n", nonce), fmt.Sprintf("GET /seen-%d-tailnet6", nonce))
	for _, from := range []string{"loopback", "own-address", "visitor"} {
		if !regexp.MustCompile(`(?m)^` + from + ` 000 52$`).MatchString(out) {
			t.Errorf("the private hostname, asked from %s, was not ended without an answer:\n%s", from, out)
		}
		if strings.Contains(out, fmt.Sprintf("GET /seen-%d-%s", nonce, from)) {
			t.Errorf("THE APP SAW the request from %s:\n%s", from, out)
		}
	}

	// Without the snippet the site would answer everywhere: refused, and
	// nothing is installed.
	applied, err := os.ReadFile(filepath.Join(m.config, site))
	if err != nil {
		t.Fatal(err)
	}
	m.edit(t, site, func(s string) string { return strings.Replace(s, "\timport private\n", "", 1) })
	m.sendConfig(t)
	out, status = m.apply()
	if status != 1 {
		t.Errorf("hive apply with a private site that lacks the snippet: status %d, want 1", status)
	}
	testkit.Wants(t, "hive apply with a private site that lacks the snippet", out,
		"REFUSED   HOST   Nothing was changed.",
		"zones/beta/site/proxy.caddy: the hostname site.home.example.com is private (the settings have private = home.example.com), and its site does not begin by ending every connection that did not arrive on a Tailscale address of this machine: it would be served on every address.",
		"The block of a private site has the line \"import private\".")
	if got := m.must(t, `grep -c 'import private' /etc/caddy/sites/site.caddy`); got != "1" {
		t.Errorf("the installed file of the app site was changed by an apply that was refused")
	}
	// The working copy is as it was applied, for whatever comes after.
	if err := os.WriteFile(filepath.Join(m.config, site), applied, 0o644); err != nil {
		t.Fatal(err)
	}
}

// Keep the first route in service while the owner adds an alias under a
// second wildcard. Neither an unguarded alias nor a missing wildcard can
// borrow the protection of the first hostname.
func privateSuffixes(t *testing.T, m *machine) {
	const site = "zones/beta/site/proxy.caddy"
	const first, second = "site.home.example.com", "site.lab.example.net"
	const installed = "sha256sum /etc/caddy/Caddyfile /etc/caddy/sites/site.caddy"
	before := m.must(t, installed)
	started := m.started(t, "beta", "site")
	m.must(t, `sed -i 's/^private = home.example.com$/& lab.example.net/' /etc/hive/hive.conf`)
	reject := func(reason string) {
		t.Helper()
		m.sendConfig(t)
		for _, cmd := range []string{"validate", "apply --all"} {
			out, code := m.sh(asOwner + "owner hive " + cmd)
			if code != 1 || !strings.Contains(out, reason) {
				t.Fatalf("%s: expected refusal with %q, got %d: %s", cmd, reason, code, out)
			}
		}
		if got := m.must(t, installed); got != before {
			t.Fatal("a refused change replaced installed proxy files")
		}
	}

	alias := strings.Replace(privateSite, first, second, 1)
	m.edit(t, site, func(s string) string { return s + alias })
	reject("no site for *.lab.example.net, and the config has private hostnames (" + second + ")")
	m.edit(t, "Caddyfile", func(s string) string {
		return s + "\n*.lab.example.net {\n\ttls internal\n\tabort\n}\n"
	})
	unguarded := strings.Replace(alias, "\timport private\n", "", 1)
	m.edit(t, site, func(s string) string { return strings.Replace(s, alias, unguarded, 1) })
	reject("the hostname " + second + " is private")

	// Both concrete names now share the same guarded app block.
	m.edit(t, site, func(s string) string {
		return strings.Replace(strings.TrimSuffix(s, unguarded), first, first+", "+second, 1)
	})
	m.sendConfig(t)
	m.must(t, asOwner+"owner hive validate")
	m.applyOK(t)
	list := m.must(t, asOwner+"owner hive list --app site")
	raw := m.must(t, asOwner+"owner hive status --app site --json")
	var status look.Status
	if err := json.Unmarshal([]byte(raw), &status); err != nil || len(status.Zones) != 1 || len(status.Zones[0].Apps) != 1 ||
		!slices.Equal(status.Zones[0].Apps[0].PrivateHostnames, []string{first, second}) {
		t.Fatalf("expected just the two private hostnames in status: %s", raw)
	}
	checks := m.must(t, asOwner+"owner hive check")
	for _, host := range []string{first, second} {
		testkit.Wants(t, "private alias", list, host+" (private)")
		diagnoseJSON(t, m, "site --host "+host+" --path /hostname", 0, `"host": "`+host+`"`, `"private": true`, `"status": 200`)
		testkit.Wants(t, "host checks", checks,
			"https://"+host+", a private hostname, answers on this machine's Tailscale addresses",
			"https://"+host+" is served on no other address: on 127.0.0.1")
	}
	testkit.Wants(t, "public route", checks, "https://site.hive.test answers on this machine")
	if m.started(t, "beta", "site") != started {
		t.Fatal("adding the private alias restarted the app")
	}
}
