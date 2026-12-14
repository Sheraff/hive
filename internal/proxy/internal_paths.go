package proxy

import (
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strings"

	"github.com/Sheraff/hive/internal/settings"
)

// Every app site must protect /internal before any handler can serve or
// rewrite a request. Check the routes themselves, including sites without a
// hostname, on separately bound listeners, and in the error handler chain.
func (c *config) internalProblems(base *config, private settings.PrivateDomains, source string) []string {
	var problems []string
	for _, s := range c.servers {
		// For a single hostless site Caddy can flatten the block into
		// the server's own routes. Only its very first rule can guard
		// the chain. Error handlers have a separate entry point.
		guarded := len(s.routes) > 0 && !s.routes[0].errorRoute && internalGuard(s.routes[0].abortMatch())
		for _, r := range s.added(base) {
			if r.denial() {
				continue
			}
			hosts := r.hosts()
			var restricted int
			for _, host := range hosts {
				if private.Suffix(host) != "" {
					restricted++
				}
			}
			block := r.route
			if sub := block.subroutes(); r.errorRoute && len(sub) == 1 && len(sub[0].subroutes()) > 0 {
				// Caddy wraps a handle_errors block in another subroute.
				block = sub[0]
			}
			where := strings.Join(hosts, ", ")
			if where == "" {
				where = "the catch-all site"
			}
			advice := `Put "import hive_internal" first in the site and "order abort first" in the Caddyfile's global options. Check the allowed remote_ip ranges.`
			if r.errorRoute {
				where = "the error handler for " + where
				advice = `Repeat the site's abort rule first inside handle_errors, for example "abort @outside_internal" with "import hive_internal" in the site.`
			}
			switch {
			case restricted > 0 && restricted < len(hosts):
				advice = `Split the public and private names into separate sites. Use "import private" for private names and "import hive_internal" for public ones.`
			case restricted > 0:
				// Private sites require the stronger, whole-site guard.
				if only := block.only(); len(r.Match) == 1 && len(only) > 0 && !slices.ContainsFunc(only, outsideTailnet) {
					continue
				}
				advice = `Begin with the Tailscale address restriction from "import private".`
			case (!r.errorRoute && guarded) || internalGuard(block.firstAbort()):
				continue
			}
			problem := fmt.Sprintf("%s: %s (%s) must protect /internal and /internal/* before serving requests. %s See hive help routes.", source, where, s.key, advice)
			if !slices.Contains(problems, problem) {
				problems = append(problems, problem)
			}
		}
	}
	return problems
}

// A site whose sole response is an unconditional refusal needs no guard.
func (r route) denial() bool {
	// Caddy can wrap the owner's catch-all in a subroute when the first
	// named site is added. Logging the refusal still serves no requests.
	for len(r.Handle) > 0 && r.Handle[0].Handler == "log_append" {
		r.Handle = r.Handle[1:]
	}
	if len(r.Handle) != 1 {
		return false
	}
	h := r.Handle[0]
	if h.Handler == "subroute" {
		return len(h.Routes) == 1 && len(h.Routes[0].Match) == 0 && h.Routes[0].denial()
	}
	return h.Handler == "static_response" && (h.Abort || refuses(&r))
}

// firstAbort returns the one matcher set of a site's leading abort.
// The same shape is used for both private sites and internal paths.
func (r route) firstAbort() map[string]json.RawMessage {
	if sub := r.subroutes(); len(sub) > 0 {
		return sub[0].abortMatch()
	}
	return nil
}

func (r route) subroutes() []route {
	if len(r.Handle) != 1 || r.Handle[0].Handler != "subroute" {
		return nil
	}
	return r.Handle[0].Routes
}

func (r route) abortMatch() map[string]json.RawMessage {
	if len(r.Handle) != 1 || r.Handle[0].Handler != "static_response" || !r.Handle[0].Abort || len(r.Match) != 1 {
		return nil
	}
	return r.Match[0]
}

// Require exactly both paths and one negated remote_ip matcher. Additional
// conditions could let some requests through. Use the actual peer address,
// never a value derived from client-supplied headers.
func internalGuard(match map[string]json.RawMessage) bool {
	var paths []string
	if len(match) != 2 || json.Unmarshal(match["path"], &paths) != nil ||
		len(paths) != 2 || !slices.Contains(paths, "/internal") || !slices.Contains(paths, "/internal/*") {
		return false
	}
	var not []map[string]map[string][]string
	if json.Unmarshal(match["not"], &not) != nil || len(not) != 1 || len(not[0]) != 1 || len(not[0]["remote_ip"]) != 1 {
		return false
	}
	ranges := not[0]["remote_ip"]["ranges"]
	return len(ranges) > 0 && !slices.ContainsFunc(ranges, func(s string) bool { return !internalSource(s) })
}

var loopback = []netip.Prefix{netip.MustParsePrefix("127.0.0.0/8"), netip.MustParsePrefix("::1/128")}
var privateNetworks = []netip.Prefix{
	netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("172.16.0.0/12"),
	netip.MustParsePrefix("192.168.0.0/16"), netip.MustParsePrefix("fd00::/8"),
}

// Hive cannot infer the actual LAN. The owner chooses its subnets. Check
// that the entire prefix fits and reject blanket private network ranges.
func internalSource(s string) bool {
	p, err := netip.ParsePrefix(s)
	if err != nil {
		a, err := netip.ParseAddr(s)
		if err != nil || a.Zone() != "" {
			return false
		}
		p = netip.PrefixFrom(a, a.BitLen())
	}
	for _, block := range privateNetworks {
		if p.Bits() > block.Bits() && block.Contains(p.Addr()) {
			return true
		}
	}
	within := func(block netip.Prefix) bool {
		return p.Bits() >= block.Bits() && block.Contains(p.Addr())
	}
	return slices.ContainsFunc(loopback, within) || slices.ContainsFunc(tailnet, within)
}
