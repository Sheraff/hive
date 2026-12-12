package recovery

import (
	"errors"
	"io"
	"strings"
	"testing"
)

var (
	key    = Key{Zone: "apps", App: "notes", UID: 2001, Source: "registry.example/notes:latest"}
	first  = strings.Repeat("1", 64)
	second = strings.Repeat("2", 64)
	third  = strings.Repeat("3", 64)
)

type fixture struct {
	identity                         Key
	saved                            Record
	live, remote, broken, malformed  string
	lease, refuseCommit, failRestore bool
	starts, pulls                    int
	commands                         []string
	t                                *testing.T
}

func makeFixture(t *testing.T) *fixture {
	return &fixture{identity: key, live: first, remote: second, t: t}
}
func active(t *testing.T) *fixture {
	f := makeFixture(t)
	f.saved = Record{Key: key, Version: 1, Current: first, CurrentDigest: "sha256:" + first}
	return f
}
func (f *fixture) Read(k Key) (Record, error) {
	if k.Source == "" {
		k.Source = f.saved.Source
	}
	if k != f.identity {
		f.t.Fatalf("wrong key: %v", k)
	}
	return f.saved, nil
}
func (f *fixture) Save(r Record) error {
	if err := r.Check(f.identity); err != nil {
		f.t.Fatal(err)
	}
	if f.refuseCommit && r.Pending == "" && f.saved.Pending != "" {
		return errors.New("disk full")
	}
	f.saved = r
	return nil
}
func (f *fixture) Retire(Record) error { f.saved = Record{}; return nil }

func (f *fixture) Begin(r Record) (io.Closer, error) {
	if r.Pending == "" || f.lease {
		f.t.Fatal("invalid trial")
	}
	f.lease = true
	return f, f.Save(r)
}
func (f *fixture) Close() error { f.lease = false; return nil }
func (f *fixture) run(args ...string) (string, error) {
	command := strings.Join(args, " ")
	f.commands = append(f.commands, command)
	switch command {
	case "sh -ec " + syncStoreCommand:
		return "", nil
	case "podman image inspect --format {{.Id}} {{.Digest}} " + key.Tag("boot"):
		return f.live + " sha256:" + f.live, nil
	case "podman image inspect --format {{.Id}} {{.Digest}} " + key.Source:
		if f.malformed != "" {
			return f.malformed, nil
		}
		return f.remote + " sha256:" + f.remote, nil
	case "podman container inspect --format {{.State.Running}} {{.Image}} {{.ImageName}} notes":
		return "true " + f.live + " " + key.Tag("boot"), nil
	case "podman pull --quiet " + key.Source:
		f.pulls++
		return "", nil
	case "systemctl --user show notes.service -p Result,NRestarts,ActiveState,SubState":
		return "Result=exit-code\nNRestarts=0\nActiveState=failed\nSubState=failed\n", nil
	case "systemctl --user reset-failed notes.service":
		if f.live != "" || f.lease {
			f.t.Fatal("cleared start counters before stop or after granting the fallback")
		}
	case "systemctl --user stop notes.service":
		f.live = ""
	case "systemctl --user restart notes.service", "systemctl --user start notes.service":
		f.starts++
		target := f.saved.Current
		if f.lease {
			target = f.saved.Pending
		}
		if target == "" || !f.lease {
			f.t.Fatal("no durable target before restart")
		}
		if target == f.broken || (args[2] == "start" && f.failRestore) {
			return "", errors.New("start failed")
		}
		f.live = target
	case "systemctl --user is-active --quiet notes.service", "podman healthcheck run notes":
		if f.live == "" {
			return "", errors.New("stopped")
		}
	default:
		if len(args) == 6 && args[1] == "image" {
			if id.MatchString(args[5]) {
				return args[5] + " sha256:" + args[5], nil
			}
			return "", errors.New("missing ref")
		}
		if len(args) != 4 || args[0] != "podman" || args[1] != "tag" || !id.MatchString(args[2]) || (args[3] != key.Tag("verified") && args[3] != key.Tag("previous")) {
			f.t.Fatalf("unexpected zone command: %s", command)
		}
	}
	return "", nil
}
func (f *fixture) act(action, want string) Result {
	f.t.Helper()
	got := (Controller{Key: key, Store: f, Policy: Automatic, Run: f.run}).Operate(action)
	if f.lease || got.Outcome != want {
		f.t.Fatalf("%s: %+v, want %s, lease %v", action, got, want, f.lease)
	}
	return got
}

func TestMalformedCandidate(t *testing.T) {
	for _, text := range []string{"-a sha256:" + second, second + " sha256:", first + "\n" + second + " sha256:" + second, second + " sha256:" + second + " --privileged"} {
		f := active(t)
		f.malformed = text
		got := f.act("update", Failed)
		if f.live != first || f.saved.Pending != "" || f.starts != 0 || strings.Contains(got.Error, text) {
			t.Fatal(got)
		}
	}
}

func TestPulledImageUnreadable(t *testing.T) {
	f := active(t)
	f.act("hold", Held)
	f.act("resume", Resumed)
	saved := f.saved
	c := Controller{Key: key, Store: f, Policy: Automatic, Run: func(args ...string) (string, error) {
		if args[1] == "image" && args[len(args)-1] == key.Source {
			return "untrusted output", errors.New("private zone error")
		}
		return f.run(args...)
	}}
	got := c.Operate("update")
	if got.OK || got.Outcome != Failed || !f.saved.Equal(saved) || !got.Record.Equal(saved) || f.starts != 0 || f.pulls != 1 || strings.Contains(got.Error, "untrusted") || strings.Contains(got.Error, "private zone error") {
		t.Fatal(got)
	}
	for _, text := range []string{"successful pull", "zone apps", "No trial started", "hive diagnose --app notes", "hive help releases"} {
		if !strings.Contains(got.Error, text) {
			t.Fatal(got.Error)
		}
	}
	f.act("hold", Held)
	f.act("automatic", Held)
	if f.starts != 0 || f.pulls != 1 {
		t.Fatal("holding the app failed to pause subsequent attempts")
	}
}

func TestInvalidCommand(t *testing.T) {
	f := makeFixture(t)
	f.act("unknown", Failed)
	if f.saved.Version != 0 || len(f.commands) > 0 {
		t.Fatal("attempted an unknown action")
	}
	invalid := key
	invalid.App = "../notes"
	if r := (Controller{Key: invalid}).Operate("update"); r.OK || r.Outcome != Failed {
		t.Fatal(r)
	}
}

func TestHoldWithoutPull(t *testing.T) {
	f := active(t)
	r := f.act("hold", Held)
	if !r.OK || !r.Held || r.Current != first || r.PinImage != "registry.example/notes@sha256:"+first || f.pulls != 0 || f.starts != 0 {
		t.Fatal(r)
	}
	if r := f.act("automatic", Held); r.OK {
		t.Fatal("reported success to updater")
	}
}

func TestAdoptLiveImage(t *testing.T) {
	pin := "registry.example/notes@sha256:" + first
	for _, tc := range []struct {
		name, ref             string
		native, held, refused bool
	}{
		{"tag", key.Source, true, false, false},
		{"pin", pin, true, true, false},
		{"unrecorded", key.Tag("boot"), false, false, true},
		{"wrong-tag", "registry.example/notes:old", true, false, true},
		{"wrong-pin", "registry.example/other@sha256:" + first, true, false, true},
		{"changed-manifest", "registry.example/notes@sha256:" + second, true, false, true},
		{"custom", "--command", true, false, true},
		{"stale-native-app", key.Source, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := makeFixture(t)
			c := Controller{Key: key, Store: f, Policy: Automatic, Run: func(args ...string) (string, error) {
				switch strings.Join(args, " ") {
				case "podman container inspect --format {{.Image}} {{.ImageName}} notes":
					return f.live + " " + tc.ref, nil
				case "podman image inspect --format {{.Id}} {{.Digest}} " + f.live:
					return f.live + " sha256:" + f.live, nil
				case "podman container inspect --format {{.State.Running}} {{.Image}} {{.ImageName}} notes":
					return "true " + f.live + " " + tc.ref, nil
				default:
					return f.run(args...)
				}
			}}
			err := c.Adopt(tc.native)
			if (err != nil) != tc.refused || f.pulls != 0 || f.starts != 0 {
				t.Fatal(err, f.saved)
			}
			if tc.refused {
				if f.saved.Version != 0 {
					t.Fatal("refusal wrote a baseline")
				}
				return
			}
			if f.saved.Held != tc.held || f.saved.Current != first || f.saved.Pin() != pin {
				t.Fatal(f.saved)
			}
			f.saved.Previous, f.saved.PreviousDigest = third, "sha256:"+third
			f.saved.exclude(imageOf(second))
			before := f.saved
			if err := c.Adopt(tc.native); err != nil || !f.saved.Equal(before) {
				t.Fatal(err, f.saved)
			}
			if tc.held {
				f.saved.Held = false
				if err := c.Adopt(true); err != nil || !f.saved.Equal(before) {
					t.Fatal("a previously unheld record did not preserve the new pin", err, f.saved)
				}
			}
			if tc.native {
				f.live = second
				if err := c.Adopt(true); err == nil || !f.saved.Equal(before) {
					t.Fatal("accepted drift after interrupted replacement")
				}
			}
		})
	}
}

func TestAdoptionRejectsBadObservation(t *testing.T) {
	for _, raw := range []string{"", "--bad " + key.Source, first + " " + key.Source + "\n" + second + " " + key.Source} {
		f := makeFixture(t)
		c := Controller{Key: key, Store: f, Policy: Automatic, Run: func(args ...string) (string, error) {
			switch strings.Join(args, " ") {
			case "podman container inspect --format {{.Image}} {{.ImageName}} notes":
				return raw, nil
			case "podman image inspect --format {{.Id}} {{.Digest}} " + first:
				return first + " sha256:" + first, nil
			default:
				t.Fatalf("unsafe args %q", args)
			}
			return "", nil
		}}
		if err := c.Adopt(true); err == nil || f.saved.Version != 0 {
			t.Fatal(raw)
		}
	}
}

func TestRefreshChecksLocalStateOnly(t *testing.T) {
	for _, tc := range []struct {
		running, lookup string
		ok              bool
	}{
		{"true " + first + " " + key.Source, first, true},
		{"true " + second + " " + key.Source, first, false},
		{"true " + first + " registry.example/notes@sha256:" + first, first, false},
		{"false " + first + " " + key.Source, first, false},
		{"true " + first + " " + key.Source, "truncated", false},
	} {
		c := Controller{Key: key, Run: func(args ...string) (string, error) {
			switch strings.Join(args, " ") {
			case "systemctl --user is-active --quiet notes.service":
				return "", nil
			case "podman image inspect --format {{.Id}} {{.Digest}} " + key.Source:
				return tc.lookup + " sha256:" + first, nil
			case "podman container inspect --format {{.State.Running}} {{.Image}} {{.ImageName}} notes":
				return tc.running, nil
			default:
				t.Fatalf("unexpected command during preflight %q", args)
				return "", nil
			}
		}}
		if got := c.RefreshRunning(); got != tc.ok {
			t.Errorf("%+v: %t", tc, got)
		}
	}
}

func TestPrepareVerifiedPin(t *testing.T) {
	r := Record{Key: key, Version: 1, Current: first, CurrentDigest: "sha256:" + first, Held: true}
	verified := first + " " + r.CurrentDigest
	for _, test := range []struct {
		name, local, fetched string
		wantPull, wantOK     bool
	}{
		{"cached offline", verified, "", false, true},
		{"fetch exact digest", "", verified, true, true},
		{"missing offline", "", "", true, false},
		{"wrong image", second + " " + r.CurrentDigest, "", false, false},
		{"wrong manifest", "", first + " sha256:" + second, true, false},
		{"untrusted output", "", "unexpected output", true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := makeFixture(t)
			f.saved = r
			pulled := false
			c := Controller{Key: key, Store: f, PinImage: r.Pin(), Run: func(args ...string) (string, error) {
				switch strings.Join(args, " ") {
				case "sh -ec " + syncStoreCommand:
					return "", nil
				case "podman image inspect --format {{.Id}} {{.Digest}} " + first:
					return verified, nil
				case "podman image inspect --format {{.Id}} {{.Digest}} " + r.Pin():
					if pulled {
						return test.fetched, nil
					}
					if test.local == "" {
						return "", errors.New("missing")
					}
					return test.local, nil
				case "podman pull --quiet " + r.Pin():
					if pulled {
						t.Fatal("repeated pull")
					}
					pulled = true
					if test.fetched == "" {
						return "", errors.New("offline")
					}
					return "", nil
				}
				t.Fatalf("unexpected command: %v", args)
				return "", nil
			}}
			if err := c.PreparePin(); (err == nil) != test.wantOK || pulled != test.wantPull || !f.saved.Equal(r) {
				t.Fatalf("got %v, pulled %t, record %+v", err, pulled, f.saved)
			}
		})
	}
	f := makeFixture(t)
	c := Controller{Key: key, Store: f, PinImage: r.Pin(), Run: f.run}
	if err := c.PreparePin(); err != nil {
		t.Fatal("ordinary pin:", err)
	}
	f.saved = r
	f.saved.Pending = second
	if c.PreparePin() == nil {
		t.Fatal("pending release accepted")
	}
	f.saved = r
	c.PinImage += "x"
	if c.PreparePin() == nil {
		t.Fatal("wrong pin accepted")
	}
	if len(f.commands) != 0 {
		t.Fatal(f.commands)
	}
}

func TestRetryFetchesLostPrevious(t *testing.T) {
	f := active(t)
	f.act("update", Promoted)
	f.act("rollback", Reverted)
	f.remote = third
	ref := "registry.example/notes@sha256:" + second
	pulled, retained := false, false
	c := Controller{Key: key, Store: f, Policy: Automatic, Run: func(args ...string) (string, error) {
		switch strings.Join(args, " ") {
		case "podman image inspect --format {{.Id}} {{.Digest}} " + second,
			"podman image inspect --format {{.Id}} {{.Digest}} " + ref:
			if !pulled {
				return "", errors.New("missing locally")
			}
			return second + " sha256:" + second, nil
		case "podman pull --quiet " + ref:
			pulled = true
			return "", nil
		case "podman tag " + second + " " + key.Tag("previous"):
			if !pulled {
				return "", errors.New("missing locally")
			}
			retained = true
		case "systemctl --user restart notes.service":
			if !retained {
				t.Fatal("started before retaining the recovered image")
			}
		}
		return f.run(args...)
	}}
	if r := c.Operate("retry"); !r.OK || !r.Held || r.Current != second || r.Previous != first || len(r.Rejected) != 0 || f.pulls != 1 {
		t.Fatal(r)
	}
}

func TestAdoptedIndexPin(t *testing.T) {
	index := "sha256:" + third
	ref := "registry.example/notes@" + index
	for _, tt := range []struct {
		name, exact string
		ok          bool
	}{
		{"platform manifest", second + " sha256:" + second, true},
		{"index manifest", second + " " + index, true},
		{"missing exact reference", "", false},
		{"different platform", second + " sha256:" + first, false},
		{"different image", first + " " + index, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := active(t)
			f.saved.exclude(Image{second, index})
			pulls, exact := 0, 0
			run := func(args ...string) (string, error) {
				switch strings.Join(args, " ") {
				case "podman image inspect --format {{.Id}} {{.Digest}} " + ref:
					exact++
					if tt.exact == "" {
						return "", errors.New("missing")
					}
					return tt.exact, nil
				case "podman pull --quiet " + ref:
					pulls++
					return "", errors.New("offline")
				}
				return f.run(args...)
			}
			c := Controller{Key: key, Store: f, Policy: Automatic, TargetDigest: index, Run: run}
			r := c.Operate("retry")
			if r.OK != tt.ok || exact == 0 || f.pulls != 0 || (!tt.ok && (f.starts != 0 || !r.Rejects(Image{second, index}))) ||
				(tt.ok && (r.CurrentDigest != index || r.Current != second || pulls != 0)) {
				t.Fatal(r, pulls, exact)
			}
			exact = 0
			f.saved = Record{Key: key, Version: 1, Current: second, CurrentDigest: index, Held: true}
			pin := Controller{Key: key, Store: f, PinImage: ref, Run: run}
			pin.Source = ""
			if err := pin.PreparePin(); (err == nil) != tt.ok || exact == 0 || (tt.ok && pulls != 0) {
				t.Fatal(err, pulls, exact)
			}
			if tt.ok {
				pin.Run = func(args ...string) (string, error) {
					if strings.Join(args, " ") == "podman container inspect --format {{.State.Running}} {{.Image}} {{.ImageName}} notes" {
						return "true " + second + " " + ref, nil
					}
					return run(args...)
				}
				if got := pin.Operate("retire"); !got.OK || got.Outcome != Retired || f.saved.Version != 0 {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestImageSyncFailure(t *testing.T) {
	f := makeFixture(t)
	attempts := 0
	c := Controller{Key: key, Store: f, Policy: Automatic, Run: func(args ...string) (string, error) {
		if strings.Join(args, " ") == "sh -ec "+syncStoreCommand {
			attempts++
			return "unverified output", errors.New("host detail")
		}
		return f.run(args...)
	}}
	if r := c.Operate("install"); r.Outcome != Failed || f.saved.Version != 0 || f.starts != 0 || attempts != 1 {
		t.Fatal("baseline saved after store failure", r)
	}
	f.saved = Record{Key: key, Version: 1, Current: first, CurrentDigest: "sha256:" + first}
	before := f.saved
	if r := c.Operate("update"); r.Outcome != Failed || !f.saved.Equal(before) || f.starts != 0 || attempts != 2 || !strings.Contains(r.Error, "sync") || strings.Contains(r.Error, "host detail") {
		t.Fatal("trial started after store failure", r)
	}
	f.remote = first
	if r := c.Operate("update"); r.Outcome != Current || attempts != 2 {
		t.Fatal("unchanged build should not flush the filesystem", r)
	}
	f.remote = second
	f.saved.exclude(imageOf(second))
	if r := c.Operate("update"); r.Outcome != Rejected || attempts != 2 {
		t.Fatal("a rejected build should not flush the filesystem", r)
	}
}

func TestRollbackByDigest(t *testing.T) {
	f := active(t)
	f.act("update", Promoted)
	c := Controller{Key: key, Store: f, Policy: Automatic, Run: f.run}
	before := f.saved
	n := len(f.commands)
	for _, v := range []string{"bad", "sha256:" + third, "sha256:" + second} {
		c.TargetDigest = v
		if got := c.Operate("rollback"); got.OK || !f.saved.Equal(before) || len(f.commands) != n {
			t.Fatal(v, got)
		}
	}
	c.TargetDigest = "sha256:" + first
	if got := c.Operate("update"); got.OK || len(f.commands) != n {
		t.Fatal(got)
	}
	if got := c.Operate("rollback"); !got.OK || got.Outcome != Reverted || !got.Held || got.CurrentDigest != c.TargetDigest {
		t.Fatal(got)
	}
	starts := f.starts
	after := f.saved
	if got := c.Operate("rollback"); !got.OK || got.Outcome != Current || f.starts != starts || !f.saved.Equal(after) {
		t.Fatal(got)
	}
	f.live = third
	if got := c.Operate("rollback"); got.OK || f.starts != starts || !f.saved.Equal(after) {
		t.Fatal(got)
	}
	f.live = first
	f.act("resume", Resumed)
	if got := c.Operate("rollback"); got.OK || f.starts != starts || f.saved.Held {
		t.Fatal(got)
	}
}
