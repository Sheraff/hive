// Package settings reads the program's own settings: where the config folder
// is, who the owner is, which DNS servers zones may ask, how much memory
// a zone may take and, on a machine that has some, which hostnames are
// private. "hive setup"
// writes them when hive is set up on a machine, and the owner may edit the
// file by hand afterwards. They are not app config and are not in the config
// folder: they say things about one machine.
//
//	# /etc/hive/hive.conf
//	config = /srv/hive
//	owner = ada
//	dns = 192.0.2.53 2001:db8::53
//	memory = 4G
//	private = home.example.com
package settings

import (
	"fmt"
	"net/netip"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Path is where the settings are.
const Path = "/etc/hive/hive.conf"

// ResolvConf is the file that names the machine's own DNS servers. "hive
// setup" takes the dns setting from it when nothing else says it.
const ResolvConf = "/etc/resolv.conf"

// Settings is the content of the settings file.
type Settings struct {
	// Config is the config folder, as a full path.
	Config string
	// Owner is the user who may ask hive for everything.
	Owner string
	// DNS are the DNS servers that every zone may ask, on port 53 and on no
	// other port: the one exception of the zones' firewall table. They are
	// kept in the order of the file. Empty: zones may ask none.
	DNS []netip.Addr
	// Memory is the most memory that everything a zone runs may take
	// together, the same for every zone, as the file has it: "4G".
	Memory string
	// Private is the suffix of the machine's private hostnames: a hostname
	// that is this name, or ends in it after a dot, is for the tailnet
	// only (package proxy). The one line that a file need not have. Empty:
	// the machine has no private hostnames.
	Private string
}

// DefaultMemory is the memory setting that "hive setup" writes on a machine
// that is set up for the first time, when nothing else is asked.
const DefaultMemory = "4G"

var userForm = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

// Parse reads the settings file. It returns what is wrong with it, one
// sentence per problem; where names the file in those sentences.
func Parse(where string, content []byte) (Settings, []string) {
	var s Settings
	var problems []string
	seen := map[string]bool{}
	problem := func(n int, format string, args ...any) {
		problems = append(problems, fmt.Sprintf("%s, line %d: ", where, n)+fmt.Sprintf(format, args...))
	}
	for i, raw := range strings.Split(string(content), "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, value, found := strings.Cut(line, "=")
		key, value = strings.TrimSpace(key), strings.TrimSpace(value)
		switch {
		case !found:
			problem(i+1, "write a setting as \"name = value\".")
		case seen[key]:
			problem(i+1, "%q is set twice.", key)
		case key == "config":
			if !strings.HasPrefix(value, "/") {
				problem(i+1, "config is the full path of the config folder, starting with \"/\".")
			}
			s.Config = strings.TrimRight(value, "/")
		case key == "owner":
			if !userForm.MatchString(value) {
				problem(i+1, "owner is the name of a user of this machine.")
			}
			s.Owner = value
		case key == "dns":
			servers, wrong := ParseDNS(value)
			for _, sentence := range wrong {
				problem(i+1, "dns: %s", sentence)
			}
			s.DNS = servers
		case key == "memory":
			if _, wrong := ParseMemory(value); wrong != "" {
				problem(i+1, "memory: %s", wrong)
			}
			s.Memory = value
		case key == "private":
			if !privateForm.MatchString(value) {
				problem(i+1, "private: %q is not the suffix of hostnames. Write one name in small letters, with nothing before it, for example: private = home.example.com", value)
			}
			s.Private = value
		default:
			problem(i+1, "there is no setting %q. The settings are config, owner, dns, memory and private.", key)
		}
		seen[key] = true
	}
	for _, key := range []string{"config", "owner", "dns"} {
		if !seen[key] {
			problems = append(problems, fmt.Sprintf("%s: the setting %q is missing.", where, key))
		}
	}
	if !seen["memory"] {
		problems = append(problems, fmt.Sprintf("%s: the setting \"memory\" is missing: the most memory that a zone may take. Add the line, for example: memory = %s", where, DefaultMemory))
	}
	if len(problems) > 0 {
		return Settings{}, problems
	}
	return s, nil
}

// ParseDNS reads the value of the dns setting: IP addresses separated by
// spaces, IPv4 and IPv6 in any order, or nothing. It returns what is wrong
// with it, one sentence per problem. The firewall rule is written from these
// addresses, so only what the rule can hold is accepted: a single address,
// without a port and without an interface.
func ParseDNS(value string) ([]netip.Addr, []string) {
	var servers []netip.Addr
	var problems []string
	for _, word := range strings.Fields(value) {
		addr, err := netip.ParseAddr(word)
		switch {
		case err == nil && addr.Zone() != "":
			problems = append(problems, fmt.Sprintf("%q names an interface (%%%s), which the firewall rule cannot hold. Write an address without one.", word, addr.Zone()))
			continue
		case err == nil:
		case isPrefix(word):
			problems = append(problems, fmt.Sprintf("%q is a range. Write the address of each DNS server.", word))
			continue
		case hasPort(word):
			problems = append(problems, fmt.Sprintf("%q has a port. Write the address alone: zones may ask port 53 of it, and no other.", word))
			continue
		default:
			problems = append(problems, fmt.Sprintf("%q is not an IP address. Write the addresses of the DNS servers, separated by spaces, for example: dns = 192.0.2.53 2001:db8::53", word))
			continue
		}
		// An IPv4 address written as an IPv6 one is asked over IPv4.
		addr = addr.Unmap()
		if slices.Contains(servers, addr) {
			problems = append(problems, fmt.Sprintf("%s is there twice.", addr))
			continue
		}
		servers = append(servers, addr)
	}
	if len(problems) > 0 {
		return nil, problems
	}
	return servers, nil
}

// memoryForm is an amount of memory as the settings have it.
var memoryForm = regexp.MustCompile(`^([1-9][0-9]{0,5})([MGT])$`)

// ParseMemory reads the value of the memory setting, a whole number and one
// of the letters M, G and T, and returns it in bytes, as systemd and the
// kernel count them: 1M is 1024 * 1024 bytes. It returns what is wrong with
// the value, as a sentence. The value is written as it is into the settings
// of each zone's user manager (MemoryMax=), so only what systemd reads the
// same way is accepted.
func ParseMemory(value string) (int64, string) {
	m := memoryForm.FindStringSubmatch(value)
	if m == nil {
		return 0, fmt.Sprintf("%q is not an amount of memory. Write a whole number and M, G or T, for example: memory = %s", value, DefaultMemory)
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	return n << map[string]uint{"M": 20, "G": 30, "T": 40}[m[2]], ""
}

// privateForm is the suffix of the private hostnames as the settings have
// it: a name of two labels or more, as Caddy writes a hostname.
var privateForm = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

func isPrefix(word string) bool {
	_, err := netip.ParsePrefix(word)
	return err == nil
}

func hasPort(word string) bool {
	_, err := netip.ParseAddrPort(word)
	return err == nil
}

// sorted returns the addresses in a fixed order, IPv4 before IPv6: what is
// written from them does not change when their order in the file does.
func sorted(servers []netip.Addr) []netip.Addr {
	out := slices.Clone(servers)
	slices.SortFunc(out, netip.Addr.Compare)
	return out
}

// FormatDNS is the value of the dns setting for these servers, as Parse
// reads it.
func FormatDNS(servers []netip.Addr) string {
	words := make([]string, len(servers))
	for i, addr := range servers {
		words[i] = addr.String()
	}
	return strings.Join(words, " ")
}

// Format is the settings file for s, as "hive setup" writes it.
func Format(s Settings) []byte {
	dns := "dns ="
	if len(s.DNS) > 0 {
		dns += " " + FormatDNS(s.DNS)
	}
	private := ""
	if s.Private != "" {
		private = "private = " + s.Private + "\n"
	}
	return fmt.Appendf(nil, `# The settings of hive on this machine. "hive setup" writes this file.
# To change a setting: sudo hive setup --change ..., or edit the line here.
# "hive setup" keeps what the lines say and writes the file again: any
# comment but this one is lost.
#
# config: the config folder. owner: the user who runs hive without sudo.
# dns: the DNS servers that zones may ask, on port 53 only, as IP addresses
# separated by spaces. "hive apply" writes the zones' firewall table from it.
# memory: the most memory that everything a zone runs may take together, a
# number and M, G or T, the same for every zone. "hive apply" writes the
# settings of each zone from it.
# private: optional, and written by hand: the suffix of this machine's
# private hostnames, for example "private = home.example.com". "hive apply"
# then refuses a site under it that is not for the tailnet only.
config = %s
owner = %s
%s
memory = %s
%s`, s.Config, s.Owner, dns, s.Memory, private)
}

// Summary says what the settings are, in one line, for a message.
func (s Settings) Summary() string {
	dns := FormatDNS(s.DNS)
	if dns == "" {
		dns = "(none)"
	}
	private := ""
	if s.Private != "" {
		private = ", private = " + s.Private
	}
	return fmt.Sprintf("config = %s, owner = %s, dns = %s, memory = %s%s", s.Config, s.Owner, dns, s.Memory, private)
}

// Equal reports whether two settings say the same. The order of the DNS
// servers says nothing.
func (s Settings) Equal(other Settings) bool {
	return s.Config == other.Config && s.Owner == other.Owner && s.Memory == other.Memory && s.Private == other.Private &&
		slices.Equal(sorted(s.DNS), sorted(other.DNS))
}

// Asked is what "hive setup" was asked for on its command line.
type Asked struct {
	// Owner and Config are each empty when it was not said.
	Owner, Config string
	// DNS is nil when it was not said. A list without an address was said:
	// zones may then ask no DNS server.
	DNS *[]netip.Addr
	// Memory is empty when it was not said.
	Memory string
	// Change says that settings the machine has may be replaced.
	Change bool
}

// Choose works out what "hive setup" writes. current is what the machine's
// settings file holds, nil when there is none.
//
// Run again with nothing said, setup keeps what the machine has, a line that
// was edited by hand included: that is an upgrade. It never repoints a
// machine without being asked to: when what is asked differs from what the
// machine has, Change must be set. With a refusal, nothing may be written.
//
// On a machine without settings, when no dns was asked, the result names no
// DNS server: the caller fills them in from the machine's own resolvers
// (Resolvers). When no memory was asked, it has DefaultMemory.
func Choose(current *Settings, asked Asked) (Settings, string) {
	if current == nil {
		if asked.Owner == "" || asked.Config == "" {
			return Settings{}, "This machine has no hive settings yet. Say who the owner is and where the config folder is:\n    sudo hive setup --owner <your user name> --config <config folder>"
		}
		wanted := Settings{Config: asked.Config, Owner: asked.Owner, Memory: DefaultMemory}
		if asked.DNS != nil {
			wanted.DNS = *asked.DNS
		}
		if asked.Memory != "" {
			wanted.Memory = asked.Memory
		}
		return wanted, ""
	}
	wanted := *current
	if asked.Owner != "" {
		wanted.Owner = asked.Owner
	}
	if asked.Config != "" {
		wanted.Config = asked.Config
	}
	if asked.Memory != "" {
		wanted.Memory = asked.Memory
	}
	differs := wanted.Owner != current.Owner || wanted.Config != current.Config || wanted.Memory != current.Memory
	// The same servers in another order: the file keeps its own.
	if asked.DNS != nil && !slices.Equal(sorted(*asked.DNS), sorted(current.DNS)) {
		wanted.DNS = *asked.DNS
		differs = true
	}
	if differs && !asked.Change {
		return Settings{}, fmt.Sprintf("hive is already set up on this machine, with other answers:\n    it has:      %s\n    this asks:   %s\nTo set hive up again as it is (an upgrade), run \"sudo hive setup\" with nothing after it.\nTo change the machine's settings on purpose, add --change.",
			current.Summary(), wanted.Summary())
	}
	return wanted, ""
}

// Skipped is a DNS server of the machine that zones are not given.
type Skipped struct {
	// Address is the server as the file names it.
	Address string
	// Why says it in a few words, for a message.
	Why string
}

// Resolvers reads the nameservers of a resolv.conf and returns those that
// "hive setup" takes as the dns setting, in the file's order, and those it
// leaves out.
//
// An address on the machine's loopback is left out: a zone cannot reach the
// loopback, so the rule would open nothing a zone can use. That is the case
// of a machine with systemd-resolved, which hive does not solve: its dns is
// set by hand. An address that is tied to an interface is left out too: the
// firewall rule cannot hold it.
func Resolvers(resolvConf []byte) (taken []netip.Addr, left []Skipped) {
	for line := range strings.SplitSeq(string(resolvConf), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "nameserver" {
			continue
		}
		addr, err := netip.ParseAddr(fields[1])
		if err != nil {
			continue
		}
		named := slices.ContainsFunc(left, func(s Skipped) bool { return s.Address == fields[1] })
		switch addr = addr.Unmap(); {
		case named || slices.Contains(taken, addr):
		case addr.Zone() != "":
			left = append(left, Skipped{fields[1], "tied to an interface, which the firewall rule cannot hold"})
		case addr.IsLoopback() || addr.IsUnspecified():
			left = append(left, Skipped{fields[1], "on the machine's loopback, which no zone can reach"})
		default:
			taken = append(taken, addr)
		}
	}
	return taken, left
}
