// Package proxy works out what the web proxy's files mean: which hostnames
// they serve, which app each hostname belongs to, how each gets its
// certificate, and whether the block that refuses every other hostname is
// there.
//
// It never reads Caddy's syntax. Caddy itself turns a set of files into JSON
// ("caddy adapt"), and this package reads that JSON: a hostname is one that
// Caddy would answer, whatever way the files were written (snippets, imports,
// several names on one block, a placeholder).
//
// It only reads text and computes. Running Caddy is done elsewhere (package
// execute), and given to Look as a function.
package proxy

import (
	"cmp"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"

	"github.com/Sheraff/hive/internal/settings"
)

// File is one app's block for the proxy: its proxy.caddy.
type File struct {
	// App names the file: Caddy reads it as sites/<App>.caddy.
	App string
	// Source says where the file is, for messages.
	Source  string
	Content []byte
}

// Set is the files of the web proxy as Caddy reads them: the Caddyfile, and
// one file per app, pulled in by the Caddyfile's line "import sites/*.caddy".
type Set struct {
	Caddyfile []byte
	Sites     []File
	// Private lists the machine's tailnet-only suffixes (private.go).
	Private settings.PrivateDomains
}

// Refused is the error of an Adapter for a set that Caddy does not accept.
// Message is what Caddy said.
type Refused struct {
	Message string
}

func (r *Refused) Error() string { return r.Message }

// Adapter gives Caddy's own reading of a set, as JSON. A set that Caddy
// refuses is a *Refused; any other error says that Caddy could not be asked.
// Look may ask about independent site files concurrently. Adapters
// must treat their inputs as read-only.
type Adapter func(Set) ([]byte, error)

// How a hostname gets its certificate.
const (
	// Public: from a public authority (Let's Encrypt), which must be able to
	// reach this machine under that name.
	Public = "public"
	// Internal: from Caddy's own authority, which no browser trusts.
	Internal = "internal"
	// Own: Caddy obtains none; the config brings the certificate.
	Own = "own"
)

// Site is one hostname that the proxy answers.
type Site struct {
	Host string `json:"host"`
	// App is the app whose file the hostname's block is in. Empty: the block
	// is in the Caddyfile itself.
	App string `json:"app,omitempty"`
	// Port is where the proxy listens for it, and Bind the address, when the
	// config names one.
	Port int    `json:"port"`
	Bind string `json:"bind,omitempty"`
	// TLS says that the hostname is served over https.
	TLS bool `json:"tls"`
	// Cert is Public, Internal or Own. Empty without TLS.
	Cert string `json:"cert,omitempty"`
	// Private says that the hostname is under a configured private suffix.
	// Only then lists the addresses of this machine that its site answers
	// on: those of the restriction that the site begins with, or none when
	// it does not begin with one.
	Private bool     `json:"private,omitempty"`
	Only    []string `json:"only,omitempty"`
}

// Wildcard reports whether the name stands for many ("*.example.com"): no
// single name to resolve or to ask for.
func (s Site) Wildcard() bool {
	return strings.Contains(s.Host, "*")
}

// Picture is what Caddy makes of a set.
type Picture struct {
	// Sites are sorted by hostname.
	Sites []Site
	// Problems are the reasons why hive refuses the set, one sentence each.
	// With problems, Sites holds what could still be read.
	Problems []string
	// HTTPPort is where the proxy listens for plain http: 80, unless the
	// Caddyfile says otherwise.
	HTTPPort int
}

// Of returns the hostnames of one app, sorted.
func (p *Picture) Of(app string) []string {
	var hosts []string
	if p == nil {
		return hosts
	}
	for _, s := range p.Sites {
		if s.App == app {
			hosts = append(hosts, s.Host)
		}
	}
	return hosts
}

// PrivateOf returns those of an app's hostnames that are private.
func (p *Picture) PrivateOf(app string) []string {
	var hosts []string
	if p == nil {
		return hosts
	}
	for _, s := range p.Sites {
		if s.App == app && s.Private {
			hosts = append(hosts, s.Host)
		}
	}
	return hosts
}

// Note is what to say with the hostnames of a picture when they cannot be
// taken as they are: Caddy could not be asked (err, as Look returned it),
// or the set has problems. "" when there is nothing to say. "hive status"
// and "hive list" print it under their table.
func (p *Picture) Note(err error) string {
	switch {
	case err != nil:
		return "The hostnames are not shown: Caddy could not be asked how it reads the proxy's files: " + err.Error()
	case p != nil && len(p.Problems) > 0:
		return "The proxy's files of the config have a problem, so the hostnames may not be right. See: hive check"
	}
	return ""
}

// Has reports whether the picture serves a hostname.
func (p *Picture) Has(host string) bool {
	if p == nil {
		return false
	}
	return slices.ContainsFunc(p.Sites, func(s Site) bool { return s.Host == host })
}

// Look asks Caddy about a set and makes the picture.
//
// Which app a hostname belongs to is found by asking Caddy several times: once
// about the Caddyfile alone, and once about the Caddyfile with each app's
// file alone. The routes that Caddy has with an app's file and does not have
// without it came from that file. So every app's file must be one that Caddy
// accepts next to the Caddyfile, with no other app's file there: an app's
// folder can then be added or deleted without a look at the others.
//
// The error is set only when Caddy could not be asked at all.
func Look(set Set, adapt Adapter) (*Picture, error) {
	p := &Picture{}
	sites := append([]File{}, set.Sites...)
	// Stable: two files of one app, which hive itself never makes, keep
	// the order they were given in.
	slices.SortStableFunc(sites, func(a, b File) int { return cmp.Compare(a.App, b.App) })

	base, refusal, err := read(Set{Caddyfile: set.Caddyfile}, adapt)
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		p.Problems = append(p.Problems, "Caddyfile: Caddy does not accept it: "+refusal)
		return p, nil
	}
	p.Sites = base.sites("", nil, set.Private)
	p.HTTPPort = base.httpPort
	sources := map[string]string{"": "Caddyfile"} // app -> its file, for messages
	owners := map[string][]string{}               // hostname -> who has a block for it
	for _, s := range p.Sites {
		owners[s.Host] = append(owners[s.Host], "the Caddyfile")
	}

	whole := base
	readable := true
	var unguarded []string
	// One batch starts at most four Caddy processes per Look. Wait for
	// all of them and report results in app order, so a failed read
	// returns the same first error and starts no further batches.
	for batch := range slices.Chunk(sites, min(4, runtime.GOMAXPROCS(0))) {
		type result struct {
			config  *config
			refusal string
			err     error
		}
		answers := make([]result, len(batch))
		var wg sync.WaitGroup
		for i, file := range batch {
			wg.Go(func() {
				a := &answers[i]
				a.config, a.refusal, a.err = read(Set{Caddyfile: set.Caddyfile, Sites: []File{file}}, adapt)
			})
		}
		wg.Wait()
		for i, answer := range answers {
			file := batch[i]
			sources[file.App] = file.Source
			if answer.err != nil {
				return nil, answer.err
			}
			if refusal := answer.refusal; refusal != "" {
				readable = false
				// A hostname that the Caddyfile has too: Caddy's words for it
				// name neither file.
				if host := ambiguous(refusal); host != "" && len(owners[host]) > 0 {
					owners[host] = append(owners[host], fmt.Sprintf("the app %s (%s)", file.App, file.Source))
					continue
				}
				p.Problems = append(p.Problems, fmt.Sprintf("%s: Caddy does not accept it next to the Caddyfile: %s", file.Source, refusal))
				continue
			}
			if len(sites) == 1 {
				whole = answer.config
			}
			unguarded = append(unguarded, answer.config.internalProblems(base, set.Private, file.Source)...)
			seen := map[string]bool{}
			for _, s := range answer.config.sites(file.App, base, set.Private) {
				p.Sites = append(p.Sites, s)
				if !seen[s.Host] {
					seen[s.Host] = true
					owners[s.Host] = append(owners[s.Host], fmt.Sprintf("the app %s (%s)", file.App, file.Source))
				}
			}
		}
	}
	slices.SortStableFunc(p.Sites, byHost)

	// One hostname, one owner.
	var twice []string
	for host, who := range owners {
		if len(who) > 1 {
			twice = append(twice, fmt.Sprintf("The hostname %s has two owners: %s. One hostname belongs to one app: take it out of one of the two.", host, strings.Join(who, " and ")))
		}
	}
	slices.Sort(twice)
	p.Problems = append(p.Problems, twice...)

	// With more than one app's file, also ask about all files together.
	if len(sites) > 1 && readable {
		together, refusal, err := read(Set{Caddyfile: set.Caddyfile, Sites: sites}, adapt)
		if err != nil {
			return nil, err
		}
		switch {
		case refusal != "" && len(twice) == 0:
			p.Problems = append(p.Problems, "Caddy accepts each proxy.caddy alone and not all of them together: "+refusal)
		case refusal == "":
			whole = together
		}
	}
	p.Problems = append(p.Problems, whole.refusesUnknown()...)
	p.Problems = append(p.Problems, p.privateProblems(set.Private, sources)...)
	if len(p.Problems) == 0 {
		// Prefer a specific file in the diagnostic. Also check the
		// final route order when Caddy combines multiple files.
		if len(unguarded) == 0 && len(sites) > 1 {
			unguarded = whole.internalProblems(base, set.Private, "Combined proxy sites")
		}
		p.Problems = unguarded
	}
	return p, nil
}

// Served lists the hostnames of a set as a whole, without saying which app
// each belongs to: one question to Caddy. A set that Caddy does not accept,
// or that has no Caddyfile, serves nothing.
func Served(set Set, adapt Adapter) (*Picture, error) {
	p := &Picture{}
	if len(set.Caddyfile) == 0 {
		return p, nil
	}
	c, refusal, err := read(set, adapt)
	if err != nil {
		return nil, err
	}
	if refusal != "" {
		p.Problems = append(p.Problems, refusal)
		return p, nil
	}
	p.Sites = c.sites("", nil, set.Private)
	slices.SortStableFunc(p.Sites, byHost)
	return p, nil
}

// byHost orders sites by hostname. A hostname can be there twice (two
// ports, or two owners), so the sort that uses it must be a stable one.
func byHost(a, b Site) int { return cmp.Compare(a.Host, b.Host) }

// ambiguous returns the hostname that Caddy found twice, when that is why
// it refused a set, or "". It reads Caddy's sentence, "ambiguous site
// definition: <address>", not its syntax; a sentence that is worded another
// way is shown as it is.
func ambiguous(refusal string) string {
	_, address, found := strings.Cut(refusal, "ambiguous site definition: ")
	if !found {
		return ""
	}
	address = strings.TrimSpace(address)
	if _, rest, hasScheme := strings.Cut(address, "://"); hasScheme {
		address = rest
	}
	if i := strings.IndexAny(address, ":/ "); i >= 0 {
		address = address[:i]
	}
	return strings.ToLower(address)
}

// read asks Caddy about one set. refusal is what Caddy said against it.
func read(set Set, adapt Adapter) (c *config, refusal string, err error) {
	raw, err := adapt(set)
	if refused, ok := errors.AsType[*Refused](err); ok {
		return nil, refused.Message, nil
	}
	if err != nil {
		return nil, "", err
	}
	c, err = parse(raw)
	if err != nil {
		return nil, "", fmt.Errorf("Caddy's reading of the proxy's files cannot be read: %w", err)
	}
	return c, "", nil
}

// Hostnames says what the DNS must hold before a set is given to Caddy.
//
// Caddy asks a public authority for a certificate for every new hostname as
// soon as it is given the files, and the authority limits failed attempts
// per hostname. So a hostname that this machine does not serve yet must
// resolve, and to an address that the hostnames it already serves resolve
// to, when there are any: that is where the authority will look for it.
//
// want is the set to install, have the set that is installed (nil when there
// is none). resolve gives the addresses of a name. Only hostnames with a
// public certificate are looked at. fresh lists every hostname of want that
// have does not serve, whatever its certificate.
//
// A private hostname is not looked at, and says nothing about where this
// machine is: it resolves to an address of the tailnet, and its certificate
// is the one of the wildcard site.
func Hostnames(want, have *Picture, resolve func(host string) ([]string, error)) (problems, fresh []string) {
	private := map[string]bool{}
	for _, s := range want.Sites {
		private[s.Host] = private[s.Host] || s.Private
	}
	var asked []Site
	for _, s := range want.Sites {
		if have.Has(s.Host) || slices.Contains(fresh, s.Host) {
			continue
		}
		fresh = append(fresh, s.Host)
		if s.Cert == Public && !s.Wildcard() && !s.Private {
			asked = append(asked, s)
		}
	}
	if len(asked) == 0 {
		return nil, fresh
	}

	// Where the hostnames that stay resolve to.
	here := map[string]bool{}
	var known []string
	if have != nil {
		for _, s := range have.Sites {
			if s.Cert != Public || s.Wildcard() || !want.Has(s.Host) || slices.Contains(known, s.Host) || private[s.Host] {
				continue
			}
			known = append(known, s.Host)
			addresses, err := resolve(s.Host)
			if err != nil {
				continue
			}
			for _, a := range addresses {
				here[a] = true
			}
		}
	}
	hereList := slices.Sorted(maps.Keys(here))

	const why = "Caddy would ask for its certificate at once, and Let's Encrypt limits failed attempts per hostname."
	for _, s := range asked {
		addresses, err := resolve(s.Host)
		slices.Sort(addresses)
		switch {
		case err != nil || len(addresses) == 0:
			reason := "no address"
			if err != nil {
				reason = err.Error()
			}
			problems = append(problems, fmt.Sprintf("The new hostname %s does not resolve (%s). %s Create its DNS record first.", s.Host, reason, why))
		case len(here) > 0 && !within(addresses, here):
			problems = append(problems, fmt.Sprintf("The new hostname %s resolves to %s, and the hostnames this machine already serves resolve to %s. %s Point its DNS record at this machine first.",
				s.Host, strings.Join(addresses, ", "), strings.Join(hereList, ", "), why))
		}
	}
	return problems, fresh
}

func within(addresses []string, set map[string]bool) bool {
	for _, a := range addresses {
		if !set[a] {
			return false
		}
	}
	return true
}
