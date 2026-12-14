package proxy_test

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/testkit"
)

// The Caddyfile of a machine with private hostnames: "order abort first",
// the snippet with the machine's Tailscale addresses, and the site of the
// wildcard name. The addresses are invented.
const privateCaddyfile = `{
	admin off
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
`

var (
	// A private site as it must be, and the same without the snippet.
	notes = app("notes", "notes.home.example.com {\n\timport private\n\treverse_proxy 127.0.0.1:20000\n}\n")
	open  = app("notes", "notes.home.example.com {\n\treverse_proxy 127.0.0.1:20000\n}\n")
)

// Every site under the private suffix begins by ending the connections that
// did not arrive on a Tailscale address, wherever its block is written, and
// the Caddyfile has the site of the wildcard name. Without a suffix in the
// settings, the same files count as public and need the internal path rule.
func TestPrivateHostnames(t *testing.T) {
	const advice = "\nThe block of a private site has the line \"import private\". The Caddyfile holds that snippet, and in its global options the line \"order abort first\", which puts the snippet's line before every other line of a site:\n" + proxy.PrivateSnippet
	const notFirst = "the hostname %s is private (the settings have private = home.example.com), and its site does not begin by ending every connection that did not arrive on a Tailscale address of this machine: it would be served on every address."
	// The snippet's line comes after "redir" and "handle" here.
	unordered := strings.Replace(privateCaddyfile, "\torder abort first\n", "", 1) + "\nstatus.home.example.com {\n\timport private\n\tredir /old /new\n\trespond \"up\"\n}\n"
	tests := []struct {
		name      string
		caddyfile string
		site      proxy.File
		sites     []string // with the suffix
		problems  []string
		public    []string // the same files without it
	}{
		{
			name:      "a private site",
			caddyfile: privateCaddyfile,
			site:      notes,
			sites: []string{
				"*.home.example.com: Caddyfile, port 443, https, internal certificate, private, on ",
				"notes.home.example.com: notes, port 443, https, public certificate, private, on 100.64.0.2 fd7a:115c:a1e0::2",
			},
			public: []string{
				"*.home.example.com: Caddyfile, port 443, https, internal certificate",
				"notes.home.example.com: notes, port 443, https, public certificate",
			},
		},
		{
			name:      "without the snippet",
			caddyfile: privateCaddyfile,
			site:      open,
			problems:  []string{"zones/main/notes/proxy.caddy: " + strings.Replace(notFirst, "%s", "notes.home.example.com", 1) + advice},
		},
		{
			name:      "the snippet is not the first thing, in an app's file and in the Caddyfile",
			caddyfile: unordered,
			site:      app("notes", "notes.home.example.com {\n\timport private\n\thandle {\n\t\treverse_proxy 127.0.0.1:20000\n\t}\n}\n"),
			problems: []string{
				"zones/main/notes/proxy.caddy: " + strings.Replace(notFirst, "%s", "notes.home.example.com", 1),
				"Caddyfile: " + strings.Replace(notFirst, "%s", "status.home.example.com", 1) + advice,
			},
		},
		{
			name:      "an address that is not Tailscale's",
			caddyfile: privateCaddyfile,
			site:      app("notes", "notes.home.example.com {\n\t@elsewhere not vars {http.request.local.host} 100.64.0.2 192.168.1.10 127.0.0.1\n\tabort @elsewhere\n\treverse_proxy 127.0.0.1:20000\n}\n"),
			problems:  []string{"zones/main/notes/proxy.caddy: the site of the private hostname notes.home.example.com is also served on 192.168.1.10, 127.0.0.1, which is no Tailscale address (100.64.0.0/10, fd7a:115c:a1e0::/48): more than the tailnet would reach it. Its restriction lists the Tailscale addresses of this machine and no other (tailscale ip)."},
		},
		{
			name:      "no site of the wildcard name",
			caddyfile: strings.Replace(privateCaddyfile, "*.home.example.com {\n\ttls internal\n\tabort\n}\n\n", "", 1),
			site:      notes,
			problems:  []string{"Caddyfile: it has no site for *.home.example.com, and the config has private hostnames (notes.home.example.com): Caddy would ask a public authority for a certificate for each of them. Add the site *.home.example.com to the Caddyfile: it has the one certificate of the private names, and its line \"abort\" refuses the private names that no app has."},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			set := proxy.Set{Caddyfile: []byte(tt.caddyfile), Sites: []proxy.File{tt.site}, Private: []string{"home.example.com"}}
			picture := look(t, caddy(t), set)
			testkit.Lines(t, "problems", picture.Problems, tt.problems)
			if tt.sites != nil {
				testkit.Lines(t, "sites", describe(picture.Sites), tt.sites)
				testkit.Lines(t, "the private hostnames of the app", picture.PrivateOf("notes"), []string{"notes.home.example.com"})
			}
			set.Private = nil
			picture = look(t, caddy(t), set)
			if len(picture.Problems) != 1 || !strings.Contains(picture.Problems[0], "import hive_internal") {
				t.Errorf("without a suffix, want a missing internal path guard, got %v", picture.Problems)
			}
			testkit.Lines(t, "the private hostnames of the app without a suffix", picture.PrivateOf("notes"), nil)
			if tt.public != nil {
				testkit.Lines(t, "sites without a suffix", describe(picture.Sites), tt.public)
			}
		})
	}
}

func TestPrivateSuffixes(t *testing.T) {
	const home, lab = "notes.home.example.com", "notes.lab.example.net"
	const second = "*.lab.example.net {\n\ttls internal\n\tabort\n}\n"
	const aliases = home + ", " + lab + " {\n\timport private\n\treverse_proxy 127.0.0.1:20000\n}\n"
	const public = "notlab.example.net {\n\trespond 404\n}\n"
	set := proxy.Set{
		Caddyfile: []byte(privateCaddyfile + second),
		Sites:     []proxy.File{app("notes", aliases+public)},
		Private:   []string{"home.example.com", "lab.example.net", "unused.example.org"},
	}
	picture := look(t, proxytest.Adapt, set)
	testkit.Lines(t, "problems", picture.Problems, nil)
	testkit.Lines(t, "all names", picture.Of("notes"), []string{home, lab, "notlab.example.net"})
	testkit.Lines(t, "private names", picture.PrivateOf("notes"), []string{home, lab})
	served, err := proxy.Served(set, proxytest.Adapt)
	if err != nil {
		t.Fatal(err)
	}
	testkit.Lines(t, "private names already served", served.PrivateOf(""), []string{"*.home.example.com", "*.lab.example.net", home, lab})

	// New private names are never resolved. Installed private names must
	// also stay out of public DNS even if the installed set has no settings.
	for _, have := range []*proxy.Picture{nil, {Sites: []proxy.Site{{Host: home, Cert: proxy.Public}, {Host: lab, Cert: proxy.Public}}}} {
		var asked []string
		problems, _ := proxy.Hostnames(picture, have, func(host string) ([]string, error) {
			asked = append(asked, host)
			return []string{"192.0.2.1"}, nil
		})
		testkit.Lines(t, "DNS problems", problems, nil)
		testkit.Lines(t, "public DNS lookups", asked, []string{"notlab.example.net"})
	}

	for _, test := range []struct{ name, caddyfile, site, problem string }{
		{"missing second wildcard", privateCaddyfile, aliases, "no site for *.lab.example.net, and the config has private hostnames (" + lab + ")"},
		{"missing first wildcard", strings.Replace(privateCaddyfile, "*.home.example.com", "*.lab.example.net", 1), aliases, "no site for *.home.example.com, and the config has private hostnames (" + home + ")"},
		{"HTTP wildcard", privateCaddyfile + "http://*.lab.example.net {\n\tabort\n}\n", aliases, "wildcard site for *.lab.example.net only serves HTTP"},
		{"HTTP wildcard on alternate port", privateCaddyfile + "http://*.lab.example.net:8080 {\n\tabort\n}\n", aliases, "wildcard site for *.lab.example.net only serves HTTP"},
		{"second site unguarded", privateCaddyfile + second, string(notes.Content) + lab + " {\n\trespond 200\n}\n", "the hostname " + lab + " is private"},
		{"apex unguarded", privateCaddyfile + second, "lab.example.net {\n\trespond 200\n}\n", "the hostname lab.example.net is private"},
		{"deep name unguarded", privateCaddyfile + second, "deep." + lab + " {\n\trespond 200\n}\n", "the hostname deep." + lab + " is private"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bad := proxy.Set{Caddyfile: []byte(test.caddyfile), Sites: []proxy.File{app("notes", test.site)}, Private: set.Private}
			problems := look(t, proxytest.Adapt, bad).Problems
			if len(problems) != 1 || !strings.Contains(problems[0], test.problem) {
				t.Errorf("problems %v, want one with %q", problems, test.problem)
			}
		})
	}
}

// A wildcard can serve a certificate supplied by the owner even with
// automatic HTTPS disabled. Only adapt these synthetic paths.
func TestPrivateWildcardExplicitTLS(t *testing.T) {
	set := proxy.Set{Private: []string{"lab.example.net"}, Caddyfile: []byte(
		"{\n\tauto_https off\n}\n*.lab.example.net {\n\ttls /example/cert.pem /example/key.pem\n\tabort\n}\nhttp://, https:// {\n\trespond 403\n}\n")}
	picture := look(t, caddy(t), set)
	testkit.Lines(t, "problems", picture.Problems, nil)
	testkit.Lines(t, "wildcard", describe(picture.Sites), []string{"*.lab.example.net: Caddyfile, port 443, https, own certificate, private, on "})
}
