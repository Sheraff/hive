// Package client is how the hive command talks to hive's service: HTTP with
// JSON over the service's local socket (package wire). What a request asks
// is in its path and its query.
package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
)

// Client asks the service on one socket.
type Client struct {
	socket string
	http   *http.Client
}

// New returns a client for the service that listens on socket.
func New(socket string) *Client {
	c := &Client{socket: socket}
	c.http = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return c.dial(ctx)
		},
		// One command, one connection: nothing is kept for later.
		DisableKeepAlives: true,
	}}
	return c
}

func (c *Client) dial(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", c.socket)
}

// Present reports whether the service's socket is there: whether hive is
// set up as a service on this machine.
func (c *Client) Present() bool {
	info, err := os.Stat(c.socket)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// Refused is an answer of the service that is not a success: what it said,
// for the person who asked.
type Refused struct {
	Status        int
	Message       string
	RecoveryPhase string
}

func (r *Refused) Error() string { return r.Message }

// unreachable says that the socket is there and nobody answers on it.
func (c *Client) unreachable(err error) error {
	return fmt.Errorf("hive's service does not answer on %s: %w\nSee: systemctl status hive.socket hive.service", c.socket, err)
}

// do sends one request. A success is returned with its body open.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, headers http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, target(path, query), nil)
	if err != nil {
		return nil, err
	}
	if headers != nil {
		req.Header = headers
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, c.unreachable(err)
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		if resp.StatusCode == http.StatusNotFound && (path == wire.Apply || path == wire.PreviewApply) {
			return nil, &Refused{Status: resp.StatusCode, Message: "Hive's service has no matching apply endpoint (404). Check hive version --service and use matching builds."}
		}
		return nil, refusal(resp)
	}
	return resp, nil
}

// target is the address of a request.
func target(path string, query url.Values) string {
	if len(query) == 0 {
		return "http://hive" + path
	}
	return "http://hive" + path + "?" + query.Encode()
}

// refusal reads an answer that is not a success.
func refusal(resp *http.Response) error {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	var said wire.Error
	if err := json.Unmarshal(raw, &said); err != nil || said.Error == "" {
		// An unrelated or truncated HTTP body is not an operator diagnostic.
		said.Error = fmt.Sprintf("Hive's service returned HTTP %d without a readable error. Check hive version --service.", resp.StatusCode)
	}
	return &Refused{Status: resp.StatusCode, Message: said.Error, RecoveryPhase: said.RecoveryPhase}
}

// JSON sends a request and reads the answer into v.
func (c *Client) JSON(ctx context.Context, method, path string, query url.Values, v any) error {
	resp, err := c.do(ctx, method, path, query, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// A single reply must end after the document and optional whitespace.
	// Decoder errors can quote values from a response intended for another caller.
	decoder := json.NewDecoder(resp.Body)
	if decoder.Decode(v) != nil || decoder.Decode(new(json.RawMessage)) != io.EOF {
		return errors.New("Hive's service returned an invalid JSON response. Check hive version --service.")
	}
	return nil
}

// errCut says that a stream ended without its last line.
var errCut = errors.New("hive's service closed the connection before the command ended (was the service restarted?)")

// Stream sends a request whose answer is what a command prints, writes that
// to stdout and stderr as it comes, and returns the command's exit status.
func (c *Client) Stream(ctx context.Context, method, path string, query url.Values, stdout, stderr io.Writer) (int, error) {
	var headers http.Header
	if wire.TextOperation(path, query) {
		headers = make(http.Header)
		terminalHeader(headers, wire.StdoutTerminal, stdout)
		terminalHeader(headers, wire.StderrTerminal, stderr)
	}
	resp, err := c.do(ctx, method, path, query, headers)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	events := json.NewDecoder(resp.Body)
	for {
		var event wire.Event
		if err := events.Decode(&event); err != nil {
			return 0, cut(err)
		}
		if event.Out != "" {
			io.WriteString(stdout, event.Out)
		}
		if event.Err != "" {
			io.WriteString(stderr, event.Err)
		}
		if event.Exit != nil {
			return *event.Exit, nil
		}
	}
}

// Only the CLI knows which destinations are interactive. Forward that
// choice to the renderer without buffering or interpreting its progress.
func terminalHeader(h http.Header, key string, w io.Writer) {
	if t, ok := w.(look.Terminal); ok && t.Width > 0 {
		value := strconv.Itoa(t.Width)
		if t.Color {
			value += ";color"
		}
		h.Set(key, value)
	}
}

// cut says why a stream ended without its last line: what came is not what
// the service sends, or the connection was closed.
func cut(err error) error {
	_, syntax := errors.AsType[*json.SyntaxError](err)
	_, kind := errors.AsType[*json.UnmarshalTypeError](err)
	if syntax || kind {
		return fmt.Errorf("the answer of hive's service cannot be read: %w", err)
	}
	return errCut
}

// Watch sends a request whose answer is a document per line, and calls each
// for every one until the service ends the answer.
func (c *Client) Watch(ctx context.Context, path string, query url.Values, each func(document []byte) error) error {
	resp, err := c.do(ctx, "GET", path, query, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	documents := json.NewDecoder(resp.Body)
	for {
		var document json.RawMessage
		if documents.Decode(&document) != nil {
			return errors.New("hive's service ended the watch (was it restarted, or does the config have a problem? See: hive status)")
		}
		if err := each(document); err != nil {
			return err
		}
	}
}
