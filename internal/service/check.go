package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Sheraff/hive/internal/config"
	"github.com/Sheraff/hive/internal/diff"
	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/probe"
	"github.com/Sheraff/hive/internal/settings"
	"github.com/Sheraff/hive/internal/zone"
)

// check answers GET /v1/check: every check, now. It reports and changes
// nothing.
func (s *Server) check(w http.ResponseWriter, r *http.Request) {
	report, err := s.runChecks(r.Context(), nil, nil)
	if err != nil {
		answer(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(report)
}

// runChecks makes every check. fresh names the hostnames that the proxy was
// given a moment ago, when "hive apply" asks; compared is then the
// comparison of the machine with the config that the apply ended on, and
// the check of the setup reads it. Without one the machine is compared
// here.
func (s *Server) runChecks(ctx context.Context, fresh []string, compared *diff.Result) (look.Report, error) {
	report := look.Report{Time: s.Now(), Checks: []look.Check{}}
	m, err := s.load()
	if err != nil && compared != nil {
		return report, fmt.Errorf("could not reload the config after apply: %w", err)
	}
	if err != nil {
		var p *problem
		if !errors.As(err, &p) {
			return report, err
		}
		report.Add("config", "the config folder can be read and has no problem", p.message)
		report.Close()
		return report, nil
	}
	// An owner may have kept editing during a long pull. Never mix a
	// successful comparison of the previous plan with the new one.
	if compared != nil && !compared.Matches(m.desired) {
		return report, errors.New("the config changed during apply. Review pending changes with hive apply --all --dry-run")
	}
	report.Add("config", "the config folder "+m.folder+" can be read and has no problem", "")

	if err := s.checkFirewall(&report); err != nil {
		return report, err
	}
	if err := s.checkTimer(&report); err != nil {
		return report, err
	}
	// Wait before comparing the setup as well as asking the proxy. At
	// boot an activating unit still counts as inactive in the comparison.
	picture, waited, err := s.lookWhenStarted(ctx, m)
	if err != nil {
		return report, err
	}
	if err := s.checkSetup(&report, m, compared); err != nil {
		return report, err
	}
	if err := s.checkFolders(&report, m); err != nil {
		return report, err
	}
	network, err := s.Machine.Network()
	if err != nil {
		return report, err
	}
	if err := s.checkProxy(ctx, &report, m, fresh, network.Own); err != nil {
		return report, err
	}
	listeners, err := s.Machine.Listeners()
	if err != nil {
		return report, err
	}
	// The zones are probed at the same time; the report keeps their order.
	probes := make([][]look.Check, len(m.desired.Zones))
	answers := make([][]look.Check, len(m.desired.Zones))
	bridges := make([][]look.Check, len(m.desired.Zones))
	var wg sync.WaitGroup
	for i := range m.desired.Zones {
		z := &m.desired.Zones[i]
		if picture.Zones[i].State != look.ZoneRunning {
			continue
		}
		if z.Network != nil {
			wg.Go(func() {
				bridges[i] = s.checkBridge(ctx, z)
			})
		}
		wg.Go(func() {
			probes[i] = s.checkIsolation(ctx, z, network)
		})
		wg.Go(func() {
			answers[i] = s.checkAnswers(ctx, z, listeners)
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return report, err
	}
	for i := range m.desired.Zones {
		z := &m.desired.Zones[i]
		s.checkApps(&report, z, picture.Zones[i], waited, listeners, network)
		if picture.Zones[i].State == look.ZoneRunning {
			s.checkMemory(&report, z, m.desired.Memory)
		}
		report.Checks = append(report.Checks, bridges[i]...)
		report.Checks = append(report.Checks, probes[i]...)
		report.Checks = append(report.Checks, answers[i]...)
	}
	report.Close()
	return report, nil
}

// How long an app that is starting gets to finish, and how often it is
// looked at meanwhile. 90 seconds is the time systemd gives a unit to start
// when its file names none.
const (
	startWait = 90 * time.Second
	startStep = time.Second
)

// lookWhenStarted uses the same config throughout so the picture and
// the checks agree on which zones to inspect, even during an edit.
// An app that is starting is not a failure yet: its unit counts as started
// only when its container is healthy and has stayed up five more seconds.
// So the picture is made again for as long as an app is starting, until the
// time is over. waited is that time when an app is starting still, and 0
// when none is.
func (s *Server) lookWhenStarted(ctx context.Context, m *machine) (picture look.Status, waited time.Duration, err error) {
	wait, step := s.startWait, s.startStep
	if wait == 0 {
		wait, step = startWait, startStep
	}
	l := &looker{s: s, unmeasured: true}
	deadline := s.Now().Add(wait)
	for {
		if picture, err = l.lookAt(ctx, snapshot{machine: m}, ""); err != nil {
			return picture, 0, err
		}
		starting := false
		for _, z := range picture.Zones {
			for _, app := range z.Apps {
				starting = starting || app.State == look.Starting
			}
		}
		if !starting {
			return picture, 0, nil
		}
		if !s.Now().Before(deadline) {
			return picture, wait, nil
		}
		select {
		case <-ctx.Done():
			return picture, 0, ctx.Err()
		case <-time.After(step):
		}
	}
}

// checkFirewall: the table that keeps zones off the home network is loaded,
// names every zone's IDs, and its unit will load it again at boot.
func (s *Server) checkFirewall(report *look.Report) error {
	chain, err := s.State.FirewallChain()
	if err != nil {
		return err
	}
	ids := zone.FirewallIDs()
	problem := ""
	switch {
	case chain == "":
		problem = "The table inet hive_zones is not loaded: nothing keeps a zone off the home network. Review the host changes with hive apply --all --dry-run."
	case !strings.Contains(chain, "skuid { "+ids+" }"):
		problem = "The table inet hive_zones is loaded, but its chain \"output\" does not name these IDs. See: sudo nft list table inet hive_zones"
	}
	report.Add("firewall", fmt.Sprintf("the zones' table is loaded and names the IDs of every zone and of every user inside a container (%s)", ids), problem)

	unit, err := s.State.SystemUnit(plan.FirewallUnit)
	if err != nil {
		return err
	}
	problem = ""
	switch {
	case !unit.Active:
		problem = plan.FirewallUnit + " is not active. Review the host changes with hive apply --all --dry-run."
	case !unit.Enabled:
		problem = plan.FirewallUnit + " is not enabled: the table would not be loaded at the next boot. Review the host changes with hive apply --all --dry-run."
	}
	report.Add("firewall", plan.FirewallUnit+", which loads the table at boot and without which no zone starts, is active and enabled", problem)
	return nil
}

// checkTimer: the machine's timer runs. It has hive's service update every
// zone, every half hour, and nothing else looks for an image that nobody
// announced. "hive setup" installs and enables it.
func (s *Server) checkTimer(report *look.Report) error {
	unit, err := s.State.SystemUnit(plan.UpdateTimer)
	if err != nil {
		return err
	}
	problem := ""
	switch {
	case !unit.Active:
		problem = plan.UpdateTimer + " is not active: nothing looks for newer images when nobody asks. Run: sudo hive setup"
	case !unit.Enabled:
		problem = plan.UpdateTimer + " is not enabled: it would not run after the next boot. Run: sudo hive setup"
	}
	report.Add("updates", "the machine's timer, "+plan.UpdateTimer+", which has hive look for newer images in every zone every half hour, is active and enabled", problem)
	return nil
}

// checkSetup: everything "hive apply" sets up is as the config wants it.
// It is the comparison of the dry run, read as a check: one check for each
// part that belongs to no zone, one per zone.
func (s *Server) checkSetup(report *look.Report, m *machine, result *diff.Result) error {
	if result == nil {
		var err error
		if result, err = diff.Compare(m.desired, s.State); err != nil {
			return err
		}
	}
	say := func(part string, changes []diff.Change, what string) {
		problem := ""
		if len(changes) > 0 {
			var list []string
			for _, c := range changes {
				list = append(list, c.Text)
			}
			problem = fmt.Sprintf("The machine differs from the config. \"hive apply\" would:\n  %s", strings.Join(list, "\n  "))
		}
		report.Add(part, what, problem)
	}
	if len(result.Refusals) > 0 {
		report.Add("config", "the machine is in a state that \"hive apply\" accepts", strings.Join(result.Refusals, "\n"))
	}
	say(diff.Rights, result.Of(diff.Rights), fmt.Sprintf("what each zone may ask of hive's service is installed as the config has it (%s)", plan.RightsFile))
	say(diff.Firewall, result.Of(diff.Firewall), "the table's file and its unit are installed as hive has them")
	say(diff.Zones, result.Of(diff.Zones), "what every zone is given (its hosts file, Podman settings, units) is installed")
	proxyChanges := result.Of(diff.Proxy)
	proxyCheck := fmt.Sprintf("the proxy's files are installed as the config has them: %s/Caddyfile, and in %s the block of every app that has one, and nothing else", plan.CaddyDir, m.desired.Proxy.SitesDir.Path)
	for _, change := range proxyChanges {
		if change.PendingProxy != nil {
			proxyCheck = "Caddy acknowledged Hive's last reload"
			break
		}
	}
	say(diff.Proxy, proxyChanges, proxyCheck)
	for i := range m.desired.Zones {
		z := &m.desired.Zones[i]
		var changes []diff.Change
		for _, c := range result.Changes {
			if c.Zone != nil && c.Zone.Name == z.Name {
				changes = append(changes, c)
			}
		}
		say(z.Name, changes, fmt.Sprintf("its settings are in place: the user %s (ID %d), its sub-IDs, the limits of its user manager, its installed files, its login to the registries, its secrets", z.User, z.UID))
	}
	return nil
}

// checkFolders: the view of every shared folder is mounted, shows the folder
// that the config names, and shows the owner's user and own group as the
// app's. It is looked at on the machine itself, now: that its unit is
// installed is part of the zone's setup (checkSetup), and here its options
// are those of the plan.
func (s *Server) checkFolders(report *look.Report, m *machine) error {
	for _, f := range m.desired.Folders() {
		problem, err := diff.ViewProblem(s.State, f)
		if err != nil {
			return err
		}
		if problem != "" {
			problem = fmt.Sprintf("The view at %s is not that: %s. Review the host changes with hive apply --all --dry-run.", f.View, problem)
		}
		mode := "it reads and writes it"
		if f.ReadOnly {
			mode = "it only reads it"
		}
		report.Add(f.Zone+"/"+f.App, fmt.Sprintf("its folder %s is %s, a folder of %s's: its view is mounted at %s, %s, and %s's user and own group appear there as the app's (%d:%d)",
			f.Name, f.Path, f.Owner.Name, f.View, mode, f.Owner.Name, f.AsUID, f.AsGID), problem)
	}
	return nil
}

// checkApps: every app of a zone runs, is healthy, and listens where its
// file says and nowhere else: on the machine itself only, or, for a port
// that its file opens to the network, on every address of the machine.
// waited is how long the apps that are starting were given to finish.
func (s *Server) checkApps(report *look.Report, z *plan.Zone, picture look.Zone, waited time.Duration, listeners []look.Listener, network Network) {
	switch picture.State {
	case look.ZoneMissing:
		report.Add(z.Name, "the zone runs", fmt.Sprintf("The zone is not created: there is no user %s. Review the host changes with hive apply --all --dry-run.", z.User))
		return
	case look.ZoneStopped, look.ZoneUnknown:
		report.Add(z.Name, "the zone runs", "The zone is "+picture.State+": "+picture.Note)
		return
	}
	for _, app := range picture.Apps {
		part := z.Name + "/" + app.Name
		problem := ""
		what := "it runs and is healthy"
		switch {
		case app.State != look.Running:
			problem = "It is " + app.State + "."
			if app.State == look.Starting {
				problem = fmt.Sprintf("It is still starting after a wait of %s.", waited)
			}
			for _, note := range app.Notes {
				problem += "\n" + note
			}
		case app.Health == "":
			what = "it runs (its container has no health check, so hive cannot say more)"
		case app.Health != "healthy":
			problem = "It runs, and its health check says: " + app.Health + ". See: hive status --app " + app.Name
		}
		report.Add(part, what, problem)
		if app.State != look.Running {
			continue
		}
		if app.Container != nil && app.Network != config.NetworkFile && slices.Contains(app.Container.Networks, plan.NetworkName) {
			report.Add(part, "it stays outside zone.network", "Podman reports this container on the zone network, but its file does not join it.")
		}
		for _, port := range app.Ports {
			if port.Open() {
				report.Add(part, fmt.Sprintf("its port %d is open to the network, as its file says (%s): it answers on every address of this machine", port.Host, config.OpenAddress),
					s.openPortProblem(port, listeners, network))
				continue
			}
			report.Add(part, fmt.Sprintf("its port %d answers on this machine itself (127.0.0.1) and on no other address", port.Host),
				s.portProblem(port, listeners, network))
		}
	}
	for _, name := range picture.Strays {
		report.Add(z.Name, "it runs only containers that the config has", fmt.Sprintf("A container %s runs that the config does not have.", name))
	}

	// Whatever the zone listens on, published by hive or not. The ports
	// that an app's file opens to the network are the only ones that may
	// be reached from there, each as its line publishes it: over TCP, by a
	// socket on every address, as the check of the port itself reads it.
	// Anything else fails as before: another port, a socket on one address
	// of the network, UDP, a port of the config that listens wider than
	// its file says.
	declared := map[int]bool{}
	var named []string
	for _, app := range z.Apps {
		for _, port := range app.Ports {
			if port.Open() {
				declared[port.Host] = true
				named = append(named, fmt.Sprintf("port %d of %s", port.Host, app.Name))
			}
		}
	}
	first, last := zone.SubIDs(z.UID)
	var open []string
	for _, l := range listeners {
		if (l.UID != z.UID && (l.UID < first || l.UID > last)) || l.OnlyLocal() {
			continue
		}
		if declared[l.Port] && !l.UDP && l.Everywhere() {
			continue
		}
		kind := "TCP"
		if l.UDP {
			kind = "UDP"
		}
		open = append(open, fmt.Sprintf("%s port %d on %s", kind, l.Port, l.Address))
	}
	slices.Sort(open)
	problem := ""
	if len(open) > 0 {
		problem = "The zone listens where the home network can reach it: " + strings.Join(open, "; ") + "."
	}
	what := "nothing of the zone listens on an address that the home network can reach"
	if len(named) > 0 {
		what += ", apart from what its apps' files open to the network (" + strings.Join(named, ", ") + ")"
	}
	report.Add(z.Name, what, problem)
}

// checkMemory: the kernel holds a zone to the memory of the machine's
// settings, and to no swap. It is read from the control group of the zone's
// user manager, which is what the kernel goes by, not from the unit's
// settings: those are what systemd was asked for.
func (s *Server) checkMemory(report *look.Report, z *plan.Zone, memory string) {
	what := fmt.Sprintf("the kernel holds everything the zone runs to %s of memory together, and to no swap", memory)
	bytes, _ := settings.ParseMemory(memory)
	has, swap, err := s.Machine.Memory(z.UID)
	problem := ""
	switch {
	case err != nil:
		problem = "The limits of the zone's user manager could not be read: " + err.Error()
	case has != fmt.Sprint(bytes) || swap != "0":
		problem = fmt.Sprintf("The kernel has memory.max = %s and memory.swap.max = %s for the zone's user manager, and the settings give a zone %s (%d bytes) and no swap (0). They are set when the user manager starts. See: systemctl show user@%d.service -p MemoryMax -p MemorySwapMax", has, swap, memory, bytes, z.UID)
	default:
		what += fmt.Sprintf(" (memory.max %s, memory.swap.max %s)", has, swap)
	}
	report.Add(z.Name, what, problem)
}

// portProblem looks at one port that is published on the machine itself
// two ways: the kernel's list of listening sockets, and a connection from
// the service itself.
func (s *Server) portProblem(port config.Port, listeners []look.Listener, network Network) string {
	local := false
	var elsewhere []string
	for _, l := range listeners {
		if l.Port != port.Host || l.UDP {
			continue
		}
		if l.OnlyLocal() {
			local = true
		} else {
			elsewhere = append(elsewhere, l.Address.String())
		}
	}
	var problems []string
	if !local {
		problems = append(problems, "Nothing listens on 127.0.0.1 port "+fmt.Sprint(port.Host)+".")
	} else if got := s.Machine.Dial("127.0.0.1", port.Host); got != probe.Open {
		problems = append(problems, fmt.Sprintf("A connection to 127.0.0.1 port %d was not accepted: %s.", port.Host, got))
	}
	if len(elsewhere) > 0 {
		problems = append(problems, fmt.Sprintf("The port also listens on %s: the home network can reach the app without the web proxy, and its file does not say so. (A port that is meant to be open to the network is published on %s.)", strings.Join(elsewhere, ", "), config.OpenAddress))
	}
	for _, own := range network.Own {
		if address, err := netip.ParseAddr(own); err != nil || !address.Is4() {
			continue
		}
		if got := s.Machine.Dial(own, port.Host); got == probe.Open {
			problems = append(problems, fmt.Sprintf("A connection to %s port %d was accepted: the port is open to the network.", own, port.Host))
		}
	}
	return strings.Join(problems, "\n")
}

// openPortProblem looks at one port that its file opens to the network, the
// same two ways. It must listen as the file says, on every address of the
// machine: one socket that the kernel lists under 0.0.0.0 or, as Podman's
// helper opens it, under "::" for IPv4 and IPv6 together. A connection from
// the service itself must be accepted on the loopback and on each of the
// machine's own IPv4 addresses. A second socket on the same port, on one
// address only, is not what a publish line makes.
func (s *Server) openPortProblem(port config.Port, listeners []look.Listener, network Network) string {
	everywhere := false
	var elsewhere []string
	for _, l := range listeners {
		if l.Port != port.Host || l.UDP {
			continue
		}
		if l.Everywhere() {
			everywhere = true
		} else {
			elsewhere = append(elsewhere, l.Address.String())
		}
	}
	var problems []string
	if !everywhere {
		problems = append(problems, fmt.Sprintf("Nothing listens on every address of this machine (%s, or :: for IPv4 and IPv6 together) on port %d: the port is not open to the network, and its file says that it is.", config.OpenAddress, port.Host))
	} else {
		addresses := []string{"127.0.0.1"}
		for _, own := range network.Own {
			if address, err := netip.ParseAddr(own); err == nil && address.Is4() {
				addresses = append(addresses, own)
			}
		}
		for _, address := range addresses {
			if got := s.Machine.Dial(address, port.Host); got != probe.Open {
				problems = append(problems, fmt.Sprintf("A connection to %s port %d was not accepted: %s.", address, port.Host, got))
			}
		}
	}
	if len(elsewhere) > 0 {
		problems = append(problems, fmt.Sprintf("The port has a socket of its own on %s: its file publishes it once, on every address.", strings.Join(elsewhere, ", ")))
	}
	return strings.Join(problems, "\n")
}

// Ports that the probe tries. Whether something listens there does not
// matter: the firewall's refusal has an answer of its own (package probe).
const (
	probePort    = 22 // on the machine itself
	probeGateway = 80 // on the home network's router
	// The name a zone must be able to resolve and reach when its apps
	// name no registry.
	probeName = "deb.debian.org"
)

// isolationTargets works out what a zone must not reach, and what it must.
func isolationTargets(z *plan.Zone, network Network) (refused, allowed []string) {
	refused = append(refused, probe.TCP("127.0.0.1", probePort))
	// The zone's own published ports, every one of them, on the loopback:
	// the web proxy reaches them, the zone itself and its neighbours do not.
	var open []int
	for _, app := range z.Apps {
		for _, port := range app.Ports {
			refused = append(refused, probe.TCP("127.0.0.1", port.Host))
			if port.Open() {
				open = append(open, port.Host)
			}
		}
	}
	refused = append(refused, probe.UDP("::1", probePort))
	for _, own := range network.Own {
		address, err := netip.ParseAddr(own)
		switch {
		case err != nil:
		case address.Is4():
			refused = append(refused, probe.TCP(own, probePort))
			// A port that is open to the network listens on this address
			// too. It is open to the network, not to the zones: a zone
			// reaches nothing of this machine, its own open ports
			// included.
			for _, port := range open {
				refused = append(refused, probe.TCP(own, port))
			}
		default:
			refused = append(refused, probe.UDP(own, probePort))
		}
	}
	// The router stands for the home network. A machine whose gateway has
	// a public address (a rented server) has no home network to protect.
	if gateway, err := netip.ParseAddr(network.Gateway); err == nil && gateway.Is4() && (gateway.IsPrivate() || gateway.IsLinkLocalUnicast()) {
		refused = append(refused, probe.TCP(network.Gateway, probeGateway))
	}
	// The socket of hive's service: a zone's view of /run is empty. A zone
	// with an app that asks hive is the exception, by its config: it must
	// have the folder of the socket.
	if !z.Socket {
		refused = append(refused, probe.Path(config.SocketDir))
	}

	name := probeName
	for _, app := range z.Apps {
		contents := app.Container.Content
		if app.ReleaseSource != "" {
			contents = []byte("Image=" + app.ReleaseSource)
		}
		if host := registryOf(contents); host != "" {
			name = host
			break
		}
	}
	allowed = []string{probe.DNS(name), probe.TCP(name, 443)}
	if z.Socket {
		allowed = append(allowed, probe.Path(config.SocketDir))
	}
	return refused, allowed
}

// registryOf returns the registry that a .container file takes its image
// from, or "" when the image names none (or a local one).
func registryOf(container []byte) string {
	for line := range strings.Lines(string(container)) {
		image, found := strings.CutPrefix(strings.TrimSpace(line), "Image=")
		if !found {
			continue
		}
		host, _, hasPath := strings.Cut(strings.TrimSpace(image), "/")
		if hasPath && strings.Contains(host, ".") && !strings.ContainsAny(host, ":@ ") {
			return host
		}
	}
	return ""
}

// probeCommand runs the probe in a zone. As the zone's user: a process that
// got out of its container. Under one of the zone's sub-IDs: a zone user
// owns 65536 more IDs, for the users inside its containers, and can run a
// process on the machine's own network under any of them.
func probeCommand(self string, subID bool, targets []string) []string {
	command := []string{self, "probe"}
	if subID {
		command = []string{"podman", "unshare", "setpriv", "--reuid", "1000", "--regid", "1000", "--clear-groups", self, "probe"}
	}
	return append(command, targets...)
}

// checkIsolation tries, from inside a zone, to reach the machine and the
// home network (which must fail with the firewall's own answer) and a name
// on the internet (which must work).
func (s *Server) checkIsolation(ctx context.Context, z *plan.Zone, network Network) []look.Check {
	var report look.Report
	refused, allowed := isolationTargets(z, network)
	for _, as := range []struct {
		who   string
		subID bool
	}{
		{"as the zone's user", false},
		{"as a user inside a container (one of the zone's sub-IDs)", true},
	} {
		out, errOut, status, err := s.ask(ctx, z.UID, false, probeCommand(s.Machine.Self(), as.subID, append(append([]string{}, refused...), allowed...))...)
		if err != nil || status != 0 {
			why := strings.TrimSpace(errOut)
			if err != nil {
				why = err.Error()
			}
			report.Add(z.Name, as.who+", the probe could be run in the zone", fmt.Sprintf("It ended with status %d: %s", status, why))
			continue
		}
		got := probe.Parse(out)
		var reached, lost []string
		for _, target := range refused {
			want := probe.Prohibited
			if strings.HasPrefix(target, "path/") {
				want = probe.Absent
			}
			if got[target] != want {
				reached = append(reached, fmt.Sprintf("%s: %s, want %s", target, orNothing(got[target]), want))
			}
		}
		for _, target := range allowed {
			want := probe.Open
			switch {
			case strings.HasPrefix(target, "dns/"):
				want = probe.Resolved
			case strings.HasPrefix(target, "path/"):
				want = probe.Present
			}
			if got[target] != want {
				lost = append(lost, fmt.Sprintf("%s: %s, want %s", target, orNothing(got[target]), want))
			}
		}
		problem := ""
		if len(reached) > 0 {
			problem = "NOT REFUSED AS EXPECTED:\n  " + strings.Join(reached, "\n  ")
		}
		closed, open := "this machine, the home network and hive's socket cannot be reached", "names resolve and the internet is reached"
		if z.Socket {
			// The zone has an app that asks hive: what it may ask is the
			// service's to decide, request by request.
			closed, open = "this machine and the home network cannot be reached", "names resolve, the internet is reached, and the folder of hive's socket is there for the app that asks hive"
		}
		report.Add(z.Name, fmt.Sprintf("%s, %s (%s)", as.who, closed, strings.Join(refused, " ")), problem)
		problem = ""
		if len(lost) > 0 {
			problem = "This must work and does not:\n  " + strings.Join(lost, "\n  ")
		}
		report.Add(z.Name, fmt.Sprintf("%s, %s (%s)", as.who, open, strings.Join(allowed, " ")), problem)
	}
	return report.Checks
}

// Where a zone listens for checkAnswers: a port of the machine's loopback
// that is no zone's, and that Linux gives to no socket by itself, so that it
// is free. Each zone has its own, since the zones are tried at the same
// time: the first of four that nothing listens on.
const answerPortFirst, answerPortStep = 61000, 1000

func answerPorts(uid int, listeners []look.Listener) []int {
	taken := map[int]bool{}
	for _, l := range listeners {
		taken[l.Port] = taken[l.Port] || !l.UDP
	}
	var ports []int
	for port := answerPortFirst + uid - zone.UIDFirst; port < 65000; port += answerPortStep {
		if !taken[port] {
			ports = append(ports, port)
		}
	}
	return ports
}

// listenCommand runs the probe in a zone as a listener, as the zone's user:
// a process that got out of its container and waits for connections.
func listenCommand(self string, port int) []string {
	return []string{self, "probe", probe.Listen("127.0.0.1", port)}
}

// How long the service waits between two knocks while the zone's listener
// is not there yet.
const knockPause = 20 * time.Millisecond

// checkAnswers tries the second wall of the zones' table for real: a zone
// answers from its own ports only. The zone's user listens for a moment on
// a port of the machine's loopback that is not the zone's, and the service
// knocks there meanwhile. The listener gets the knock and answers; the
// table drops the answer. So the knock must end with no answer at all
// ("timeout": not "refused", which is what a port says where nothing
// listens), and the listener must say that nobody reached it.
func (s *Server) checkAnswers(ctx context.Context, z *plan.Zone, listeners []look.Listener) []look.Check {
	var report look.Report
	const what = "as the zone's user, a listener on a port that is not the zone's gets no connection: the zones' table drops its answer"
	problem := "No port from " + fmt.Sprint(answerPortFirst) + " on is free on 127.0.0.1 for the listener."
	target := ""
	for _, port := range answerPorts(z.UID, listeners) {
		target = probe.Listen("127.0.0.1", port)
		var out, errOut string
		var status int
		var err error
		asked := make(chan struct{})
		go func() {
			defer close(asked)
			out, errOut, status, err = s.ask(ctx, z.UID, false, listenCommand(s.Machine.Self(), port)...)
		}()
		knock, over := probe.Refused, false
		for !over {
			if knock = s.Machine.Knock(port); knock != probe.Refused {
				break
			}
			select {
			case <-asked:
				over = true
			case <-time.After(knockPause):
			}
		}
		<-asked
		// What the listener says is the zone's word.
		said := printable(probe.Parse(out)[target], 200)
		switch {
		case err != nil:
			problem = "The listener could not be run in the zone: " + err.Error()
		case status != 0:
			problem = fmt.Sprintf("The listener could not be run in the zone: it ended with status %d: %s", status, printable(strings.TrimSpace(errOut), 200))
		case strings.HasPrefix(said, "error:") && strings.Contains(said, "address already in use"):
			// Taken since the listeners were listed: the next port.
			problem = "The listener could not have its port: " + said
			continue
		case knock == probe.Open || said == probe.Reached:
			problem = fmt.Sprintf("A CONNECTION WAS MADE to a listener of the zone's user on port %d, which is not a port of the zone: the listener says %s, and the knock from hive's service %s. See: sudo nft list table inet hive_zones", port, orNothing(said), knock)
		case knock != probe.Timeout || said != probe.Unreached:
			problem = fmt.Sprintf("The test could not be made: the listener says %s (want %s), and the knock from hive's service %s (want %s).", orNothing(said), probe.Unreached, knock, probe.Timeout)
		default:
			problem = ""
		}
		break
	}
	if target != "" {
		target = " (" + target + ")"
	}
	report.Add(z.Name, what+target, problem)
	return report.Checks
}

func orNothing(verdict string) string {
	if verdict == "" {
		return "no answer"
	}
	return verdict
}
