package program

import (
	"strings"
	"testing"
	"time"
)

const sh = "/bin/sh"

func TestRunReturnsWhatTheProgramPrintedAndItsStatus(t *testing.T) {
	result, err := Run(How{Limit: time.Minute, Stdin: []byte("in\n")}, sh, "-c", "cat; echo problem >&2; exit 3")
	if err != nil {
		t.Fatal(err)
	}
	if result.Stdout != "in\n" || result.Stderr != "problem\n" || result.Status != 3 {
		t.Errorf("got %+v", result)
	}
}

// Nothing of the caller's environment reaches the program, and it does not
// run in the caller's folder.
func TestRunGivesAnEnvironmentAndAFolderOfItsOwn(t *testing.T) {
	t.Setenv("HIVE_TEST_LEAK", "leaked")
	t.Chdir(t.TempDir())
	result, err := Run(How{Limit: time.Minute, Env: []string{"EXTRA=given"}}, sh, "-c", `echo "$HIVE_TEST_LEAK|$EXTRA|$LC_ALL|$PATH|$(pwd)"`)
	if err != nil {
		t.Fatal(err)
	}
	if want := "|given|C|/usr/sbin:/usr/bin:/sbin:/bin|/\n"; result.Stdout != want {
		t.Errorf("the program saw %q, want %q", result.Stdout, want)
	}
}

func TestRunStopsAProgramAtItsLimit(t *testing.T) {
	began := time.Now()
	_, err := Run(How{Limit: 200 * time.Millisecond}, "/bin/sleep", "60")
	if err == nil || !strings.Contains(err.Error(), "sleep 60 did not finish within 200ms and was stopped") {
		t.Errorf("got the error %v", err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("a limit of 200ms was kept after %s", took)
	}
}

// A program decides how much it prints, not how much hive keeps: one that
// prints without end is stopped where Run stops reading, with a line break
// now and then or with none, on its output or on its error output.
func TestRunStopsAProgramThatPrintsWithoutEnd(t *testing.T) {
	ioWait = 200 * time.Millisecond
	defer func() { ioWait = 5 * time.Second }()
	for name, script := range map[string]string{
		"lines":                         "while :; do echo a line of a program that never stops; done",
		"no line break":                 "exec cat /dev/zero",
		"no line break, as its errors":  "exec cat /dev/zero >&2",
		"from a process that it leaves": "cat /dev/zero & sleep 60",
	} {
		t.Run(name, func(t *testing.T) {
			began := time.Now()
			result, err := Run(How{Limit: time.Minute}, sh, "-c", script)
			if err == nil || !strings.Contains(err.Error(), "sh printed more than hive reads of a program (4194304 bytes) and was stopped") {
				t.Errorf("got the error %v", err)
			}
			if result.Stdout != "" || result.Stderr != "" || result.Status != -1 {
				t.Errorf("got a result of %d and %d bytes, status %d", len(result.Stdout), len(result.Stderr), result.Status)
			}
			if took := time.Since(began); took > 20*time.Second {
				t.Errorf("it was stopped after %s", took)
			}
		})
	}
	// Up to there, everything is kept.
	result, err := Run(How{Limit: time.Minute}, sh, "-c", "head -c 4194304 /dev/zero")
	if err != nil || len(result.Stdout) != Most {
		t.Errorf("got %d bytes and the error %v", len(result.Stdout), err)
	}
}

// A program that ends and leaves a process with its output open is not
// waited for beyond a few seconds: what it printed until then is the
// result.
func TestRunDoesNotWaitForWhatAProgramLeft(t *testing.T) {
	ioWait = 200 * time.Millisecond
	defer func() { ioWait = 5 * time.Second }()
	began := time.Now()
	result, err := Run(How{Limit: time.Minute}, sh, "-c", "sleep 30 & echo done")
	if err != nil || result.Stdout != "done\n" || result.Status != 0 {
		t.Errorf("got %+v and the error %v", result, err)
	}
	if took := time.Since(began); took > 10*time.Second {
		t.Errorf("it returned after %s", took)
	}
}

func TestRunSaysWhenAProgramCannotBeRun(t *testing.T) {
	result, err := Run(How{Limit: time.Minute}, "/nonexistent/program")
	if err == nil || !strings.HasPrefix(err.Error(), "could not run /nonexistent/program: ") || result.Status != -1 {
		t.Errorf("got %+v and the error %v", result, err)
	}
}

func TestName(t *testing.T) {
	for _, c := range []struct {
		path string
		args []string
		want string
	}{
		{"/usr/bin/systemctl", []string{"start", "x.service"}, "systemctl start"},
		{"/usr/bin/systemd-run", []string{"--quiet", "x"}, "systemd-run"},
		{"/usr/sbin/nft", nil, "nft"},
	} {
		if got := Name(c.path, c.args...); got != c.want {
			t.Errorf("Name(%q, %q) = %q, want %q", c.path, c.args, got, c.want)
		}
	}
}

func TestPipe(t *testing.T) {
	t.Setenv("UNSAFE_INPUT", "leaked")
	for _, tc := range []struct {
		name, from, to string
		ok             bool
	}{
		{"stream", "head -c 6291456 /dev/zero", "test $(wc -c) -eq 6291456", true},
		{"clean environment", "echo \"$LC_ALL$UNSAFE_INPUT$(pwd)\"", "read data && test \"$data$UNSAFE_INPUT\" = C/", true},
		{"empty", ":", "cat", false},
		{"failed save", "echo partial; exit 1", "cat", false},
		{"failed load", "echo payload", "cat; exit 1", false},
		{"early close", "exec cat /dev/zero", "head -c 1", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := Pipe(t.Context(), 5*time.Second, sh, []string{"-c", tc.from}, []string{"-c", tc.to})
			if (err == nil) != tc.ok {
				t.Fatalf("Pipe: %v, want success %t", err, tc.ok)
			}
		})
	}
}

func TestPipeTimeout(t *testing.T) {
	for name, cmds := range map[string][2]string{
		"blocked read":  {"exec sleep 60", "exec cat"},
		"blocked write": {"exec cat /dev/zero", "exec sleep 60"},
	} {
		t.Run(name, func(t *testing.T) {
			started := time.Now()
			err := Pipe(t.Context(), 100*time.Millisecond, sh, []string{"-c", cmds[0]}, []string{"-c", cmds[1]})
			if err == nil || time.Since(started) > 5*time.Second {
				t.Fatalf("stalled transfer returned %v after %v", err, time.Since(started))
			}
		})
	}
}
