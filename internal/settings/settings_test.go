package settings

import (
	"net/netip"
	"reflect"
	"strings"
	"testing"
)

// addrs reads addresses that a test wrote. The tests use the addresses that
// are kept for examples (192.0.2.0/24, 2001:db8::/32), and Tailscale's
// resolver, which is the same on every machine.
func addrs(list ...string) []netip.Addr {
	out := make([]netip.Addr, len(list))
	for i, a := range list {
		out[i] = netip.MustParseAddr(a)
	}
	return out
}

func TestParse(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    Settings
	}{
		{"the four settings", "config = /home/sam/.config/hive\nowner = sam\ndns = 192.0.2.53\nmemory = 4G\n", Settings{Config: "/home/sam/.config/hive", Owner: "sam", DNS: addrs("192.0.2.53"), Memory: "4G"}},
		{"comments, blank lines and no spaces", "# hive\n\nowner=sam\n  config=/srv/hive  \ndns=192.0.2.53\nmemory = 4G\n", Settings{Config: "/srv/hive", Owner: "sam", DNS: addrs("192.0.2.53"), Memory: "4G"}},
		{"a slash at the end of the folder is dropped", "config = /srv/hive/\nowner = sam\ndns =\nmemory = 4G\n", Settings{Config: "/srv/hive", Owner: "sam", Memory: "4G"}},
		{"a folder with a space and an equal sign", "config = /srv/my hive=1\nowner = sam\ndns =\nmemory = 4G\n", Settings{Config: "/srv/my hive=1", Owner: "sam", Memory: "4G"}},
		{"IPv4 and IPv6 servers, mixed, in the order of the file", "config = /srv/hive\nowner = sam\ndns = 2001:db8::53 100.100.100.100   192.0.2.53 fd7a:115c:a1e0::53\nmemory = 4G\n",
			Settings{Config: "/srv/hive", Owner: "sam", DNS: addrs("2001:db8::53", "100.100.100.100", "192.0.2.53", "fd7a:115c:a1e0::53"), Memory: "4G"}},
		{"an empty dns: zones may ask no server", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\n", Settings{Config: "/srv/hive", Owner: "sam", Memory: "4G"}},
		{"memory in megabytes, in terabytes", "config = /srv/hive\nowner = sam\ndns =\nmemory=512M\n", Settings{Config: "/srv/hive", Owner: "sam", Memory: "512M"}},
		{"an IPv4 address written as an IPv6 one", "config = /srv/hive\nowner = sam\ndns = ::ffff:192.0.2.53\nmemory = 4G\n", Settings{Config: "/srv/hive", Owner: "sam", DNS: addrs("192.0.2.53"), Memory: "4G"}},
		{"the suffix of the private hostnames", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = home.example.com\n", Settings{Config: "/srv/hive", Owner: "sam", Memory: "4G", Private: []string{"home.example.com"}}},
		{"multiple private suffixes in file order", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = lab.example.net   \thome.example.org\n", Settings{Config: "/srv/hive", Owner: "sam", Memory: "4G", Private: []string{"lab.example.net", "home.example.org"}}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, problems := Parse("hive.conf", []byte(tt.content))
			if len(problems) > 0 {
				t.Fatalf("problems: %v", problems)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseRefuses(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []string
	}{
		{"an empty file", "", []string{`hive.conf: the setting "config" is missing.`, `hive.conf: the setting "owner" is missing.`, `hive.conf: the setting "dns" is missing.`,
			`hive.conf: the setting "memory" is missing: the most memory that a zone may take. Add the line, for example: memory = 4G`}},
		{"no memory line", "config = /srv/hive\nowner = sam\ndns = 192.0.2.53\n", []string{`hive.conf: the setting "memory" is missing: the most memory that a zone may take. Add the line, for example: memory = 4G`}},
		{"memory without a unit", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4096\n", []string{`hive.conf, line 4: memory: "4096" is not an amount of memory. Write a whole number and M, G or T, for example: memory = 4G`}},
		{"memory emptied", "config = /srv/hive\nowner = sam\ndns =\nmemory =\n", []string{`hive.conf, line 4: memory: "" is not an amount of memory.`}},
		{"memory as systemd also takes it", "config = /srv/hive\nowner = sam\ndns =\nmemory = infinity\n", []string{`hive.conf, line 4: memory: "infinity" is not an amount of memory.`}},
		{"memory with a fraction, a percentage, a small letter", "config = /srv/hive\nowner = sam\ndns =\nmemory = 1.5G\n", []string{`hive.conf, line 4: memory: "1.5G" is not an amount of memory.`}},
		{"memory of nothing", "config = /srv/hive\nowner = sam\ndns =\nmemory = 0G\n", []string{`hive.conf, line 4: memory: "0G" is not an amount of memory.`}},
		{"memory twice", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nmemory = 8G\n", []string{`hive.conf, line 5: "memory" is set twice.`}},
		{"no owner", "config = /srv/hive\ndns =\nmemory = 4G\n", []string{`hive.conf: the setting "owner" is missing.`}},
		{"no dns line", "config = /srv/hive\nowner = sam\nmemory = 4G\n", []string{`hive.conf: the setting "dns" is missing.`}},
		{"a folder that is not a full path", "config = hive\nowner = sam\ndns =\nmemory = 4G\n", []string{"hive.conf, line 1: config is the full path of the config folder"}},
		{"a home shortcut", "config = ~/.config/hive\nowner = sam\ndns =\nmemory = 4G\n", []string{"hive.conf, line 1: config is the full path"}},
		{"an owner that is no user name", "config = /srv/hive\nowner = Sam Doe\ndns =\nmemory = 4G\n", []string{"hive.conf, line 2: owner is the name of a user"}},
		{"an owner given as a number", "config = /srv/hive\nowner = 1000\ndns =\nmemory = 4G\n", []string{"hive.conf, line 2: owner is the name of a user"}},
		{"a setting that does not exist", "config = /srv/hive\nowner = sam\ndns =\nregistry = ghcr.io\nmemory = 4G\n", []string{`hive.conf, line 4: there is no setting "registry". The settings are config, owner, dns, memory and private.`}},
		{"a private suffix written as a wildcard", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = *.home.example.com\n",
			[]string{`hive.conf, line 5: private: "*.home.example.com" is not the suffix of hostnames. Write lowercase names separated by spaces, for example private = home.example.org lab.example.net`}},
		{"a private suffix with a dot before it", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = .home.example.com\n", []string{`hive.conf, line 5: private: ".home.example.com" is not the suffix of hostnames.`}},
		{"a private suffix in capitals", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = Home.Example.com\n", []string{`hive.conf, line 5: private: "Home.Example.com" is not the suffix of hostnames.`}},
		{"duplicate suffix", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = home.example.org lab.example.net home.example.org\n", []string{`hive.conf, line 5: private: home.example.org is there twice.`}},
		{"overlapping suffixes", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = example.org home.example.org\n", []string{`hive.conf, line 5: private: example.org and home.example.org overlap.`}},
		{"overlap in reverse order", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = home.example.org example.org\n", []string{`hive.conf, line 5: private: home.example.org and example.org overlap.`}},
		{"a second private line", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = home.example.org\nprivate = lab.example.net\n", []string{`hive.conf, line 6: "private" is set twice.`}},
		{"each bad suffix is reported", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = home.example.org, lab.example.net 192.0.2.1 *.bad.example\n", []string{
			`hive.conf, line 5: private: "home.example.org," is not the suffix of hostnames.`,
			`hive.conf, line 5: private: "192.0.2.1" is not the suffix of hostnames.`,
			`hive.conf, line 5: private: "*.bad.example" is not the suffix of hostnames.`,
		}},
		{"a private suffix of one label", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate = home\n", []string{`hive.conf, line 5: private: "home" is not the suffix of hostnames.`}},
		{"an emptied private line", "config = /srv/hive\nowner = sam\ndns =\nmemory = 4G\nprivate =\n", []string{`hive.conf, line 5: private: add a suffix or omit the line`}},
		{"a DNS server given by name", "config = /srv/hive\nowner = sam\ndns = 192.0.2.53 router.example\nmemory = 4G\n",
			[]string{`hive.conf, line 3: dns: "router.example" is not an IP address. Write the addresses of the DNS servers, separated by spaces, for example: dns = 192.0.2.53 2001:db8::53`}},
		{"a range", "config = /srv/hive\nowner = sam\n\ndns = 192.0.2.0/24\nmemory = 4G\n", []string{`hive.conf, line 4: dns: "192.0.2.0/24" is a range. Write the address of each DNS server.`}},
		{"an IPv6 range", "config = /srv/hive\nowner = sam\ndns = 2001:db8::/32\nmemory = 4G\n", []string{`hive.conf, line 3: dns: "2001:db8::/32" is a range.`}},
		{"a port", "config = /srv/hive\nowner = sam\ndns = 192.0.2.53:53\nmemory = 4G\n", []string{`hive.conf, line 3: dns: "192.0.2.53:53" has a port. Write the address alone: zones may ask port 53 of it, and no other.`}},
		{"a port on an IPv6 address", "config = /srv/hive\nowner = sam\ndns = [2001:db8::53]:53\nmemory = 4G\n", []string{`hive.conf, line 3: dns: "[2001:db8::53]:53" has a port.`}},
		{"a server named twice", "dns = 192.0.2.53 2001:db8::53 192.0.2.53\nconfig = /srv/hive\nowner = sam\nmemory = 4G\n", []string{`hive.conf, line 1: dns: 192.0.2.53 is there twice.`}},
		{"a server named twice, written in two ways", "config = /srv/hive\nowner = sam\ndns = 2001:db8::53 2001:DB8:0:0::53\nmemory = 4G\n", []string{`hive.conf, line 3: dns: 2001:db8::53 is there twice.`}},
		{"an address tied to an interface", "config = /srv/hive\nowner = sam\ndns = fe80::1%eth0\nmemory = 4G\n", []string{`hive.conf, line 3: dns: "fe80::1%eth0" names an interface (%eth0), which the firewall rule cannot hold.`}},
		{"commas between the addresses", "config = /srv/hive\nowner = sam\ndns = 192.0.2.53, 2001:db8::53\nmemory = 4G\n", []string{`hive.conf, line 3: dns: "192.0.2.53," is not an IP address.`}},
		{"every wrong word of the line", "config = /srv/hive\nowner = sam\ndns = dns.example 192.0.2.0/24\nmemory = 4G\n", []string{`hive.conf, line 3: dns: "dns.example" is not an IP address.`, `hive.conf, line 3: dns: "192.0.2.0/24" is a range.`}},
		{"the line twice", "config = /srv/hive\nowner = sam\ndns = 192.0.2.53\ndns = 192.0.2.54\nmemory = 4G\n", []string{`hive.conf, line 4: "dns" is set twice.`}},
		{"a setting given twice", "config = /a\nconfig = /b\nowner = sam\ndns =\nmemory = 4G\n", []string{`hive.conf, line 2: "config" is set twice.`}},
		{"a line that is no setting", "config = /srv/hive\nowner = sam\ndns =\nhello\nmemory = 4G\n", []string{`hive.conf, line 4: write a setting as "name = value".`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, problems := Parse("hive.conf", []byte(tt.content))
			if !reflect.DeepEqual(got, Settings{}) {
				t.Errorf("settings were returned together with problems: %+v", got)
			}
			if len(problems) != len(tt.want) {
				t.Fatalf("got %d problems, want %d: %v", len(problems), len(tt.want), problems)
			}
			for i, want := range tt.want {
				if !strings.Contains(problems[i], want) {
					t.Errorf("problem %d:\n got: %s\nwant: %s", i, problems[i], want)
				}
			}
		})
	}
}

func TestPrivateDomains(t *testing.T) {
	domains, problems := parsePrivate("home.example.org lab.example.net mylab.example.net")
	if len(problems) != 0 {
		t.Fatal(problems)
	}
	for host, want := range map[string]string{
		"home.example.org":         "home.example.org",
		"notes.home.example.org":   "home.example.org",
		"lab.example.net":          "lab.example.net",
		"*.lab.example.net":        "lab.example.net",
		"deep.api.lab.example.net": "lab.example.net",
		"api.lab.example.net.":     "lab.example.net",
		"api.mylab.example.net":    "mylab.example.net",
		"fakehome.example.org":     "",
		"notlab.example.net":       "",
		"lab.example.net.example":  "",
		"example.net":              "",
	} {
		if got := domains.Suffix(host); got != want {
			t.Errorf("suffix of %s is %q, want %q", host, got, want)
		}
	}
	original := Settings{Private: domains}
	reordered := Settings{Private: []string{"lab.example.net", "mylab.example.net", "home.example.org"}}
	if !original.Equal(reordered) || original.Equal(Settings{Private: domains[:1]}) || original.Private.String() != "home.example.org lab.example.net mylab.example.net" {
		t.Errorf("settings lost suffix membership or file order: %s", original.Summary())
	}
	for _, bad := range []string{"lab.example.net.", "lab..example", "lab.example:443", "https://lab.example", strings.Repeat("x", 64) + ".example", strings.Repeat("word.", 50) + "example"} {
		if got, wrong := parsePrivate("home.example.org " + bad); len(wrong) == 0 || got != nil {
			t.Errorf("accepted a bad private suffix %q: %v", bad, got)
		}
	}
}

// What "hive setup" writes, for every way it is run.
func TestChoose(t *testing.T) {
	has := &Settings{Config: "/srv/hive", Owner: "ada", DNS: addrs("192.0.2.53", "2001:db8::53"), Memory: "4G"}
	// The owner emptied the line by hand. It is also what the first setup
	// gives when no DNS server is named: the caller fills them in.
	none := &Settings{Config: "/srv/hive", Owner: "ada", Memory: "4G"}
	dns := func(list ...string) *[]netip.Addr { a := addrs(list...); return &a }
	with := func(s Settings, change func(*Settings)) Settings { change(&s); return s }
	tests := []struct {
		name    string
		current *Settings
		asked   Asked
		want    Settings
		refusal string // a part of it; "" when setup goes on
	}{
		{"the first time", nil, Asked{Owner: "ada", Config: "/srv/hive"}, *none, ""},
		{"the first time, with --change, which changes nothing", nil, Asked{Owner: "ada", Config: "/srv/hive", Change: true}, *none, ""},
		{"the first time, with DNS servers", nil, Asked{Owner: "ada", Config: "/srv/hive", DNS: dns("2001:db8::53", "192.0.2.53")},
			Settings{Config: "/srv/hive", Owner: "ada", DNS: addrs("2001:db8::53", "192.0.2.53"), Memory: "4G"}, ""},
		{"the first time, with no DNS server on purpose", nil, Asked{Owner: "ada", Config: "/srv/hive", DNS: dns()}, Settings{Config: "/srv/hive", Owner: "ada", DNS: []netip.Addr{}, Memory: "4G"}, ""},
		{"the first time, with another memory", nil, Asked{Owner: "ada", Config: "/srv/hive", Memory: "512M"}, Settings{Config: "/srv/hive", Owner: "ada", Memory: "512M"}, ""},
		{"the first time, memory alone", nil, Asked{Memory: "8G"}, Settings{}, "This machine has no hive settings yet"},
		{"the first time, nothing said", nil, Asked{}, Settings{}, "This machine has no hive settings yet"},
		{"the first time, no folder", nil, Asked{Owner: "ada"}, Settings{}, "sudo hive setup --owner <your user name> --config <config folder>"},
		{"the first time, no owner", nil, Asked{Config: "/srv/hive"}, Settings{}, "This machine has no hive settings yet"},
		{"the first time, DNS servers alone", nil, Asked{DNS: dns("192.0.2.53")}, Settings{}, "This machine has no hive settings yet"},
		{"again with nothing said: an upgrade", has, Asked{}, *has, ""},
		{"again with the same answers", has, Asked{Owner: "ada", Config: "/srv/hive", DNS: dns("192.0.2.53", "2001:db8::53")}, *has, ""},
		{"again with the same owner alone", has, Asked{Owner: "ada"}, *has, ""},
		{"the same DNS servers in another order: the file keeps its own", has, Asked{DNS: dns("2001:db8::53", "192.0.2.53")}, *has, ""},
		{"another owner", has, Asked{Owner: "bob"}, Settings{}, "it has:      config = /srv/hive, owner = ada, dns = 192.0.2.53 2001:db8::53, memory = 4G\n    this asks:   config = /srv/hive, owner = bob, dns = 192.0.2.53 2001:db8::53, memory = 4G"},
		{"another folder", has, Asked{Config: "/srv/other"}, Settings{}, "To change the machine's settings on purpose, add --change."},
		{"other DNS servers", has, Asked{DNS: dns("192.0.2.54")}, Settings{}, "it has:      config = /srv/hive, owner = ada, dns = 192.0.2.53 2001:db8::53, memory = 4G\n    this asks:   config = /srv/hive, owner = ada, dns = 192.0.2.54, memory = 4G"},
		{"one DNS server less", has, Asked{DNS: dns("192.0.2.53")}, Settings{}, "To change the machine's settings on purpose, add --change."},
		{"no DNS server any more", has, Asked{DNS: dns()}, Settings{}, "this asks:   config = /srv/hive, owner = ada, dns = (none), memory = 4G"},
		{"another owner, on purpose", has, Asked{Owner: "bob", Change: true}, with(*has, func(s *Settings) { s.Owner = "bob" }), ""},
		{"another folder, on purpose", has, Asked{Config: "/srv/other", Change: true}, with(*has, func(s *Settings) { s.Config = "/srv/other" }), ""},
		{"both, on purpose", has, Asked{Owner: "bob", Config: "/srv/other", Change: true}, with(*has, func(s *Settings) { s.Owner, s.Config = "bob", "/srv/other" }), ""},
		{"other DNS servers, on purpose", has, Asked{DNS: dns("192.0.2.54"), Change: true}, with(*has, func(s *Settings) { s.DNS = addrs("192.0.2.54") }), ""},
		{"no DNS server any more, on purpose", has, Asked{DNS: dns(), Change: true}, with(*has, func(s *Settings) { s.DNS = []netip.Addr{} }), ""},
		{"--change with nothing to change", has, Asked{Change: true}, *has, ""},
		{"the same memory", has, Asked{Memory: "4G"}, *has, ""},
		{"another memory", has, Asked{Memory: "8G"}, Settings{}, "this asks:   config = /srv/hive, owner = ada, dns = 192.0.2.53 2001:db8::53, memory = 8G\nTo set hive up again as it is"},
		{"another memory, on purpose", has, Asked{Memory: "8G", Change: true}, with(*has, func(s *Settings) { s.Memory = "8G" }), ""},
		// A line emptied by hand is an answer like any other.
		{"an emptied line is kept", none, Asked{}, *none, ""},
		{"an emptied line is not filled without --change", none, Asked{DNS: dns("192.0.2.53")}, Settings{}, "it has:      config = /srv/hive, owner = ada, dns = (none), memory = 4G"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, refusal := Choose(tt.current, tt.asked)
			if !got.Equal(tt.want) || len(got.DNS) != len(tt.want.DNS) || (len(got.DNS) > 0 && got.DNS[0] != tt.want.DNS[0]) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
			if (tt.refusal == "") != (refusal == "") || !strings.Contains(refusal, tt.refusal) {
				t.Errorf("the refusal is %q, want one with %q", refusal, tt.refusal)
			}
		})
	}
}

// What setup writes is what Parse reads.
func TestFormat(t *testing.T) {
	for _, want := range []Settings{
		{Config: "/srv/my hive", Owner: "ada", DNS: addrs("2001:db8::53", "192.0.2.53"), Memory: "4G"},
		{Config: "/srv/hive", Owner: "ada", DNS: addrs("192.0.2.53"), Memory: "512M"},
		{Config: "/srv/hive", Owner: "ada", Memory: "1T"},
		{Config: "/srv/hive", Owner: "ada", Memory: "4G", Private: []string{"home.example.com"}},
	} {
		written := Format(want)
		got, problems := Parse("hive.conf", written)
		if len(problems) > 0 || !got.Equal(want) {
			t.Errorf("got %+v, %v, from:\n%s", got, problems, written)
		}
		if !strings.HasSuffix(string(written), "\n") || strings.Contains(string(written), " \n") {
			t.Errorf("the file has a space at the end of a line, or no end of line:\n%q", written)
		}
	}
	// The header says what the file is for and that the setup writes it
	// again, since a comment that the owner adds does not survive that.
	header := string(Format(Settings{Config: "/srv/hive", Owner: "ada", Memory: "4G"}))
	for _, want := range []string{"edit the line here", "any\n# comment but this one is lost", "dns: the DNS servers that zones may ask, on port 53 only",
		"memory: the most memory that everything a zone runs may take together", "private: optional, and written by hand"} {
		if !strings.Contains(header, want) {
			t.Errorf("the header does not say %q:\n%s", want, header)
		}
	}
}

// A file that the owner edited by hand, comments and all, read and written
// again as a second "hive setup" does: every value is kept, in its order.
func TestAHandEditedFileSurvivesSetup(t *testing.T) {
	edited := "# my notes\nowner = ada\n\n# the router, then Tailscale\ndns = 192.0.2.254 100.100.100.100 fd7a:115c:a1e0::53\nprivate = lab.example.net   home.example.org\nmemory = 6G\nconfig = /srv/hive\n"
	current, problems := Parse("hive.conf", []byte(edited))
	if len(problems) > 0 {
		t.Fatal(problems)
	}
	wanted, refusal := Choose(&current, Asked{})
	if refusal != "" {
		t.Fatal(refusal)
	}
	written := string(Format(wanted))
	if !strings.HasSuffix(written, "config = /srv/hive\nowner = ada\ndns = 192.0.2.254 100.100.100.100 fd7a:115c:a1e0::53\nmemory = 6G\nprivate = lab.example.net home.example.org\n") {
		t.Errorf("the second setup would write:\n%s", written)
	}
	if strings.Contains(written, "my notes") {
		t.Errorf("the owner's comment was kept, which the header says is not:\n%s", written)
	}
	// A third setup writes the same file: nothing changes any more.
	again, _ := Parse("hive.conf", []byte(written))
	if third, _ := Choose(&again, Asked{}); string(Format(third)) != written {
		t.Errorf("a third setup would write another file:\n%s", Format(third))
	}
}

// What "hive setup" takes from the machine's /etc/resolv.conf when nothing
// names the DNS servers of the zones. The files are text of the test: this
// machine's own file is not read.
func TestResolvers(t *testing.T) {
	tests := []struct {
		name       string
		resolvConf string
		taken      []string
		left       []Skipped
	}{
		{"one server", "nameserver 192.0.2.53\n", []string{"192.0.2.53"}, nil},
		{"a file as Tailscale writes it", "# resolv.conf(5) file generated by tailscale\n# DO NOT EDIT THIS FILE BY HAND -- CHANGES WILL BE OVERWRITTEN\n\nnameserver 100.100.100.100\nsearch example.ts.net lan\n",
			[]string{"100.100.100.100"}, nil},
		{"IPv4 and IPv6, in the order of the file", "search lan\nnameserver 2001:db8::53\nnameserver 192.0.2.53\noptions edns0\n", []string{"2001:db8::53", "192.0.2.53"}, nil},
		{"systemd-resolved: only the loopback, which no zone can reach", "nameserver 127.0.0.53\noptions edns0 trust-ad\nsearch .\n", nil,
			[]Skipped{{"127.0.0.53", "on the machine's loopback, which no zone can reach"}}},
		{"a local resolver next to a real one", "nameserver 127.0.0.1\nnameserver ::1\nnameserver 192.0.2.53\n", []string{"192.0.2.53"},
			[]Skipped{{"127.0.0.1", "on the machine's loopback, which no zone can reach"}, {"::1", "on the machine's loopback, which no zone can reach"}}},
		{"0.0.0.0 stands for the machine itself", "nameserver 0.0.0.0\n", nil, []Skipped{{"0.0.0.0", "on the machine's loopback, which no zone can reach"}}},
		{"an address tied to an interface", "nameserver fe80::1%eth0\nnameserver 192.0.2.53\n", []string{"192.0.2.53"},
			[]Skipped{{"fe80::1%eth0", "tied to an interface, which the firewall rule cannot hold"}}},
		{"a server named twice", "nameserver 192.0.2.53\nnameserver 192.0.2.53\nnameserver 127.0.0.53\nnameserver 127.0.0.53\n", []string{"192.0.2.53"},
			[]Skipped{{"127.0.0.53", "on the machine's loopback, which no zone can reach"}}},
		{"comments, tabs and lines that name nothing", "; old style comment\n#nameserver 192.0.2.1\nnameserver\n\tnameserver\t192.0.2.53\nnameserver not-an-address\ndomain example\n", []string{"192.0.2.53"}, nil},
		{"an empty file", "", nil, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			taken, left := Resolvers([]byte(tt.resolvConf))
			if FormatDNS(taken) != strings.Join(tt.taken, " ") {
				t.Errorf("taken %v, want %v", taken, tt.taken)
			}
			if !reflect.DeepEqual(left, tt.left) {
				t.Errorf("left out %v, want %v", left, tt.left)
			}
			// What is taken is a value that the settings file accepts.
			if _, problems := ParseDNS(FormatDNS(taken)); len(problems) > 0 {
				t.Errorf("what was taken is refused as a dns setting: %v", problems)
			}
		})
	}
}

func TestSummary(t *testing.T) {
	tests := []struct {
		s    Settings
		want string
	}{
		{Settings{Config: "/srv/hive", Owner: "ada", DNS: addrs("192.0.2.53", "2001:db8::53"), Memory: "4G"}, "config = /srv/hive, owner = ada, dns = 192.0.2.53 2001:db8::53, memory = 4G"},
		{Settings{Config: "/srv/hive", Owner: "ada", Memory: "512M"}, "config = /srv/hive, owner = ada, dns = (none), memory = 512M"},
		{Settings{Config: "/srv/hive", Owner: "ada", Memory: "4G", Private: []string{"home.example.com"}}, "config = /srv/hive, owner = ada, dns = (none), memory = 4G, private = home.example.com"},
	}
	for _, tt := range tests {
		if got := tt.s.Summary(); got != tt.want {
			t.Errorf("got %q, want %q", got, tt.want)
		}
	}
}

func TestParseMemory(t *testing.T) {
	for value, want := range map[string]int64{"1M": 1 << 20, "300M": 300 << 20, "4G": 4 << 30, "2T": 2 << 40} {
		if got, problem := ParseMemory(value); got != want || problem != "" {
			t.Errorf("ParseMemory(%q) = %d, %q, want %d", value, got, problem, want)
		}
	}
	for _, value := range []string{"", "4", "4g", "4 G", "4GB", "4K", "04G", "-1G", "50%", "infinity", "max", "1234567G"} {
		if got, problem := ParseMemory(value); got != 0 || problem == "" {
			t.Errorf("ParseMemory(%q) = %d, %q, want a refusal", value, got, problem)
		}
	}
}
