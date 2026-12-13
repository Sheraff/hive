package cli

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/wire"
)

func TestZoneJournalInputs(t *testing.T) {
	for _, verb := range []string{"logs", "history"} {
		for _, flags := range []string{"--zone apps --zone second", "--zone apps --app web", "--zone apps web", "--zone .*", "--zone apps -n -2"} {
			out, diag, code := runEnv(t, Env{}, strings.Fields(verb+" "+flags)...)
			if code != exitUsage || out != "" || diag == "" {
				t.Error(verb, flags, code, out, diag)
			}
		}
	}
}

func TestZoneJournalOlderService(t *testing.T) {
	for verb, path := range map[string]string{"logs": wire.LogsZone, "history": wire.HistoryZone} {
		env := getReply(t, path, 404, "404 page not found")
		out, diag, code := runEnv(t, env, verb, "--zone", "apps")
		if code != exitRefused || out != "" || !strings.Contains(diag, "hive version --service") {
			t.Error(verb, code, out, diag)
		}
	}
}

func TestZoneHistoryReply(t *testing.T) {
	for _, body := range []string{
		"null",
		`[{"zone":"apps","time":"2026-12-11T00:00:00Z"}]`,
		`[{"app":"web","zone":"apps"},{"app":"db","zone":"apps"}]`,
		`[{"app":"web","zone":"apps","time":"2026-12-11T00:00:00Z"},{"app":"db","zone":"private","time":"2026-12-10T00:00:00Z"}]`,
	} {
		out, diag, code := runEnv(t, getReply(t, wire.HistoryZone, 200, body), "history", "--zone", "apps", "--json")
		if code != exitRefused || diag != "" || !json.Valid([]byte(out)) || !strings.Contains(out, "Unexpected deployment history") ||
			strings.Contains(out, "private") || strings.Contains(out, "web") {
			t.Error(code, out, diag)
		}
	}
	out, diag, code := runEnv(t, getReply(t, wire.HistoryZone, 200, "[]"), "history", "--zone", "apps", "--json")
	if code != exitDone || diag != "" || !strings.Contains(out, `"entries": []`) || !strings.Contains(out, `"zone": "apps"`) ||
		!strings.Contains(out, "hive status --zone apps") || strings.Contains(out, "--app") {
		t.Error(code, out, diag)
	}
}
