package proxy_test

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/proxy"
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
// settings, the same files have no private hostname and no such rule.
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
			set := proxy.Set{Caddyfile: []byte(tt.caddyfile), Sites: []proxy.File{tt.site}, Private: "home.example.com"}
			picture := look(t, caddy(t), set)
			testkit.Lines(t, "problems", picture.Problems, tt.problems)
			if tt.sites != nil {
				testkit.Lines(t, "sites", describe(picture.Sites), tt.sites)
				testkit.Lines(t, "the private hostnames of the app", picture.PrivateOf("notes"), []string{"notes.home.example.com"})
			}
			set.Private = ""
			picture = look(t, caddy(t), set)
			testkit.Lines(t, "problems without a suffix", picture.Problems, nil)
			testkit.Lines(t, "the private hostnames of the app without a suffix", picture.PrivateOf("notes"), nil)
			if tt.public != nil {
				testkit.Lines(t, "sites without a suffix", describe(picture.Sites), tt.public)
			}
		})
	}
}
