package cli

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/wire"
)

func statusReply(t *testing.T, code int, body string) Env {
	t.Helper()
	return getReply(t, wire.Status, code, body)
}

func getReply(t *testing.T, path string, code int, body string) Env {
	t.Helper()
	socket := filepath.Join(t.TempDir(), "status.sock")
	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	server := http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != path {
			t.Errorf("expected GET %s, got %s %s", path, r.Method, r.RequestURI)
		}
		w.WriteHeader(code)
		io.WriteString(w, body)
	})}
	go server.Serve(ln)
	t.Cleanup(func() { server.Close() })
	return Env{Socket: socket}
}

const statusHeader = `"time":"2026-12-10T00:36:40Z","config":"/config"`
const statusApp = `{"name":"web","unit":"web.service","zone":"apps","state":"failed","systemd":{"active":"failed"},"detail":{}}`
const statusWeb = `{` + statusHeader + `,"app":"web","zones":[{"name":"apps","state":"running","apps":[` + statusApp + `]}]}`

func TestInvalidStatusResponse(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		host       bool
	}{
		{"missing snapshot", `{}`, true},
		{"missing zones", `{` + statusHeader + `}`, true},
		{"missing time", `{"config":"/config","zones":[]}`, true},
		{"error in sample", `{` + statusHeader + `,"zones":[],"error":"private"}`, true},
		{"contradictory status", `{` + statusHeader + `,"zones":[],"ok":false,"outcome":"failed"}`, true},
		{"unrequested detail", statusWeb, true},
		{"wrong app", strings.Replace(statusWeb, `"app":"web"`, `"app":"private"`, 1), false},
		{"contradictory state", strings.Replace(statusWeb, `"state":"failed"`, `"state":"running"`, 1), false},
		{"contradictory health", strings.Replace(statusWeb, `"detail":{}`, `"detail":{},"health":"healthy","container":{"name":"web","health":"unhealthy"}`, 1), false},
		{"wrong container", strings.Replace(statusWeb, `"detail":{}`, `"detail":{},"container":{"name":"private"}`, 1), false},
		{"missing detail", strings.Replace(statusWeb, `"detail":{}`, `"detail":null`, 1), false},
		{"wrong row", strings.Replace(statusWeb, `"name":"web"`, `"name":"private"`, 1), false},
		{"wrong zone", strings.Replace(statusWeb, `"zone":"apps"`, `"zone":"private"`, 1), false},
		{"extra app", strings.Replace(statusWeb, statusApp, statusApp+`,{"name":"private"}`, 1), false},
		{"missing app", strings.Replace(statusWeb, statusApp, "", 1), false},
		{"unrelated strays", strings.Replace(statusWeb, `"apps":[`, `"strays":["private"],"apps":[`, 1), false},
		{"second result", statusWeb + `{"unexpected":"private"}`, false},
		{"malformed reply", `{"time":"private"`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := statusReply(t, 200, tc.body)
			args := []string{"status"}
			if !tc.host {
				args = append(args, "--app", "web")
			}
			out, diag, code := runEnv(t, env, args...)
			if code != exitRefused || out != "" || diag == "" || strings.Contains(diag, "private") {
				t.Fatal(code, out, diag)
			}
			out, diag, code = runEnv(t, env, append(args, "--json")...)
			var got struct {
				OK                  bool
				Outcome, App, Error string
			}
			if code != exitRefused || diag != "" || json.Unmarshal([]byte(out), &got) != nil || got.OK || got.Outcome != "unknown" ||
				got.Error == "" || !tc.host && got.App != "web" || strings.Contains(out, "private") {
				t.Fatal(code, out, diag)
			}
		})
	}
}

func TestStatusEmptyAndDiagnosticReplies(t *testing.T) {
	for _, zones := range []string{"null", "[]"} {
		env := statusReply(t, 200, `{`+statusHeader+`,"zones":`+zones+`}`)
		out, diag, code := runEnv(t, env, "status")
		if code != exitDone || diag != "" || !strings.Contains(out, "There are no zones") {
			t.Fatal(code, out, diag)
		}
		out, diag, code = runEnv(t, env, "status", "--json")
		if code != exitDone || diag != "" || !strings.Contains(out, `"ok": true`) || !strings.Contains(out, `"outcome": "observed"`) || !strings.Contains(out, `"zones": `+zones) {
			t.Fatal(code, out, diag)
		}
	}
	env := statusReply(t, 200, strings.Replace(statusWeb, `"app":"web"`, `"configError":"broken draft","app":"web"`, 1))
	out, diag, code := runEnv(t, env, "status", "--app", "web", "--json")
	if code != exitDone || diag != "" || !strings.Contains(out, `"ok": true`) || !strings.Contains(out, `"state": "failed"`) || !strings.Contains(out, "broken draft") {
		t.Fatal(code, out, diag)
	}
	env = statusReply(t, 403, `{"error":"Access denied."}`)
	out, diag, code = runEnv(t, env, "status", "--app", "web", "--json")
	if code != exitRefused || diag != "" || !strings.Contains(out, `"outcome": "refused"`) || !strings.Contains(out, "Access denied.") {
		t.Fatal(code, out, diag)
	}
}

func TestStatusWatchRejectsBadSample(t *testing.T) {
	for _, tail := range []string{"", `{"time":"private"`, strings.ReplaceAll(statusWeb, "web", "private")} {
		env := statusReply(t, 200, statusWeb+"\n"+tail)
		out, diag, code := runEnv(t, env, "status", "--app", "web", "--watch", "--json")
		lines := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
		if code != exitRefused || diag != "" || strings.Contains(out, "private") || len(lines) != 2 {
			t.Fatal(code, out, diag)
		}
		for i, line := range lines {
			var got struct {
				OK           bool
				App, Outcome string
			}
			if json.Unmarshal([]byte(line), &got) != nil || got.App != "web" || got.OK != (i == 0) || got.Outcome != []string{"observed", "unknown"}[i] {
				t.Fatal(line)
			}
		}
	}
}
