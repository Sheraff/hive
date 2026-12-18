package service

import (
	"context"
	"errors"
	"io"

	"github.com/Sheraff/hive/internal/look"
	"github.com/Sheraff/hive/internal/proxy"
)

// Machine is what the service does on the machine besides reading it
// (state.Reader) and changing it for "hive apply" (execute.Machine): it
// runs commands inside zones. Real does it; tests give the service a
// machine that answers from memory.
type Machine interface {
	// InZone runs a command in a zone, as the zone's user and under the
	// zone's settings (package inzone), and returns its exit status.
	//
	// When ctx ends first, the command is stopped, with everything it
	// started in the zone, a process inside a container included; InZone
	// returns only once that is done, with the error of ctx. This is what
	// makes "a command whose caller goes away is stopped" true.
	//
	// ErrZoneStopped says that the zone's user manager does not run.
	InZone(ctx context.Context, uid int, run Run) (status int, err error)

	// Listeners lists the sockets that wait for connections or packets on
	// the machine, for every user.
	Listeners() ([]look.Listener, error)

	// Network says what "hive check" tries to reach from inside a zone.
	Network() (Network, error)

	// Dial tries to open a TCP connection from the service itself, as
	// root, and says how that went in one word, as the probe does.
	Dial(address string, port int) string

	// Knock tries the same on the machine's loopback and gives it a moment
	// only: a listener of this machine answers at once or not at all. "hive
	// check" knocks at a listener that it has a zone open on a port that is
	// not the zone's (checkAnswers).
	Knock(port int) string

	// Memory reads what the kernel holds a zone to: the most memory that
	// everything the zone's user manager runs may take together, and the
	// most swap, as the manager's control group has them (memory.max and
	// memory.swap.max): a number of bytes, or "max" for no limit.
	Memory(uid int) (memory, swap string, err error)

	// Self is the path of the hive program, which a zone runs as its probe.
	Self() string

	// Adapt gives Caddy's own reading of a set of the proxy's files, as
	// JSON ("caddy adapt" on a copy). A set that Caddy refuses is a
	// *proxy.Refused. Nothing of the machine's Caddy is touched.
	// Independent site files can be read concurrently.
	Adapt(set proxy.Set) ([]byte, error)

	// Site asks the web proxy, at an address of this machine, for one
	// hostname, and returns the HTTP status of its answer or what went
	// wrong. With withTLS the certificate must be valid for the name. The
	// status is probe.Closed when the proxy ended the connection without
	// an answer.
	Site(address, host string, withTLS bool) (status int, problem string)
}

// Run is one command to run in a zone.
type Run struct {
	Command []string
	// Stdin is the command's input. Nil: none.
	Stdin io.Reader
	// Stdout and Stderr get what the command writes. Nil: it is dropped.
	Stdout, Stderr io.Writer
	// Terminal gives the command a terminal of its own. Everything it
	// writes then goes to Stdout.
	Terminal *Terminal
	// Silent keeps the run out of the journal: for what is asked again and
	// again.
	Silent bool
	// ImageScratch is for "podman image save" without a terminal only: it
	// builds the archive in the zone's RAM scratch space instead of on the
	// disk, with the memory of the save capped (inzone.Call). InZone does
	// not start such a run, and says why, when the zone's drop-in does not
	// mount the space (errImageScratchUnavailable) or when the zone or the
	// machine may not have the memory for it (errImageScratchMemory).
	ImageScratch bool
}

// Terminal is the terminal of a command.
type Terminal struct {
	Rows, Cols uint16
	// Resize gives the new size whenever the caller's terminal changes.
	Resize <-chan [2]uint16
}

// ErrZoneStopped says that a zone's user manager does not run, or that its
// settings are not installed: nothing can be asked inside it.
var ErrZoneStopped = errors.New("the zone is not running")

// errImageScratchUnavailable means the zone lacks the intended private
// mount or the unit's own memory limit. Podman has not been started.
var errImageScratchUnavailable = errors.New("the zone has no RAM scratch for image exports")

// errImageScratchMemory says that a Run with ImageScratch was not started:
// the zone or the machine may not have the memory that the save may take,
// or it could not be read.
var errImageScratchMemory = errors.New("not enough memory for the RAM scratch of an image export")

// Network is the machine's place on its network.
type Network struct {
	// Own are the addresses of the machine itself, the loopback's left
	// out.
	Own []string
	// Gateway is where the machine sends what is not for its own network:
	// on a home network, the router. Empty when there is none.
	Gateway string
}
