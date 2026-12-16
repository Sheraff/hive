package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/Sheraff/hive/internal/capped"
	"github.com/Sheraff/hive/internal/zonevol"
)

// The service copies a named volume by having its zone run hive's volume
// helper (package zonevol) in the zone's own user namespace, as the zone's
// user: "podman unshare <hive> __zone-volume <op> <uid> <name>". The
// service passes no path and reads or writes no file of a volume itself;
// it carries the archive between the helper and its caller.

// volumeSizeTime bounds the walk of a volume for its size.
const volumeSizeTime = 10 * time.Minute

// volumeBytes estimates the size of the archive of the volume name in the
// zone uid, for the free space a capture needs. The volume must be a plain
// local volume that the helper could copy (zonevol.ParseVolume) and no
// container may mount it with an overlay; whether its users run is checked
// again by saveVolume.
func (s *Server) volumeBytes(ctx context.Context, uid int, name string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, volumeSizeTime)
	defer cancel()
	out := &capped.Writer{Left: 32, Over: cancel}
	if err := s.zoneVolume(ctx, zonevol.Request{Op: zonevol.Size, UID: uid, Name: name}, nil, out); err != nil {
		return 0, err
	}
	if out.Cut() {
		return 0, fmt.Errorf("the size of volume %s of the zone with UID %d is not a number", name, uid)
	}
	n, err := strconv.ParseInt(strings.TrimSuffix(out.String(), "\n"), 10, 64)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("the size of volume %s of the zone with UID %d is not a number", name, uid)
	}
	return n, nil
}

// saveVolume writes the portable archive of the volume name of the zone uid
// to dst. With cold, every container that mounts the volume must be
// stopped, before and after the copy. Without, it may run: the copy fails
// when a file changes while it is read.
//
// On an error, dst may hold part of an archive: the caller discards it.
func (s *Server) saveVolume(ctx context.Context, uid int, name string, cold bool, dst io.Writer) error {
	if dst == nil {
		return errors.New("no destination for the volume's archive")
	}
	w := &countingWriter{w: dst}
	if err := s.zoneVolume(ctx, zonevol.Request{Op: zonevol.Export, UID: uid, Name: name, Cold: cold}, nil, w); err != nil {
		return err
	}
	if w.n == 0 {
		return fmt.Errorf("the archive of volume %s of the zone with UID %d is empty", name, uid)
	}
	return nil
}

// loadVolume creates the volume name in the zone uid, which must not exist,
// and fills it from the portable archive src. With src nil it creates the
// volume empty, as Podman creates a disposable volume.
//
// On an error the volume may exist, partly filled; it is left so. A second
// load of the same name is refused: a restore only fills new volumes.
func (s *Server) loadVolume(ctx context.Context, uid int, name string, src io.Reader) error {
	if src == nil {
		return s.zoneVolume(ctx, zonevol.Request{Op: zonevol.Create, UID: uid, Name: name}, nil, nil)
	}
	return s.zoneVolume(ctx, zonevol.Request{Op: zonevol.Import, UID: uid, Name: name}, src, nil)
}

// volumeCheckTime bounds a check of a volume: a few questions to the zone's
// Podman and one look at its folder.
const volumeCheckTime = 3 * time.Minute

// checkVolume checks, and changes nothing, the volume name of the zone uid
// that a restore made: a plain local Podman volume whose folder is real and
// safe (zonevol.ParseVolume and the helper's own checks), with the options
// hive creates it with. imported is for a volume filled from an archive
// (loadVolume with an archive): it keeps the options of a restored volume,
// and with nonempty, for an archive that held more than its root folder,
// its folder may not be empty. Without imported, the volume is a
// disposable one: it has no option, and it may hold files already, as an
// app that ran since filled it. nonempty without imported is refused.
//
// Nothing of the volume's content is listed or passed on: the helper
// answers with its exit code only.
func (s *Server) checkVolume(ctx context.Context, uid int, name string, imported, nonempty bool) error {
	ctx, cancel := context.WithTimeout(ctx, volumeCheckTime)
	defer cancel()
	r := zonevol.Request{Op: zonevol.Check, UID: uid, Name: name, Imported: imported, NonEmpty: nonempty}
	return s.zoneVolume(ctx, r, nil, nil)
}

// helperErrLimit is how much of the helper's error output the service
// keeps. It is not passed on: an exit code says what happened.
const helperErrLimit = 4 << 10

// zoneVolume runs the helper for one request in the zone r.UID.
func (s *Server) zoneVolume(ctx context.Context, r zonevol.Request, stdin io.Reader, stdout io.Writer) error {
	command, err := zonevol.Command(s.Machine.Self(), r)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	errOut := &capped.Writer{Left: helperErrLimit}
	status, err := s.Machine.InZone(ctx, r.UID, Run{Command: command, Stdin: stdin, Stdout: stdout, Stderr: errOut})
	switch {
	case errors.Is(err, ErrZoneStopped):
		return fmt.Errorf("the zone with UID %d is not running: volume %s cannot be reached", r.UID, r.Name)
	case err != nil && ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		return fmt.Errorf("volume %s of the zone with UID %d: %w", r.Name, r.UID, err)
	case status != zonevol.OK:
		return errors.New(zonevol.Message(status, r.UID, r.Name))
	}
	return nil
}

// countingWriter counts what passes.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}
