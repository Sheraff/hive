package recovery

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func imageOf(id string) Image { return Image{id, "sha256:" + id} }

func TestRollbackAndResume(t *testing.T) {
	f := active(t)
	f.act("update", Promoted)
	r := f.act("rollback", Reverted)
	if !r.Held || r.Current != first || r.Previous != second || !r.Rejects(imageOf(second)) {
		t.Fatal(r)
	}
	f.act("rollback", Failed)
	f.act("automatic", Held)
	f.act("resume", Resumed)
	f.act("automatic", Rejected)
	f.act("update", Rejected)
	if f.live != first || f.starts != 2 || f.saved.Held {
		t.Fatal(f)
	}
	f.remote = third
	r = f.act("automatic", Promoted)
	if f.live != third || r.Previous != first || !r.Rejects(imageOf(second)) {
		t.Fatal(r)
	}
	f.remote = second
	f.act("automatic", Rejected)
}

func TestExactOfflineRetryWhileHeld(t *testing.T) {
	f := active(t)
	f.act("automatic", Promoted)
	f.act("rollback", Reverted)
	f.remote = third
	r := f.act("retry", Promoted)
	if !r.OK || !r.Held || len(r.Rejected) != 0 || f.live != second || f.pulls != 1 {
		t.Fatal(r)
	}
	f.act("automatic", Held)
	f.act("retry", Failed)
	f.act("resume", Resumed)
	f.act("automatic", Promoted)
}

func TestMultipleRefusals(t *testing.T) {
	f := active(t)
	for _, candidate := range []string{second, third} {
		f.remote, f.broken = candidate, candidate
		r := f.act("automatic", Restored)
		if r.OK || r.Held || f.live != first || !r.Rejects(imageOf(candidate)) || r.AttemptedDigest != imageOf(candidate).Digest {
			t.Fatal(r)
		}
	}
	f.broken = ""
	f.remote = second
	f.act("automatic", Rejected)
	f.remote = third
	f.act("automatic", Rejected)
	if f.starts != 4 {
		t.Fatal("retried a rejected build")
	}
	c := Controller{Key: key, Policy: Automatic, Store: f, Run: f.run, TargetDigest: imageOf(second).Digest}
	got := c.Operate("retry")
	if !got.OK || got.Current != second || got.Rejects(imageOf(second)) || !got.Rejects(imageOf(third)) {
		t.Fatal(got)
	}
	f.act("automatic", Rejected)
	got = f.act("rollback", Reverted)
	if !got.Rejects(imageOf(second)) || !got.Rejects(imageOf(third)) {
		t.Fatal(got)
	}
	f.act("retry", Promoted)
	if !f.saved.Rejects(imageOf(third)) {
		t.Fatal(f.saved)
	}
}

func TestExplicitUpdate(t *testing.T) {
	for _, held := range []bool{false, true} {
		f := active(t)
		f.saved.Held = held
		if r := f.act("update", Promoted); r.Held != held {
			t.Fatal(r)
		}
		f.broken, f.remote = third, third
		r := f.act("update", Failed)
		if f.starts != 2 || !r.Held || r.Pending != third || !r.Rejects(imageOf(third)) || r.Current != second {
			t.Fatal(r)
		}
		for _, action := range []string{"resume", "automatic", "update", "rollback", "hold", "install", "retire"} {
			f.act(action, Failed)
		}
		if f.starts != 2 || f.pulls != 2 {
			t.Fatal("unattended recovery")
		}
		r = f.act("restore", Recovered)
		if r.Current != second || r.Previous != first || r.Pending != "" || !r.Held || f.starts != 3 {
			t.Fatal(r)
		}
		f.act("retry", Failed)
		if f.starts != 4 || f.saved.Pending != third {
			t.Fatal(f.saved)
		}
	}
}

func TestRetryPendingCandidateWithoutStartingOldCode(t *testing.T) {
	f := active(t)
	f.broken = second
	f.saved.exclude(imageOf(third))
	f.act("update", Failed)
	f.remote, f.broken = third, ""
	c := Controller{Key: key, Policy: Automatic, Store: f, Run: f.run, TargetDigest: imageOf(third).Digest}
	if r := c.Operate("retry"); r.OK || r.Pending != second || f.starts != 1 {
		t.Fatal(r)
	}
	r := f.act("retry", Promoted)
	if r.Current != second || r.Previous != first || !r.Held || r.Pending != "" || f.starts != 2 || f.pulls != 1 || !r.Rejects(imageOf(third)) {
		t.Fatal(r)
	}
}

func TestManualPolicy(t *testing.T) {
	f := active(t)
	c := Controller{Key: key, Policy: Manual, Store: f, Run: f.run}
	for _, a := range []string{"hold", "resume", "automatic"} {
		if r := c.Operate(a); r.OK || len(f.commands) != 0 {
			t.Fatal(r)
		}
	}
	if r := c.Operate("update"); !r.OK || r.Current != second || r.Policy != Manual {
		t.Fatal(r)
	}
	f.remote, f.broken = third, third
	r := c.Operate("update")
	if r.OK || r.Pending != third || f.starts != 2 {
		t.Fatal(r)
	}
	f.remote = strings.Repeat("4", 64)
	if r := c.Operate("replace"); !r.OK || r.Previous != second || r.Current != f.remote || !r.Rejects(imageOf(third)) {
		t.Fatal(r)
	}
	if r := c.Operate("rollback"); !r.OK || r.Current != second {
		t.Fatal(r)
	}
}

func TestInterruptedRecoveryOfRollback(t *testing.T) {
	f := active(t)
	f.act("update", Promoted)
	f.refuseCommit = true
	for _, action := range []string{"rollback", "restore", "restore"} {
		last := f.saved.Attempt
		r := f.act(action, Failed)
		if !r.RollingBack || r.Attempt == last || !r.Held || r.RestoreTarget() != imageOf(first) || !r.Rejects(imageOf(second)) || !strings.Contains(r.Error, "hive release restore --app "+r.App) || strings.Contains(r.Error, "hive release retry") {
			t.Fatal(r)
		}
		f.live = "" // reboot
		f.act("automatic", Failed)
		f.act("retry", Failed)
		if f.live != "" {
			t.Fatal("retried the rejected rollback source during recovery")
		}
	}
	f.refuseCommit = false
	f.act("restore", Recovered)
	if f.pulls != 1 || !f.saved.Held || f.live != first || f.saved.Previous != second {
		t.Fatal(f.saved)
	}
	f.act("resume", Resumed)
	f.act("automatic", Rejected)
	f.remote = third
	f.act("automatic", Promoted)
}

// A failed job can already be followed by a skipped systemd retry when
// the controller reads Result. An initial skipped condition alone does
// not prove a startup failure. Never guess at missing or malformed data.
func TestScheduledRestartAndSkippedCondition(t *testing.T) {
	const waiting = "Result=success\nNRestarts=1\nActiveState=activating\nSubState=condition\n"
	const blocked = "ActiveState=inactive\nSubState=dead\nResult=exec-condition\nNRestarts="
	for _, tc := range []struct {
		name, first, next string
		restore           bool
	}{
		{"skipped retry", blocked + "1", "", true},
		{"retry in progress", waiting, blocked + "1", true},
		{"initial skip", blocked + "0", "", false},
		{"contradictory reread", waiting, "Result=exec-condition\nNRestarts=1\nActiveState=active\nSubState=running", false},
		{"bad failure count", "Result=exit-code\nNRestarts=invalid\nActiveState=failed\nSubState=failed", "", false},
		{"start limit", "Result=start-limit-hit\nNRestarts=1\nActiveState=failed\nSubState=failed", "", false},
		{"extra restart", blocked + "2", "", false},
		{"invalid count", blocked + "unknown", "", false},
		{"incomplete", "Result=exec-condition\nNRestarts=1", "", false},
		{"lost reply", waiting, "", false},
		{"never settled", waiting, waiting, false},
		{"already active", "Result=success\nNRestarts=1\nActiveState=active\nSubState=running", blocked + "1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := active(t)
			f.broken = second
			reads := 0
			c := Controller{Key: key, Policy: Automatic, Store: f, Run: func(args ...string) (string, error) {
				if args[0] == "systemctl" && args[2] == "show" {
					reads++
					if reads == 1 {
						return tc.first, nil
					}
					if tc.next == "" {
						return "", errors.New("no connection")
					}
					return tc.next, nil
				}
				return f.run(args...)
			}}
			r := c.Operate("automatic")
			if r.OK || !r.Rejects(imageOf(second)) || r.Current != first || reads > 4 {
				t.Fatal(r, reads)
			}
			if tc.restore {
				if r.Outcome != Restored || r.Pending != "" || r.Held || f.starts != 2 {
					t.Fatal(r)
				}
			} else if r.Outcome != Failed || r.Pending != second || !r.Held || f.starts != 1 {
				t.Fatal("unconfirmed trial caused an automatic fallback", r)
			}
		})
	}
}

func TestAutomaticFallbackStartLimit(t *testing.T) {
	const reset = "systemctl --user reset-failed notes.service"
	for _, failure := range []string{"stop", "unloaded", "inactive", "owner"} {
		t.Run(failure, func(t *testing.T) {
			f := active(t)
			f.broken = second
			resets := 0
			c := Controller{Key: key, Policy: Automatic, Store: f, Run: func(args ...string) (string, error) {
				switch strings.Join(args, " ") {
				case "systemctl --user stop notes.service":
					if failure == "stop" {
						return "", errors.New("failed to stop")
					}
				case reset:
					resets++
					return "", errors.New("could not reset start limit")
				case "systemctl --user start notes.service":
					if failure == "inactive" {
						f.starts++ // systemd acknowledged the start but skipped it
						return "", nil
					}
				}
				return f.run(args...)
			}}
			action := "automatic"
			if failure == "owner" {
				action = "update"
			}
			r := c.Operate(action)
			switch failure {
			case "stop", "owner":
				if resets != 0 || f.starts != 1 || r.Outcome != Failed || !r.Held || r.Pending != second {
					t.Fatal(resets, f.starts, r)
				}
			case "unloaded":
				if resets != 1 || f.starts != 2 || r.Outcome != Restored || f.live != first {
					t.Fatal(resets, f.starts, r)
				}
			case "inactive":
				if resets != 1 || f.starts != 2 || r.Outcome != Failed || !r.Held || r.Pending != first {
					t.Fatal(resets, f.starts, r)
				}
			}
		})
	}
}

func TestInterruptedTrialAndAutomaticFallback(t *testing.T) {
	for _, failure := range []string{"failed-commit", "failed-start", "failed-fallback-commit", "ambiguous"} {
		t.Run(failure, func(t *testing.T) {
			f := active(t)
			f.refuseCommit = strings.Contains(failure, "commit")
			if failure != "failed-commit" {
				f.broken = second
			}
			f.failRestore = failure == "failed-start"
			c := Controller{Key: key, Policy: Automatic, Store: f, Run: func(args ...string) (string, error) {
				if failure == "ambiguous" && args[0] == "systemctl" && args[2] == "show" {
					return "", errors.New("no connection")
				}
				return f.run(args...)
			}}
			r := c.Operate("automatic")
			if r.OK || r.Outcome != Failed || !r.Held || r.Pending == "" || r.Current != first || !r.Rejects(imageOf(second)) {
				t.Fatal(r)
			}
			if failure == "ambiguous" && f.starts != 1 {
				t.Fatal("guessed at startup outcome")
			}
			if failure == "failed-start" || failure == "failed-fallback-commit" {
				stop := slices.Index(f.commands, "systemctl --user stop notes.service")
				reset := slices.Index(f.commands, "systemctl --user reset-failed notes.service")
				if stop < 0 || stop >= reset || reset >= slices.Index(f.commands, "systemctl --user start notes.service") {
					t.Fatal(f.commands)
				}
			}
			f.refuseCommit, f.failRestore = false, false
			f.act("automatic", Failed)
			f.act("restore", Recovered)
			f.act("resume", Resumed)
			f.act("automatic", Rejected)
			if f.live != first {
				t.Fatal(f.saved)
			}
		})
	}
}

// A first installation of a unit that is not running starts it: a restart
// would also restart the units that require it.
func TestInitialStartOfAStoppedUnit(t *testing.T) {
	for _, live := range []string{"", first} {
		f := makeFixture(t)
		f.live = live
		f.act("install", Promoted)
		verb := "restart"
		if live == "" {
			verb = "start"
		}
		if !slices.Contains(f.commands, "systemctl --user "+verb+" notes.service") || f.starts != 1 {
			t.Fatalf("running %q: %q", live, f.commands)
		}
	}
}

func TestInitialStart(t *testing.T) {
	f := makeFixture(t)
	f.act("automatic", Failed)
	f.act("update", Failed)
	f.act("hold", Failed)
	if len(f.commands) > 0 {
		t.Fatal(f.commands)
	}
	r := f.act("install", Promoted)
	if r.Previous != "" || r.Current != second || r.Held || !r.OK {
		t.Fatal(r)
	}
	for _, a := range []string{"replace", "retry"} {
		f = makeFixture(t)
		f.broken = second
		r = f.act("install", Failed)
		if r.Current != "" || r.Pending != second || r.Pin() != "" || !strings.Contains(r.Error, "hive release replace --app "+r.App) || strings.Contains(r.Error, "hive release restore") {
			t.Fatal(r)
		}
		f.act("install", Failed)
		f.act("restore", Failed)
		f.act("automatic", Failed)
		if f.starts != 1 {
			t.Fatal(f.saved)
		}
		f.broken = ""
		if a == "replace" {
			f.remote = third
		}
		r = f.act(a, Promoted)
		if !r.Held || r.Current != f.remote || r.Previous != "" || r.Pending != "" {
			t.Fatal(r)
		}
	}
}

func TestRetryFetchesOnlyRecordedDigest(t *testing.T) {
	for _, available := range []bool{false, true} {
		f := active(t)
		f.saved.exclude(imageOf(second))
		f.remote = third
		ref := "registry.example/notes@sha256:" + second
		c := Controller{Key: key, Policy: Automatic, Store: f, Run: func(args ...string) (string, error) {
			switch strings.Join(args, " ") {
			case "podman image inspect --format {{.Id}} {{.Digest}} " + second:
				return "", errors.New("not local")
			case "podman pull --quiet " + ref:
				return "", nil
			case "podman image inspect --format {{.Id}} {{.Digest}} " + ref:
				if available {
					return second + " sha256:" + second, nil
				}
				return third + " sha256:" + third, nil
			}
			return f.run(args...)
		}}
		if r := c.Operate("retry"); r.OK != available || f.pulls != 0 || (!available && f.starts != 0) {
			t.Fatal(r)
		}
	}
}
