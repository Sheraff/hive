package client

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"

	"github.com/Sheraff/hive/internal/wire"
)

// Shell runs a command inside an app's container and carries its input and
// output. It returns the command's exit status.
//
// When stdin and stdout are both terminals, the command gets a terminal of
// its own, of the same size, and follows when the window is resized;
// otherwise it gets pipes, and what it writes to its error output comes
// out on stderr.
//
// The connection is all there is between the two: when this process ends,
// however it ends, the service stops the command.
func (c *Client) Shell(app string, command []string, stdin io.Reader, stdout, stderr io.Writer) (int, error) {
	in, _ := stdin.(*os.File)
	out, _ := stdout.(*os.File)
	query := url.Values{"app": {app}, "arg": command}
	tty := in != nil && out != nil && IsTerminal(in) && IsTerminal(out)
	if tty {
		rows, cols := size(out)
		query.Set("tty", "1")
		query.Set("rows", strconv.Itoa(int(rows)))
		query.Set("cols", strconv.Itoa(int(cols)))
	}

	conn, err := c.dial(context.Background())
	if err != nil {
		return 0, c.unreachable(err)
	}
	defer conn.Close()
	request, err := http.NewRequest("POST", target(wire.Shell, query), nil)
	if err != nil {
		return 0, err
	}
	if err := request.Write(conn); err != nil {
		return 0, c.unreachable(err)
	}
	reader := bufio.NewReader(conn)
	resp, err := http.ReadResponse(reader, request)
	if err != nil {
		return 0, c.unreachable(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		defer resp.Body.Close()
		return 0, refusal(resp)
	}

	var write sync.Mutex
	send := func(kind byte, payload []byte) error {
		write.Lock()
		defer write.Unlock()
		return wire.WriteFrame(conn, kind, payload)
	}

	restore := func() {}
	if tty {
		if put, err := raw(in); err == nil {
			restore = put
		}
		// A signal that would end this process: the terminal is put back
		// first. (Ctrl-C is a key like any other in raw mode, and goes to
		// the command.)
		ended := make(chan os.Signal, 1)
		signal.Notify(ended, syscall.SIGTERM, syscall.SIGHUP)
		resized := make(chan os.Signal, 1)
		signal.Notify(resized, syscall.SIGWINCH)
		go func() {
			for {
				select {
				case s := <-ended:
					restore()
					os.Exit(128 + int(s.(syscall.Signal)))
				case <-resized:
					rows, cols := size(out)
					send(wire.FrameResize, wire.Size(rows, cols))
				}
			}
		}()
	}
	defer restore()

	// The input, to the command. This goroutine is left reading when the
	// command ends first: the process ends then.
	go func() {
		buf := make([]byte, 32<<10)
		for {
			n, err := stdin.Read(buf)
			if n > 0 {
				if send(wire.FrameStdin, buf[:n]) != nil {
					return
				}
			}
			if err != nil {
				send(wire.FrameStdinEnd, nil)
				return
			}
		}
	}()

	for {
		kind, payload, err := wire.ReadFrame(reader)
		if err != nil {
			return 0, errCut
		}
		switch kind {
		case wire.FrameStdout:
			stdout.Write(payload)
		case wire.FrameStderr:
			stderr.Write(payload)
		case wire.FrameExit:
			status, _ := wire.ReadExitStatus(payload)
			return status, nil
		case wire.FrameError:
			return 0, &Refused{Status: http.StatusConflict, Message: string(payload)}
		default:
			return 0, fmt.Errorf("hive's service sent a frame of a kind this command does not know (%d)", kind)
		}
	}
}
