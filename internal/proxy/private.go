package proxy

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

// Private hostnames are for the devices of the tailnet only. They are the
// names under one suffix, the setting "private" of hive's settings, and
// their DNS answer is this machine's Tailscale address. Caddy listens on
// every address of the machine, so the site of a private hostname must
// itself end every connection that did not arrive on a Tailscale address:
// it begins with the snippet below, which the owner's Caddyfile holds.
//
// hive checks that every site under the suffix begins that way, as Caddy's
// JSON shows it, that the addresses are Tailscale's, and that the Caddyfile
// has the site of the wildcard name, which has the one certificate of the
// private names. It installs none of this.

// PrivateSnippet is the snippet as it is written in a Caddyfile. Its line
// "abort" comes before every other line of a site only when the Caddyfile's
// global options have "order abort first".
const PrivateSnippet = `    (private) {
        @private_elsewhere not vars {http.request.local.host} <this machine's Tailscale addresses>
        abort @private_elsewhere
    }`

// Tailscale's ranges: every address of a tailnet is in one of the two.
var tailnet = []netip.Prefix{netip.MustParsePrefix("100.64.0.0/10"), netip.MustParsePrefix("fd7a:115c:a1e0::/48")}

// under reports whether a hostname is private: the suffix itself, or a name
// under it.
func under(host, suffix string) bool {
	return suffix != "" && (host == suffix || strings.HasSuffix(host, "."+suffix))
}

// only returns the addresses of the restriction that a site begins with:
// the first route of its block ends every connection that did not arrive on
// one of them. It is recognised as the snippet comes out of Caddy, and in
// no other spelling: a route whose one handler is "abort", and whose one
// condition is "not vars {http.request.local.host} <addresses>". Nil: the
// site does not begin with it.
func (r route) only() []string {
	if len(r.Handle) != 1 || r.Handle[0].Handler != "subroute" || len(r.Handle[0].Routes) == 0 {
		return nil
	}
	first := r.Handle[0].Routes[0]
	if len(first.Handle) != 1 || first.Handle[0].Handler != "static_response" || !first.Handle[0].Abort || len(first.Match) != 1 || len(first.Match[0]) != 1 {
		return nil
	}
	var not []map[string]map[string][]string
	if json.Unmarshal(first.Match[0]["not"], &not) != nil || len(not) != 1 || len(not[0]) != 1 || len(not[0]["vars"]) != 1 {
		return nil
	}
	return not[0]["vars"]["{http.request.local.host}"]
}

// privateProblems says what is wrong with the sites under the private
// suffix. sources names the file of each app, for the messages.
func (p *Picture) privateProblems(suffix string, sources map[string]string) []string {
	var problems, names []string
	wildcard, open := false, false
	say := func(problem string) { // a hostname on two ports is said once
		if !slices.Contains(problems, problem) {
			problems = append(problems, problem)
		}
	}
	for _, s := range p.Sites {
		if !s.Private {
			continue
		}
		if s.App == "" && s.Host == "*."+suffix {
			// The site of the wildcard name is the Caddyfile's own.
			wildcard = true
			continue
		}
		if !slices.Contains(names, s.Host) {
			names = append(names, s.Host)
		}
		var outside []string
		for _, address := range s.Only {
			if a, err := netip.ParseAddr(address); err != nil || !(tailnet[0].Contains(a) || tailnet[1].Contains(a)) {
				outside = append(outside, address)
			}
		}
		switch {
		case len(s.Only) == 0:
			say(fmt.Sprintf("%s: the hostname %s is private (the settings have private = %s), and its site does not begin by ending every connection that did not arrive on a Tailscale address of this machine: it would be served on every address.", sources[s.App], s.Host, suffix))
			open = true
		case len(outside) > 0:
			say(fmt.Sprintf("%s: the site of the private hostname %s is also served on %s, which is no Tailscale address (100.64.0.0/10, fd7a:115c:a1e0::/48): more than the tailnet would reach it. Its restriction lists the Tailscale addresses of this machine and no other (tailscale ip).", sources[s.App], s.Host, strings.Join(outside, ", ")))
		}
	}
	if open {
		// How to write it: once, with the last problem of a site.
		problems[len(problems)-1] += "\nThe block of a private site has the line \"import private\". The Caddyfile holds that snippet, and in its global options the line \"order abort first\", which puts the snippet's line before every other line of a site:\n" + PrivateSnippet
	}
	if len(names) > 0 && !wildcard {
		problems = append(problems, fmt.Sprintf("Caddyfile: it has no site for *.%s, and the config has private hostnames (%s): Caddy would ask a public authority for a certificate for each of them. Add the site *.%s to the Caddyfile: it has the one certificate of the private names, and its line \"abort\" refuses the private names that no app has.", suffix, strings.Join(names, ", "), suffix))
	}
	return problems
}
