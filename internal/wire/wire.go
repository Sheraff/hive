// Package wire is what the hive command and hive's service say to each
// other: HTTP with JSON, over the service's socket. Requests have no body.
//
//	GET  /v1/version                             buildinfo.Info
//	GET  /v1/status   ?app= &watch=1 &interval= &stats=0 &recent=0   look.Status, as JSON; with watch, one per line
//	GET  /v1/history  ?app= &lines=              []look.Deployment, latest first
//	GET  /v1/history/zone ?zone= &lines=         []look.Deployment, latest first
//	GET  /v1/logs     ?app= &lines= &since= &follow=1   a stream
//	GET  /v1/logs/zone ?zone= &lines= &since= &follow=1   a stream
//	GET  /v1/check                                look.Report, as JSON
//	GET  /v2/recovery ?app=                      recovery.Result (owner)
//	GET  /v2/recovery ?zone=                     []recovery.Result for installed apps (owner)
//	POST /v2/recovery ?app= &action=             recovery.Result (owner)
//	POST /v2/recovery ?app= &action=rollback-to|retry-to &digest=    compare saved target (owner)
//	POST /v1/restart  ?app=                       a stream
//	POST /v1/restart/result ?app=                a stream with one JSON result
//	POST /v2/update/app ?app=                    one owner-selected app, recovery.Result
//	POST /v2/update/zone[/result] ?zone=         automatic checks in one zone (owner)
//	POST /v2/update/all[/result]                 automatic checks across zones (owner)
//	POST /v2/update/signal[/result] ?app=        one automatic check (receiver)
//	POST /v1/shell    ?app= &arg=... &tty=1 &rows= &cols=   101, then frames both ways
//	GET  /v1/storage                             look.LiveStorage
//	POST /v2/preview ?intent= &scope= &new-volume= &json=1 &config=    preview
//	POST /v2/apply   ?intent= &scope= &new-volume= &json=1 &no-dns-check=1   apply
//	GET  /v1/prune                                the zones whose folder is gone, as JSON
//	POST /v1/prune    ?zone=...                   a stream
//	POST /v2/backup/capture                      101, then a backup session (owner alone, backup.go)
//	POST /v2/backup/restore                      101, then a backup session (owner alone)
//	GET  /v2/recovery/release                    preview only, backup.RecoveryResult (owner alone)
//	POST /v2/recovery/release                    backup.RecoveryResult (owner alone)
//
// "arg" is one word of the command of a shell, and "zone" one zone to
// delete; each is there as often as it takes. "config" is another config
// folder to compare the machine with, for a dry run only.
//
// A stream is what a command prints, as it prints it: lines of JSON, each
// an Event, the last one with the exit status. An answer that is not 200
// (or 101) is {"error": "..."}, a sentence for the person who asked.
// For human-readable operations the CLI can request a terminal layout
// independently for each stream. These optional headers only affect text.
//
// The service learns who calls from the kernel, when the connection is
// made, and decides by that alone (package rights). Nothing in a request
// says who the caller is.
package wire

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/url"
)

// Socket is where the service listens. systemd makes the socket and keeps
// it across restarts of the service (hive.socket).
const Socket = "/run/hive/hive.sock"

// The paths of the service.
const (
	Version       = "/v1/version"
	Status        = "/v1/status"
	Storage       = "/v1/storage"
	History       = "/v1/history"
	HistoryZone   = "/v1/history/zone"
	Logs          = "/v1/logs"
	LogsZone      = "/v1/logs/zone"
	Check         = "/v1/check"
	Recovery      = "/v2/recovery"
	Restart       = "/v1/restart"
	PreviewApply  = "/v2/preview"
	Apply         = "/v2/apply"
	RestartResult = "/v1/restart/result"
	Signal        = "/v2/update/signal"
	SignalResult  = "/v2/update/signal/result"
	UpdateOnly    = "/v2/update/app"
	Shell         = "/v1/shell"
	Prune         = "/v1/prune"

	// Older services can ignore a selector on the all-zone update routes.
	UpdateAll        = "/v2/update/all"
	UpdateAllResult  = "/v2/update/all/result"
	UpdateZone       = "/v2/update/zone"
	UpdateZoneResult = "/v2/update/zone/result"
)

// The header value is the width in columns, optionally followed by
// ";color". An absent header requests the original plain text.
const (
	StdoutTerminal = "Hive-Stdout-Terminal"
	StderrTerminal = "Hive-Stderr-Terminal"
)

// TextOperation excludes logs, deployment signals and structured replies.
func TextOperation(path string, q url.Values) bool {
	switch path {
	case PreviewApply, Apply, Prune, Restart, UpdateAll, UpdateZone:
		return !q.Has(JSON)
	}
	return false
}

// Error is the body of an answer that is not a success.
type Error struct {
	Error string `json:"error"`
	// A refused recovery release can have started applications already.
	RecoveryPhase string `json:"recoveryPhase,omitempty"`
}

// Event is one line of a stream: something the command printed, or, last,
// its exit status.
type Event struct {
	Out  string `json:"out,omitempty"`
	Err  string `json:"err,omitempty"`
	Exit *int   `json:"exit,omitempty"`
}

// ApplyIntent is mandatory on both paths. Dropping a guard or its target
// must invalidate the request, never authorize a broader change.
type ApplyIntent string

const (
	ApplyAll     ApplyIntent = "all"
	ApplyScoped  ApplyIntent = "scoped"
	ApplyFresh   ApplyIntent = "fresh"
	ApplyRefresh ApplyIntent = "refresh"
)

const (
	DryRun     = "dry-run"
	JSON       = "json"
	NoDNSCheck = "no-dns-check"
)

// Gone is the answer to GET /v1/prune.
type Gone struct {
	Config string     `json:"config"` // the config folder
	Zones  []GoneZone `json:"zones"`
}

// GoneZone is one zone whose folder is gone from the config.
type GoneZone struct {
	Name string `json:"name"`
	User string `json:"user"`
	UID  int    `json:"uid"`
	Home string `json:"home"`
}

// ShellProtocol is what the connection speaks after the answer 101.
const ShellProtocol = "hive-shell"

// The kinds of frame of a shell. A frame is one byte of kind, four bytes of
// length (big-endian) and that many bytes.
const (
	// From the command to the service.
	FrameStdin    byte = 0 // bytes for the command's input
	FrameStdinEnd byte = 1 // the input has ended
	FrameResize   byte = 2 // the terminal's new size: rows, columns, two bytes each
	// From the service to the command.
	FrameStdout byte = 3
	FrameStderr byte = 4
	FrameExit   byte = 5 // the command ended: its exit status, four bytes. The last frame.
	FrameError  byte = 6 // the command could not be run: a sentence. The last frame.
)

// The most bytes one frame may carry.
const frameMax = 1 << 20

// WriteFrame writes one frame.
func WriteFrame(w io.Writer, kind byte, payload []byte) error {
	var buf frameBuffer
	return buf.write(w, kind, payload)
}

// frameBuffer keeps the space for the largest frame so far. Each call
// writes the whole frame immediately, including its five-byte header.
type frameBuffer []byte

func (b *frameBuffer) write(w io.Writer, kind byte, payload []byte) error {
	if len(payload) > frameMax {
		return errors.New("a frame is too long")
	}
	size := 5 + len(payload)
	if len(*b) < size {
		*b = make([]byte, size)
	}
	buf := (*b)[:size]
	buf[0] = kind
	binary.BigEndian.PutUint32(buf[1:], uint32(len(payload)))
	copy(buf[5:], payload)
	_, err := w.Write(buf)
	return err
}

// ReadFrame reads one frame.
func ReadFrame(r io.Reader) (kind byte, payload []byte, err error) {
	var head [5]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(head[1:])
	if n > frameMax {
		return 0, nil, fmt.Errorf("a frame of %d bytes is too long", n)
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, nil, err
	}
	return head[0], payload, nil
}

// Size is the payload of a FrameResize.
func Size(rows, cols uint16) []byte {
	return []byte{byte(rows >> 8), byte(rows), byte(cols >> 8), byte(cols)}
}

// ReadSize reads the payload of a FrameResize.
func ReadSize(payload []byte) (rows, cols uint16, ok bool) {
	if len(payload) != 4 {
		return 0, 0, false
	}
	return uint16(payload[0])<<8 | uint16(payload[1]), uint16(payload[2])<<8 | uint16(payload[3]), true
}

// Status is the payload of a FrameExit.
func ExitStatus(status int) []byte {
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], uint32(int32(status)))
	return b[:]
}

// ReadExitStatus reads the payload of a FrameExit.
func ReadExitStatus(payload []byte) (int, bool) {
	if len(payload) != 4 {
		return 0, false
	}
	return int(int32(binary.BigEndian.Uint32(payload))), true
}
