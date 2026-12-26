package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"sync"

	"github.com/Sheraff/hive/internal/wire"
)

// shellCommand is what runs a command inside an app's container. Without
// one it is a shell. The caller's words come after the container's name,
// where Podman reads no option any more.
func shellCommand(app string, command []string, tty bool) []string {
	flags := "--interactive"
	if len(command) == 0 {
		command = []string{"sh"}
	}
	podman := []string{"podman", "exec", flags}
	if tty {
		podman = append(podman, "--tty")
	}
	return append(append(podman, "--", app), command...)
}

// shell answers POST /v1/shell: a shell, or one command (the words "arg" of
// the query), inside the app's container, with the caller's input and
// output carried over the connection. With "tty" the command gets a
// terminal of its own, of "rows" by "cols".
//
// The service stands between the caller and the zone: the command's
// terminal or pipes are made here, and only bytes cross. Nothing that the
// caller holds (its terminal, a file it reads from) is ever handed to a
// process of the zone.
//
// When the connection closes, the command is stopped, the process inside
// the container included (Machine.InZone).
func (s *Server) shell(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	for k, v := range q {
		switch k {
		case "arg":
			continue
		case "app", "rows", "cols":
			if len(v) == 1 {
				continue
			}
		case "tty":
			if len(v) == 1 && v[0] == "1" {
				continue
			}
		}
		fail(w, http.StatusBadRequest, "Unknown or repeated shell option.")
		return
	}
	tty := q.Get("tty") != ""
	rows, _ := strconv.ParseUint(q.Get("rows"), 10, 16)
	cols, _ := strconv.ParseUint(q.Get("cols"), 10, 16)
	name := q.Get("app")
	z, err := s.installedApp(name)
	if err != nil {
		answer(w, err)
		return
	}
	if z.RootOnlyShell != nil && peerOf(r).uid != 0 {
		fail(w, http.StatusForbidden, fmt.Sprintf("REFUSED   %s\n\nShell access to this zone requires root.\nAsk the owner for explicit permission before proceeding.", z.Name))
		return
	}
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		fail(w, http.StatusInternalServerError, "this connection cannot carry a shell")
		return
	}
	conn, rw, err := hijacker.Hijack()
	if err != nil {
		fail(w, http.StatusInternalServerError, err.Error())
		return
	}
	defer conn.Close()
	fmt.Fprintf(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", wire.ShellProtocol)
	rw.Flush()

	// The connection is the service's own now: it ends with the service,
	// or when the caller goes away, which the reader below sees.
	ctx, gone := context.WithCancel(s.base)
	defer gone()

	var write sync.Mutex
	send := func(kind byte, payload []byte) error {
		write.Lock()
		defer write.Unlock()
		return wire.WriteFrame(conn, kind, payload)
	}

	stdinRead, stdinWrite := io.Pipe()
	resize := make(chan [2]uint16, 4)
	go func() {
		defer gone()
		defer stdinWrite.Close()
		for {
			kind, payload, err := wire.ReadFrame(rw)
			if err != nil {
				return // the caller went away
			}
			switch kind {
			case wire.FrameStdin:
				// Keep handling resizes and disconnects after the command closes stdin.
				_, _ = stdinWrite.Write(payload)
			case wire.FrameStdinEnd:
				stdinWrite.Close()
			case wire.FrameResize:
				if rows, cols, ok := wire.ReadSize(payload); ok {
					select {
					case resize <- [2]uint16{rows, cols}:
					default:
					}
				}
			}
		}
	}()

	run := Run{
		Command: shellCommand(name, q["arg"], tty),
		Stdin:   stdinRead,
		Stdout:  frames{send, wire.FrameStdout},
		Stderr:  frames{send, wire.FrameStderr},
	}
	if tty {
		run.Terminal = &Terminal{Rows: uint16(rows), Cols: uint16(cols), Resize: resize}
	}
	status, err := s.Machine.InZone(ctx, z.UID, run)
	stdinRead.Close()
	switch {
	case errors.Is(err, ErrZoneStopped):
		send(wire.FrameError, []byte(stopped(z).Error()))
	case err != nil:
		send(wire.FrameError, []byte(fmt.Sprintf("The command was stopped: %v", err)))
	default:
		send(wire.FrameExit, wire.ExitStatus(status))
	}
}

// frames sends what is written to it as frames of one kind.
type frames struct {
	send func(kind byte, payload []byte) error
	kind byte
}

func (f frames) Write(p []byte) (int, error) {
	sent := 0
	for part := range slices.Chunk(p, 32<<10) {
		if err := f.send(f.kind, part); err != nil {
			return sent, err
		}
		sent += len(part)
	}
	return sent, nil
}
