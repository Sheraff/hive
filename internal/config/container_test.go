package config

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	tests := []struct {
		name    string
		content string
		want    []setting
	}{
		{
			name:    "keys of every section, comments and blank lines skipped",
			content: "# top\n[Unit]\nDescription=app\n\n[Container]\n; other comment\nImage=x:main\n",
			want:    []setting{{"[Unit]", "Description", "app"}, {"[Container]", "Image", "x:main"}},
		},
		{
			name:    "spaces around the key, the equal sign and the value",
			content: "  PublishPort =  127.0.0.1:20000:3000  \n",
			want:    []setting{{"", "PublishPort", "127.0.0.1:20000:3000"}},
		},
		{
			name:    "a value may hold equal signs",
			content: "Secret=app:.env,target=/app/.env\n",
			want:    []setting{{"", "Secret", "app:.env,target=/app/.env"}},
		},
		{
			name:    "Windows line ends",
			content: "Image=x\r\nPublishPort=127.0.0.1:20000:1\r\n",
			want:    []setting{{"", "Image", "x"}, {"", "PublishPort", "127.0.0.1:20000:1"}},
		},
		{
			name:    "no line break at the end",
			content: "Image=x",
			want:    []setting{{"", "Image", "x"}},
		},
		{
			name:    "a commented-out key is not a key",
			content: "#PublishPort=0.0.0.0:80:80\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := settings([]byte(tt.content)); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestImage(t *testing.T) {
	tests := []struct {
		name, content, want string
	}{
		{"as written, with its registry and tag", "[Container]\nImage=registry.example/web:main\n", "registry.example/web:main"},
		{"a digest, and spaces around the equal sign", "Image = registry.example/web@sha256:0123abcd\n", "registry.example/web@sha256:0123abcd"},
		{"a file of Quadlet is shown as its name", "Image=web.image\n", "web.image"},
		{"written twice: the last line counts", "Image=a:1\nImage=b:2\n", "b:2"},
		{"a commented-out line is no line", "#Image=a:1\n", ""},
		{"no line", "[Container]\nPublishPort=127.0.0.1:20000:80\n", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := image(settings([]byte(tt.content))); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPublishOption(t *testing.T) {
	tests := []struct {
		args string
		want string // the word that is refused, or "" when the line passes
	}{
		{"--memory 1g", ""},
		{"--pids-limit 100", ""},
		{"--pull=newer --pod x", ""},
		{"--env FOO=-p", ""},
		{"-v /srv/app:/app", ""},
		{"", ""},
		{"--publish 8080:80", "--publish"},
		{"--publish=8080:80", "--publish=8080:80"},
		{"--publish-all", "--publish-all"},
		{"-p 8080:80", "-p"},
		{"-P", "-P"},
		{"--memory 1g -p 8080:80", "-p"},
		// In quotes, and with the value attached.
		{`"-p" "8080:80"`, `"-p"`},
		{"'--publish' 1:1", "'--publish'"},
		{"-p=8080:80", "-p=8080:80"},
		{"-p8080:80", "-p8080:80"},
		{"--memory 1g -p127.0.0.1:8080:80 --pids-limit 10", "-p127.0.0.1:8080:80"},
		{`"-p8080:80"`, `"-p8080:80"`},
		// Other options that hold the letter, and one-dash options run
		// together, which are not taken apart.
		{"-ePORT=3000", ""},
		{"-e=p", ""},
		{"-dp 8080:80", ""},
	}
	for _, tt := range tests {
		if got := publishOption(tt.args); got != tt.want {
			t.Errorf("publishOption(%q) = %q, want %q", tt.args, got, tt.want)
		}
	}
}

func TestParsePort(t *testing.T) {
	accepted := []struct {
		value string
		want  Port
	}{
		{"127.0.0.1:20000:3000", Port{"127.0.0.1:20000:3000", "127.0.0.1", 20000, 3000}},
		{"127.0.0.1:20001:80/tcp", Port{"127.0.0.1:20001:80/tcp", "127.0.0.1", 20001, 80}},
		{"127.0.0.1:20001:53/udp", Port{"127.0.0.1:20001:53/udp", "127.0.0.1", 20001, 53}},
		// The form is right; the block of the zone is checked by package plan.
		{"127.0.0.1:80:80", Port{"127.0.0.1:80:80", "127.0.0.1", 80, 80}},
		// The second address: a port that is open to the network.
		{"0.0.0.0:20101:2222", Port{"0.0.0.0:20101:2222", "0.0.0.0", 20101, 2222}},
		{"0.0.0.0:20102:79/tcp", Port{"0.0.0.0:20102:79/tcp", "0.0.0.0", 20102, 79}},
	}
	for _, tt := range accepted {
		got, problem := parsePort(tt.value)
		if problem != "" || got != tt.want {
			t.Errorf("parsePort(%q) = %+v, %q; want %+v", tt.value, got, problem, tt.want)
		}
		if open := tt.want.Address == "0.0.0.0"; got.Open() != open {
			t.Errorf("parsePort(%q).Open() = %v, want %v", tt.value, got.Open(), open)
		}
	}

	refused := []struct {
		value string
		want  string // part of the sentence
	}{
		// Podman's shorter forms: every address, or a port of its choice.
		{"3000", "write the address and both ports"},
		{"20000:3000", "write the address and both ports"},
		{"127.0.0.1::3000", "write the address and both ports"},
		{":20000:3000", "write the address and both ports"},
		{"127.0.0.1:20000-20010:3000-3010", "write the address and both ports"},
		{"127.0.0.1:20000:3000/sctp", "write the address and both ports"},
		{"127.0.0.1:20000:3000 extra", "write the address and both ports"},
		{"localhost:20000:3000", "write the address and both ports"},
		{"${ADDRESS}:20000:3000", "write the address and both ports"},
		{"", "write the address and both ports"},
		// Written in full, on an address that is neither of the two: the
		// machine's address on its network, another loopback address, IPv6,
		// and the two addresses written another way.
		{"192.0.2.10:20000:3000", "publish on 127.0.0.1 or on 0.0.0.0, and on no other address: 192.0.2.10 is neither."},
		{"127.0.0.2:20000:3000", "127.0.0.2 is neither."},
		{"[::]:20000:3000", "[::] is neither."},
		{"[::1]:20000:3000", "[::1] is neither."},
		{"[::ffff:0.0.0.0]:20000:3000", "[::ffff:0.0.0.0] is neither."},
		{"0:20000:3000", "0 is neither."},
		{"0.0.0:20000:3000", "0.0.0 is neither."},
		{"00.0.0.0:20000:3000", "00.0.0.0 is neither."},
		{"127.1:20000:3000", "127.1 is neither."},
		// The short forms mean every address to Podman. They stay refused:
		// a port is open to the network only when its line says 0.0.0.0.
		{"*:20000:3000", "write the address and both ports"},
		// Not ports.
		{"127.0.0.1:20000:0", "a port is a number from 1 to 65535"},
		{"127.0.0.1:20000:70000", "a port is a number from 1 to 65535"},
		{"127.0.0.1:99999999999999999999:3000", "a port is a number from 1 to 65535"},
	}
	for _, tt := range refused {
		_, problem := parsePort(tt.value)
		if !strings.Contains(problem, tt.want) {
			t.Errorf("parsePort(%q) says %q, want it to say %q", tt.value, problem, tt.want)
		}
	}

	// A refusal for the address, and one for the form, say what the two
	// choices are and what the second one means.
	const choices = "On 127.0.0.1 only this machine reaches the port, which is where the web proxy finds the app. On 0.0.0.0 the port is open to the network: it answers on every address of the machine, IPv4 and IPv6, without the web proxy in front."
	for value, want := range map[string]string{
		"192.0.2.10:20000:3000": "publish on 127.0.0.1 or on 0.0.0.0, and on no other address: 192.0.2.10 is neither. " + choices,
		"20000:3000":            "write the address and both ports, for example 127.0.0.1:20000:3000. " + choices + " \"hive ports --zone ZONE --next\" gives a free port.",
	} {
		if _, problem := parsePort(value); problem != want {
			t.Errorf("parsePort(%q) says:\n%s\nwant:\n%s", value, problem, want)
		}
	}
}

func TestParseSecret(t *testing.T) {
	accepted := map[string]string{
		"sso:.env":                               ".env",
		"sso:.env,target=/app/.env":              ".env",
		"sso:id_ed25519,target=/k,mode=0400":     "id_ed25519",
		"sso:signing-key.pem,type=mount":         "signing-key.pem",
		" sso:.env ,target=/app/.env":            ".env",
		"sso:..env":                              "..env",
		"sso:a.b_c-d,uid=1000,gid=1000,target=x": "a.b_c-d",
	}
	for value, want := range accepted {
		got, problem := parseSecret("sso", value)
		if problem != "" || got != want {
			t.Errorf("parseSecret(%q) = %q, %q; want %q", value, got, problem, want)
		}
	}

	refused := map[string]string{
		".env":               "name the secret sso:<file>",
		"env,target=/x":      "name the secret sso:<file>",
		"other:.env":         "name the secret sso:<file>", // another app's secret
		"sso-2:.env":         "name the secret sso:<file>",
		"":                   "name the secret sso:<file>",
		"sso:":               "the file name after the colon",
		"sso:.":              "the file name after the colon",
		"sso:..":             "the file name after the colon",
		"sso:keys/id":        "the file name after the colon",
		"sso:../other/.env":  "the file name after the colon",
		"sso:a b":            "the file name after the colon",
		"sso:a:b":            "the file name after the colon",
		"sso:%i,target=/app": "the file name after the colon",
	}
	for value, want := range refused {
		_, problem := parseSecret("sso", value)
		if !strings.Contains(problem, want) {
			t.Errorf("parseSecret(%q) says %q, want it to say %q", value, problem, want)
		}
	}
}

// A Volume= line is read as Quadlet reads it, and nothing in it is refused:
// what hive cannot name is kept as written.
func TestParseVolume(t *testing.T) {
	for value, want := range map[string]Volume{
		"web-data:/data":          {Kind: VolumeNamed, Source: "web-data", Target: "/data"},
		"web-data:/data:ro":       {Kind: VolumeNamed, Source: "web-data", Target: "/data", Options: "ro"},
		"shared_1.cache:/c:Z,U":   {Kind: VolumeNamed, Source: "shared_1.cache", Target: "/c", Options: "Z,U"},
		"/srv/music:/music:ro":    {Kind: VolumeBind, Source: "/srv/music", Target: "/music", Options: "ro"},
		"/etc/localtime:/etc/lt":  {Kind: VolumeBind, Source: "/etc/localtime", Target: "/etc/lt"},
		"/cache":                  {Kind: VolumeAnonymous, Target: "/cache"},
		"data.volume:/data":       {Kind: VolumeUnit, Source: "data.volume", Target: "/data"},
		"%h/data:/data":           {Kind: VolumeOther},
		"./data:/data:ro":         {Kind: VolumeOther},
		":/data":                  {Kind: VolumeOther},
		"a:b:c:d":                 {Kind: VolumeNamed, Source: "a", Target: "b", Options: "c:d"},
		`"web data:/data"`:        {Kind: VolumeOther},
		"/srv/a folder:/in/there": {Kind: VolumeBind, Source: "/srv/a folder", Target: "/in/there"},
	} {
		want.Line = "Volume=" + value
		if got := parseVolume(value); got != want {
			t.Errorf("parseVolume(%q) = %+v, want %+v", value, got, want)
		}
	}
}

// The Volume= lines of a file come first, in the file's order, then its
// Mount= lines, which are kept as written. A line without a value empties
// the list, as it does for systemd. None of it is a problem, whatever it
// names: a shared volume and a folder of the machine included.
func TestCheckContainerVolumes(t *testing.T) {
	content := `[Container]
Image=x
Volume=forgotten:/gone
Volume=
Mount=type=bind,source=/srv/photos,destination=/photos,ro
Volume=app-state:/state
Volume=/srv/music:/music:ro
Volume=/:/machine
Volume=other-apps-data:/theirs
`
	_, _, volumes, problems := checkContainer("app", settings([]byte(content)))
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	var got []string
	for _, v := range volumes {
		got = append(got, v.Kind+" "+v.Line)
	}
	want := []string{
		"volume Volume=app-state:/state",
		"bind Volume=/srv/music:/music:ro",
		"bind Volume=/:/machine",
		"volume Volume=other-apps-data:/theirs",
		"mount Mount=type=bind,source=/srv/photos,destination=/photos,ro",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("volumes:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, _, volumes, _ := checkContainer("app", settings([]byte("[Container]\nImage=x\n"))); volumes != nil {
		t.Errorf("a file without such a line has the volumes %+v", volumes)
	}
}

func TestCheckContainer(t *testing.T) {
	content := `[Container]
Image=x
PublishPort=127.0.0.1:20000:3000
PublishPort=127.0.0.1:20001:3001/udp
Secret=app:.env,target=/app/.env
Secret=app:.env,target=/other/.env
Secret=app:key
PodmanArgs=--memory 1g
`
	ports, secrets, _, problems := checkContainer("app", settings([]byte(content)))
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	if len(ports) != 2 || ports[0].Host != 20000 || ports[1].Host != 20001 {
		t.Errorf("ports = %+v", ports)
	}

	// An app with several ports: one behind the web proxy, three that are
	// open to the network. Every line is kept, in the file's order.
	several := "[Container]\nPublishPort=127.0.0.1:20100:3000\nPublishPort=0.0.0.0:20101:2222\nPublishPort=0.0.0.0:20102:79\nPublishPort=0.0.0.0:20103:9418\n"
	ports, _, _, problems = checkContainer("app", settings([]byte(several)))
	if len(problems) > 0 {
		t.Fatalf("problems: %v", problems)
	}
	var got []string
	for _, p := range ports {
		got = append(got, fmt.Sprintf("%d>%d open=%v", p.Host, p.Container, p.Open()))
	}
	if want := []string{"20100>3000 open=false", "20101>2222 open=true", "20102>79 open=true", "20103>9418 open=true"}; !reflect.DeepEqual(got, want) {
		t.Errorf("ports = %v, want %v", got, want)
	}
	// A file given at two places is one file.
	if !reflect.DeepEqual(secrets, []string{".env", "key"}) {
		t.Errorf("secrets = %v", secrets)
	}

	_, _, _, problems = checkContainer("app", settings([]byte("PublishPort=3000\nPodmanArgs=-p 1:1\nSecret=x\n")))
	if len(problems) != 3 {
		t.Fatalf("got %d problems, want one per line: %v", len(problems), problems)
	}
	for i, want := range []string{"PublishPort=3000: ", "PodmanArgs=-p 1:1: ", "Secret=x: "} {
		if !strings.HasPrefix(problems[i], want) {
			t.Errorf("problem %d is %q, want it to start with %q", i, problems[i], want)
		}
	}
}

// Apart from the zone's own network and "none", a Network= line could
// open a port no PublishPort= names, or join an unmanaged network.
func TestAContainerJoinsOnlyItsZonesNetwork(t *testing.T) {
	const (
		chosen = "only Network=zone.network and Network=none are supported. Other values could join an unmanaged network or open ports that no PublishPort= line names. Remove the line, and publish the app's ports with PublishPort=. For a container that needs no network at all, write Network=none."
		host   = "a container does not get the machine's own network: the app could listen on the home network, on ports that no file names. Remove the line and publish the app's ports with PublishPort=."
		args   = "hive would not see it. Remove the option, and publish the app's ports with PublishPort=. For a container that needs no network at all, write Network=none."
	)
	refused := []struct {
		content string
		want    []string // the problems, one per line that is refused
	}{
		// What Podman can be asked for, each with the whole sentence.
		{"Network=pasta\n", []string{"Network=pasta: " + chosen}},
		{"Network=pasta:-t,20150\n", []string{"Network=pasta:-t,20150: " + chosen}},
		{"Network=pasta:--map-gw\n", []string{"Network=pasta:--map-gw: " + chosen}},
		{"Network=slirp4netns:port_handler=slirp4netns\n", []string{"Network=slirp4netns:port_handler=slirp4netns: " + chosen}},
		{"Network=bridge\n", []string{"Network=bridge: " + chosen}},
		{"Network=private\n", []string{"Network=private: " + chosen}},
		{"Network=container:other\n", []string{"Network=container:other: " + chosen}},
		{"Network=ns:/proc/1/ns/net\n", []string{"Network=ns:/proc/1/ns/net: " + chosen}},
		// A network of Quadlet's, a network by its name, and the network of
		// another app of the zone, as Quadlet writes "container:".
		{"Network=name.network\n", []string{"Network=name.network: " + chosen}},
		{"Network=shared\n", []string{"Network=shared: " + chosen}},
		{"Network=other.container\n", []string{"Network=other.container: " + chosen}},
		// The machine's own network keeps its own sentence.
		{"Network=host\n", []string{"Network=host: " + host}},

		// The spellings of the file format: spaces around the key and the
		// value, another section, Windows line ends.
		{"Network = pasta:-t,20150\n", []string{"Network=pasta:-t,20150: " + chosen}},
		{"  Network  =  host  \n", []string{"Network=host: " + host}},
		{"\tNetwork=bridge\r\n", []string{"Network=bridge: " + chosen}},
		{"[Service]\nNetwork=private\n", []string{"Network=private: " + chosen}},
		// "none" is one value, written one way. Quadlet gives Podman a
		// value as written: quotes would be part of a network's name.
		{"Network=None\n", []string{"Network=None: " + chosen}},
		{"Network=NONE\n", []string{"Network=NONE: " + chosen}},
		{"Network=\"none\"\n", []string{"Network=\"none\": " + chosen}},
		{"Network='none'\n", []string{"Network='none': " + chosen}},
		{"Network=none:\n", []string{"Network=none:: " + chosen}},
		{"Network=none,pasta\n", []string{"Network=none,pasta: " + chosen}},
		{"Network=none pasta\n", []string{"Network=none pasta: " + chosen}},
		{"Network=nonet\n", []string{"Network=nonet: " + chosen}},
		{"Network=%N\n", []string{"Network=%N: " + chosen}},
		// A line without a value: for Quadlet it empties the list of the
		// lines before it. It is no way to say "none".
		{"Network=\n", []string{"Network=: " + chosen}},
		{"Network=pasta\nNetwork=\n", []string{"Network=pasta: " + chosen, "Network=: " + chosen}},

		// The line written twice. No line wins: Quadlet gives Podman every
		// one of them, so each is read, wherever "none" stands.
		{"Network=none\nNetwork=pasta:-t,20150\n", []string{"Network=pasta:-t,20150: " + chosen}},
		{"Network=pasta:-t,20150\nNetwork=none\n", []string{"Network=pasta:-t,20150: " + chosen}},
		{"[Container]\nImage=x\nNetwork=pasta\nNetwork=host\n", []string{"Network=pasta: " + chosen, "Network=host: " + host}},
		{"Network=host\nNetwork=none\n", []string{"Network=host: " + host}},

		// The same through PodmanArgs=, whatever the network, "none"
		// included: the option alone or with its value attached, under
		// both of its names, in quotes.
		{"PodmanArgs=--network host\n", []string{"PodmanArgs=--network host: a container's network is not chosen through PodmanArgs= (--network): " + args}},
		{"PodmanArgs=--network=host\n", []string{"PodmanArgs=--network=host: a container's network is not chosen through PodmanArgs= (--network=host): " + args}},
		{"PodmanArgs=--net host\n", []string{"PodmanArgs=--net host: a container's network is not chosen through PodmanArgs= (--net): " + args}},
		{"PodmanArgs=--net=host\n", []string{"PodmanArgs=--net=host: a container's network is not chosen through PodmanArgs= (--net=host): " + args}},
		{"PodmanArgs=--network pasta:-t,20150\n", []string{"PodmanArgs=--network pasta:-t,20150: a container's network is not chosen through PodmanArgs= (--network): " + args}},
		{"PodmanArgs=--network=pasta:-t,20150\n", []string{"PodmanArgs=--network=pasta:-t,20150: a container's network is not chosen through PodmanArgs= (--network=pasta:-t,20150): " + args}},
		{"PodmanArgs=--net=container:other\n", []string{"PodmanArgs=--net=container:other: a container's network is not chosen through PodmanArgs= (--net=container:other): " + args}},
		{"PodmanArgs=--network=none\n", []string{"PodmanArgs=--network=none: a container's network is not chosen through PodmanArgs= (--network=none): " + args}},
		{"PodmanArgs=--network none\n", []string{"PodmanArgs=--network none: a container's network is not chosen through PodmanArgs= (--network): " + args}},
		{"PodmanArgs=--net none\n", []string{"PodmanArgs=--net none: a container's network is not chosen through PodmanArgs= (--net): " + args}},
		{"PodmanArgs=--network=\n", []string{"PodmanArgs=--network=: a container's network is not chosen through PodmanArgs= (--network=): " + args}},
		{"PodmanArgs=--network\n", []string{"PodmanArgs=--network: a container's network is not chosen through PodmanArgs= (--network): " + args}},
		{"PodmanArgs='--network=host'\n", []string{"PodmanArgs='--network=host': a container's network is not chosen through PodmanArgs= ('--network=host'): " + args}},
		{"PodmanArgs=\"--network\" \"bridge\"\n", []string{"PodmanArgs=\"--network\" \"bridge\": a container's network is not chosen through PodmanArgs= (\"--network\"): " + args}},
		{"PodmanArgs = --memory 1g --net=bridge --pids-limit 10\n", []string{"PodmanArgs=--memory 1g --net=bridge --pids-limit 10: a container's network is not chosen through PodmanArgs= (--net=bridge): " + args}},
		// A line of each kind: each is said.
		{"Network=none\nPodmanArgs=--network=none\n", []string{"PodmanArgs=--network=none: a container's network is not chosen through PodmanArgs= (--network=none): " + args}},
		{"PodmanArgs=--net host\nPodmanArgs=--network=bridge\n", []string{
			"PodmanArgs=--net host: a container's network is not chosen through PodmanArgs= (--net): " + args,
			"PodmanArgs=--network=bridge: a container's network is not chosen through PodmanArgs= (--network=bridge): " + args}},
	}
	for _, tt := range refused {
		if _, _, _, problems := checkContainer("app", settings([]byte(tt.content))); !reflect.DeepEqual(problems, tt.want) {
			t.Errorf("%q: the problems are\n%s\nwant\n%s", tt.content, strings.Join(problems, "\n"), strings.Join(tt.want, "\n"))
		}
	}

	accepted := []string{
		// No line, or one of the two allowed networks.
		"[Container]\nImage=x\nPublishPort=127.0.0.1:20000:3000\n",
		"Network=none\n",
		"Network = none\n",
		"  Network=none  \n",
		"Network=none\r\n",
		"[Container]\nImage=x\nNetwork=none\n",
		"[Container]\nImage=x\nNetwork=zone.network\n",
		// A commented-out line is no line.
		"#Network=host\n",
		"; Network=pasta:-t,20150\n",
		// A key is written one way: systemd and Quadlet tell upper case
		// from lower. This is not the key, and gives no network: Quadlet
		// refuses the file for a key it does not know, before it is
		// installed.
		"network=host\n",
		"NETWORK=pasta:-t,20150\n",
		// Not a network: other options and other lines that hold the words.
		"PodmanArgs=--network-alias web\n",
		"PodmanArgs=--memory 1g --hostname host\n",
		"PodmanArgs=--env NET=--network\n",
		"Environment=NETWORK=host\n",
		"Label=Network=host\n",
	}
	for _, content := range accepted {
		if _, _, _, problems := checkContainer("app", settings([]byte(content))); len(problems) > 0 {
			t.Errorf("%q: problems = %q, want none", content, problems)
		}
	}
}

// A container joins no pod: it would have the pod's network, with the pod's
// other containers in it, and no file of the config describes that network.
// Quadlet refuses a Pod= line on its own, for the .pod file that hive never
// installs; "--pod new:<name>" in PodmanArgs= needs no file.
func TestAContainerJoinsNoPod(t *testing.T) {
	const why = "it would share the pod's network with the pod's other containers, and hive does not manage that network."
	refused := []struct {
		content string
		want    string
	}{
		{"Pod=shared.pod\n", "Pod=shared.pod: a container does not join a pod: " + why + " Remove the line."},
		{"Pod = shared\n", "Pod=shared: a container does not join a pod: " + why + " Remove the line."},
		{"PodmanArgs=--pod new:shared\n", "PodmanArgs=--pod new:shared: a container does not join a pod (--pod): " + why + " Remove the option."},
		{"PodmanArgs=--pod=shared\n", "PodmanArgs=--pod=shared: a container does not join a pod (--pod=shared): " + why + " Remove the option."},
		{"PodmanArgs=--memory 1g \"--pod\" shared\n", "PodmanArgs=--memory 1g \"--pod\" shared: a container does not join a pod (\"--pod\"): " + why + " Remove the option."},
		{"PodmanArgs=--pod-id-file /run/pod.id\n", "PodmanArgs=--pod-id-file /run/pod.id: a container does not join a pod (--pod-id-file): " + why + " Remove the option."},
		{"PodmanArgs=--pod-id-file=/run/pod.id\n", "PodmanArgs=--pod-id-file=/run/pod.id: a container does not join a pod (--pod-id-file=/run/pod.id): " + why + " Remove the option."},
	}
	for _, tt := range refused {
		if _, _, _, problems := checkContainer("app", settings([]byte(tt.content))); !reflect.DeepEqual(problems, []string{tt.want}) {
			t.Errorf("%q: the problems are\n%s\nwant\n%s", tt.content, strings.Join(problems, "\n"), tt.want)
		}
	}
	for _, content := range []string{
		"pod=shared.pod\n", // not the key: Quadlet refuses the file
		"#Pod=shared.pod\n",
		"Pod=\n", // a line without a value names no pod
		"PodmanArgs=--pids-limit 100\n",
		"PodmanArgs=--hostname pod\n",
		"Environment=POD=--pod\n",
		"StartWithPod=false\n",
	} {
		if _, _, _, problems := checkContainer("app", settings([]byte(content))); len(problems) > 0 {
			t.Errorf("%q: problems = %q, want none", content, problems)
		}
	}
}

// Which addresses a container may publish on is said in one function: the
// machine itself, and every address of the machine. Both are written in
// full and in one way.
func TestMayPublishOn(t *testing.T) {
	for address, want := range map[string]bool{
		"127.0.0.1": true, "0.0.0.0": true,
		"127.0.0.2": false, "192.0.2.10": false, "[::1]": false, "[::]": false, "": false,
		"0": false, "0.0.0": false, "000.000.000.000": false, "127.1": false, "localhost": false, "*": false,
	} {
		if got := mayPublishOn(address); got != want {
			t.Errorf("mayPublishOn(%q) = %v, want %v", address, got, want)
		}
	}
}

// When an app counts as started: the wait that apps use, the line they used
// before, and a wait that could never end well.
func TestCheckStart(t *testing.T) {
	const wait = "ExecStartPost=/usr/bin/podman wait --condition=healthy %N\nExecStartPost=/usr/bin/sleep 5\n"
	const health = "HealthCmd=wget -q -O /dev/null http://127.0.0.1:8080/\nHealthTimeout=5s\n"
	tests := []struct {
		name     string
		content  string
		start    Start
		warnings []string // how each starts
		problems []string
	}{
		{name: "no health check and no wait", content: "ContainerName=app\nImage=x\n", start: Start{HealthTimeout: 30}},
		{name: "the lines apps use", content: "[Container]\nContainerName=app\n" + health + "[Service]\n" + wait, start: Start{HealthTimeout: 5, WaitsHealthy: true}},
		{name: "a comment that names the old line is not the old line",
			content: "ContainerName=app\n" + health + "# No Notify=healthy: the message can be lost.\n" + wait, start: Start{HealthTimeout: 5, WaitsHealthy: true}},
		{name: "a health check with Podman's own time, and no wait", content: "ContainerName=other\nHealthCmd=true\n", start: Start{HealthTimeout: 30}},
		{name: "a time in minutes", content: "HealthTimeout=1m30s\n", start: Start{HealthTimeout: 90}},
		{name: "a time as a number", content: "HealthTimeout=7\n", start: Start{HealthTimeout: 7}},
		{name: "another program after the start", content: "ExecStartPost=/usr/bin/sleep 5\nExecStartPost=/usr/bin/podman wait other\n", start: Start{HealthTimeout: 30}},
		{name: "the wait names the container itself", content: "ContainerName=other\n" + health + "ExecStartPost=podman wait --condition healthy other\n",
			start: Start{HealthTimeout: 5, WaitsHealthy: true}},

		{name: "Notify=healthy", content: "ContainerName=app\n" + health + "Notify=healthy\n", start: Start{NotifyHealthy: true, HealthTimeout: 5},
			warnings: []string{`Notify=healthy: Podman's message that the container is healthy can get lost on its way to systemd; the app then runs but counts as starting, until systemd stops it and starts it again. Remove the line and write these two under [Service] instead: "ExecStartPost=/usr/bin/podman wait --condition=healthy %N" and "ExecStartPost=/usr/bin/sleep 5".`}},
		{name: "Notify=healthy next to the wait", content: "ContainerName=app\n" + health + "Notify = healthy\n" + wait, start: Start{NotifyHealthy: true, HealthTimeout: 5, WaitsHealthy: true},
			warnings: []string{"Notify=healthy: Podman's message that the container is healthy can get lost on its way to systemd; the app then runs but counts as starting, until systemd stops it and starts it again. Remove the line: the file already waits for the health check with ExecStartPost=."}},
		{name: "another Notify= is nothing to say", content: "Notify=true\n", start: Start{HealthTimeout: 30}},

		{name: "the wait without a health check", content: "ContainerName=app\n" + wait, start: Start{HealthTimeout: 30, WaitsHealthy: true},
			problems: []string{`ExecStartPost=/usr/bin/podman wait --condition=healthy %N: this waits for the container's health check, and the file has no HealthCmd= line. Without a health check "podman wait" ends at once with status 125, and the app would fail at every start. Add a HealthCmd= line, or remove this one.`}},
		{name: "the wait with the health check switched off", content: "ContainerName=app\nHealthCmd=none\n" + wait, start: Start{HealthTimeout: 30, WaitsHealthy: true},
			problems: []string{"ExecStartPost=/usr/bin/podman wait --condition=healthy %N: this waits for the container's health check, and the file has no HealthCmd= line."}},
		{name: "the wait for another name than the container's", content: "ContainerName=other\n" + health + wait, start: Start{HealthTimeout: 5, WaitsHealthy: true},
			problems: []string{"ExecStartPost=/usr/bin/podman wait --condition=healthy %N: %N stands for the file's name, app, and the file names its container other (ContainerName=other). The wait would find no container app and end at once with status 125, and the app would fail at every start. Write ContainerName=app."}},
		{name: "the wait for a container that Podman names", content: health + "ExecStartPost=-/usr/bin/podman wait --condition=healthy %N\n", start: Start{HealthTimeout: 5, WaitsHealthy: true},
			problems: []string{"ExecStartPost=-/usr/bin/podman wait --condition=healthy %N: %N stands for the file's name, app, and the file has no ContainerName= line, so Podman names the container systemd-app. The wait would find no container app and end at once with status 125, and the app would fail at every start. Write ContainerName=app."}},
		{name: "both", content: wait, start: Start{HealthTimeout: 30, WaitsHealthy: true},
			problems: []string{"ExecStartPost=/usr/bin/podman wait --condition=healthy %N: this waits for the container's health check", "ExecStartPost=/usr/bin/podman wait --condition=healthy %N: %N stands for the file's name"}},
	}
	for _, tt := range tests {
		start, warnings, problems := checkStart("app", settings([]byte(tt.content)))
		if start != tt.start {
			t.Errorf("%s: start = %+v, want %+v", tt.name, start, tt.start)
		}
		for what, pair := range map[string][2][]string{"warnings": {warnings, tt.warnings}, "problems": {problems, tt.problems}} {
			got, want := pair[0], pair[1]
			if len(got) != len(want) {
				t.Errorf("%s: %s = %q, want %d", tt.name, what, got, len(want))
				continue
			}
			for i := range want {
				if !strings.HasPrefix(got[i], want[i]) {
					t.Errorf("%s: %s[%d] is\n%s\nwant it to start with\n%s", tt.name, what, i, got[i], want[i])
				}
			}
		}
	}
}

func TestHealthPortHint(t *testing.T) {
	p := Port{Host: 20402, Container: 3100}
	const prefix = "[Container]\nHealthCmd=wget -q -O /dev/null http://127.0.0.1:"
	const startup = "\nHealthStartupCmd=wget -q -O /dev/null http://127.0.0.1:"
	for _, tc := range []struct {
		ports []Port
		probe string
		warn  bool
	}{
		{[]Port{p}, prefix + "20402/live", true},
		{[]Port{p}, prefix + "3100/live" + startup + "20402/live", true},
		{[]Port{p}, prefix + "3100/live", false},
		{[]Port{p}, prefix + "3101/live", false},
		{[]Port{p, p}, prefix + "20402/live", false},
		{nil, prefix + "20402/live", false},
		{[]Port{{Host: 20402, Container: 20402}}, prefix + "20402/live", false},
	} {
		if got := healthPortHint(settings([]byte(tc.probe)), tc.ports); (got != "") != tc.warn {
			t.Errorf("%v: %q", tc, got)
		}
	}
}

func TestProxyPortHint(t *testing.T) {
	const upstream = "    reverse_proxy 127.0.0.1:20002\n"
	one := Port{Address: LocalAddress, Host: 20401, Container: 3100}
	open := Port{Address: OpenAddress, Host: 20401, Container: 3100}
	for _, tc := range []struct {
		name, body string
		ports      []Port
		want       bool
	}{
		{"ordinary", upstream, []Port{one}, true},
		{"public guard", "    import hive_internal\n" + upstream, []Port{one}, true},
		{"unknown snippet", "    import site\n" + upstream, []Port{one}, false},
		{"private", "    import private\n" + upstream, []Port{one}, true},
		{"matching", "    reverse_proxy 127.0.0.1:20401\n", []Port{one}, false},
		{"open", upstream, []Port{open}, false},
		{"none", upstream, nil, false},
		{"two ports", upstream, []Port{one, open}, false},
		{"complex site", "    header X-Private do-not-print\n" + upstream, []Port{one}, false},
		{"dynamic port", "    reverse_proxy 127.0.0.1:{env.PORT}\n", []Port{one}, false},
		{"many upstreams", "    reverse_proxy 127.0.0.1:20002 127.0.0.1:20003\n", []Port{one}, false},
		{"other backend", "    reverse_proxy remote.example.org:20002\n", []Port{one}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := App{Name: "notes", Zone: "shared", Ports: tc.ports, Proxy: []byte("notes.example.org {\n" + tc.body + "}\n")}
			hint := a.proxyPortHint(nil)
			if (hint != "") != tc.want || (tc.want && !strings.Contains(hint, "reverse_proxy 127.0.0.1:20401")) {
				t.Fatal(hint)
			}
		})
	}
}
