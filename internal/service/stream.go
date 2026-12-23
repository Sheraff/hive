package service

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/wire"
)

// stream sends what a command prints to the caller, as it is printed: one
// wire.Event per line, each sent at once.
type stream struct {
	mu     sync.Mutex
	w      http.ResponseWriter
	closed bool
	result *look.OperationResult
	stdout io.Writer
	stderr io.Writer
}

// newStream starts the answer. From here on the caller is not refused with
// a sentence and a status any more: what goes wrong is an event.
func newStream(w http.ResponseWriter, r *http.Request) *stream {
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.WriteHeader(http.StatusOK)
	http.NewResponseController(w).Flush()
	s := &stream{w: w}
	s.stdout, s.stderr = streamWriter{s, false}, streamWriter{s, true}
	if wire.TextOperation(r.URL.Path, r.URL.Query()) {
		s.stdout = streamOutput(s.stdout, r.Header.Get(wire.StdoutTerminal))
		s.stderr = streamOutput(s.stderr, r.Header.Get(wire.StderrTerminal))
	}
	return s
}

func streamOutput(w io.Writer, hint string) io.Writer {
	if hint == "" {
		return w
	}
	columns, color := strings.CutSuffix(hint, ";color")
	width, err := strconv.ParseUint(columns, 10, 16)
	if err != nil || width == 0 {
		return w
	}
	return look.Terminal{Writer: w, Width: int(width), Color: color}
}

func (s *stream) send(e wire.Event) {
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.w.Write(append(line, '\n'))
	http.NewResponseController(s.w).Flush()
}

// Out is the command's standard output, Err its error output.
func (s *stream) Out() io.Writer {
	if s.result != nil {
		return io.Discard
	}
	return s.stdout
}
func (s *stream) Err() io.Writer { return s.stderr }

type streamWriter struct {
	s   *stream
	err bool
}

func (w streamWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if w.err {
		w.s.send(wire.Event{Err: string(p)})
	} else {
		w.s.send(wire.Event{Out: string(p)})
	}
	return len(p), nil
}

// Exit ends the stream with the command's exit status.
func (s *stream) Exit(status int) {
	if s.result != nil {
		s.result.OK = new(status == 0)
		data, _ := json.MarshalIndent(s.result, "", "  ")
		s.send(wire.Event{Out: string(data) + "\n"})
	}
	s.send(wire.Event{Exit: &status})
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
}

// lineLimit is how many bytes of one line are kept (lines). A line of what
// the service reads this way is short: one entry of a journal as JSON, whose
// fields are 4096 bytes at most each, or one word of a script of hive's own.
const lineLimit = 64 << 10

// lines calls each for every whole line written to it. A line that is
// longer than lineLimit is passed on cut to that length: what comes after
// it, until the line break, is dropped. So it never keeps more than one
// line of that length, however much is written to it without a line break:
// a zone decides how much it prints, not how much the service keeps.
type lines struct {
	rest []byte
	each func(line string)
}

func (l *lines) Write(p []byte) (int, error) {
	written := len(p)
	for len(p) > 0 {
		end := bytes.IndexByte(p, '\n')
		part := p
		if end >= 0 {
			part = p[:end]
		}
		l.rest = append(l.rest, part[:min(len(part), lineLimit-len(l.rest))]...)
		if end < 0 {
			break
		}
		l.each(string(l.rest))
		l.rest = l.rest[:0]
		p = p[end+1:]
	}
	return written, nil
}

// Close passes on a last line that did not end with a line break.
func (l *lines) Close() {
	if len(l.rest) > 0 {
		l.each(string(l.rest))
		l.rest = nil
	}
}
