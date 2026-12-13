//go:build vm

package vm

import (
	"github.com/Sheraff/hive/internal/testkit"
	"testing"
)

// One app uses [updates] and [folders]. Its worker records the
// version it actually receives over the bridge, independently of Hive.
func TestGuardedCatalog(t *testing.T) {
	chain(t, step{"catalog with a stateful consumer", installCatalog},
		step{"attach a read-only folder to an automatic app", attachCatalog},
		step{"promote, roll back offline and resume", rollCatalog})
}

func attachCatalog(t *testing.T, m *machine) {
	worker := m.started(t, "apps", "indexer")
	readyCatalog(t, m)
	guardCmd(t, m, "owner hive release status --app feed --json", 0, `"held": false`)
	m.as(t, "owner", "umask 077; mkdir Archive; echo marker > Archive/example")
	m.must(t, asOwner+"owner hive share --app feed /home/owner/Archive --at /archive")
	const share = "owner hive apply --share feed/archive"
	m.must(t, asOwner+share+" --dry-run && "+share)
	readyCatalog(t, m)
	if m.started(t, "apps", "indexer") != worker {
		t.Fatal("changing the feed restarted its consumer")
	}
	checkViews(t, m)
}
func checkViews(t *testing.T, m *machine) {
	t.Helper()
	if got := m.inApp(t, "apps/feed", "cat /archive/example"); got != "marker" {
		t.Fatalf("expected a readable marker, got %q", got)
	}
	testkit.Wants(t, "read-only feed", m.refusedInApp(t, "apps/feed", "touch /archive/write"), "Read-only file system")
	testkit.Wants(t, "live storage", m.must(t, asOwner+"owner hive storage --app indexer --live --json"), "indexer-state", `"comparison": "matching"`)
}
func rollCatalog(t *testing.T, m *machine) {
	m.clearOfTick(t, 150)
	worker := m.started(t, "apps", "indexer")
	peer := m.started(t, "apps", "one")
	before := m.must(t, "echo "+buildOf("feed"))
	m.push(t, "one", "good")
	next := m.push(t, "feed", "good")
	guardCmd(t, m, "owner hive release update --app feed --json", 0, `"outcome": "updated"`)
	verifyIndex(t, m, next)
	readyCatalog(t, m)
	checkViews(t, m)
	m.must(t, "systemctl stop hive-test-registry.service")
	guardCmd(t, m, "owner hive release rollback --app feed --json", 0, `"held": true`)
	verifyIndex(t, m, before)
	readyCatalog(t, m)
	checkViews(t, m)
	if m.started(t, "apps", "one") != peer || m.started(t, "apps", "indexer") != worker {
		t.Fatal("targeted rollout restarted another app")
	}
	m.must(t, "systemctl start hive-test-registry.service")
	m.restart(t)
	readyCatalog(t, m)
	verifyIndex(t, m, before)
	guardCmd(t, m, "owner hive release status --app feed --json", 0, `"held": true`)
	checkViews(t, m)
	guardCmd(t, m, "owner hive release resume --app feed", 0, "RESUMED")
	guardCmd(t, m, "owner hive release update --app feed --json", 1, `"outcome": "rejected"`)
	verifyIndex(t, m, before)
	guardCmd(t, m, "owner hive release retry --app feed --json", 0, `"outcome": "updated"`)
	verifyIndex(t, m, next)
	readyCatalog(t, m)
	checkViews(t, m)
}
