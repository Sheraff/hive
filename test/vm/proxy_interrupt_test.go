//go:build vm

package vm

import (
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

func TestInterruptedProxy(t *testing.T) {
	chain(t, step{"ordinary sites", installed},
		step{"interrupt a public route change", func(t *testing.T, m *machine) { interruptSite(t, m, false) }},
		step{"private sites", privateNames},
		step{"interrupt a private route change", func(t *testing.T, m *machine) { interruptSite(t, m, true) }},
		step{"lose the successful reload response", interruptAfterReload},
		step{"remove a site before stopping its app", interruptRemoval})
}

// Only inside the disposable VM. Kill the Hive service after its last
// file write, immediately before or after the real reload. Leave Caddy up.
func interruptReload(t *testing.T, m *machine, after bool) {
	if after {
		m.must(t, "touch /run/test-after-hive")
	}
	t.Helper()
	m.must(t, `set -eu
cp /usr/bin/caddy /root/test-real-caddy
cat >/root/test-interrupt-caddy <<'SCRIPT'
#!/bin/sh
set -eu
if [ "$1" = reload ]; then
	test "$PPID" = "$(systemctl show --property MainPID --value hive.service)"
	test "$(readlink /proc/$PPID/exe)" = /usr/local/bin/hive
	if test -f /run/test-after-hive; then
		rm /run/test-after-hive
		/root/test-real-caddy "$@"
	fi
	echo "$PPID" >/run/test-killed-hive
	kill -KILL "$PPID"
	exit 1
fi
exec /root/test-real-caddy "$@"
SCRIPT
chmod 700 /root/test-interrupt-caddy
mount --bind /root/test-interrupt-caddy /usr/bin/caddy`)
	out, status := m.apply()
	if status == 0 {
		t.Fatal("the service survived the cut", out)
	}
	m.must(t, `set -eu
umount /usr/bin/caddy
old=$(cat /run/test-killed-hive)
rm /run/test-killed-hive
for i in $(seq 100); do
	current=$(systemctl show --property MainPID --value hive.service)
	if [ "$current" != "$old" ] && [ "$current" != 0 ] && systemctl is-active --quiet hive.service; then exit 0; fi
	sleep 0.1
done
exit 1`)
	t.Log("interrupted apply:", out)
}

func interruptSite(t *testing.T, m *machine, private bool) {
	const site = "zones/beta/site/proxy.caddy"
	const installed = "/etc/caddy/sites/site.caddy"
	m.clearOfTick(t, 65)
	public := "site.hive.test"
	host, bind, upstream := public, "127.0.0.1", "127.0.0.1:20100"
	if private {
		host, bind, upstream = "site.home.example.com", "100.64.0.2", "127.0.0.1:20101"
	}
	ask := func() string {
		return m.must(t, "curl -fsS --max-time 5 --resolve "+host+":443:"+bind+" https://"+host+"/hive-route")
	}
	m.edit(t, site, func(s string) string {
		return strings.Replace(s, "reverse_proxy "+upstream, "respond /hive-route before\n\treverse_proxy "+upstream, 1)
	})
	m.sendConfig(t)
	m.applyOK(t)
	if got := ask(); got != "before" {
		t.Fatal(got)
	}
	before, app := m.caddyProcess(t), m.started(t, "beta", "site")
	m.edit(t, site, func(s string) string {
		return strings.Replace(s, "respond /hive-route before", "respond /hive-route after", 1)
	})
	m.sendConfig(t)
	interruptReload(t, m, false)
	m.must(t, "cmp "+configDir+"/"+site+" "+installed)
	if got := ask(); got != "before" {
		t.Fatal("unexpected response before reload", got)
	}
	out, status := m.sh(asOwner + "owner hive check 2>&1")
	t.Logf("%s installed=after live=before check=%d\n%s", host, status, out)
	if status != 1 || !strings.Contains(out, "unconfirmed reload") {
		t.Fatal("check missed the interruption")
	}
	const marker = "/etc/hive/caddy-reload.pending"
	m.must(t, `test "$(stat -c '%u:%g:%a' `+marker+`)" = 0:0:600 && grep -qx install `+marker)
	preview := m.must(t, asOwner+"owner hive apply --all --dry-run 2>&1")
	t.Log("retry preview:", preview)
	testkit.Wants(t, "retry preview", preview, "unconfirmed reload", "hive apply --all --dry-run")
	refuse := func(args, why string) {
		t.Helper()
		out, status := m.sh(asOwner + "owner hive " + args + " 2>&1")
		if status != 1 || !strings.Contains(out, why) {
			t.Fatalf("%s exited %d: %s", args, status, out)
		}
	}
	refuse("diagnose --app site", "Cannot confirm the last Caddy reload")
	refuse("apply --app site --dry-run", "[outside]")
	m.must(t, "echo '# another change' >>"+configDir+"/"+site)
	refuse("apply --app site --dry-run", "[outside]")
	refuse("apply --app site", "outside")
	m.sendConfig(t)
	if private {
		// If another site is removed, an intermediate reload happens
		// before zone changes. Do not send a partially installed private
		// block to Caddy even though the final declaration is valid.
		m.must(t, "set -e; cp "+installed+" /tmp/pending-private; sed -i '/import private/d' "+installed+"; rm "+configDir+"/zones/alpha/web/proxy.caddy; echo '# reload' >>"+configDir+"/zones/alpha/web/web.container")
		refuse("apply --all", "private")
		m.must(t, "test -f /etc/caddy/sites/web.caddy && mv /tmp/pending-private "+installed)
		m.sendConfig(t)
	}
	if got := ask(); got != "before" {
		t.Fatal("unexpected reload on preview or refusal", got)
	}
	out, status = m.apply()
	live := ask()
	t.Logf("unchanged retry=%d live=%s\n%s", status, live, out)
	if live != "after" || status != 0 {
		t.Errorf("%s still serves %q after retry", host, live)
	}
	m.must(t, "test ! -e "+marker)
	testkit.Wants(t, "clean second apply", m.applyOK(t), "Nothing to change.")
	if private {
		if out, code := m.sh("curl -sS --max-time 4 --http1.1 --resolve " + host + ":443:127.0.0.1 https://" + host + "/hive-route"); code != 52 {
			t.Fatal("private route on loopback", code, out)
		}
	}
	if before != m.caddyProcess(t) || app != m.started(t, "beta", "site") {
		t.Fatal("unexpected restart")
	}
}

func interruptAfterReload(t *testing.T, m *machine) {
	m.edit(t, "zones/beta/site/proxy.caddy", func(s string) string {
		return strings.Replace(s, "respond /hive-route after", "respond /hive-route accepted", 1)
	})
	m.sendConfig(t)
	before := m.caddyProcess(t)
	interruptReload(t, m, true)
	if got := m.https(t, "site.hive.test", "/hive-route"); got != "accepted[200]" {
		t.Fatal(got)
	}
	testkit.Wants(t, "reapply after lost successful reply", m.applyOK(t), "unconfirmed reload")
	if before != m.caddyProcess(t) {
		t.Fatal("Caddy restarted")
	}
}

func interruptRemoval(t *testing.T, m *machine) {
	m.drop(t, "zones/alpha/web")
	m.sendConfig(t)
	interruptReload(t, m, false)
	m.must(t, "test ! -e /etc/caddy/sites/web.caddy")
	if got := m.https(t, "web.hive.test", "/hostname"); !strings.HasSuffix(got, "[200]") {
		t.Fatal(got)
	}
	out := m.applyOK(t)
	t.Log("retry after removal:", out)
	testkit.Wants(t, "removal recovery", out, "reload Caddy", "stop web.service")
	if strings.Index(out, "reload Caddy") > strings.Index(out, "stop web.service") {
		t.Fatal("stopped the app before withdrawing the route")
	}
	if got := m.https(t, "web.hive.test", "/hostname"); strings.HasSuffix(got, "[200]") {
		t.Fatal("the removed route still answers", got)
	}
}
