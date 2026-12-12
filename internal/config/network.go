package config

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

// NetworkFile is both the Quadlet in the zone folder and what a member
// names in Network=. Quadlet makes zone-network.service from this file.
const NetworkFile = "zone.network"

// CheckNetworkMember checks a proposed addition against the real naming
// rules, including aliases and the service name reserved for the bridge.
// The loader populates fields from each file, so discard the parsed values
// on a copy before asking it to check the proposed zone.
func (z Zone) CheckNetworkMember(app App) error {
	z.Apps = append(slices.Clone(z.Apps), app)
	for i := range z.Apps {
		z.Apps[i].Network, z.Apps[i].NetworkAliases = "", nil
	}
	z.Network = []byte("[Network]\n")
	var l loader
	l.networks(&z, "zones/"+z.Name)
	if len(l.problems) > 0 {
		return errors.New(strings.Join(l.problems, "\n"))
	}
	return nil
}

// Allow only a plain bridge. In particular a file cannot name an existing
// network, change the name of the generated unit, or disable DNS.
func (l *loader) networkFile(path string, data []byte) {
	section, driver := false, false
	for i, raw := range strings.Split(string(data), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		switch {
		case !section && line == "[Network]":
			section = true
		case section && !driver && found && strings.TrimSpace(key) == "Driver" && strings.TrimSpace(value) == "bridge":
			driver = true
		default:
			l.problem(path, "line %d: write [Network] once, optionally followed by Driver=bridge. No other settings are supported.", i+1)
			return
		}
	}
	if !section {
		l.problem(path, "the [Network] section is missing.")
	}
}

var networkLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// networks checks names together, after every member has been read. The
// same alias can mean another container in another zone.
func (l *loader) networks(z *Zone, dir string) int {
	var members []string
	path := dir + "/" + NetworkFile
	names := map[string]string{}
	for i := range z.Apps {
		a := &z.Apps[i]
		where := a.ContainerPath()
		service := l.membership(a, where)
		if z.Network != nil && (a.Name == "zone-network" || service == "zone-network") {
			l.problem(where, "zone-network.service is already the unit of %s. Rename the app or remove ServiceName=zone-network.", path)
		}
		if a.Network != NetworkFile {
			continue
		}
		members = append(members, a.Name)
		if z.Network == nil {
			l.problem(where, "Network=zone.network needs %s. Create the file with a [Network] section, or remove the Network= line.", path)
		}
		for _, name := range append([]string{a.Name}, a.NetworkAliases...) {
			switch {
			case !networkLabel.MatchString(name):
				l.problem(where, "%q is not a DNS label: use 1 to 63 lowercase letters, digits and dashes, with no dash at either end.", name)
			case names[name] != "":
				l.problem(where, "network name %q is already used by %s. Each member and alias needs its own name in this zone.", name, names[name])
			default:
				names[name] = where
			}
		}
	}
	if len(members) > 0 {
		l.warnings = append(l.warnings, path+": "+strings.Join(members, ", ")+". Members can reach each other's listening ports directly, without the web proxy. Published ports may hide the caller's address.")
	}
	return len(members)
}

// membership reads the names Quadlet passes to Podman. A container must
// have its app's name so that the other members can find it by that name.
func (l *loader) membership(a *App, path string) (service string) {
	var name, override string
	for _, s := range settings(a.Container) {
		switch s.Key {
		case "Network", "NetworkAlias":
			if s.Section != "[Container]" && (s.Key == "NetworkAlias" || s.Value == NetworkFile) {
				l.problem(path, "%s=%s belongs under [Container].", s.Key, s.Value)
				continue
			}
			if s.Key == "NetworkAlias" {
				a.NetworkAliases = append(a.NetworkAliases, s.Value)
			} else if a.Network != "" {
				l.problem(path, "write only one Network= line per app.")
			} else {
				a.Network = s.Value
			}
		case "ServiceName":
			service = s.Value
		case "ContainerName":
			if s.Section == "[Container]" {
				name = s.Value
			}
		case "PodmanArgs":
			if arg := option(s.Value, "--name", "--network-alias"); arg != "" {
				override = arg
			}
		}
	}
	if a.Network == NetworkFile {
		if name != a.Name {
			l.problem(path, "Network=zone.network needs ContainerName=%s under [Container].", a.Name)
		}
		if override != "" {
			l.problem(path, "remove %s from PodmanArgs= and use ContainerName= and NetworkAlias= to name a member.", override)
		}
	} else if len(a.NetworkAliases) > 0 {
		l.problem(path, "NetworkAlias= needs Network=zone.network.")
	}
	return service
}
