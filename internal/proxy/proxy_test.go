package proxy_test

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
	"github.com/Sheraff/hive/internal/testkit"
)

// These tests read what Caddy itself answered. The answers are kept in
// testdata/caddy, one file per set of proxy files that a test asks about, so
// that the tests run on a machine without Caddy.
//
//	go test ./internal/proxy -update
//
// on a machine that has Caddy asks it again and rewrites the files. Without
// -update, on a machine that has Caddy, every answer is also compared with
// what the installed Caddy says now: a new version of Caddy that writes its
// JSON another way is noticed here.

func hasCaddy() bool {
	info, err := os.Stat(plan.Caddy)
	return err == nil && info.Mode()&0o111 != 0
}

type recorded struct {
	Refused string          `json:"refused,omitempty"`
	JSON    json.RawMessage `json:"json,omitempty"`
}

// caddy is the adapter of these tests: Caddy's own answer, kept in a file.
func caddy(t *testing.T) proxy.Adapter {
	t.Helper()
	var fixture sync.Mutex
	return func(set proxy.Set) ([]byte, error) {
		t.Helper()
		hash := sha256.New()
		fmt.Fprintf(hash, "%d:%s", len(set.Caddyfile), set.Caddyfile)
		for _, site := range set.Sites {
			fmt.Fprintf(hash, "%s:%d:%s", site.App, len(site.Content), site.Content)
		}
		path := filepath.Join("testdata", "caddy", fmt.Sprintf("%x.json", hash.Sum(nil)[:8]))

		var now *recorded
		if hasCaddy() {
			now = &recorded{}
			raw, err := execute.Adapt(set)
			var refused *proxy.Refused
			switch {
			case errors.As(err, &refused):
				now.Refused = refused.Message
			case err != nil:
				return nil, fmt.Errorf("Caddy could not be asked: %v", err)
			default:
				now.JSON = raw
			}
		}
		if *testkit.Update {
			// Identical inputs share a recording path.
			fixture.Lock()
			defer fixture.Unlock()
			if now == nil {
				return nil, fmt.Errorf("-update needs Caddy (%s)", plan.Caddy)
			}
			content, err := json.MarshalIndent(now, "", "\t")
			if err != nil {
				return nil, err
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return nil, err
			}
			if err := os.WriteFile(path, append(content, '\n'), 0o644); err != nil {
				return nil, err
			}
		}
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("Caddy's answer for this set is not kept (%v). Run the test with -update on a machine that has Caddy.", err)
		}
		var kept recorded
		if err := json.Unmarshal(content, &kept); err != nil {
			return nil, fmt.Errorf("%s: %v", path, err)
		}
		if now != nil && (now.Refused != kept.Refused || !sameJSON(now.JSON, kept.JSON)) {
			t.Errorf("the installed Caddy does not answer as %s has it. Run the test with -update and read the diff.", path)
		}
		if kept.Refused != "" {
			return nil, &proxy.Refused{Message: kept.Refused}
		}
		return kept.JSON, nil
	}
}

func sameJSON(a, b []byte) bool {
	var x, y any
	if len(a) == 0 || len(b) == 0 {
		return len(a) == len(b)
	}
	return json.Unmarshal(a, &x) == nil && json.Unmarshal(b, &y) == nil && reflect.DeepEqual(x, y)
}

// The Caddyfile of these tests: a setting, a snippet, a site of its own, the
// apps' files, and the block that refuses every other hostname. Nothing in
// it ever asks a public authority for a certificate while a test runs:
// "caddy adapt" obtains nothing.
const caddyfile = `{
	admin off
	order abort first
}

` + proxytest.InternalSnippet + `
(site) {
	import hive_internal
	encode gzip
}

status.example.com {
	import site
	respond "up"
}

import sites/*.caddy

http://, https:// {
	log
	respond 403
}
`

func app(name, content string) proxy.File {
	return proxy.File{App: name, Source: "zones/main/" + name + "/proxy.caddy", Content: []byte(content)}
}

var (
	web   = app("web", "web.example.com, www.example.com {\n\timport site\n\treverse_proxy 127.0.0.1:20000\n}\n")
	api   = app("api", "api.example.com {\n\timport hive_internal\n\ttls internal\n\treverse_proxy 127.0.0.1:20001\n}\n")
	plain = app("plain", "http://plain.example.com:8080 {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20002\n}\n")
	local = app("local", "tool.home.arpa {\n\timport hive_internal\n\treverse_proxy 127.0.0.1:20003\n}\n")
)

func look(t *testing.T, adapt proxy.Adapter, set proxy.Set) *proxy.Picture {
	t.Helper()
	picture, err := proxy.Look(set, adapt)
	if err != nil {
		t.Fatal(err)
	}
	return picture
}

func describe(sites []proxy.Site) []string {
	var out []string
	for _, s := range sites {
		owner := s.App
		if owner == "" {
			owner = "Caddyfile"
		}
		how := "http"
		if s.TLS {
			how = "https, " + s.Cert + " certificate"
		}
		if s.Private {
			how += ", private, on " + strings.Join(s.Only, " ")
		}
		out = append(out, fmt.Sprintf("%s: %s, port %d, %s", s.Host, owner, s.Port, how))
	}
	return out
}

// Every hostname is found with the app whose file its block is in, however
// the block is written: two names on one block, a snippet, http on a port of
// its own. How it gets its certificate is read from Caddy's answer too.
func TestEveryHostnameHasItsApp(t *testing.T) {
	set := proxy.Set{Caddyfile: []byte(caddyfile), Sites: []proxy.File{web, api, plain, local}}
	picture := look(t, caddy(t), set)
	testkit.Lines(t, "problems", picture.Problems, nil)
	testkit.Lines(t, "sites", describe(picture.Sites), []string{
		"api.example.com: api, port 443, https, internal certificate",
		"plain.example.com: plain, port 8080, http",
		"status.example.com: Caddyfile, port 443, https, public certificate",
		// A name that no public authority can vouch for.
		"tool.home.arpa: local, port 443, https, internal certificate",
		"web.example.com: web, port 443, https, public certificate",
		"www.example.com: web, port 443, https, public certificate",
	})
	testkit.Lines(t, "the hostnames of web", picture.Of("web"), []string{"web.example.com", "www.example.com"})
	testkit.Lines(t, "the hostnames of an app without a site", picture.Of("worker"), nil)
	if picture.HTTPPort != 80 {
		t.Errorf("the http port is %d", picture.HTTPPort)
	}
}

func TestSiteReadErrorStopsAfterCurrentBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		set := proxy.Set{Caddyfile: []byte(caddyfile), Sites: []proxy.File{web, plain, local, api, app("z", "")}}
		var calls atomic.Int32
		_, err := proxy.Look(set, func(s proxy.Set) ([]byte, error) {
			if len(s.Sites) == 0 {
				return proxytest.Adapt(s)
			}
			calls.Add(1)
			name := s.Sites[0].App
			if name == "api" {
				// The first app in sorted order finishes last in simulated time.
				time.Sleep(time.Second)
			}
			return nil, errors.New(name)
		})
		if err == nil || err.Error() != "api" {
			t.Errorf("first error = %v, want api", err)
		}
		if got, want := int(calls.Load()), min(4, runtime.GOMAXPROCS(0)); got != want {
			t.Errorf("site reads = %d, want one batch of %d", got, want)
		}
	})
}

func TestOneSiteIsAlreadyTheWholeSet(t *testing.T) {
	set := proxy.Set{Caddyfile: []byte(proxytest.InternalSnippet + "import sites/*.caddy\n"), Sites: []proxy.File{api}}
	var sizes []int
	picture := look(t, func(s proxy.Set) ([]byte, error) {
		sizes = append(sizes, len(s.Sites))
		return proxytest.Adapt(s)
	}, set)
	if !slices.Equal(sizes, []int{0, 1}) {
		t.Errorf("sites per Caddy call = %v, want [0 1]", sizes)
	}
	// Only the app adds HTTPS. Checking the base alone would miss this problem.
	testkit.Wants(t, "problems", strings.Join(picture.Problems, "\n"), "over https (port 443)")
}

// What is said with hostnames that cannot be taken as they are: nothing for
// a set without a problem, one sentence for a set with one, and why Caddy
// could not be asked, when it could not. Then there is no picture at all.
func TestNote(t *testing.T) {
	good := look(t, caddy(t), proxy.Set{Caddyfile: []byte(caddyfile), Sites: []proxy.File{web}})
	if note := good.Note(nil); note != "" {
		t.Errorf("a set without a problem: %q", note)
	}
	bad := &proxy.Picture{Problems: []string{"Caddyfile: Caddy does not accept it"}}
	if note := bad.Note(nil); note != "The proxy's files of the config have a problem, so the hostnames may not be right. See: hive check" {
		t.Errorf("a set with a problem: %q", note)
	}
	var none *proxy.Picture
	if note := none.Note(errors.New("could not run /usr/bin/caddy")); note != "The hostnames are not shown: Caddy could not be asked how it reads the proxy's files: could not run /usr/bin/caddy" {
		t.Errorf("Caddy could not be asked: %q", note)
	}
	if note := none.Note(nil); note != "" {
		t.Errorf("no picture and no error: %q", note)
	}
}

// One hostname belongs to one app. Caddy refuses the files together with
// "ambiguous site definition"; hive names both owners.
func TestOneHostnameOneOwner(t *testing.T) {
	tests := []struct {
		name  string
		sites []proxy.File
		want  string
	}{
		{
			name:  "two apps",
			sites: []proxy.File{web, app("shop", "shop.example.com, web.example.com {\n\timport hive_internal\n\trespond 204\n}\n")},
			want:  "The hostname web.example.com has two owners: the app shop (zones/main/shop/proxy.caddy) and the app web (zones/main/web/proxy.caddy). One hostname belongs to one app: take it out of one of the two.",
		},
		{
			name:  "an app and the Caddyfile",
			sites: []proxy.File{app("shop", "status.example.com {\n\timport hive_internal\n\trespond 204\n}\n")},
			want:  "The hostname status.example.com has two owners: the Caddyfile and the app shop (zones/main/shop/proxy.caddy). One hostname belongs to one app: take it out of one of the two.",
		},
		{
			name:  "one app, twice",
			sites: []proxy.File{app("shop", "shop.example.com {\n\timport hive_internal\n\trespond 204\n}\nshop.example.com {\n\timport hive_internal\n\trespond 204\n}\n")},
			want:  "zones/main/shop/proxy.caddy: Caddy does not accept it next to the Caddyfile: ambiguous site definition: shop.example.com",
		},
		{
			// Caddy would take these two together; hive does not: which
			// app answers "web.example.com" must not depend on the path.
			name:  "two apps, one for a path only",
			sites: []proxy.File{web, app("shop", "web.example.com/shop/* {\n\timport hive_internal\n\trespond 204\n}\n")},
			want:  "The hostname web.example.com has two owners: the app shop (zones/main/shop/proxy.caddy) and the app web (zones/main/web/proxy.caddy). One hostname belongs to one app: take it out of one of the two.",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			picture := look(t, caddy(t), proxy.Set{Caddyfile: []byte(caddyfile), Sites: tt.sites})
			testkit.Lines(t, "problems", picture.Problems, []string{tt.want})
		})
	}
}

// A file that Caddy does not accept is named as it is in the config folder,
// with what Caddy said.
func TestAFileThatCaddyRefuses(t *testing.T) {
	bad := app("bad", "bad.example.com {\n\tno_such_directive\n}\n")
	picture := look(t, caddy(t), proxy.Set{Caddyfile: []byte(caddyfile), Sites: []proxy.File{web, bad}})
	if len(picture.Problems) != 1 || !strings.HasPrefix(picture.Problems[0], "zones/main/bad/proxy.caddy: Caddy does not accept it next to the Caddyfile: ") ||
		!strings.Contains(picture.Problems[0], "no_such_directive") {
		t.Errorf("problems = %q", picture.Problems)
	}
	// What can be read still is.
	testkit.Lines(t, "the hostnames of web", picture.Of("web"), []string{"web.example.com", "www.example.com"})

	picture = look(t, caddy(t), proxy.Set{Caddyfile: []byte("status.example.com {\n"), Sites: []proxy.File{web}})
	if len(picture.Problems) != 1 || !strings.HasPrefix(picture.Problems[0], "Caddyfile: Caddy does not accept it: ") {
		t.Errorf("problems = %q", picture.Problems)
	}
}

// The block that refuses every hostname no site has must be there, over http
// and over https, and refuse. What else it holds is the owner's.
func TestTheRefusingBlockMustBeThere(t *testing.T) {
	with := func(last string) proxy.Set {
		head := caddyfile[:strings.Index(caddyfile, "http://, https://")]
		return proxy.Set{Caddyfile: []byte(head + last), Sites: []proxy.File{web}}
	}
	const advice = "\nThe Caddyfile must hold the block that refuses every other hostname, after the line \"import sites/*.caddy\":\n" + proxy.RefusingBlock
	tests := []struct {
		name string
		set  proxy.Set
		want []string
	}{
		{name: "as hive asks for it", set: with("http://, https:// {\n\tlog\n\trespond 403\n}\n")},
		{name: "written another way", set: with(":80, :443 {\n\trespond \"no such site\" 404\n}\n")},
		{name: "with nothing but the answer", set: with("http://, https:// {\n\trespond 403\n}\n")},
		{name: "with a line of the owner's own", set: with("http://, https:// {\n\tlog\n\tlog_append refused yes\n\trespond 403\n}\n")},
		{
			name: "no such block",
			set:  with(""),
			want: []string{
				"Caddyfile: over http (port 80), no block answers the hostnames that no site has: they would get an empty page.",
				"Caddyfile: over https (port 443), no block answers the hostnames that no site has: they would get an empty page." + advice,
			},
		},
		{
			name: "over http only",
			set:  with("http:// {\n\trespond 403\n}\n"),
			want: []string{"Caddyfile: over https (port 443), no block answers the hostnames that no site has: they would get an empty page." + advice},
		},
		{
			name: "it answers, and does not refuse",
			set:  with("http://, https:// {\n\trespond \"hello\"\n}\n"),
			want: []string{
				"Caddyfile: over http (port 80), the block for the hostnames that no site has does not refuse them: it must answer with an error (respond 403).",
				"Caddyfile: over https (port 443), the block for the hostnames that no site has does not refuse them: it must answer with an error (respond 403)." + advice,
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			testkit.Lines(t, "problems", look(t, caddy(t), tt.set).Problems, tt.want)
		})
	}
}

// A machine with no site over https has nothing to refuse there.
func TestWithoutASiteOverHTTPSOnlyHTTPIsAsked(t *testing.T) {
	set := proxy.Set{Caddyfile: []byte(proxytest.InternalSnippet + "import sites/*.caddy\n\nhttp:// {\n\trespond 403\n}\n"), Sites: []proxy.File{plain}}
	testkit.Lines(t, "problems", look(t, caddy(t), set).Problems, nil)
}

// The stand-in for Caddy that other packages' tests use reads the same
// files the same way, as far as hive looks.
func TestTheStandInAgreesWithCaddy(t *testing.T) {
	sets := map[string]proxy.Set{
		"the files of these tests":  {Caddyfile: []byte(caddyfile), Sites: []proxy.File{web, api, plain, local}},
		"incomplete internal guard": {Caddyfile: []byte(strings.Replace(caddyfile, "path /internal /internal/*", "path /internal/*", 1)), Sites: []proxy.File{web}},
		"encode before guard":       {Caddyfile: []byte(strings.Replace(caddyfile, "\torder abort first\n", "", 1)), Sites: []proxy.File{web}},
		"no refusing block":         {Caddyfile: []byte(proxytest.InternalSnippet + "import sites/*.caddy\n"), Sites: []proxy.File{api}},
		"nothing but the answer":    {Caddyfile: []byte(proxytest.InternalSnippet + "import sites/*.caddy\nhttp://, https:// {\n\trespond 403\n}\n"), Sites: []proxy.File{api, plain}},
		"a line of the owner's own": {Caddyfile: []byte(proxytest.InternalSnippet + "import sites/*.caddy\nhttp://, https:// {\n\tlog\n\tlog_append refused yes\n\trespond 403\n}\n"), Sites: []proxy.File{api, plain}},
		"two owners":                {Caddyfile: []byte(caddyfile), Sites: []proxy.File{web, app("shop", "web.example.com {\n\timport hive_internal\n\trespond 204\n}\n")}},
		"a private hostname":        {Caddyfile: []byte(privateCaddyfile), Sites: []proxy.File{notes}, Private: []string{"home.example.com"}},
		"one without the snippet":   {Caddyfile: []byte(privateCaddyfile), Sites: []proxy.File{open}, Private: []string{"home.example.com"}},
		"the fixture of the repo":   fixture(t, "../../testdata/basic"),
		"the fixture of the VM":     fixture(t, "../../testdata/vm"),
	}
	for name, set := range sets {
		t.Run(name, func(t *testing.T) {
			real := look(t, caddy(t), set)
			standIn := look(t, proxytest.Adapt, set)
			testkit.Lines(t, "sites", describe(standIn.Sites), describe(real.Sites))
			testkit.Lines(t, "problems", standIn.Problems, real.Problems)
			if len(real.Sites) == 0 {
				t.Error("the set has no site: it compares nothing")
			}
		})
	}
}

// fixture reads the proxy's files of a config folder of the repo.
func fixture(t *testing.T, folder string) proxy.Set {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(folder, "Caddyfile"))
	if err != nil {
		t.Fatal(err)
	}
	set := proxy.Set{Caddyfile: content}
	files, err := filepath.Glob(filepath.Join(folder, "zones", "*", "*", "proxy.caddy"))
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	for _, path := range files {
		content, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		name := filepath.Base(filepath.Dir(path))
		rel, _ := filepath.Rel(folder, path)
		set.Sites = append(set.Sites, proxy.File{App: name, Source: rel, Content: content})
	}
	return set
}

// Served reads a set as a whole, as it is installed: which hostnames, not
// whose. Files that Caddy cannot read serve nothing.
func TestServed(t *testing.T) {
	set := proxy.Set{Caddyfile: []byte(caddyfile), Sites: []proxy.File{web, api}}
	picture, err := proxy.Served(set, caddy(t))
	if err != nil {
		t.Fatal(err)
	}
	var hosts []string
	for _, s := range picture.Sites {
		hosts = append(hosts, s.Host)
	}
	testkit.Lines(t, "hostnames", hosts, []string{"api.example.com", "status.example.com", "web.example.com", "www.example.com"})

	none, err := proxy.Served(proxy.Set{}, func(proxy.Set) ([]byte, error) {
		t.Error("Caddy was asked about a machine without a Caddyfile")
		return nil, nil
	})
	if err != nil || len(none.Sites) != 0 {
		t.Errorf("a machine without a Caddyfile serves %v (%v)", none.Sites, err)
	}
}

// What the DNS must hold before Caddy is given a new hostname.
func TestHostnames(t *testing.T) {
	site := func(host, cert string) proxy.Site {
		return proxy.Site{Host: host, Port: 443, TLS: cert != "", Cert: cert}
	}
	have := &proxy.Picture{Sites: []proxy.Site{site("old.example.com", proxy.Public), site("gone.example.com", proxy.Public), site("lab.example.com", proxy.Internal)}}
	private := func(host string) proxy.Site {
		s := site(host, proxy.Public)
		s.Private = true
		return s
	}
	dns := map[string][]string{
		"app.home.example.com": {"100.64.0.2"},
		"home.example.com":     {"100.64.0.2"},
		"old.example.com":      {"203.0.113.7"},
		"gone.example.com":     {"198.51.100.1"}, // is being removed: says nothing about this machine
		"new.example.com":      {"203.0.113.7"},
		"other.example.com":    {"198.51.100.9"},
		"both.example.com":     {"198.51.100.9", "203.0.113.7"},
	}
	tests := []struct {
		name      string
		have      *proxy.Picture
		want      []proxy.Site
		problems  []string
		fresh     []string
		mustNotBe []string // hostnames the resolver is never asked
	}{
		{
			name:  "nothing new",
			have:  have,
			want:  []proxy.Site{site("old.example.com", proxy.Public)},
			fresh: nil,
		},
		{
			name:  "a new hostname that resolves to where the others do",
			have:  have,
			want:  []proxy.Site{site("old.example.com", proxy.Public), site("new.example.com", proxy.Public)},
			fresh: []string{"new.example.com"},
		},
		{
			name:     "a new hostname that does not resolve",
			have:     have,
			want:     []proxy.Site{site("old.example.com", proxy.Public), site("typo.example.com", proxy.Public)},
			problems: []string{"The new hostname typo.example.com does not resolve (no such name). Caddy would ask for its certificate at once, and Let's Encrypt limits failed attempts per hostname. Create its DNS record first."},
			fresh:    []string{"typo.example.com"},
		},
		{
			name:     "a new hostname that resolves to another machine",
			have:     have,
			want:     []proxy.Site{site("old.example.com", proxy.Public), site("other.example.com", proxy.Public)},
			problems: []string{"The new hostname other.example.com resolves to 198.51.100.9, and the hostnames this machine already serves resolve to 203.0.113.7. Caddy would ask for its certificate at once, and Let's Encrypt limits failed attempts per hostname. Point its DNS record at this machine first."},
			fresh:    []string{"other.example.com"},
		},
		{
			name:     "a new hostname with one address here and one elsewhere",
			have:     have,
			want:     []proxy.Site{site("old.example.com", proxy.Public), site("both.example.com", proxy.Public)},
			problems: []string{"The new hostname both.example.com resolves to 198.51.100.9, 203.0.113.7, and the hostnames this machine already serves resolve to 203.0.113.7. Caddy would ask for its certificate at once, and Let's Encrypt limits failed attempts per hostname. Point its DNS record at this machine first."},
			fresh:    []string{"both.example.com"},
		},
		{
			name:  "the first hostnames of a machine only have to resolve",
			have:  &proxy.Picture{},
			want:  []proxy.Site{site("other.example.com", proxy.Public), site("new.example.com", proxy.Public)},
			fresh: []string{"other.example.com", "new.example.com"},
		},
		{
			name:  "a machine that has no proxy files yet",
			have:  nil,
			want:  []proxy.Site{site("new.example.com", proxy.Public)},
			fresh: []string{"new.example.com"},
		},
		{
			name: "what needs no public certificate is not asked about",
			have: have,
			want: []proxy.Site{
				site("old.example.com", proxy.Public),
				site("inside.example.com", proxy.Internal), site("plain.example.com", ""), site("mine.example.com", proxy.Own),
				site("*.wild.example.com", proxy.Public),
			},
			fresh:     []string{"inside.example.com", "plain.example.com", "mine.example.com", "*.wild.example.com"},
			mustNotBe: []string{"inside.example.com", "plain.example.com", "mine.example.com", "*.wild.example.com", "old.example.com"},
		},
		{
			// Caddy's JSON may give it a public certificate of its own: the
			// wildcard site has the one of every private name.
			name:      "a private hostname is not asked about",
			have:      have,
			want:      []proxy.Site{site("old.example.com", proxy.Public), private("*.home.example.com"), private("app.home.example.com"), private("home.example.com")},
			fresh:     []string{"*.home.example.com", "app.home.example.com", "home.example.com"},
			mustNotBe: []string{"app.home.example.com", "home.example.com"},
		},
		{
			name:      "a private hostname that is served does not say where this machine is",
			have:      &proxy.Picture{Sites: []proxy.Site{site("old.example.com", proxy.Public), site("*.home.example.com", proxy.Public), site("app.home.example.com", proxy.Public)}},
			want:      []proxy.Site{site("old.example.com", proxy.Public), private("*.home.example.com"), private("app.home.example.com"), site("other.example.com", proxy.Public)},
			problems:  []string{"The new hostname other.example.com resolves to 198.51.100.9, and the hostnames this machine already serves resolve to 203.0.113.7. Caddy would ask for its certificate at once, and Let's Encrypt limits failed attempts per hostname. Point its DNS record at this machine first."},
			fresh:     []string{"other.example.com"},
			mustNotBe: []string{"app.home.example.com"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var asked []string
			resolve := func(host string) ([]string, error) {
				asked = append(asked, host)
				addresses, known := dns[host]
				if !known {
					return nil, errors.New("no such name")
				}
				return append([]string{}, addresses...), nil
			}
			problems, fresh := proxy.Hostnames(&proxy.Picture{Sites: tt.want}, tt.have, resolve)
			testkit.Lines(t, "problems", problems, tt.problems)
			testkit.Lines(t, "new hostnames", fresh, tt.fresh)
			for _, host := range tt.mustNotBe {
				for _, a := range asked {
					if a == host {
						t.Errorf("the DNS was asked about %s", host)
					}
				}
			}
		})
	}
}
