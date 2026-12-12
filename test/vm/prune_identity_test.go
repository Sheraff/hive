//go:build vm

package vm

import (
	"strings"
	"testing"
)

func TestPruneIdentity(t *testing.T) {
	chain(t, step{"normal installation", installed}, step{"interrupted setup and an ambiguous home", pruneIdentity})
}

func pruneIdentity(t *testing.T, m *machine) {
	before := m.started(t, "alpha", "api")
	m.must(t, asOwner+"owner hive shell --app api -- sh -ec 'echo retained >/data/marker' </dev/null")
	refuse := func(names, why string) {
		t.Helper()
		text, code := m.sh(asOwner + "owner hive prune " + names + " </dev/null 2>&1")
		if code != 1 || !strings.Contains(text, why) || !strings.Contains(text, "Nothing was deleted.") || strings.Contains(text, "Type the zone") {
			t.Fatalf("prune %q: %d %s", names, code, text)
		}
	}
	// The group can precede the user. No account yet means no candidate.
	m.must(t, "groupadd --gid 2002 hive-half")
	refuse("--zone half", "no user hive-half")
	// A valid record alone is enough for the first stage of a partial
	// install. No folder, Quadlets, sub-IDs or user manager exist yet.
	m.must(t, `set -e
useradd --uid 2002 --gid 2002 --home-dir /var/lib/hive/zones/half --shell /usr/sbin/nologin --no-create-home -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 hive-half
test ! -e /var/lib/hive/zones/half
test ! -e /etc/containers/systemd/users/2002
mv `+configDir+`/zones/alpha /tmp/retained-alpha
groupadd --gid 2003 hive-stray
useradd --uid 2003 --gid 2003 --home-dir /var/lib/hive/zones/alpha --shell /usr/sbin/nologin --no-create-home -K SUB_UID_COUNT=0 -K SUB_GID_COUNT=0 hive-stray`)
	refuse("--zone half --zone stray", "cannot verify")
	refuse("--zone alpha", "shares")
	refuse("", "shares")
	m.must(t, `set -e
id hive-half
id hive-stray
usermod --home /var/lib/hive/zones/stray --shell /bin/sh hive-stray`)
	refuse("--zone alpha --zone stray", "cannot verify")
	if marker := m.must(t, "in-zone alpha podman exec api cat /data/marker"); marker != "retained" {
		t.Fatal("lost retained volume")
	}
	if m.started(t, "alpha", "api") != before {
		t.Fatal("stopped the valid retained app")
	}
	// Explicit cleanup of the half-installed account still works. A
	// different malformed account cannot be selected in the same batch.
	m.must(t, asOwner+"owner hive prune --zone half")
	m.must(t, "! id hive-half && id hive-stray && id hive-alpha")
	refuse("--zone stray", "cannot verify")
	m.must(t, "mv /tmp/retained-alpha "+configDir+"/zones/alpha")
	m.healthy(t, "alpha", "api", "web")
}
