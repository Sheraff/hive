package service

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/plan"
)

func TestBridgeProblem(t *testing.T) {
	z := plan.Zone{Apps: []plan.App{
		{Name: "db", Network: "none"},
		{Name: "one", Network: config.NetworkFile, NetworkAliases: []string{"web"}},
		{Name: "two", Network: config.NetworkFile},
	}}
	const good = `[{"name":"systemd-zone","dns_enabled":true,"driver":"bridge","internal":false,
		"containers":{"b":{"name":"two"},"a":{"name":"one"}}}]
"one" {"systemd-zone":{"Aliases":["web","2e4a95c7bf1a"]}}
"two" {"systemd-zone":{}}`
	if got := bridgeProblem(&z, good); got != "" {
		t.Fatal(got)
	}
	for _, tt := range []struct{ old, replacement, want string }{
		{`"dns_enabled":true`, `"dns_enabled":false`, "DNS"},
		{`"internal":false`, `"internal":true`, "Internal"},
		{`"bridge"`, `"macvlan"`, "bridge"},
		{`"name":"one"`, `"name":"db"`, "members"},
		{`"web"`, `"missing"`, "alias"},
		{`"two" {"systemd-zone":{}}`, `"two" {}`, "attached"},
		{`"two" {"systemd-zone":{}}`, `"two" {"systemd-zone":{},"stray":{}}`, "attached"},
		{`"two" {"systemd-zone":{}}`, "", "Missing"},
		{`[{`, "!", "Cannot read"},
	} {
		if got := bridgeProblem(&z, strings.Replace(good, tt.old, tt.replacement, 1)); !strings.Contains(got, tt.want) {
			t.Errorf("%s to %s: %q, want %q", tt.old, tt.replacement, got, tt.want)
		}
	}
}
