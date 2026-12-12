package state

import "testing"

func TestZoneIdentity(t *testing.T) {
	a := User{Name: "hive-notes", UID: 2001, GID: 2001, Home: "/var/lib/hive/zones/notes", Shell: "/usr/sbin/nologin"}
	if name, ok := a.ZoneName(); !ok || name != "notes" {
		t.Fatal("valid zone rejected")
	}
	for kind, mutate := range map[string]func(*User){
		"prefix":        func(u *User) { u.Name = "notes" },
		"invalid name":  func(u *User) { u.Name = "hive-Bad"; u.Home = "/var/lib/hive/zones/Bad" },
		"uid":           func(u *User) { u.UID = 1000; u.GID = 1000 },
		"primary group": func(u *User) { u.GID = 2000 },
		"home":          func(u *User) { u.Home = "/var/lib/hive/zones/other" },
		"unclean home":  func(u *User) { u.Home = "/var/lib/hive/zones/temp/../notes" },
		"shell":         func(u *User) { u.Shell = "/bin/bash" },
	} {
		b := a
		mutate(&b)
		if _, ok := b.ZoneName(); ok || b.CheckPrune([]User{b}) == nil || a.CheckPrune([]User{b}) == nil {
			t.Errorf("%s accepted", kind)
		}
	}
	if a.CheckPrune(nil) == nil {
		t.Error("account vanished")
	}
	for _, other := range []User{a, {Name: a.Name}, {Name: "alias", UID: a.UID}, {Name: "subuid", UID: 2001*65536 + 1}, {Home: a.Home + "/"}, {Home: a.Home + "/child"}} {
		if a.CheckPrune([]User{a, other}) == nil {
			t.Errorf("accepted alias %+v", other)
		}
	}
	if err := a.CheckPrune([]User{a, {Name: "hive-notes2", UID: 2002, Home: a.Home + "2"}}); err != nil {
		t.Fatal(err)
	}
}
