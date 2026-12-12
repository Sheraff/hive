package execute_test

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/execute"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/state"
	"github.com/Sheraff/hive/internal/statetest"
	"github.com/Sheraff/hive/internal/testkit"
)

// The plan of the fixture: the zone shared (ID 2000) with demo-clock and
// demo-graph, the zone sso (ID 2001) with sso and worker.
func desired(t *testing.T) *plan.Desired {
	t.Helper()
	cfg, problems := config.Load(os.DirFS("../../testdata/basic"))
	if len(problems) > 0 {
		t.Fatalf("the fixture has problems: %v", problems)
	}
	d, problems := plan.Build(cfg, map[string]int{"shared": 2000, "sso": 2001}, nil, "4G", plan.Sharing{})
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	return d
}

func fresh(t *testing.T, d *plan.Desired) *state.Fake {
	t.Helper()
	f := statetest.Debian()
	statetest.PlaceSecrets(f, d)
	return f
}

func changes(t *testing.T, d *plan.Desired, f *state.Fake) []diff.Change {
	t.Helper()
	result, err := diff.Compare(d, f)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.Refusals) > 0 {
		t.Fatalf("refusals: %v", result.Refusals)
	}
	return result.Changes
}

// run carries the changes out and returns what was reported, one line per
// event: "<what>: <change>".
func run(list []diff.Change, m execute.Machine) (execute.Outcome, []string) {
	var events []string
	outcome := execute.Run(list, m, func(e execute.Event) {
		events = append(events, e.What+": "+e.Change.String())
	})
	return outcome, events
}

func has(lines []string, want string) bool {
	return slices.Contains(lines, want)
}

// making is the changes that a run reported as being made, in the order it
// reported them.
func making(events []string) []string {
	var out []string
	for _, e := range events {
		if text, found := strings.CutPrefix(e, "making: "); found {
			out = append(out, text)
		}
	}
	return out
}

// without is the changes of a list, as they are printed, but those of
// another.
func without(list, but []diff.Change) []string {
	var out []string
	for _, c := range list {
		if !slices.ContainsFunc(but, func(b diff.Change) bool { return b.String() == c.String() }) {
			out = append(out, c.String())
		}
	}
	return out
}

// of is the lines of a list that begin with one of the scopes, or, with no
// scope, those that begin with none of the zones'.
func of(lines []string, scopes ...string) []string {
	var out []string
	for _, line := range lines {
		scope, _, _ := strings.Cut(line, ": ")
		zone := scope == "shared" || scope == "sso"
		if slices.Contains(scopes, scope) || len(scopes) == 0 && !zone {
			out = append(out, line)
		}
	}
	return out
}

// meeting is where so many callers wait for each other: each is let go when
// all have come. It says no to one who waited five seconds for nothing.
type meeting struct {
	mu   sync.Mutex
	left int
	all  chan struct{}
}

func meet(callers int) *meeting { return &meeting{left: callers, all: make(chan struct{})} }

func (m *meeting) join() bool {
	m.mu.Lock()
	if m.left--; m.left == 0 {
		close(m.all)
	}
	m.mu.Unlock()
	select {
	case <-m.all:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

// machineFunc is a machine whose changes go through a function.
type machineFunc struct {
	execute.Machine
	do func(c diff.Change) error
}

func (m machineFunc) Do(c diff.Change) error { return m.do(c) }

// On a fresh machine every change is made, the proxy's, the logins and the
// secrets included; and a second comparison finds nothing left. What the run
// reports is in the order of the list. What is carried out is in that order
// for the parts that belong to no zone and inside each zone; the zones go
// side by side.
func TestRunOnAFreshMachine(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	list := changes(t, d, f)
	m := statetest.NewMachine(f, d)
	outcome, events := run(list, m)

	if outcome.Made != len(list) || len(outcome.Failures) > 0 || len(outcome.NotMade) > 0 {
		t.Errorf("outcome = %+v, want %d made and nothing else", outcome, len(list))
	}
	if len(m.Done) != len(list) {
		t.Fatalf("%d changes were carried out, want %d", len(m.Done), len(list))
	}
	all := without(list, nil)
	testkit.Lines(t, "what the run reported as being made", making(events), all)
	// (The apps of a zone are started together, at the end of its changes:
	// those begin in no one order.)
	apps := func(lines []string) (others, starts []string) {
		for _, line := range lines {
			if strings.Contains(line, ": (re)start ") {
				starts = append(starts, line)
			} else {
				others = append(others, line)
			}
		}
		slices.Sort(starts)
		return others, starts
	}
	for _, scopes := range [][]string{nil, {"shared"}, {"sso"}} {
		got, gotStarts := apps(of(m.Done, scopes...))
		want, wantStarts := apps(of(all, scopes...))
		testkit.Lines(t, fmt.Sprintf("what was carried out, of %v", scopes), got, want)
		testkit.Lines(t, fmt.Sprintf("the apps that were started, of %v", scopes), gotStarts, wantStarts)
	}
	// Nothing of a zone before the firewall and what the zones share, and
	// the proxy's files after every zone.
	ofAZone := func(done string) bool { return len(of([]string{done}, "shared", "sso")) == 1 }
	first, last := slices.IndexFunc(m.Done, ofAZone), len(m.Done)-1
	for !ofAZone(m.Done[last]) {
		last--
	}
	if len(of(m.Done[first:last+1])) != 0 || !has(m.Done[:first], "firewall: load the firewall table of the zones") || !has(m.Done[last+1:], "proxy: reload Caddy") {
		t.Errorf("the zones' changes are not together, after the firewall's and before the proxy's:\n%s", strings.Join(m.Done, "\n"))
	}
	for _, want := range []string{
		"making: firewall: load the firewall table of the zones",
		"making: shared: install its login to the registries, to pull private images",
		"making: sso: store the secret sso:.env in the zone's store, from /etc/hive/secrets/sso/.env",
		"making: sso: (re)start worker.service with the new settings",
		"making: proxy: install /etc/caddy/Caddyfile",
		"making: proxy: reload Caddy",
	} {
		if !has(events, want) {
			t.Errorf("no event %q in:\n%s", want, strings.Join(events, "\n"))
		}
	}
	if left := changes(t, d, f); len(left) > 0 {
		t.Errorf("after the run, changes are left: %v", left)
	}
}

// The proxy's changes that follow each other are handed over together: they
// are one set of files for Caddy. On a fresh machine that is once, after
// the zones: the files, then the reload.
func TestTheProxysChangesAreMadeAsOne(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	m := statetest.NewMachine(f, d)
	run(changes(t, d, f), m)
	if len(m.Groups) != 1 {
		t.Fatalf("the proxy's changes were handed over %d times, want once: %q", len(m.Groups), m.Groups)
	}
	group := m.Groups[0]
	if group[0] != "proxy: install /etc/caddy/Caddyfile" || group[len(group)-1] != "proxy: reload Caddy" {
		t.Errorf("the group is %q, want the files first and the reload last", group)
	}
	for _, c := range group {
		if !strings.HasPrefix(c, "proxy: ") {
			t.Errorf("%q is in the proxy's group", c)
		}
	}
}

// When Caddy refuses the files at the reload, none of the group's changes
// is made, the run stops there, and what Caddy said is the failure.
func TestAReloadThatCaddyRefusesLeavesTheProxyAsItWas(t *testing.T) {
	d := desired(t)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	const site = "/etc/caddy/sites/demo-clock.caddy"
	before, _ := f.ReadFile(site)
	f.PutFile(site, 0o644, 0, 0, []byte("what an earlier run installed\n"))
	// Something to do after the proxy, to see that the run stops: a site
	// that no app has is taken away before the zones are touched, a zone
	// has a change of its own, and the site above comes last.
	const stray = "/etc/caddy/sites/gone.caddy"
	f.PutFile(stray, 0o644, 0, 0, []byte("gone.example.com {\n}\n"))
	f.PutFile(plan.CronDeny, 0o644, 0, 0, []byte("hive-shared\n"))
	list := changes(t, d, f)

	m := statetest.NewMachine(f, d)
	m.RefuseReload = "listening on :22: address already in use"
	outcome, events := run(list, m)

	if len(outcome.Failures) != 1 || outcome.Failures[0] != "proxy: the proxy step did not finish: listening on :22: address already in use" {
		t.Errorf("failures = %q", outcome.Failures)
	}
	if !has(events, "failed: proxy: the proxy step did not finish") {
		t.Errorf("the failure was not reported: %q", events)
	}
	if outcome.Made != 0 || len(m.Done) != 0 {
		t.Errorf("%d changes made (%q), want none", outcome.Made, m.Done)
	}
	if len(outcome.NotMade) != 3 {
		t.Errorf("not made: %v, want the zone's change and the two for %s", outcome.NotMade, site)
	}
	if now, _ := f.ReadFile(site); string(now) != "what an earlier run installed\n" {
		t.Errorf("%s was changed", site)
	}
	if info, _ := f.Stat(stray); info.Kind != state.File {
		t.Errorf("%s was removed", stray)
	}
	// Without the refusal, the same list goes through.
	m.RefuseReload = ""
	if outcome, _ := run(list, m); len(outcome.Failures) > 0 {
		t.Fatalf("failures: %v", outcome.Failures)
	}
	if now, _ := f.ReadFile(site); string(now) != string(before) {
		t.Errorf("%s was not installed", site)
	}
}

// Every change of a zone says which zone it is of, so that a zone named
// like a part of the setup is carried out as a zone, and not handed over
// with the proxy's files.
func TestAZoneNamedLikeAPart(t *testing.T) {
	cfg, problems := config.Load(os.DirFS(testkit.Config(t, map[string]string{
		"Caddyfile":                     "import sites/*.caddy\n",
		"zones/proxy/app/app.container": "[Container]\nImage=x\nPublishPort=127.0.0.1:20000:80\n",
	})))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	d, problems := plan.Build(cfg, map[string]int{"proxy": 2000}, nil, "4G", plan.Sharing{})
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	f := statetest.Debian()
	list := changes(t, d, f)
	m := statetest.NewMachine(f, d)
	run(list, m)
	for _, want := range []string{
		"proxy: create the user hive-proxy, ID 2000",
		"proxy: install /etc/containers/systemd/users/2000/app.container",
		"proxy: (re)start app.service with the new settings",
		"proxy: install /etc/caddy/Caddyfile",
	} {
		if !has(m.Done, want) {
			t.Errorf("%q was not carried out", want)
		}
	}
	for _, group := range m.Groups {
		for _, c := range group {
			if !strings.HasPrefix(c, "proxy: install /etc/caddy/") && c != "proxy: create the folder /etc/caddy/sites" && c != "proxy: reload Caddy" {
				t.Errorf("%q, a change of the zone named proxy, was handed over with the proxy's files", c)
			}
		}
	}
}

// A unit that does not start is a failure, and the run goes on: the other
// apps and zones are still brought up.
func TestAUnitThatDoesNotStartStopsNothing(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	list := changes(t, d, f)
	m := statetest.NewMachine(f, d)
	const restart = "shared: (re)start demo-clock.service with the new settings"
	m.Fail[restart] = "Job for demo-clock.service failed"
	outcome, events := run(list, m)

	if len(outcome.Failures) != 1 || outcome.Failures[0] != restart+": Job for demo-clock.service failed" {
		t.Errorf("failures = %q", outcome.Failures)
	}
	if len(outcome.NotMade) > 0 {
		t.Errorf("%d changes were not tried, want the run to go on", len(outcome.NotMade))
	}
	if !has(events, "failed: "+restart) {
		t.Error("the failure was not reported")
	}
	for _, want := range []string{
		"shared: (re)start demo-graph.service with the new settings",
		"sso: (re)start sso.service with the new settings",
	} {
		if !has(m.Done, want) {
			t.Errorf("%q was not carried out after the failure", want)
		}
	}
}

// Any other failure stops the run: what follows builds on it.
func TestAnyOtherFailureStopsTheRun(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	list := changes(t, d, f)
	m := statetest.NewMachine(f, d)
	const load = "firewall: load the firewall table of the zones"
	m.Fail[load] = "nft said no"
	outcome, events := run(list, m)

	if len(outcome.Failures) != 1 || !strings.HasPrefix(outcome.Failures[0], load+": nft said no") {
		t.Errorf("failures = %q", outcome.Failures)
	}
	// The table of the zones' rights, and the firewall's four before the
	// one that fails.
	if outcome.Made != 5 || outcome.Made+1+len(outcome.NotMade) != len(list) {
		t.Errorf("%d made and %d not made, of %d: want 5 made, then the failure, then all the rest not made", outcome.Made, len(outcome.NotMade), len(list))
	}
	for _, done := range m.Done {
		if strings.HasPrefix(done, "shared: ") || strings.HasPrefix(done, "zones: ") {
			t.Errorf("%q was carried out after the firewall failed", done)
		}
	}
	if has(events, "making: zones: install /etc/hive/zone-hosts") {
		t.Error("a change after the failure was reported as being made")
	}
}

// When a zone's user manager is (re)started, it starts the zone's units by
// itself and the list has no change for them. The run waits for each of
// them at the end of the zone's changes, and reports one that is down.
func TestUnitsAreWaitedForAfterTheirManagerStarts(t *testing.T) {
	d := desired(t)
	f, err := statetest.Converged(d)
	if err != nil {
		t.Fatal(err)
	}
	// As after the firewall unit was stopped: both user managers are down.
	for _, z := range d.Zones {
		f.Units[z.Manager] = state.Unit{}
		for _, a := range z.Apps {
			delete(f.ZoneUnits, state.ZoneUnitKey(z.UID, a.Unit))
		}
	}
	// (The store of a stopped zone cannot be seen: the secrets of sso are
	// stored again, and sso.service, which reads them, is started with them.)
	list := changes(t, d, f)
	if len(list) != 5 || list[0].Kind != diff.StartUnit || list[1].Kind != diff.StartUnit || list[4].Unit != "sso.service" {
		t.Fatalf("the changes are %v, want the start of the two user managers, and the secrets of sso stored again", list)
	}

	m := statetest.NewMachine(f, d)
	m.Down[state.ZoneUnitKey(2001, "worker.service")] = true
	outcome, events := run(list, m)

	// (sso.service is not waited for here: its restart is a change.)
	// (The units of a zone are waited for together, and the zones side by
	// side: the waits begin in no one order.)
	wantWaited := []string{"shared/demo-clock.service", "shared/demo-graph.service", "sso/worker.service"}
	slices.Sort(m.Waited)
	if strings.Join(m.Waited, " ") != strings.Join(wantWaited, " ") {
		t.Errorf("waited for %v, want %v", m.Waited, wantWaited)
	}
	if len(outcome.Failures) != 1 || !strings.Contains(outcome.Failures[0], "sso: worker.service did not come up with its user manager") {
		t.Errorf("failures = %q, want the one unit that is down", outcome.Failures)
	}
	if !has(events, "not-up: sso: worker.service did not come up with its user manager") {
		t.Errorf("the unit that is down was not reported: %q", events)
	}
	// What is reported is in the order of the list.
	if events[0] != "making: shared: start its systemd user manager" {
		t.Errorf("the first event is %q", events[0])
	}
}

// A unit that a later change (re)starts is waited for by that change, and
// not a second time.
func TestUnitsStartedByAChangeAreNotWaitedForTwice(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	m := statetest.NewMachine(f, d)
	outcome, _ := run(changes(t, d, f), m)
	if len(outcome.Failures) > 0 {
		t.Fatalf("failures: %v", outcome.Failures)
	}
	if len(m.Waited) > 0 {
		t.Errorf("waited for %v; every unit was (re)started by a change of its own", m.Waited)
	}
}

// The zones are changed side by side: here the start of each zone's user
// manager waits for the other's to have begun. The run reports its changes
// in the order of the list all the same.
func TestZonesAreChangedSideBySide(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	list := changes(t, d, f)
	inner := statetest.NewMachine(f, d)
	managers := meet(2)
	outcome, events := run(list, machineFunc{inner, func(c diff.Change) error {
		if c.Kind == diff.StartUnit && c.Zone != nil && !managers.join() {
			t.Errorf("%s: the user manager of the other zone was not started meanwhile", c)
		}
		return inner.Do(c)
	}})
	if outcome.Made != len(list) || len(outcome.Failures) > 0 || len(outcome.NotMade) > 0 {
		t.Errorf("outcome = %+v, want %d made and nothing else", outcome, len(list))
	}
	testkit.Lines(t, "what the run reported as being made", making(events), without(list, nil))
}

// The apps of a zone that the list starts one after the other are started
// together: here the start of each app of the zone shared waits for the
// other's to have begun.
func TestTheAppsOfAZoneAreStartedTogether(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	list := changes(t, d, f)
	inner := statetest.NewMachine(f, d)
	apps := meet(2)
	outcome, events := run(list, machineFunc{inner, func(c diff.Change) error {
		if c.Kind == diff.ZoneRestart && c.Zone.Name == "shared" && !apps.join() {
			t.Errorf("%s: the other app of the zone was not started meanwhile", c)
		}
		return inner.Do(c)
	}})
	if outcome.Made != len(list) || len(outcome.Failures) > 0 || len(outcome.NotMade) > 0 {
		t.Errorf("outcome = %+v, want %d made and nothing else", outcome, len(list))
	}
	testkit.Lines(t, "what the run reported as being made", making(events), without(list, nil))
}

// A failure that stops the run, in a zone, while another zone is being
// changed: no change is begun after it, in either zone or after them, and
// when what the other zone was doing fails too, both failures are reported,
// in the order of the list.
func TestAFailureInAZoneStopsTheOtherZonesToo(t *testing.T) {
	d := desired(t)
	f := fresh(t, d)
	list := changes(t, d, f)
	inner := statetest.NewMachine(f, d)
	reloads := meet(2)
	outcome, events := run(list, machineFunc{inner, func(c diff.Change) error {
		if c.Kind == diff.ZoneReload {
			if !reloads.join() {
				t.Errorf("%s: the other zone did not come to the same change meanwhile", c)
			}
			return errors.New("systemd said no")
		}
		return inner.Do(c)
	}})
	const reload = "make the zone's systemd read its units again: systemd said no"
	testkit.Lines(t, "the failures", outcome.Failures, []string{"shared: " + reload, "sso: " + reload})
	if outcome.Made+2+len(outcome.NotMade) != len(list) {
		t.Errorf("%d made, 2 failed and %d not made, of %d", outcome.Made, len(outcome.NotMade), len(list))
	}
	for _, want := range []string{
		"shared: (re)start demo-clock.service with the new settings",
		"sso: (re)start sso.service with the new settings",
		"proxy: reload Caddy",
	} {
		if !slices.ContainsFunc(outcome.NotMade, func(c diff.Change) bool { return c.String() == want }) {
			t.Errorf("%q is not among the changes that were not made", want)
		}
		if has(inner.Done, want) {
			t.Errorf("%q was carried out after the failure", want)
		}
	}
	// Everything that was begun is reported, in the order of the list.
	testkit.Lines(t, "what the run reported as being made", making(events), without(list, outcome.NotMade))
}
