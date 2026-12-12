package zone

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestValidName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"shared", true},
		{"a", true},
		{"demo-graph", true},
		{"app2", true},
		{"a-", true},
		{strings.Repeat("a", 27), true},
		{strings.Repeat("a", 28), false},
		{"", false},
		{"2app", false},
		{"-app", false},
		{"App", false},
		{"my_app", false},
		{"my.app", false},
		{"my app", false},
		{"app/other", false},
		{"..", false},
		{"app\n", false},
		{"café", false},
	}
	for _, tt := range tests {
		if got := ValidName(tt.name); got != tt.want {
			t.Errorf("ValidName(%q) = %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestUser(t *testing.T) {
	if got := User("shared"); got != "hive-shared" {
		t.Errorf("User(shared) = %q", got)
	}
	// The longest zone name still makes a user name Linux accepts (32).
	if got := len(User(strings.Repeat("a", 27))); got != 32 {
		t.Errorf("the longest user name has %d characters, want 32", got)
	}
}

func TestIsUID(t *testing.T) {
	for id, want := range map[int]bool{1999: false, 2000: true, 2500: true, 2999: true, 3000: false, 0: false, 1000: false} {
		if got := IsUID(id); got != want {
			t.Errorf("IsUID(%d) = %v, want %v", id, got, want)
		}
	}
}

func TestSubIDs(t *testing.T) {
	tests := []struct{ uid, first, last int }{
		{2000, 131072000, 131137535},
		{2001, 131137536, 131203071},
		{2999, 196542464, 196607999},
	}
	for _, tt := range tests {
		first, last := SubIDs(tt.uid)
		if first != tt.first || last != tt.last {
			t.Errorf("SubIDs(%d) = %d-%d, want %d-%d", tt.uid, first, last, tt.first, tt.last)
		}
	}
}

func TestPorts(t *testing.T) {
	tests := []struct {
		uid, first, last int
		ok               bool
	}{
		{2000, 20000, 20099, true},
		{2001, 20100, 20199, true},
		{2126, 32600, 32699, true},
		{2127, 32700, 32799, false}, // past the last block
		{2999, 119900, 119999, false},
		{1999, 19900, 19999, false}, // not a zone user
	}
	for _, tt := range tests {
		first, last, ok := Ports(tt.uid)
		if first != tt.first || last != tt.last || ok != tt.ok {
			t.Errorf("Ports(%d) = %d-%d %v, want %d-%d %v", tt.uid, first, last, ok, tt.first, tt.last, tt.ok)
		}
	}
}

func TestLastUIDWithPorts(t *testing.T) {
	if got := LastUIDWithPorts(); got != 2126 {
		t.Errorf("LastUIDWithPorts() = %d, want 2126: 127 blocks", got)
	}
	if _, _, ok := Ports(LastUIDWithPorts()); !ok {
		t.Error("the last ID with ports has no ports")
	}
	if _, _, ok := Ports(LastUIDWithPorts() + 1); ok {
		t.Error("the ID after the last one with ports has ports")
	}
}

func TestFirewallIDs(t *testing.T) {
	if got, want := FirewallIDs(), "2000-2999, 131072000-196607999"; got != want {
		t.Errorf("FirewallIDs() = %q, want %q", got, want)
	}
}

func TestUIDOfPort(t *testing.T) {
	tests := []struct {
		port, uid int
		ok        bool
	}{
		{20000, 2000, true},
		{20099, 2000, true},
		{20100, 2001, true},
		{32699, 2126, true},
		{32700, 0, false},
		{19999, 0, false},
		{8080, 0, false},
		{0, 0, false},
	}
	for _, tt := range tests {
		uid, ok := UIDOfPort(tt.port)
		if uid != tt.uid || ok != tt.ok {
			t.Errorf("UIDOfPort(%d) = %d %v, want %d %v", tt.port, uid, ok, tt.uid, tt.ok)
		}
		if first, last, _ := Ports(uid); ok && (tt.port < first || tt.port > last) {
			t.Errorf("port %d is not in the block of the ID it gives, %d-%d", tt.port, first, last)
		}
	}
}

// want is a zone with the ports it publishes, written as "zones/<name>:<port>".
func want(name string, ports ...int) Want {
	w := Want{Name: name}
	for _, port := range ports {
		w.Ports = append(w.Ports, Published{Port: port, Where: "zones/" + name + ":" + fmt.Sprint(port)})
	}
	return w
}

func TestAssignIDs(t *testing.T) {
	root := Account{"root", 0}
	sam := Account{"sam", 1000}
	tests := []struct {
		name   string
		zones  []Want
		users  []Account
		groups []Account
		want   map[string]int
	}{
		{
			name:  "a zone's ports give its ID, whatever the order of the names",
			zones: []Want{want("alpha", 20100), want("beta", 20000, 20001)},
			users: []Account{root, sam},
			want:  map[string]int{"alpha": 2001, "beta": 2000},
		},
		{
			name:  "blocks need not follow each other",
			zones: []Want{want("alpha", 20500), want("beta", 32699)},
			users: []Account{root},
			want:  map[string]int{"alpha": 2005, "beta": 2126},
		},
		{
			name:  "the same config makes the same machine again: users that exist change nothing",
			zones: []Want{want("alpha", 20100), want("beta", 20000, 20001)},
			users: []Account{root, {"hive-alpha", 2001}, {"hive-beta", 2000}},
			want:  map[string]int{"alpha": 2001, "beta": 2000},
		},
		{
			name:  "a zone that publishes nothing keeps the ID its user has",
			zones: []Want{want("worker")},
			users: []Account{root, {"hive-worker", 2005}},
			want:  map[string]int{"worker": 2005},
		},
		{
			name:  "zones that publish nothing get free IDs in the order they are named",
			zones: []Want{want("alpha"), want("beta"), want("gamma")},
			users: []Account{root},
			want:  map[string]int{"alpha": 2000, "beta": 2001, "gamma": 2002},
		},
		{
			name:  "a zone that publishes nothing does not take the block of a zone that publishes",
			zones: []Want{want("alpha"), want("web", 20000), want("zeta", 20200)},
			users: []Account{root},
			want:  map[string]int{"alpha": 2001, "web": 2000, "zeta": 2002},
		},
		{
			name:  "nor the ID of a zone named after it",
			zones: []Want{want("alpha"), want("shared")},
			users: []Account{{"hive-shared", 2000}},
			want:  map[string]int{"alpha": 2001, "shared": 2000},
		},
		{
			name:  "an ID that another user has is skipped, zone user or not",
			zones: []Want{want("new")},
			users: []Account{{"hive-gone", 2000}, {"someone", 2001}},
			want:  map[string]int{"new": 2002},
		},
		{
			name:   "an ID that a group has is skipped: the zone's group gets the same number",
			zones:  []Want{want("new")},
			users:  []Account{root},
			groups: []Account{{"docker", 2000}, {"other", 2001}},
			want:   map[string]int{"new": 2002},
		},
		{
			name:  "no zones",
			users: []Account{root},
			want:  map[string]int{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, problems := AssignIDs(tt.zones, tt.users, tt.groups)
			if len(problems) > 0 {
				t.Fatalf("problems: %v", problems)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestAssignIDsRefuses(t *testing.T) {
	tests := []struct {
		name   string
		zones  []Want
		users  []Account
		groups []Account
		want   []string // a part of each problem, in order
	}{
		{
			name:  "a zone user outside the range",
			zones: []Want{want("shared"), want("web")},
			users: []Account{{"hive-shared", 1001}, {"hive-web", 3000}},
			want:  []string{"hive-shared exists with ID 1001, outside 2000-2999", "hive-web exists with ID 3000"},
		},
		{
			name:  "a zone's ports in two blocks",
			zones: []Want{want("web", 20000, 20100, 20001, 20250)},
			want: []string{
				"zones/web:20100: port 20100 is outside the block of the zone web, 20000-20099. A zone has one block of 100 ports",
				"zones/web:20250: port 20250 is outside the block of the zone web, 20000-20099",
			},
		},
		{
			name:  "a port that is in no block",
			zones: []Want{want("web", 8080, 20000), want("api", 32700)},
			want: []string{
				"zones/web:8080: port 8080 is not a port of the zones, which are 20000-32699",
				"zones/api:32700: port 32700 is not a port of the zones",
			},
		},
		{
			name:  "a user that exists with another ID than its zone's ports give",
			zones: []Want{want("web", 20100, 20101)},
			users: []Account{{"hive-web", 2000}},
			want: []string{
				"zones/web:20100: port 20100 is outside the block of the zone web, 20000-20099. Its user hive-web exists with ID 2000, and the ID gives the block.",
				"zones/web:20101: port 20101 is outside the block",
			},
		},
		{
			name:  "a user that exists and one port outside its block",
			zones: []Want{want("web", 20000, 20100)},
			users: []Account{{"hive-web", 2000}},
			want:  []string{"zones/web:20100: port 20100 is outside the block of the zone web, 20000-20099"},
		},
		{
			name:  "a user that exists with an ID that has no block of ports",
			zones: []Want{want("web", 20000)},
			users: []Account{{"hive-web", 2500}},
			want:  []string{"zones/web:20000: the zone web cannot publish: its user hive-web has ID 2500, which has no block of ports"},
		},
		{
			name:  "two zones in one block",
			zones: []Want{want("alpha", 20000), want("beta", 20001)},
			want:  []string{"zones/beta: its ports are in the block 20000-20099, which is the block of the zone alpha"},
		},
		{
			name:  "a new zone in the block of a zone that exists",
			zones: []Want{want("alpha", 20000), want("beta")},
			users: []Account{{"hive-beta", 2000}},
			want:  []string{"zones/alpha: its ports are in the block 20000-20099, which is the block of the zone beta"},
		},
		{
			name:  "the ID belongs to a zone whose folder is gone",
			zones: []Want{want("new", 20100)},
			users: []Account{{"hive-old", 2001}},
			want:  []string{"zones/new: its ports are in the block 20100-20199, which gives its user the ID 2001, and the user hive-old has that ID. Zone old has no folder here but may retain data. Keep it and use another block."},
		},
		{
			name:   "the ID belongs to another user or group",
			zones:  []Want{want("a", 20000), want("b", 20100)},
			users:  []Account{{"someone", 2000}},
			groups: []Account{{"docker", 2001}},
			want: []string{
				"zones/a: its ports are in the block 20000-20099, which gives its user the ID 2000, and the user someone has that ID. Use the ports of another block",
				"zones/b: its ports are in the block 20100-20199, which gives its user the ID 2001, and the group docker has that ID. Use the ports of another block",
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ids, problems := AssignIDs(tt.zones, tt.users, tt.groups)
			if ids != nil || len(problems) != len(tt.want) {
				t.Fatalf("got %v and %d problems, want no IDs and %d problems:\n%s", ids, len(problems), len(tt.want), strings.Join(problems, "\n"))
			}
			for i, want := range tt.want {
				if !strings.Contains(problems[i], want) {
					t.Errorf("problem %d is\n    %q\nwant it to say\n    %q", i, problems[i], want)
				}
			}
		})
	}

	t.Run("no ID left", func(t *testing.T) {
		var users []Account
		for id := UIDFirst; id <= UIDLast; id++ {
			users = append(users, Account{"other", id})
		}
		ids, problems := AssignIDs([]Want{want("new")}, users, nil)
		if ids != nil || len(problems) != 1 || !strings.Contains(problems[0], "No ID is free between 2000 and 2999") {
			t.Fatalf("got %v, %v", ids, problems)
		}
	})
}
