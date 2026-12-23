package cli

import (
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Sheraff/hive/internal/wire"
)

func TestUnexpectedStreamResult(t *testing.T) {
	// Even a complete stream with exit 0 must name the requested operation.
	// Keep invalid payloads out of the result and never retry a mutation.
	for _, tc := range []struct {
		name, args, data string
		exit             int
	}{
		{"missing fields", "restart --app web", `{}`, 0},
		{"missing confirmation", "restart --app web", `{"app":"web","zone":"apps","outcome":"failed"}`, 1},
		{"unknown health", "restart --app web", `{"app":"web","zone":"apps","ok":true,"outcome":"restarted","state":"running","health":"bogus"}`, 0},
		{"duplicate zone", "release update --all", `{"action":"update","intent":"automatic_check","scope":"all","ok":true,"outcome":"completed","zones":[{"zone":"apps","outcome":"skipped","apps":[]},{"zone":"apps","outcome":"skipped","apps":[]}]}`, 0},
		{"duplicate update", "release update --zone apps", `{"action":"update","intent":"automatic_check","scope":"zone","zone":"apps","ok":true,"outcome":"completed","zones":[{"zone":"apps","outcome":"completed","apps":[{"app":"web","outcome":"held"},{"app":"web","outcome":"held"}]}]}`, 0},
		{"other zone restarted", "restart --zone apps", `{"ok":true,"outcome":"restarted","zone":"other","apps":[{"app":"web","outcome":"restarted","state":"running"}]}`, 0},
		{"empty restart", "restart --zone apps", `{"ok":true,"outcome":"restarted","zone":"apps","apps":[]}`, 0},
		{"duplicate restart", "restart --zone apps", `{"ok":true,"outcome":"restarted","zone":"apps","apps":[{"app":"web","outcome":"restarted","state":"running"},{"app":"web","outcome":"restarted","state":"running"}]}`, 0},
		{"zone still starting", "restart --zone apps", `{"ok":true,"outcome":"restarted","zone":"apps","apps":[{"app":"web","outcome":"restarted","state":"running","health":"starting"}]}`, 0},
		{"partial success", "restart --zone apps", `{"ok":true,"outcome":"restarted","zone":"apps","apps":[{"app":"web","outcome":"failed","state":"failed"}]}`, 0},
		{"different app", "restart --app web", `{"app":"other","zone":"apps","state":"running","ok":true,"outcome":"restarted"}`, 0},
		{"opposite exit", "restart --app web", `{"app":"web","zone":"apps","state":"running","ok":true,"outcome":"restarted"}`, 1},
		{"failed restart", "restart --app web", `{"app":"web","zone":"apps","ok":false,"outcome":"failed"}`, 0},
		{"missing ok", "restart --app web", `{"app":"web","zone":"apps","state":"running","outcome":"restarted"}`, 0},
		{"error on success", "restart --app web", `{"app":"web","zone":"apps","ok":true,"outcome":"failed"}`, 0},
		{"different zone", "release update --zone apps", `{"action":"update","intent":"automatic_check","scope":"zone","zone":"apps","zones":[{"zone":"other","outcome":"skipped","apps":[]}],"ok":true,"outcome":"completed"}`, 0},
		{"wider apply", "apply --app web", `{"scope":"all","ok":true,"outcome":"applied","checks":"passed"}`, 0},
		{"missing refresh", "apply --app web --refresh", `{}`, 0},
		{"missing volume", "apply --share web/books --require-new-volume saved --dry-run", `{}`, 0},
		{"different receiver app", "release update --signal --app web", `{"app":"other","ok":true,"outcome":"updated"}`, 0},
		{"receiver payload", "release update --signal --app web", `{"app":"web","ok":true,"outcome":{"notes":"other"}}`, 0},
		{"skipped receiver", "release update --signal --app web", `{"app":"web","ok":true,"outcome":"held"}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			socket := filepath.Join(t.TempDir(), "hive.sock")
			ln, err := net.Listen("unix", socket)
			if err != nil {
				t.Fatal(err)
			}
			var calls atomic.Int32
			server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				enc := json.NewEncoder(w)
				enc.Encode(wire.Event{Err: "other diagnostic"})
				enc.Encode(wire.Event{Out: tc.data})
				enc.Encode(wire.Event{Exit: &tc.exit})
			})}
			go server.Serve(ln)
			defer server.Close()
			out, diag, code := runEnv(t, Env{Socket: socket}, strings.Fields(tc.args+" --json")...)
			var got map[string]any
			if code != exitRefused || calls.Load() != 1 || diag != "" || json.Unmarshal([]byte(out), &got) != nil || got["ok"] != false ||
				got["outcome"] != "unknown" || strings.Contains(out, "other") {
				t.Fatalf("exit %d, calls %d, stdout %q stderr %q", code, calls.Load(), out, diag)
			}
			if strings.Contains(tc.args, "--signal") {
				if len(got) != 3 || got["app"] != "web" {
					t.Fatal(out)
				}
			} else if !strings.Contains(out, "hive version --service") {
				t.Fatal(out)
			}
			if strings.Contains(tc.args, "--refresh") && (got["scope"] != "app" || got["target"] != "web" || got["requestedRefresh"] != true || got["guard"] != nil) {
				t.Fatal(out)
			}
			if strings.Contains(tc.args, "--require-new-volume") && (got["scope"] != "share" || got["target"] != "web/books" || !reflect.DeepEqual(got["requestedNewVolumes"], []any{"saved"}) || got["guard"] != nil) {
				t.Fatal(out)
			}
		})
	}
}

func TestStreamedApplySafeguards(t *testing.T) {
	app := url.Values{"intent": {"scoped"}, "scope": {"web"}}
	zone := url.Values{"intent": {"scoped"}, "scope": {"zone:web"}}
	share := url.Values{"intent": {"fresh"}, "scope": {"share:web/docs"}, "new-volume": {"store"}}
	refresh := url.Values{"intent": {"refresh"}, "scope": {"web"}}
	all := url.Values{"intent": {"all"}}
	const fresh = `{"scope":"share","target":"web/docs","guard":{"target":"share:web/docs","allowed":true,"newVolumes":["store"],"volumeApp":"web"},"ok":true,"outcome":"applied","checks":"passed"}`
	const preview = `{"scope":"app","target":"web","guard":{"target":"web","allowed":true},"preflight":"passed","refusals":[],"changes":[]}`
	many := url.Values{"intent": {"fresh"}, "scope": {"share:web/docs"}, "new-volume": {"store", "index"}}
	both := strings.Replace(fresh, `"newVolumes":["store"]`, `"newVolumes":["store","index"]`, 1)
	const zonePreview = `{"scope":"zone","target":"web","guard":{"target":"zone:web","allowed":true},"preflight":"passed","refusals":[],"changes":[]}`
	for _, tc := range []struct {
		path  string
		query url.Values
		code  int
		data  string
		valid bool
	}{
		{wire.Apply, share, 0, fresh, true},
		{wire.Apply, many, 0, both, true},
		{wire.Apply, many, 0, fresh, false},
		{wire.Apply, share, 0, both, false},
		{wire.Apply, many, 0, strings.Replace(both, "index", "other", 1), false},
		{wire.Apply, share, 0, strings.Replace(fresh, "store", "other", 1), false},
		{wire.Apply, share, 0, strings.Replace(fresh, "share:web/docs", "share:web/other", 1), false},
		{wire.Apply, share, 0, strings.Replace(fresh, `"volumeApp":"web"`, `"volumeApp":"other"`, 1), false},
		{wire.Apply, app, 0, `{"scope":"app","target":"web","ok":true,"outcome":"applied","checks":"passed"}`, false},
		{wire.Apply, app, 1, `{"scope":"app","target":"web","ok":false,"outcome":"refused"}`, true},
		{wire.Apply, all, 1, `{"scope":"all","ok":false,"outcome":"unchanged","checks":"failed"}`, true},
		{wire.Apply, all, 1, `{"scope":"all","ok":false,"outcome":"partial","checks":"skipped"}`, true},
		{wire.Apply, all, 0, `{"scope":"all","ok":true,"outcome":"applied","checks":"failed"}`, false},
		{wire.PreviewApply, app, 0, preview, true},
		{wire.PreviewApply, zone, 0, zonePreview, true},
		{wire.PreviewApply, zone, 0, preview, false},
		{wire.PreviewApply, app, 0, zonePreview, false},
		{wire.PreviewApply, zone, 0, strings.Replace(zonePreview, "zone:web", "web", 1), false},
		{wire.PreviewApply, refresh, 0, preview, false},
		{wire.PreviewApply, refresh, 0, strings.Replace(preview, `"allowed":true`, `"allowed":true,"refresh":true`, 1), true},
		{wire.PreviewApply, app, 0, strings.Replace(preview, `"allowed":true`, `"allowed":false`, 1), false},
		{wire.PreviewApply, app, 0, strings.Replace(preview, `"refusals":[]`, `"refusals":["blocked"]`, 1), false},
		{wire.PreviewApply, app, 1, `{"scope":"app","target":"web","preflight":"blocked","refusals":["missing files"],"changes":[]}`, true},
	} {
		if validStreamResult(tc.path, tc.query, tc.code, []byte(tc.data)) != tc.valid {
			t.Errorf("%s %v exit %d: want valid=%t for %s", tc.path, tc.query, tc.code, tc.valid, tc.data)
		}
	}
}

func TestStreamedUpdateOutcomes(t *testing.T) {
	q := url.Values{"zone": {"apps"}}
	const completed = `{"action":"update","intent":"automatic_check","scope":"zone","zone":"apps","zones":[{"zone":"apps","outcome":"completed","apps":[{"app":"web","outcome":"held"}]}],"ok":true,"outcome":"completed"}`
	for _, row := range []struct{ from, to string }{
		{"held", "rolled_back"}, {"held", "failed"}, {"automatic_check", "owner_trial"}, {`"scope":"zone"`, `"scope":"all"`},
	} {
		if validStreamResult(wire.UpdateZoneResult, q, 0, []byte(strings.Replace(completed, row.from, row.to, 1))) {
			t.Errorf("accepted %q in place of %q", row.to, row.from)
		}
	}
	if !validStreamResult(wire.UpdateZoneResult, q, 0, []byte(completed)) {
		t.Fatal("skipping a held app is normal for a zone sweep")
	}
	const none = `{"action":"update","intent":"automatic_check","scope":"all","zones":[],"ok":true,"outcome":"completed"}`
	if !validStreamResult(wire.UpdateAllResult, nil, 0, []byte(none)) {
		t.Fatal("an empty host is a valid result")
	}
}
