package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/proxy"
)

// sitesCache keeps Caddy's reading of the proxy's files of the config: the
// status asks for it at every look, and Caddy is asked again only when one
// of the files has changed.
type sitesCache struct {
	mu      sync.Mutex
	key     [sha256.Size]byte
	picture *proxy.Picture
}

// sites works out which hostnames the proxy's files of the config serve, and
// which app each belongs to. Caddy itself reads the files (package proxy
// says how); nothing of the machine's Caddy is touched.
func (s *Server) sites(m *machine) (*proxy.Picture, error) {
	return s.Sites(m.desired.Proxy.Set())
}

// Sites is Caddy's reading of a set of the proxy's files, kept as long as
// the next set asked for has the same content. The check before an apply
// reads it too (execute.Real says where).
func (s *Server) Sites(set proxy.Set) (*proxy.Picture, error) {
	hash := sha256.New()
	part := func(b []byte) {
		fmt.Fprintf(hash, "%d:", len(b))
		hash.Write(b)
	}
	part(set.Caddyfile)
	part([]byte(set.Private.String()))
	for _, site := range set.Sites {
		part([]byte(site.App))
		part([]byte(site.Source))
		part(site.Content)
	}
	var key [sha256.Size]byte
	hash.Sum(key[:0])

	s.proxy.mu.Lock()
	defer s.proxy.mu.Unlock()
	if s.proxy.picture != nil && s.proxy.key == key {
		return s.proxy.picture, nil
	}
	picture, err := proxy.Look(set, s.Machine.Adapt)
	if err != nil {
		return nil, err
	}
	s.proxy.key, s.proxy.picture = key, picture
	return picture, nil
}

// How long a hostname that is new gets to answer with its certificate, and
// how often it is asked meanwhile.
const (
	newSiteWait = time.Minute
	newSiteStep = 2 * time.Second
)

// A name that is nobody's: the proxy must refuse it.
const unknownHost = "no-such-site.hive.invalid"

// checkProxy: the web proxy runs and will run after a boot, Caddy accepts
// the config's files, and every hostname answers on this machine with a
// valid certificate for its name. A private hostname answers on the
// Tailscale addresses that its site lists, and on no other: own are the
// addresses of this machine.
//
// fresh names the hostnames that were given to Caddy a moment ago: those
// get a minute, the time Caddy needs to obtain a certificate.
func (s *Server) checkProxy(ctx context.Context, report *look.Report, m *machine, fresh, own []string) error {
	unit, err := s.State.SystemUnit(plan.ProxyUnit)
	if err != nil {
		return err
	}
	problem := ""
	switch {
	case !unit.Active:
		problem = plan.ProxyUnit + " is not running: no site is served. hive does not start it. Run: sudo systemctl enable --now caddy"
	case !unit.Enabled:
		problem = plan.ProxyUnit + " runs, but is not enabled: no site would be served after the next boot. hive does not enable it. Run: sudo systemctl enable caddy"
	}
	report.Add("proxy", plan.ProxyUnit+", the web proxy, is running and enabled", problem)

	const accepted = "Caddy accepts the proxy's files of the config, every hostname has one owner, and a hostname that no site has is refused"
	picture, err := s.sites(m)
	if err != nil {
		report.Add("proxy", accepted, "Caddy could not be asked how it reads them: "+err.Error())
		return nil
	}
	report.Add("proxy", accepted, strings.Join(picture.Problems, "\n"))
	if !unit.Active {
		// Nothing answers: one failure says it, not one per hostname.
		return nil
	}

	zoneOf := map[string]string{}
	for _, z := range m.desired.Zones {
		for _, a := range z.Apps {
			zoneOf[a.Name] = z.Name
		}
	}
	type asked struct {
		part, what, problem string
	}
	var sites []proxy.Site
	for _, site := range picture.Sites {
		if !site.Wildcard() {
			sites = append(sites, site)
		}
	}
	answers := make([][]asked, len(sites)+1)
	var wg sync.WaitGroup
	limit := make(chan struct{}, 8)
	for i, site := range sites {
		wg.Go(func() {
			limit <- struct{}{}
			defer func() { <-limit }()
			a := asked{part: "proxy"}
			if zone, ofApp := zoneOf[site.App]; ofApp {
				a.part = zone + "/" + site.App
			}
			url, certificate, handshake := "http://"+site.Host, "", ""
			if site.TLS {
				url, certificate, handshake = "https://"+site.Host, " with a valid certificate for its name", " after the TLS handshake,"
			}
			isNew := slices.Contains(fresh, site.Host)
			if len(site.Only) == 0 {
				a.what = fmt.Sprintf("%s answers on this machine (port %d)%s", url, site.Port, certificate)
				a.problem = s.askSite(ctx, site, site.Bind, isNew)
				answers[i] = []asked{a}
				return
			}
			// A private hostname: where it must answer, and where not.
			served, refused := a, a
			served.what = fmt.Sprintf("%s, a private hostname, answers on this machine's Tailscale addresses (port %d)%s", url, site.Port, certificate)
			var here, problems []string
			for _, address := range site.Only {
				if !slices.Contains(own, address) {
					continue
				}
				here = append(here, address)
				// A new hostname gets its time once, at the first address.
				if problem := s.askSite(ctx, site, address, isNew && len(here) == 1); problem != "" {
					problems = append(problems, "On "+address+": "+problem)
				}
			}
			switch {
			case len(here) == 0:
				served.problem = fmt.Sprintf("This machine has none of the addresses that the site lists (%s): Tailscale is down, or the snippet that the site begins with names addresses that are not this machine's. See: tailscale ip", strings.Join(site.Only, ", "))
			case len(problems) > 0:
				served.problem = strings.Join(problems, "\n")
			default:
				served.what += " (asked on " + strings.Join(here, ", ") + ")"
			}
			refused.what = fmt.Sprintf("%s is served on no other address: on 127.0.0.1 (port %d),%s the proxy ends the connection without an HTTP answer", url, site.Port, handshake)
			switch status, problem := s.Machine.Site(net.JoinHostPort("127.0.0.1", strconv.Itoa(site.Port)), site.Host, site.TLS); {
			case status == probe.Closed:
			case problem != "":
				refused.problem = "It could not be tried: " + problem
			default:
				refused.problem = fmt.Sprintf("The proxy answered with status %d: the private site is served on an address that is not a Tailscale address of this machine.", status)
			}
			answers[i] = []asked{served, refused}
		})
	}
	wg.Go(func() {
		port := picture.HTTPPort
		if port == 0 {
			port = 80
		}
		a := asked{part: "proxy", what: "a request for a hostname that no site has is refused (tried over http on this machine, with the name " + unknownHost + ")"}
		status, problem := s.Machine.Site(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), unknownHost, false)
		switch {
		case problem != "":
			a.problem = "It could not be tried: " + problem
		case status < 400:
			a.problem = fmt.Sprintf("The proxy answered it with status %d: every name that points at this machine gets an answer.", status)
		}
		answers[len(sites)] = []asked{a}
	})
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	for _, a := range slices.Concat(answers...) {
		report.Add(a.part, a.what, a.problem)
	}
	return nil
}

// askSite asks the proxy for one hostname, as a browser on this machine
// would, at one address of the machine (the loopback when none is given),
// and returns what is wrong, or "".
func (s *Server) askSite(ctx context.Context, site proxy.Site, address string, isNew bool) string {
	if address == "" {
		address = "127.0.0.1"
	}
	address = net.JoinHostPort(address, strconv.Itoa(site.Port))
	wait, step := s.newSiteWait, s.newSiteStep
	if wait == 0 {
		wait, step = newSiteWait, newSiteStep
	}
	deadline := s.Now().Add(wait)
	for {
		status, problem := s.Machine.Site(address, site.Host, site.TLS)
		switch {
		case problem != "":
			problem = strings.ToUpper(problem[:1]) + problem[1:]
		case status == 502 || status == 503 || status == 504:
			// The proxy's own words for an app that does not answer it.
			problem = fmt.Sprintf("The proxy answers with status %d: what it passes the requests to does not answer.", status)
		}
		if problem == "" || !isNew || !s.Now().Before(deadline) {
			if problem != "" && isNew {
				problem += fmt.Sprintf(" (asked again for %s, as the hostname is new)", wait)
			}
			return problem
		}
		select {
		case <-ctx.Done():
			return problem
		case <-time.After(step):
		}
	}
}
