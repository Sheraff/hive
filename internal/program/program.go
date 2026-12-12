// Package program starts a program, waits for it and returns what it
// printed. It is the one way hive runs a program to its end: the state
// reader asks with it, the executor changes with it. (The service starts
// what a caller asked for in a zone by itself: that is copied while it
// runs, and stopped when the caller leaves.)
//
// Every program gets a time limit, an environment of its own and "/" as its
// folder. hive runs as root: nothing of the caller's environment may choose
// what runs, and root's current folder may be one a zone user cannot enter.
package program

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/capped"
)

var cleanEnv = []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "LC_ALL=C"}

// How is what a program is given besides its arguments.
type How struct {
	// Limit is how long the program may take. It is then stopped, and Run
	// returns an error.
	Limit time.Duration
	// Stdin is what the program reads.
	Stdin []byte
	// Env comes on top of the clean environment.
	Env []string
}

// Result is what a program printed, and its exit status.
type Result struct {
	Stdout, Stderr string
	Status         int
}

// Most is how many bytes of a program's output, and as many of its error
// output, Run keeps. Some of what hive runs is run in a zone, as the zone's
// user, and prints what the zone likes: a zone decides how much that is,
// not how much hive keeps. What hive itself asks for is far below it (the
// longest is Caddy's reading of the proxy's files, as JSON).
const Most = 4 << 20

// ioWait is how long Run waits for the end of a program's output once the
// program has ended or was stopped. A program that hive runs in a zone
// hands its output to a process of the zone, which can keep it open.
var ioWait = 5 * time.Second

// Run runs a program, named in full. err is set only when the program could
// not be run at all, did not finish within the limit, or printed more than
// Run keeps (Most), where it is stopped: a status other than 0 is a result.
func Run(how How, path string, args ...string) (Result, error) {
	ctx, cancel := context.WithTimeout(context.Background(), how.Limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Env = append(append([]string{}, cleanEnv...), how.Env...)
	cmd.Stdin = bytes.NewReader(how.Stdin)
	cmd.Dir = "/"
	cmd.WaitDelay = ioWait
	out, errOut := &capped.Writer{Left: Most, Over: cancel}, &capped.Writer{Left: Most, Over: cancel}
	cmd.Stdout, cmd.Stderr = out, errOut
	err := cmd.Run()
	if out.Cut() || errOut.Cut() {
		return Result{Status: -1}, fmt.Errorf("%s printed more than hive reads of a program (%d bytes) and was stopped", Name(path, args...), Most)
	}
	if err == nil {
		return Result{Stdout: out.String(), Stderr: errOut.String()}, nil
	}
	if ctx.Err() != nil {
		return Result{Stdout: out.String(), Stderr: errOut.String(), Status: -1},
			fmt.Errorf("%s did not finish within %s and was stopped", Name(path, args...), how.Limit)
	}
	if exit, ok := errors.AsType[*exec.ExitError](err); ok {
		return Result{Stdout: out.String(), Stderr: errOut.String(), Status: exit.ExitCode()}, nil
	}
	if errors.Is(err, exec.ErrWaitDelay) {
		// It ended well, and something it started keeps its output open.
		return Result{Stdout: out.String(), Stderr: errOut.String()}, nil
	}
	return Result{Status: -1}, fmt.Errorf("could not run %s: %w", path, err)
}

// Name is how a command is named in a message: the program without its
// folder, and its first argument when that is not an option.
func Name(path string, args ...string) string {
	name := filepath.Base(path)
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		name += " " + args[0]
	}
	return name
}

// Pipe streams between two commands with a shared deadline. No archive is
// kept in memory or written to disk by Hive. Close our pipe ends on timeout
// even if a transient unit outlives the invoking program. An empty stream or
// a failure on either side is a failed transfer.
func Pipe(parent context.Context, timeout time.Duration, path string, from, to []string) error {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	src, dst := exec.CommandContext(ctx, path, from...), exec.CommandContext(ctx, path, to...)
	for _, cmd := range []*exec.Cmd{src, dst} {
		cmd.Dir, cmd.Env, cmd.WaitDelay = "/", cleanEnv, ioWait
	}
	r, err := src.StdoutPipe()
	if err != nil {
		return err
	}
	defer r.Close()
	if err := src.Start(); err != nil {
		return err
	}
	w, err := dst.StdinPipe()
	if err == nil {
		err = dst.Start()
	}
	if err != nil {
		cancel()
		src.Wait()
		return err
	}
	stop := context.AfterFunc(ctx, func() {
		r.Close()
		w.Close()
	})
	defer stop()
	n, err := io.Copy(w, r)
	w.Close()
	if err == nil && n == 0 {
		err = errors.New("empty transfer")
	}
	if err != nil {
		cancel()
	}
	return errors.Join(err, src.Wait(), dst.Wait(), ctx.Err())
}
