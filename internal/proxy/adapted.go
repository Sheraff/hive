package proxy

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/settings"
)

// What follows reads the JSON that "caddy adapt" prints: Caddy's native
// config. Only the few fields hive needs are named.

type adapted struct {
	Apps struct {
		HTTP struct {
			HTTPPort  int                        `json:"http_port"`
			HTTPSPort int                        `json:"https_port"`
			Servers   map[string]json.RawMessage `json:"servers"`
		} `json:"http"`
		TLS struct {
			Automation struct {
				Policies []policy `json:"policies"`
			} `json:"automation"`
		} `json:"tls"`
	} `json:"apps"`
}

// policy says how the certificates of some hostnames are obtained. Without
// subjects it is for every hostname that no other policy names.
type policy struct {
	Subjects []string `json:"subjects"`
	Issuers  []struct {
		Module string `json:"module"`
	} `json:"issuers"`
}

type server struct {
	Listen []string          `json:"listen"`
	Routes []json.RawMessage `json:"routes"`
	Errors struct {
		Routes []json.RawMessage `json:"routes"`
	} `json:"errors"`
	TLSPolicies    []json.RawMessage `json:"tls_connection_policies"`
	AutomaticHTTPS struct {
		Disable             bool     `json:"disable"`
		DisableCertificates bool     `json:"disable_certificates"`
		Skip                []string `json:"skip"`
		SkipCertificates    []string `json:"skip_certificates"`
	} `json:"automatic_https"`
}

// route is one entry of a server's list: when a request matches, its
// handlers answer.
type route struct {
	Match  []map[string]json.RawMessage `json:"match"`
	Handle []handler                    `json:"handle"`
}

type handler struct {
	Handler string `json:"handler"`
	// subroute
	Routes []route `json:"routes"`
	// static_response; Caddy writes the status as a number or as text.
	// Abort: it ends the connection without an answer.
	StatusCode json.RawMessage `json:"status_code"`
	Abort      bool            `json:"abort"`
}

// config is one adapted set, as far as hive reads it.
type config struct {
	httpPort, httpsPort int
	servers             []parsedServer // sorted by name
	policies            []policy
}

type parsedServer struct {
	name string
	server
	// key names the server by where it listens: the same in two sets that
	// differ by one app's file.
	key    string
	routes []parsedRoute
}

type parsedRoute struct {
	route
	errorRoute bool // a separate chain, for handle_errors
	// same is the route as Caddy wrote it, with its keys in order: two
	// routes are the same route when this is equal.
	same string
}

func parse(raw []byte) (*config, error) {
	var a adapted
	if err := json.Unmarshal(raw, &a); err != nil {
		return nil, err
	}
	c := &config{httpPort: a.Apps.HTTP.HTTPPort, httpsPort: a.Apps.HTTP.HTTPSPort, policies: a.Apps.TLS.Automation.Policies}
	if c.httpPort == 0 {
		c.httpPort = 80
	}
	if c.httpsPort == 0 {
		c.httpsPort = 443
	}
	for name, rawServer := range a.Apps.HTTP.Servers {
		s := parsedServer{name: name}
		if err := json.Unmarshal(rawServer, &s.server); err != nil {
			return nil, fmt.Errorf("server %s: %w", name, err)
		}
		listen := append([]string{}, s.Listen...)
		slices.Sort(listen)
		s.key = strings.Join(listen, " ")
		for i, rawRoute := range append(s.Routes, s.Errors.Routes...) {
			r := parsedRoute{errorRoute: i >= len(s.Routes)}
			if err := json.Unmarshal(rawRoute, &r.route); err != nil {
				return nil, fmt.Errorf("server %s: %w", name, err)
			}
			// Through "any" and back: the keys come out sorted.
			var plain any
			if err := json.Unmarshal(rawRoute, &plain); err != nil {
				return nil, err
			}
			ordered, err := json.Marshal(plain)
			if err != nil {
				return nil, err
			}
			r.same = string(ordered)
			if r.errorRoute {
				r.same = "error " + r.same
			}
			s.routes = append(s.routes, r)
		}
		c.servers = append(c.servers, s)
	}
	slices.SortFunc(c.servers, func(a, b parsedServer) int { return cmp.Compare(a.name, b.name) })
	return c, nil
}

// hosts returns the hostnames a route answers to. None: it answers to all.
func (r route) hosts() []string {
	var out []string
	for _, set := range r.Match {
		raw, has := set["host"]
		if !has {
			continue
		}
		var hosts []string
		if json.Unmarshal(raw, &hosts) != nil {
			continue
		}
		for _, h := range hosts {
			if h = strings.ToLower(h); !slices.Contains(out, h) {
				out = append(out, h)
			}
		}
	}
	return out
}

// listens returns the port a server listens on, and the address when its
// config names one. A server on several addresses is described by the first.
func (s parsedServer) listens() (bind string, port int) {
	for _, address := range s.Listen {
		// "tcp/[::1]:443", ":443", "127.0.0.1:8080"
		if i := strings.LastIndex(address, "/"); i >= 0 {
			address = address[i+1:]
		}
		i := strings.LastIndex(address, ":")
		if i < 0 {
			continue
		}
		p, err := strconv.Atoi(address[i+1:])
		if err != nil {
			continue
		}
		return strings.Trim(address[:i], "[]"), p
	}
	return "", 0
}

func (s parsedServer) on(port int) bool {
	return slices.ContainsFunc(s.Listen, func(address string) bool {
		return strings.HasSuffix(address, ":"+strconv.Itoa(port))
	})
}

// added returns the routes introduced by an app's file, including those
// without a hostname. Only subtract identical routes on the same listener.
func (s parsedServer) added(without *config) []parsedRoute {
	if without == nil {
		return s.routes
	}
	known := map[string]int{}
	for _, other := range without.servers {
		if other.key == s.key {
			for _, r := range other.routes {
				known[r.same]++
			}
		}
	}
	var routes []parsedRoute
	for _, r := range s.routes {
		if known[r.same] > 0 {
			known[r.same]--
			continue
		}
		routes = append(routes, r)
	}
	return routes
}

// sites lists the hostnames of the config, as the app's. With without, only
// the hostnames of the routes that without does not have are listed: those
// that came with the app's file.
func (c *config) sites(app string, without *config, private settings.PrivateDomains) []Site {
	var out []Site
	for _, s := range c.servers {
		bind, port := s.listens()
		for _, r := range s.added(without) {
			if r.errorRoute {
				continue
			}
			for _, host := range r.hosts() {
				site := Site{Host: host, App: app, Port: port, Bind: bind}
				// Explicit TLS policies can serve a certificate even with
				// automatic HTTPS disabled.
				site.TLS = port != c.httpPort && !slices.Contains(s.AutomaticHTTPS.Skip, host) &&
					(!s.AutomaticHTTPS.Disable || len(s.TLSPolicies) > 0)
				if site.TLS {
					site.Cert = c.cert(host, s)
				}
				if site.Private = private.Suffix(host) != ""; site.Private {
					site.Only = r.only()
				}
				out = append(out, site)
			}
		}
	}
	return out
}

// cert says how Caddy gets the certificate of a hostname.
func (c *config) cert(host string, s parsedServer) string {
	if s.AutomaticHTTPS.Disable || s.AutomaticHTTPS.DisableCertificates || slices.Contains(s.AutomaticHTTPS.SkipCertificates, host) {
		return Own
	}
	var general, named *policy
	for i := range c.policies {
		p := &c.policies[i]
		if len(p.Subjects) == 0 {
			if general == nil {
				general = p
			}
			continue
		}
		for _, subject := range p.Subjects {
			if named == nil && subjectCovers(strings.ToLower(subject), host) {
				named = p
			}
		}
	}
	if named == nil {
		named = general
	}
	if named != nil && len(named.Issuers) > 0 {
		internal := true
		for _, issuer := range named.Issuers {
			internal = internal && issuer.Module == "internal"
		}
		if internal {
			return Internal
		}
	}
	if !qualifiesForPublic(host) {
		return Internal
	}
	return Public
}

// subjectCovers reports whether a policy's subject stands for a hostname:
// the same name, or a wildcard for its first label.
func subjectCovers(subject, host string) bool {
	if subject == host {
		return true
	}
	if rest, wild := strings.CutPrefix(subject, "*."); wild {
		if _, after, found := strings.Cut(host, "."); found {
			return after == rest
		}
	}
	return false
}

// qualifiesForPublic reports whether a public authority can issue a
// certificate for the name. For the others Caddy uses its own authority
// without being told. The list is Caddy's (certmagic).
func qualifiesForPublic(host string) bool {
	if host == "" || host == "localhost" {
		return false
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return false
		}
	}
	if _, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return false
	}
	return !strings.ContainsAny(host, "{}")
}

// The block hive asks for, as it is written in a Caddyfile.
const RefusingBlock = `    http://, https:// {
        log
        respond 403
    }`

// refusesUnknown checks that every hostname no site has is refused, on the
// ports for http and https.
//
// The block that does it is recognised in Caddy's JSON by two things: it
// is a route with no condition at all (so it gets every request that no
// site's route took, and it is the first such route of its server), and it
// answers with an error status (400 to 599). A server with no such route
// answers an unknown hostname with an empty page, status 200.
func (c *config) refusesUnknown() []string {
	var problems []string
	say := func(over string, port int, what string) {
		problems = append(problems, fmt.Sprintf("Caddyfile: over %s (port %d), %s", over, port, what))
	}
	for _, want := range []struct {
		over string
		port int
	}{{"http", c.httpPort}, {"https", c.httpsPort}} {
		listening := false
		for _, s := range c.servers {
			if !s.on(want.port) {
				continue
			}
			listening = true
			var last *route
			for i := range s.routes {
				if !s.routes[i].errorRoute && len(s.routes[i].Match) == 0 {
					last = &s.routes[i].route
					break
				}
			}
			switch {
			case last == nil:
				say(want.over, want.port, "no block answers the hostnames that no site has: they would get an empty page.")
			case !refuses(last):
				say(want.over, want.port, "the block for the hostnames that no site has does not refuse them: it must answer with an error (respond 403).")
			}
		}
		// Without a site over https there is nothing to refuse there. Over
		// http Caddy always listens: it redirects to https.
		if !listening && want.over == "http" {
			say(want.over, want.port, "no block answers the hostnames that no site has: they would get an empty page.")
		}
	}
	if len(problems) > 0 {
		problems[len(problems)-1] += "\nThe Caddyfile must hold the block that refuses every other hostname, after the line \"import sites/*.caddy\":\n" + RefusingBlock
	}
	return problems
}

// refuses walks the handlers of a route that has no condition, and those of
// the routes without condition inside it, for an answer with an error
// status.
func refuses(r *route) bool {
	for _, h := range r.Handle {
		switch h.Handler {
		case "subroute":
			for i := range h.Routes {
				if len(h.Routes[i].Match) == 0 && refuses(&h.Routes[i]) {
					return true
				}
			}
		case "static_response":
			status, _ := strconv.Atoi(string(bytes.Trim(h.StatusCode, `"`)))
			if status >= 400 && status <= 599 {
				return true
			}
		}
	}
	return false
}
