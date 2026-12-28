package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestPreviewRecognizesOnlyLiveCalls(t *testing.T) {
	w := start(t)
	calls := &zoneCalls{Reader: w.state}
	w.set(func(s *Server) { s.State = calls })
	const (
		unit       = "hive-call-0123456789abcdef"
		dir        = "/run/user/2000/systemd/transient/"
		live       = dir + unit + ".service"
		lookalike  = dir + "hive-call-abcdef0123456789.service"
		otherZone  = "/run/user/2001/systemd/transient/" + unit + ".service"
		persistent = "/run/user/2000/systemd/user/" + unit + ".service"
	)
	for _, path := range []string{live, lookalike, persistent} {
		w.state.PutFile(path, 0o644, sharedID, sharedID, nil)
	}
	w.state.PutFile(otherZone, 0o644, ssoID, ssoID, nil)
	preview := func(visible bool) {
		t.Helper()
		out, diag, code := w.hive("apply", "--zone", "sso", "--dry-run")
		if code != 0 || strings.Contains(out, live) != visible {
			t.Fatalf("want live path visible=%t, exit %d: %s %s", visible, code, out, diag)
		}
		for _, path := range []string{lookalike, otherZone, persistent} {
			if !strings.Contains(out, path) {
				t.Fatalf("missing warning for %s: %s", path, out)
			}
		}
	}
	preview(true)
	done := calls.track(sharedID, unit)
	preview(false)
	w.state.PutLink(live, lookalike)
	preview(true)
	w.state.PutFile(live, 0o644, otherID, otherID, nil)
	preview(true)
	w.state.PutFile(live, 0o644, sharedID, sharedID, nil)
	preview(false)
	done()
	preview(true)
}

// buffer is what a command printed, read while the command may still write.
type buffer struct {
	mu   sync.Mutex
	kept bytes.Buffer
}

func (b *buffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.kept.Write(p)
}

func (b *buffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.kept.String()
}

// sh runs a script as Real.InZone runs a command in a zone, without the
// zone.
func sh(ctx context.Context, run Run, stop func(), script string) (int, error) {
	if stop == nil {
		stop = func() {}
	}
	return carry(ctx, exec.CommandContext(ctx, "/bin/sh", "-c", script), run, stop)
}

// What a command prints and its exit status come back, and its input is the
// caller's.
func TestACommandIsCarried(t *testing.T) {
	var out, errOut buffer
	status, err := sh(t.Context(), Run{Stdin: strings.NewReader("asked\n"), Stdout: &out, Stderr: &errOut}, nil, "cat; echo wrong >&2; exit 3")
	if status != 3 || err != nil || out.String() != "asked\n" || errOut.String() != "wrong\n" {
		t.Errorf("status %d, error %v, stdout %q, stderr %q", status, err, out.String(), errOut.String())
	}
	// Nothing is asked of a caller that wants nothing.
	if status, err := sh(t.Context(), Run{}, nil, "echo dropped; echo dropped >&2"); status != 0 || err != nil {
		t.Errorf("with nothing to copy: status %d, error %v", status, err)
	}
	if _, err := carry(t.Context(), exec.CommandContext(t.Context(), "/nonexistent/program"), Run{}, func() {}); err == nil || !strings.Contains(err.Error(), "could not run /nonexistent/program") {
		t.Errorf("a program that is not there: %v", err)
	}
}

// A command that has ended is not kept by an input that has not: the
// caller of a shell leaves its input open.
func TestACommandDoesNotWaitForItsInput(t *testing.T) {
	input, never := io.Pipe()
	defer never.Close()
	began := time.Now()
	status, err := sh(t.Context(), Run{Stdin: input}, nil, "exit 4")
	if status != 4 || err != nil || time.Since(began) > lastWait/2 {
		t.Errorf("status %d, error %v, after %s", status, err, time.Since(began))
	}
}

// When the caller goes away the command is stopped by what stops its
// units, and the answer is the error of the context.
func TestACommandIsStoppedWithItsCaller(t *testing.T) {
	ctx, leave := context.WithCancel(t.Context())
	var out buffer
	stops := 0
	stop := func() {
		stops++
		pid, err := strconv.Atoi(strings.TrimSpace(out.String()))
		if err != nil {
			t.Errorf("the command did not print its process ID: %q", out.String())
			return
		}
		syscall.Kill(pid, syscall.SIGKILL)
	}
	go func() {
		for out.String() == "" {
			time.Sleep(time.Millisecond)
		}
		leave()
	}()
	began := time.Now()
	status, err := sh(ctx, Run{Stdout: &out}, stop, "echo $$; exec sleep 60")
	if status != -1 || !errors.Is(err, context.Canceled) || stops != 1 || time.Since(began) > lastWait/2 {
		t.Errorf("status %d, error %v, stopped %d times, after %s", status, err, stops, time.Since(began))
	}
	// A caller that had gone before: nothing is run.
	if status, err := sh(ctx, Run{Stdout: &out}, stop, "echo ran"); status != -1 || !errors.Is(err, context.Canceled) || strings.Contains(out.String(), "ran") {
		t.Errorf("for a caller that had gone: status %d, error %v, stdout %q", status, err, out.String())
	}
}

// A command that is still there a while after it was stopped is killed.
// One that ended and left something behind that holds its output open is
// waited for that long, and no longer.
func TestACommandsLastWait(t *testing.T) {
	before := lastWait
	lastWait = 300 * time.Millisecond
	defer func() { lastWait = before }()

	ctx, leave := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer leave()
	began := time.Now()
	status, err := sh(ctx, Run{}, nil, "exec sleep 60")
	if took := time.Since(began); status != -1 || !errors.Is(err, context.DeadlineExceeded) || took < 400*time.Millisecond || took > 5*time.Second {
		t.Errorf("a command that nothing stops: status %d, error %v, after %s", status, err, took)
	}

	var out buffer
	began = time.Now()
	status, err = sh(t.Context(), Run{Stdout: &out}, nil, "sleep 5 & echo said")
	if took := time.Since(began); status != 0 || err != nil || out.String() != "said\n" || took < 300*time.Millisecond || took > 4*time.Second {
		t.Errorf("a command whose output is held open: status %d, error %v, stdout %q, after %s", status, err, out.String(), took)
	}
}

// A command with a terminal writes everything to it, and has its size.
func TestACommandWithATerminal(t *testing.T) {
	if _, err := os.Stat("/dev/ptmx"); err != nil {
		t.Skipf("no terminal can be made here: %v", err)
	}
	var out buffer
	status, err := sh(t.Context(), Run{Stdout: &out, Terminal: &Terminal{Rows: 40, Cols: 120}}, nil, "stty size; echo wrong >&2; exit 5")
	if status != 5 || err != nil || out.String() != "40 120\r\nwrong\r\n" {
		t.Errorf("status %d, error %v, the terminal showed %q", status, err, out.String())
	}
}
