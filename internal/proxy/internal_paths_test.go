package proxy_test

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/proxy"
	"github.com/Sheraff/hive/internal/proxy/proxytest"
)

// Exercise the structures Caddy returns directly, including ones which the
// small adapter used in other tests cannot produce.
const (
	testRemote = `"remote_ip":{"ranges":["127.0.0.0/8","::1/128","100.64.0.0/10","fd7a:115c:a1e0::/48","192.168.10.0/24"]}`
	testGuard  = `{"match":[{"not":[{` + testRemote + `}],"path":["/internal","/internal/*"]}],"handle":[{"handler":"static_response","abort":true}]}`
	testProxy  = `{"handle":[{"handler":"reverse_proxy"}]}`
	testDeny   = `{"handle":[{"handler":"static_response","status_code":404}]}`
)

func hostBlock(routes string) string {
	return `{"match":[{"host":["app.example.org","tool"]}],"handle":[{"handler":"subroute","routes":[` + routes + `]}]}`
}

func adaptedRoutes(routes, errorRoutes string) []byte {
	// The owner has a separate site on 80. The app supplies only the
	// custom listener's routes, including any errors.
	return []byte(`{"apps":{"http":{"servers":{
		"base":{"listen":[":80"],"routes":[{"match":[{"host":["owner.example.org"]}],"handle":[{"handler":"file_server"}]},` + testDeny + `]},
		"custom":{"listen":["127.0.0.1:9443"],"routes":[` + routes + `],"errors":{"routes":[` + errorRoutes + `]}}
	}}}}`)
}

func TestInternalPaths(t *testing.T) {
	guard := func(old, replacement string) string {
		return strings.Replace(testGuard, old, replacement, 1)
	}
	for _, test := range []struct {
		name, guard string
		accepted    bool
	}{
		{"both paths and trusted networks", testGuard, true},
		{"reversed path order", guard(`"/internal","/internal/*"`, `"/internal/*","/internal"`), true},
		{"explicit addresses and smaller LANs", guard("192.168.10.0/24", `10.0.0.0/16","172.30.0.0/16","192.168.1.12","::1","fd12:3456::/48`), true},
		{"missing", "", false},
		{"missing root", guard(`"/internal",`, ""), false},
		{"missing subtree", guard(`,"/internal/*"`, ""), false},
		{"other paths", guard("/internal/*", "/internal*"), false},
		{"other matcher", guard(`"path":`, `"method":["GET"],"path":`), false},
		{"multiple matcher sets", guard(`"match":[`, `"match":[{},`), false},
		{"multiple exclusions", guard(`"not":[`, `"not":[{},`), false},
		{"extra condition inside not", guard(testRemote, testRemote+`,"vars":{}`), false},
		{"forwarded address", guard("remote_ip", "client_ip"), false},
		{"extra remote_ip option", guard(`"ranges":`, `"forwarded":true,"ranges":`), false},
		{"no addresses", guard(testRemote, `"remote_ip":{"ranges":[]}`), false},
		{"malformed range", guard("192.168.10.0/24", "192.168.1.2/33"), false},
		{"public address", guard("192.168.10.0/24", "203.0.113.1"), false},
		{"range spans public addresses", guard("192.168.10.0/24", "192.168.10.0/0"), false},
		{"broad loopback", guard("127.0.0.0/8", "127.0.0.0/7"), false},
		{"broad CGNAT", guard("100.64.0.0/10", "100.64.0.0/9"), false},
		{"all class A private addresses", guard("192.168.10.0/24", "10.0.0.0/8"), false},
		{"all class B private addresses", guard("192.168.10.0/24", "172.16.0.0/12"), false},
		{"all class C private addresses", guard("192.168.10.0/24", "192.168.0.0/16"), false},
		{"all local IPv6 addresses", guard("192.168.10.0/24", "fd00::/8"), false},
		{"IPv6 zone identifier", guard("::1/128", "::1%eth0"), false},
		{"not abort", guard("true", "false"), false},
		{"extra handler", guard(`"handle":[`, `"handle":[{"handler":"file_server"},`), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			routes := testProxy
			if test.guard != "" {
				routes = test.guard + "," + routes
			}
			checkInternal(t, hostBlock(routes), "", test.accepted)
		})
	}
}

func TestInternalPathOrder(t *testing.T) {
	const serve = `{"handle":[{"handler":"file_server"}]}`
	for _, test := range []struct {
		name, routes, errors string
		accepted             bool
	}{
		{"late", hostBlock(testProxy + "," + testGuard), "", false},
		{"only one site guarded", hostBlock(testGuard+","+testProxy) + "," + testProxy, "", false},
		{"catch-all", testProxy, "", false},
		{"hostless site flattened by Caddy", testGuard + "," + testProxy, "", true},
		{"late in flattened site", serve + "," + testGuard + "," + testProxy, "", false},
		{"catch-all refusal", testDeny, "", true},
		{"named refusal", hostBlock(testDeny), "", true},
		{"unconditional abort", hostBlock(`{"handle":[{"handler":"static_response","abort":true}]}`), "", true},
		{"late refusal", hostBlock(serve + "," + testDeny), "", false},
		{"respond can serve content", hostBlock(strings.Replace(testDeny, "404", "200", 1)), "", false},
		{"error handler", hostBlock(testGuard + "," + serve), hostBlock(testProxy), false},
		{"guard inside handle_errors", hostBlock(testGuard + "," + serve), hostBlock(`{"handle":[{"handler":"subroute","routes":[` + testGuard + "," + testProxy + `]}]}`), true},
		{"independent error chain", testGuard + "," + serve, testProxy, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			checkInternal(t, test.routes, test.errors, test.accepted)
		})
	}
}

func checkInternal(t *testing.T, routes, errorRoutes string, accepted bool) {
	t.Helper()
	set := proxy.Set{Sites: []proxy.File{app("test", "")}}
	adapt := func(s proxy.Set) ([]byte, error) {
		if len(s.Sites) == 0 {
			return adaptedRoutes("", ""), nil
		}
		return adaptedRoutes(routes, errorRoutes), nil
	}
	got := look(t, adapt, set).Problems
	if accepted {
		if len(got) > 0 {
			t.Fatalf("unexpected refusal: %v", got)
		}
		return
	}
	if len(got) == 0 || !strings.Contains(got[0], set.Sites[0].Source) || !strings.Contains(got[0], "import hive_internal") || !strings.Contains(got[0], "hive help routes") {
		t.Fatalf("expected a refusal with the file and repair instructions, got %v", got)
	}
}

func TestInternalPathsTogether(t *testing.T) {
	set := proxy.Set{Sites: []proxy.File{app("one", ""), app("two", "")}}
	adapt := func(s proxy.Set) ([]byte, error) {
		switch len(s.Sites) {
		case 0:
			return adaptedRoutes("", ""), nil
		case 1:
			return adaptedRoutes(testGuard+","+testProxy, ""), nil
		default:
			return adaptedRoutes(testProxy+","+testGuard, ""), nil
		}
	}
	got := look(t, adapt, set).Problems
	if len(got) == 0 || !strings.Contains(got[0], "import hive_internal") {
		t.Fatalf("expected the combined routes to be refused, got %v", got)
	}
}

func TestInternalPathsMixedNames(t *testing.T) {
	mixed := strings.Replace(string(notes.Content), "notes.home.example.com", "notes.home.example.com, notes.example.org", 1)
	set := proxy.Set{Caddyfile: []byte(privateCaddyfile), Sites: []proxy.File{app("notes", mixed)}, Private: []string{"home.example.com"}}
	got := look(t, proxytest.Adapt, set).Problems
	if len(got) != 1 || !strings.Contains(got[0], "notes.example.org") || !strings.Contains(got[0], "import hive_internal") {
		t.Fatalf("expected the public alias to need its own guard, got %v", got)
	}
}
