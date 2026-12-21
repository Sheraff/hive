//go:build vm

package vm

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

// The dependent sorts first. Restarting one unit at a time in name order
// would bring it up against the old server. The manager must stay up.
func TestZoneRestart(t *testing.T) {
	chain(t,
		step{"install an ordered pair", func(t *testing.T, m *machine) {
			m.edit(t, "zones/alpha/api/api.container", func(s string) string {
				s = strings.Replace(s, "[Unit]", "[Unit]\nWants=web.service\nAfter=web.service", 1)
				return strings.Replace(s, "Restart=on-failure", "Restart=no\nExecStartPre=/usr/bin/test ! -e %h/refuse-api", 1)
			})
			installed(t, m)
		}},
		step{"restart the installed pair without applying edits", func(t *testing.T, m *machine) {
			defer func() {
				if t.Failed() {
					log, _ := m.sh(`journalctl -b --no-pager -o short-monotonic _UID=2000 | grep -E '(api|web)\.service|Error:|failed|limit|[Ss]tarting|[Ss]tarted' | tail -65`)
					t.Log(log)
				}
			}()
			const manager = "systemctl show user@2000.service -p InvocationID --value"
			before := m.must(t, manager)
			other := m.started(t, "beta", "site")
			web, api := m.started(t, "alpha", "web"), m.started(t, "alpha", "api")
			// A plan that would break web and add a third app must not be used.
			m.edit(t, "zones/alpha/web/web.container", func(s string) string {
				return strings.Replace(s, "Exec=httpd", "Exec=/missing", 1)
			})
			m.put(t, "zones/alpha/extra/extra.container", "[Container]\nContainerName=extra\nImage=quay.io/prometheus/busybox:latest\nExec=sleep 60\n")
			m.sendConfig(t)
			out := m.must(t, asOwner+"owner hive restart --zone alpha --json")
			var r struct {
				OK            bool
				Zone, Outcome string
				Apps          []struct{ App, Outcome, State, Health string }
			}
			if err := json.Unmarshal([]byte(out), &r); err != nil || !r.OK || r.Zone != "alpha" || r.Outcome != "restarted" || len(r.Apps) != 2 {
				t.Fatal(out, err)
			}
			for i, name := range []string{"api", "web"} {
				a := r.Apps[i]
				if a.App != name || a.State != "running" || a.Health != "healthy" || a.Outcome != "restarted" {
					t.Fatal(out)
				}
			}
			if web == m.started(t, "alpha", "web") || api == m.started(t, "alpha", "api") {
				t.Fatal("an installed container was not replaced")
			}
			ordered := func() {
				t.Helper()
				m.must(t, `set -eu
ready=$(in-zone alpha systemctl --user show web.service -p ActiveEnterTimestampMonotonic --value)
began=$(in-zone alpha systemctl --user show api.service -p ExecMainStartTimestampMonotonic --value)
test "$ready" -gt 0
test "$began" -ge "$ready"
left=$(in-zone alpha systemctl --user list-units --all --no-legend 'hive-restart-*.service')
test -z "$left"`)
			}
			ordered()
			draft := m.must(t, asOwner+"owner hive status --zone alpha --json")
			testkit.Wants(t, "unapplied files", draft, `"quadlet": "changed"`, `"quadlet": "desired-only"`)
			// A refused startup must not hide the successful sibling or
			// cause a second restart attempt.
			m.must(t, `in-zone alpha sh -c 'touch "$HOME/refuse-api"'`)
			web = m.started(t, "alpha", "web")
			out, code := m.sh(asOwner + "owner hive restart --zone alpha --json")
			if code != 1 || json.Unmarshal([]byte(out), &r) != nil || r.OK || r.Outcome != "failed" || len(r.Apps) != 2 ||
				r.Apps[0].App != "api" || r.Apps[0].Outcome != "failed" ||
				r.Apps[1].App != "web" || r.Apps[1].Outcome != "restarted" || web == m.started(t, "alpha", "web") {
				t.Fatalf("partial restart (%d) %s", code, out)
			}
			m.must(t, `in-zone alpha sh -c 'rm "$HOME/refuse-api"'`)
			// Combine recovery and the stopped-member case. Keep the
			// normal systemd start limit in force throughout the drill.
			m.must(t, "in-zone alpha systemctl --user stop api.service")
			text := m.must(t, asOwner+"owner hive restart --zone alpha")
			testkit.Wants(t, "restart with a stopped member", text, "RESTARTED   alpha/api", "RESTARTED   alpha/web")
			m.healthy(t, "alpha", "api", "web")
			ordered()
			if before == "" || m.must(t, manager) != before || m.started(t, "beta", "site") != other {
				t.Fatal("restart changed the user manager or the other zone")
			}
		}},
	)
}
