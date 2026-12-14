// Package proxytest is for tests only. It stands in for "caddy adapt" on
// machines that have no Caddy: it turns a small set of proxy files into JSON
// of the shape Caddy prints.
//
// It reads Caddy's syntax, which hive itself never does (package proxy says
// why), and only the little of it that the fixtures use: a block of global
// options, snippets, "import", site blocks with their addresses, and inside
// a block "tls internal", "bind", "respond" and "reverse_proxy", and the
// guards for private hostnames and internal paths. The tests of package proxy
// compare it with the real Caddy wherever Caddy is installed, on the same
// files.
package proxytest

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Sheraff/hive/internal/proxy"
)

// InternalSnippet is the shared test site's guard, with a sample LAN.
const InternalSnippet = `(hive_internal) {
	@outside_internal {
		path /internal /internal/*
		not remote_ip 127.0.0.0/8 ::1/128 192.168.1.0/24 100.64.0.0/10 fd7a:115c:a1e0::/48
	}
	abort @outside_internal
}
`

// block is one braced block of a Caddyfile: the words before its brace, and
// the lines inside it.
type block struct {
	head  string
	lines []string
}

type site struct {
	hosts     []string // none: every hostname
	port      int
	plain     bool // asked for as http://
	bind      string
	internal  bool
	handlers  []map[string]any
	first     []map[string]any // routes before the handlers
	fromBlock int              // which block it came from, to keep the order
}

// Adapt is a proxy.Adapter.
func Adapt(set proxy.Set) ([]byte, error) {
	files := append([]proxy.File{}, set.Sites...)
	slices.SortStableFunc(files, func(a, b proxy.File) int { return cmp.Compare(a.App, b.App) })

	// Pull the apps' files in where the Caddyfile imports them.
	var text []string
	for line := range strings.SplitSeq(string(set.Caddyfile), "\n") {
		if strings.TrimSpace(line) == "import sites/*.caddy" {
			for _, f := range files {
				text = append(text, strings.Split(string(f.Content), "\n")...)
			}
			continue
		}
		text = append(text, line)
	}
	blocks, err := split(text)
	if err != nil {
		return nil, &proxy.Refused{Message: err.Error()}
	}

	httpPort, httpsPort := 80, 443
	abortFirst := false
	snippets := map[string][]string{}
	var sites []site
	for i, b := range blocks {
		switch {
		case b.head == "" && i == 0:
			for _, line := range b.lines {
				words := strings.Fields(line)
				if len(words) == 2 && words[0] == "http_port" {
					httpPort, _ = strconv.Atoi(words[1])
				}
				if len(words) == 2 && words[0] == "https_port" {
					httpsPort, _ = strconv.Atoi(words[1])
				}
				if line == "order abort first" {
					abortFirst = true
				}
			}
		case strings.HasPrefix(b.head, "(") && strings.HasSuffix(b.head, ")"):
			lines, err := expand(b.lines, snippets)
			if err != nil {
				return nil, &proxy.Refused{Message: err.Error()}
			}
			snippets[strings.Trim(b.head, "()")] = lines
		default:
			made, err := read(b, i, snippets, httpPort, httpsPort, abortFirst)
			if err != nil {
				return nil, &proxy.Refused{Message: err.Error()}
			}
			sites = append(sites, made...)
		}
	}

	// One hostname on one port, once.
	seen := map[string]bool{}
	for _, s := range sites {
		for _, h := range s.hosts {
			key := fmt.Sprintf("%s:%d", h, s.port)
			if seen[key] {
				return nil, &proxy.Refused{Message: "ambiguous site definition: " + address(h, s, httpsPort)}
			}
			seen[key] = true
		}
	}

	type server struct {
		Listen []string         `json:"listen"`
		Routes []map[string]any `json:"routes"`
		Auto   *struct {
			Skip []string `json:"skip,omitempty"`
		} `json:"automatic_https,omitempty"`
	}
	byPort := map[string]*server{}
	var listens []string
	var policies []map[string]any
	// Sites with a hostname first, the one for every hostname last, as Caddy
	// orders them.
	slices.SortStableFunc(sites, func(a, b site) int {
		switch {
		case len(a.hosts) > 0 && len(b.hosts) == 0:
			return -1
		case len(a.hosts) == 0 && len(b.hosts) > 0:
			return 1
		}
		return 0
	})
	for _, s := range sites {
		listen := fmt.Sprintf("%s:%d", s.bind, s.port)
		srv := byPort[listen]
		if srv == nil {
			srv = &server{Listen: []string{listen}}
			byPort[listen] = srv
			listens = append(listens, listen)
		}
		routes := append(s.first, map[string]any{"handle": s.handlers})
		route := map[string]any{
			"handle":   []map[string]any{{"handler": "subroute", "routes": routes}},
			"terminal": true,
		}
		if len(s.hosts) > 0 {
			route["match"] = []map[string]any{{"host": s.hosts}}
		}
		srv.Routes = append(srv.Routes, route)
		if s.plain && s.port != httpPort && len(s.hosts) > 0 {
			if srv.Auto == nil {
				srv.Auto = &struct {
					Skip []string `json:"skip,omitempty"`
				}{}
			}
			srv.Auto.Skip = append(srv.Auto.Skip, s.hosts...)
		}
		if s.internal && len(s.hosts) > 0 {
			policies = append(policies, map[string]any{"subjects": s.hosts, "issuers": []map[string]any{{"module": "internal"}}})
		}
		// A site under a wildcard name that has a policy gets one of its
		// own, before that one, as Caddy writes it.
		under := slices.ContainsFunc(sites, func(w site) bool {
			return w.internal && len(w.hosts) == 1 && len(s.hosts) > 0 && strings.HasPrefix(w.hosts[0], "*.") && strings.HasSuffix(s.hosts[0], w.hosts[0][1:])
		})
		if under && !s.internal && !s.plain {
			policies = append([]map[string]any{{"subjects": s.hosts}}, policies...)
		}
	}
	slices.Sort(listens)
	servers := map[string]*server{}
	for i, listen := range listens {
		servers[fmt.Sprintf("srv%d", i)] = byPort[listen]
	}
	http := map[string]any{"servers": servers}
	if httpPort != 80 {
		http["http_port"] = httpPort
	}
	if httpsPort != 443 {
		http["https_port"] = httpsPort
	}
	apps := map[string]any{"http": http}
	if len(policies) > 0 {
		apps["tls"] = map[string]any{"automation": map[string]any{"policies": policies}}
	}
	return json.MarshalIndent(map[string]any{"apps": apps}, "", "\t")
}

func address(host string, s site, httpsPort int) string {
	switch {
	case s.plain:
		return "http://" + host
	case s.port != httpsPort:
		return fmt.Sprintf("%s:%d", host, s.port)
	}
	return host
}

// split cuts a Caddyfile into its top-level blocks.
func split(lines []string) ([]block, error) {
	var blocks []block
	depth := 0
	for n, line := range lines {
		line = strings.TrimSpace(line)
		if i := strings.Index(line, "#"); i == 0 || (i > 0 && line[i-1] == ' ') {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		opens, closes := strings.HasSuffix(line, "{"), line == "}"
		switch {
		case depth == 0 && opens:
			blocks = append(blocks, block{head: strings.TrimSpace(strings.TrimSuffix(line, "{"))})
			depth = 1
		case depth == 0:
			return nil, fmt.Errorf("Caddyfile:%d: unrecognized directive: %s", n+1, strings.Fields(line)[0])
		case closes:
			depth--
			if depth > 0 {
				blocks[len(blocks)-1].lines = append(blocks[len(blocks)-1].lines, line)
			}
		default:
			if opens {
				depth++
			}
			blocks[len(blocks)-1].lines = append(blocks[len(blocks)-1].lines, line)
		}
	}
	if depth != 0 {
		return nil, fmt.Errorf("Caddyfile: unexpected end of file: a block is not closed")
	}
	return blocks, nil
}

// A site's snippet can itself import a previously defined snippet.
func expand(body []string, snippets map[string][]string) ([]string, error) {
	var lines []string
	for _, line := range body {
		words := strings.Fields(line)
		if len(words) == 2 && words[0] == "import" {
			body, known := snippets[words[1]]
			if !known {
				return nil, fmt.Errorf("File to import not found: %s", words[1])
			}
			lines = append(lines, body...)
			continue
		}
		lines = append(lines, line)
	}
	return lines, nil
}

// read makes the sites of one block: one per port its addresses name.
func read(b block, index int, snippets map[string][]string, httpPort, httpsPort int, abortFirst bool) ([]site, error) {
	lines, err := expand(b.lines, snippets)
	if err != nil {
		return nil, err
	}
	base := site{fromBlock: index}
	var before, respond, others []map[string]any
	matchers := map[string]map[string]any{}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		words := strings.Fields(line)
		switch {
		case len(words) >= 5 && strings.HasPrefix(words[0], "@") && words[1] == "not" && words[2] == "vars":
			matchers[words[0]] = map[string]any{"not": []map[string]any{{"vars": map[string]any{words[3]: words[4:]}}}}
		case len(words) == 2 && strings.HasPrefix(words[0], "@") && words[1] == "{":
			match := map[string]any{}
			for i++; i < len(lines) && lines[i] != "}"; i++ {
				parts := strings.Fields(lines[i])
				if len(parts) >= 3 && parts[0] == "not" && parts[1] == "remote_ip" {
					match["not"] = []map[string]any{{"remote_ip": map[string]any{"ranges": parts[2:]}}}
				} else {
					match[parts[0]] = parts[1:]
				}
			}
			matchers[words[0]] = match
		case len(words) == 2 && words[0] == "abort" && matchers[words[1]] != nil:
			base.first = append(base.first, map[string]any{
				"handle": []map[string]any{{"abort": true, "handler": "static_response"}},
				"match":  []map[string]any{matchers[words[1]]},
			})
		case !abortFirst && (words[0] == "encode" || words[0] == "redir" || words[0] == "handle"):
			before = append(before, map[string]any{"handle": []map[string]any{{"handler": words[0]}}})
		case len(words) == 2 && words[0] == "tls" && words[1] == "internal":
			base.internal = true
		case len(words) == 2 && words[0] == "bind":
			base.bind = words[1]
		case len(words) >= 2 && words[0] == "respond":
			status, err := strconv.Atoi(words[len(words)-1])
			if err != nil {
				others = append(others, map[string]any{"handler": "static_response", "body": strings.Trim(strings.Join(words[1:], " "), `"`)})
				continue
			}
			respond = append(respond, map[string]any{"handler": "static_response", "status_code": status})
		case len(words) >= 2 && words[0] == "reverse_proxy":
			others = append(others, map[string]any{"handler": "reverse_proxy", "upstreams": []map[string]any{{"dial": words[1]}}})
		}
	}
	base.first = append(before, base.first...)
	base.handlers = append(others, respond...)

	byPort := map[int]*site{}
	var order []int
	for a := range strings.SplitSeq(b.head, ",") {
		a = strings.TrimSpace(a)
		if a == "" {
			continue
		}
		plain := strings.HasPrefix(a, "http://")
		a = strings.TrimPrefix(strings.TrimPrefix(a, "http://"), "https://")
		port := httpsPort
		if plain {
			port = httpPort
		}
		host := a
		if i := strings.LastIndex(a, ":"); i >= 0 {
			host = a[:i]
			port, _ = strconv.Atoi(a[i+1:])
		}
		s := byPort[port]
		if s == nil {
			copied := base
			copied.port, copied.plain = port, plain || port == httpPort
			s = &copied
			byPort[port] = s
			order = append(order, port)
		}
		if host != "" {
			s.hosts = append(s.hosts, strings.ToLower(host))
		}
	}
	var out []site
	for _, port := range order {
		out = append(out, *byPort[port])
	}
	return out, nil
}
