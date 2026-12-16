package rights

import (
	"reflect"
	"strings"
	"testing"
)

var users = []User{
	{"root", 0}, {"ada", 1000}, {"bob", 1001}, {"hive-alpha", 2000}, {"hive-beta", 2001},
	// In the zones' range, not made by hive.
	{"stray", 2500},
}

func TestWho(t *testing.T) {
	tests := []struct {
		name  string
		uid   int
		owner string
		want  Caller
		says  string
	}{
		{"root", 0, "ada", Caller{Kind: Root, UID: 0, Name: "root"}, "root"},
		{"the owner", 1000, "ada", Caller{Kind: Owner, UID: 1000, Name: "ada"}, "the owner, ada (ID 1000)"},
		{"another user", 1001, "ada", Caller{Kind: Other, UID: 1001, Name: "bob"}, "the user bob (ID 1001)"},
		{"an ID with no name", 4242, "ada", Caller{Kind: Other, UID: 4242}, "the user with ID 4242"},
		{"no owner is known", 1000, "", Caller{Kind: Other, UID: 1000, Name: "ada"}, "the user ada (ID 1000)"},
		{"a zone's user", 2000, "ada", Caller{Kind: Zone, UID: 2000, Name: "hive-alpha", Zone: "alpha"}, "the zone alpha (ID 2000)"},
		{"the first sub-ID of a zone", 2000 * 65536, "ada", Caller{Kind: Zone, UID: 131072000, Zone: "alpha", SubID: true}, "the zone alpha (ID 131072000, a user inside one of its containers)"},
		{"the last sub-ID of a zone", 2001*65536 + 65535, "ada", Caller{Kind: Zone, UID: 131203071, Zone: "beta", SubID: true}, "the zone beta (ID 131203071, a user inside one of its containers)"},
		{"the zones' range, no zone", 2002, "ada", Caller{Kind: Zone, UID: 2002}, "an ID of the zones' range that no zone has (ID 2002)"},
		{"the sub-IDs' range, no zone", 2999*65536 + 5, "ada", Caller{Kind: Zone, UID: 196542469, SubID: true}, "an ID of the zones' range that no zone has (ID 196542469, a user inside one of its containers)"},
		{"the zones' range, not hive's user", 2500, "ada", Caller{Kind: Zone, UID: 2500, Name: "stray"}, "an ID of the zones' range that no zone has (ID 2500)"},
		{"just below the zones", 1999, "ada", Caller{Kind: Other, UID: 1999}, "the user with ID 1999"},
		{"just above the zones", 3000, "ada", Caller{Kind: Other, UID: 3000}, "the user with ID 3000"},
		{"just below the sub-IDs", 2000*65536 - 1, "ada", Caller{Kind: Other, UID: 131071999}, "the user with ID 131071999"},
		{"just above the sub-IDs", 3000 * 65536, "ada", Caller{Kind: Other, UID: 196608000}, "the user with ID 196608000"},
		// The number decides, never the name: an owner setting that names a
		// zone's user gives that zone nothing.
		{"the owner setting names a zone user", 2000, "hive-alpha", Caller{Kind: Zone, UID: 2000, Name: "hive-alpha", Zone: "alpha"}, "the zone alpha (ID 2000)"},
		{"the owner setting names root", 0, "root", Caller{Kind: Root, UID: 0, Name: "root"}, "root"},
	}
	for _, tt := range tests {
		got := Who(tt.uid, tt.owner, users)
		if got != tt.want {
			t.Errorf("%s: Who(%d) = %+v, want %+v", tt.name, tt.uid, got, tt.want)
		}
		if got.String() != tt.says {
			t.Errorf("%s: it is called %q, want %q", tt.name, got.String(), tt.says)
		}
	}
}

func TestMay(t *testing.T) {
	everything := map[Action]bool{}
	for _, a := range Actions {
		everything[a] = true
	}
	nothing := map[Action]bool{}
	update := map[Action]bool{Update: true}
	// Root may ask everything but what is the owner's alone.
	root := map[Action]bool{}
	for _, a := range Actions {
		root[a] = a != Backup
	}
	// What the installed config gives: one zone may ask for an update.
	table := Table{"hooks": {Update}, "quiet": {}}
	tests := []struct {
		name   string
		caller Caller
		may    map[Action]bool
		why    string // part of every refusal
	}{
		{"root", Caller{Kind: Root}, root, "hive refuses root: only the owner of this machine's hive may ask for \"backup\"."},
		{"the owner", Caller{Kind: Owner, UID: 1000, Name: "ada"}, everything, ""},
		{"another user", Caller{Kind: Other, UID: 1001, Name: "bob"}, nothing, "hive refuses the user bob (ID 1001): only root and the owner"},
		{"a zone", Caller{Kind: Zone, UID: 2000, Zone: "alpha"}, nothing, `hive refuses the zone alpha (ID 2000): the zone alpha may not ask for`},
		{"a user inside a container", Caller{Kind: Zone, UID: 131072001, Zone: "alpha", SubID: true}, nothing, "hive refuses the zone alpha (ID 131072001, a user inside one of its containers)"},
		{"the zones' range, no zone", Caller{Kind: Zone, UID: 2002}, nothing, "hive refuses an ID of the zones' range that no zone has (ID 2002)"},
		// The zone with the right: the one action, as its user and as a
		// user inside one of its containers, and nothing else.
		{"the zone with the right", Caller{Kind: Zone, UID: 2005, Zone: "hooks"}, update, "hive refuses the zone hooks (ID 2005): the zone hooks may not ask for"},
		{"a user inside a container of that zone", Caller{Kind: Zone, UID: 131400679, Zone: "hooks", SubID: true}, update, "hive refuses the zone hooks (ID 131400679, a user inside one of its containers): the zone hooks may not ask for"},
		{"a zone that is listed with nothing", Caller{Kind: Zone, UID: 2006, Zone: "quiet"}, nothing, "No right on hive is given to it."},
		// A user who is not a zone gets nothing from a table, whatever its name.
		{"a user named like the zone", Caller{Kind: Other, UID: 1002, Name: "hooks"}, nothing, "only root and the owner"},
	}
	for _, tt := range tests {
		for _, a := range Actions {
			ok, why := May(tt.caller, a, table)
			if ok != tt.may[a] {
				t.Errorf("%s, %s: allowed %v, want %v", tt.name, a, ok, tt.may[a])
			}
			if ok != (why == "") {
				t.Errorf("%s, %s: allowed %v with the reason %q", tt.name, a, ok, why)
			}
			if !ok && !strings.Contains(why, tt.why) {
				t.Errorf("%s, %s: refused with %q, want it to say %q", tt.name, a, why, tt.why)
			}
		}
	}
}

// A backup is the owner's alone: root, a zone, and a table that would give
// it to a zone are all refused, and no config can give it.
func TestABackupIsTheOwners(t *testing.T) {
	if !reflect.DeepEqual(OwnerOnly, []Action{Backup}) {
		t.Errorf("unexpected owner-only actions %v", OwnerOnly)
	}
	table := Table{"hooks": {Backup, Update}}
	for _, c := range []Caller{
		{Kind: Root, UID: 0, Name: "root"},
		{Kind: Zone, UID: 2005, Zone: "hooks"},
		{Kind: Zone, UID: 131400679, Zone: "hooks", SubID: true},
		{Kind: Other, UID: 1001, Name: "bob"},
		{Kind: Other, UID: -1},
	} {
		if ok, why := May(c, Backup, table); ok || why == "" {
			t.Errorf("%s may ask for a backup", c)
		}
	}
	if ok, _ := May(Caller{Kind: Owner, UID: 1000, Name: "ada"}, Backup, nil); !ok {
		t.Error("the owner may not ask for a backup")
	}
	if _, problems := ParseTable([]byte("hooks = backup\n")); len(problems) != 1 {
		t.Errorf("a table gives a backup: %q", problems)
	}
}

// What a zone is told when it is refused: what it asked for, and what it
// may ask for instead, if anything.
func TestARefusalSaysWhatAZoneMayAsk(t *testing.T) {
	table := Table{"hooks": {Update}}
	for _, tt := range []struct {
		caller Caller
		want   string
	}{
		{Caller{Kind: Zone, UID: 2005, Zone: "hooks"}, `hive refuses the zone hooks (ID 2005): the zone hooks may not ask for "status". It may ask for: update.`},
		{Caller{Kind: Zone, UID: 2000, Zone: "alpha"}, `hive refuses the zone alpha (ID 2000): the zone alpha may not ask for "status". No right on hive is given to it.`},
		{Caller{Kind: Zone, UID: 2002}, `hive refuses an ID of the zones' range that no zone has (ID 2002): it may not ask for "status". No right on hive is given to it.`},
	} {
		if _, why := May(tt.caller, Status, table); why != tt.want {
			t.Errorf("got  %q\nwant %q", why, tt.want)
		}
	}
}

// Without a table, and with an empty one, no zone may ask anything: a
// machine where no apply has installed one, or a file that cannot be read.
func TestNoTableNoRights(t *testing.T) {
	for _, table := range []Table{nil, {}} {
		for _, a := range Actions {
			if ok, _ := May(Caller{Kind: Zone, UID: 2005, Zone: "hooks"}, a, table); ok {
				t.Errorf("the zone hooks may %s with the table %v", a, table)
			}
		}
	}
}

// A table gives a zone only what a config can give. Should a table list
// more, by a hand that edited the file or by a mistake of hive's, it is not
// given: everything but Grantable is for root and the owner.
func TestATableGivesOnlyWhatCanBeGranted(t *testing.T) {
	table := Table{"hooks": append([]Action{}, Actions...)}
	hooks := Caller{Kind: Zone, UID: 2005, Zone: "hooks"}
	for _, a := range Actions {
		if ok, _ := May(hooks, a, table); ok != (a == Update) {
			t.Errorf("%s: allowed %v", a, ok)
		}
	}
	// An ID that no zone has never matches a line of the table, the line
	// of the empty name included.
	table[""] = []Action{Update}
	if ok, _ := May(Caller{Kind: Zone, UID: 2002}, Update, table); ok {
		t.Error("an ID with no zone may update")
	}
	if !reflect.DeepEqual(Grantable, []Action{Update}) {
		t.Errorf("unexpected grantable actions %v", Grantable)
	}
}

func TestTheTable(t *testing.T) {
	text := FormatTable([]Grant{
		{Zone: "hooks", May: []Action{Update}, Apps: []string{"receiver"}},
		{Zone: "tools", May: []Action{Update}, Apps: []string{"deploy", "watch"}},
	})
	const lines = "\n# for receiver\nhooks = update\n\n# for deploy, watch\ntools = update\n"
	if !strings.HasSuffix(string(text), lines) || !strings.HasPrefix(string(text), "# What each zone may ask of hive's service. Written by \"hive apply\"") {
		t.Errorf("the table:\n%s", text)
	}
	// What is written is what is read.
	table, problems := ParseTable(text)
	if want := (Table{"hooks": {Update}, "tools": {Update}}); len(problems) > 0 || !reflect.DeepEqual(table, want) {
		t.Errorf("read back: %v, problems %q", table, problems)
	}
	// No grant: a table with its comment, which gives nothing.
	table, problems = ParseTable(FormatTable(nil))
	if len(problems) > 0 || len(table) != 0 {
		t.Errorf("the table of no grant, read back: %v, problems %q", table, problems)
	}
}

func TestATableThatCannotBeRead(t *testing.T) {
	for _, tt := range []struct {
		name, content string
		want          []string
	}{
		{"an action that cannot be given", "hooks = update shell\n", []string{`line 1: "shell" is not an action that a zone can be given.`}},
		{"a line that is no line of the table", "hooks may update\n", []string{`line 1: a line is "zone = actions".`}},
		{"ambiguous scope", "hooks = update-guarded update\n", []string{`line 1: "update-guarded" is not an action that a zone can be given.`}},
		{"a name that no zone has", "Hooks = update\n", []string{`line 1: a line is "zone = actions".`}},
		{"a zone twice", "hooks = update\n# again\nhooks = update\n", []string{"line 3: the zone hooks is there twice."}},
	} {
		table, problems := ParseTable([]byte(tt.content))
		// With a problem there is no table at all: a line that could be
		// read gives nothing either.
		if table != nil || !reflect.DeepEqual(problems, tt.want) {
			t.Errorf("%s: table %v, problems %q, want %q", tt.name, table, problems, tt.want)
		}
	}
}
