package service

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/wire"
)

func TestUpdateOnlyRefusals(t *testing.T) {
	w := start(t)
	w.grant("sso")
	for _, c := range []struct {
		uid  int
		want string
	}{{ssoID, `may not ask for "recovery"`}, {ownerID, "has no Hive update policy"}} {
		w.caller.Store(int64(c.uid))
		out, msg, code := w.hive("release", "update", "--app", "demo-clock")
		if code != 1 || out != "" || !strings.Contains(msg, c.want) {
			t.Fatalf("uid %d: %d %s %s", c.uid, code, out, msg)
		}
	}
	if ran := w.zones.commands(); len(ran) != 0 {
		t.Fatal(ran)
	}
	for _, q := range []string{"", "app=one&app=two", "app=one&action=update", "app=one&action=rollback", "app=one&tag=external", "app=one&bad=%XX"} {
		req := httptest.NewRequest("POST", wire.UpdateOnly, nil)
		req.URL.RawQuery = q
		reply := httptest.NewRecorder()
		new(Server).recovery(reply, req)
		if reply.Code != 400 {
			t.Fatalf("%s: %d", q, reply.Code)
		}
	}
}
