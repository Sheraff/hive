package diff_test

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

const (
	networkDir  = "/etc/containers/systemd/users/2000/"
	networkPath = networkDir + "zone.network"
)

func networkPlan(t *testing.T, network, alias string) *plan.Desired {
	t.Helper()
	web := "[Container]\nImage=x/web:main\nContainerName=web\n"
	files := fstest.MapFS{
		"Caddyfile":                  {Data: []byte("import sites/*.caddy\n")},
		"zones/apps/db/db.container": {Data: []byte("[Container]\nImage=x/db:main\nNetwork=none\n")},
	}
	if network != "" {
		files["zones/apps/zone.network"] = &fstest.MapFile{Data: []byte(network)}
		web += "Network=zone.network\nNetworkAlias=" + alias + "\n"
	}
	files["zones/apps/web/web.container"] = &fstest.MapFile{Data: []byte(web)}
	cfg, problems := config.Load(files)
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	d, problems := plan.Build(cfg, map[string]int{"apps": 2000}, nil, "4G", plan.Sharing{})
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	return d
}

func TestZoneNetwork(t *testing.T) {
	plain := networkPlan(t, "", "")
	with := networkPlan(t, "[Network]\n", "api")
	z := with.Zones[0]
	if n := z.Network; n == nil || n.Path != networkPath || string(n.Content) != "[Network]\n" || n.UID != 0 || n.GID != 0 || n.Mode != 0o644 {
		t.Fatalf("network file: %+v", n)
	}
	if z.Apps[0].Network != "none" || z.Apps[1].Network != "zone.network" || !slices.Equal(z.Apps[1].NetworkAliases, []string{"api"}) {
		t.Fatalf("network membership: %+v", z.Apps)
	}

	f := converged(t, plain)
	apply := func(d *plan.Desired, want ...string) {
		t.Helper()
		r := compare(t, d, f)
		testkit.Lines(t, "refusals", r.Refusals, nil)
		testkit.Lines(t, "changes", lines(r.Changes), want)
		for _, change := range r.Changes {
			statetest.Apply(f, d, change)
		}
		testkit.Lines(t, "what remains", lines(compare(t, d, f).Changes), nil)
	}
	const (
		installWeb = "apps: replace " + networkDir + "web.container: its content differs"
		reload     = "apps: make the zone's systemd read its units again"
		restart    = "apps: (re)start web.service with the new settings"
	)
	apply(with, "apps: install "+networkPath, installWeb, reload, restart)
	apply(networkPlan(t, "[Network]\n", "worker"), installWeb, reload, restart)
	apply(networkPlan(t, "[Network]\nDriver=bridge\n", "worker"), "apps: replace "+networkPath+": its content differs", reload)
	apply(plain, "apps: stop zone-network.service and remove the Podman network systemd-zone", installWeb,
		"apps: remove "+networkPath+": the config has no such file", reload, restart)
}

// Never remove a declaration after failing to remove the Podman network.
// A later apply must be able to retry, including when the unit was stopped.
func TestNetworkRemovalFailure(t *testing.T) {
	f := converged(t, networkPlan(t, "[Network]\n", "api"))
	plain := networkPlan(t, "", "")
	changes := compare(t, plain, f).Changes
	if len(changes) == 0 || changes[0].Kind != diff.RemoveNetwork {
		t.Fatalf("changes: %v", changes)
	}
	m := statetest.NewMachine(f, plain)
	m.Fail[changes[0].String()] = "network is still in use"
	out := execute.Run(changes, m, func(execute.Event) {})
	if len(out.Failures) != 1 || len(out.NotMade) != len(changes)-1 {
		t.Fatalf("outcome: %+v", out)
	}
	testkit.Lines(t, "retry", lines(compare(t, plain, f).Changes), lines(changes))
}

func TestNetworkTransientScopes(t *testing.T) {
	d := networkPlan(t, "[Network]\n", "api")
	f := converged(t, d)
	const (
		ns    = "rootless-netns-4c9097fd.scope"
		dns   = "run-p882-i1182.scope"
		other = "run-p885-i1186.scope"
	)
	f.DNSScopes = map[int]map[string]bool{2000: {dns: true}}
	for _, name := range []string{ns, dns, other} {
		f.PutFile("/run/user/2000/systemd/transient/"+name, 0o644, 2000, 2000, nil)
	}
	notes := strings.Join(compare(t, d, f).Notes, "\n")
	if strings.Contains(notes, ns) || strings.Contains(notes, dns) || !strings.Contains(notes, other) {
		t.Errorf("want only the unrelated scope in: %s", notes)
	}
	f.DNSScopes = nil
	if !strings.Contains(strings.Join(compare(t, d, f).Notes, "\n"), dns) {
		t.Error("an unidentified scope was ignored")
	}
}
