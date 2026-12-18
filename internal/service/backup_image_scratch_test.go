package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"slices"
	"strings"
	"sync"
	"testing"
)

// scratchSaves is a zone holding one image, whose saves follow a script:
// one step per "podman image save", in order.
type scratchSaves struct {
	t     *testing.T
	img   archivedImage
	steps []saveStep

	mu       sync.Mutex
	scratch  []bool   // Run.ImageScratch of each save
	commands []string // each save's words
	others   []string // every other command
}

type saveStep func(ctx context.Context, r Run, archive []byte) (int, error)

func (f *scratchSaves) InZone(ctx context.Context, uid int, r Run) (int, error) {
	words := strings.Join(r.Command, " ")
	if !strings.HasPrefix(words, "podman image save ") {
		if r.ImageScratch {
			f.t.Errorf("%q asked for the image scratch", words)
		}
		f.mu.Lock()
		f.others = append(f.others, words)
		f.mu.Unlock()
		if words != "podman image inspect --format {{.Id}} {{.ManifestType}} "+f.img.id {
			f.t.Errorf("unexpected zone command %q", words)
			return 125, nil
		}
		io.WriteString(r.Stdout, f.img.id+" "+f.img.manifestType+"\n")
		return 0, nil
	}
	f.mu.Lock()
	f.scratch = append(f.scratch, r.ImageScratch)
	f.commands = append(f.commands, words)
	n := len(f.scratch)
	f.mu.Unlock()
	if n > len(f.steps) {
		f.t.Errorf("save %d was not expected", n)
		return 125, nil
	}
	return f.steps[n-1](ctx, r, f.img.archive)
}

func (f *scratchSaves) saves() ([]bool, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.scratch), slices.Clone(f.commands)
}

// writes is a save that prints data (the archive when nil) and ends.
func writes(data []byte) saveStep {
	return func(_ context.Context, r Run, archive []byte) (int, error) {
		if data == nil {
			data = archive
		}
		if _, err := r.Stdout.Write(data); err != nil {
			return 125, nil // a broken pipe
		}
		return 0, nil
	}
}

// fails is a save that prints n bytes of the archive, then says and
// returns this.
func fails(n int, said string, status int, err error) saveStep {
	return func(_ context.Context, r Run, archive []byte) (int, error) {
		if n > 0 {
			r.Stdout.Write(archive[:n])
		}
		io.WriteString(r.Stderr, said)
		return status, err
	}
}

const (
	enospc     = "Error: writing blob: write /run/user/2001/hive-image/oci123/blobs/sha256/abc: no space left on device\n"
	scratchDir = "/run/user/2001/hive-image"
)

type scratchCase struct {
	f    *scratchSaves
	s    *Server
	logs *bytes.Buffer
}

func newScratchCase(t *testing.T, oci bool, steps ...saveStep) scratchCase {
	t.Helper()
	f := &scratchSaves{t: t, img: makeImage(t, "1.0", oci), steps: steps}
	logs := &bytes.Buffer{}
	return scratchCase{f, &Server{Machine: machineFunc{nil, f.InZone}, Log: log.New(logs, "", 0)}, logs}
}

// noLeak checks that an error says neither what Podman printed nor where.
func noLeak(t *testing.T, err error) {
	t.Helper()
	if err != nil && (strings.Contains(err.Error(), scratchDir) || strings.Contains(err.Error(), "no space left") || strings.Contains(err.Error(), "/run/user")) {
		t.Errorf("the error leaks the zone's words: %v", err)
	}
}

// The RAM scratch is asked first, with the same command, and is enough.
func TestSaveImageUsesTheScratchFirst(t *testing.T) {
	for _, oci := range []bool{false, true} {
		c := newScratchCase(t, oci, writes(nil))
		var out bytes.Buffer
		reason, err := c.s.saveImage(t.Context(), 2001, c.f.img.id, &out)
		if err != nil || reason != "" {
			t.Fatalf("oci %v: %q, %v", oci, reason, err)
		}
		if !bytes.Equal(out.Bytes(), c.f.img.archive) {
			t.Error("the archive was changed on its way")
		}
		scratch, commands := c.f.saves()
		want := "podman image save --quiet --format docker-archive " + c.f.img.id
		if oci {
			want = "podman image save --quiet --format oci-archive --uncompressed " + c.f.img.id
		}
		if !slices.Equal(scratch, []bool{true}) || !slices.Equal(commands, []string{want}) {
			t.Errorf("saves %v %q, want one in the scratch: %q", scratch, commands, want)
		}
		if len(c.f.others) != 1 {
			t.Errorf("other commands: %q", c.f.others)
		}
		if c.logs.Len() != 0 {
			t.Errorf("logged %q", c.logs.String())
		}
	}
}

// If the RAM save is unavailable or exits unsuccessfully before any
// output, the same command runs once on disk. Only its archive reaches dst.
func TestSaveImageFallsBackToDisk(t *testing.T) {
	for _, tt := range []struct {
		name, reason string
		first        saveStep
	}{
		{"no scratch", "unavailable", fails(0, "", -1, errImageScratchUnavailable)},
		{"a wrapped no scratch", "unavailable", fails(0, "", -1, fmt.Errorf("zone 2001: %w", errImageScratchUnavailable))},
		{"not enough memory", "memory", fails(0, "", -1, fmt.Errorf("zone 2001: %w", errImageScratchMemory))},
		{"a full scratch", "full", fails(0, enospc, 125, nil)},
		{"a full scratch, in capitals", "full", fails(0, "Error: write /tmp/x: No Space Left On Device", 125, nil)},
		{"a temporary path that cannot be opened", "failed", fails(0, "Error: open "+scratchDir+": permission denied\n", 125, nil)},
		{"a unit that could not start", "failed", fails(0, "", 233, nil)},
		{"an exit without words", "failed", fails(0, "", 1, nil)},
		{"a save killed at its memory cap", "failed", fails(0, "", 137, nil)},
	} {
		for _, oci := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s oci %v", tt.name, oci), func(t *testing.T) {
				c := newScratchCase(t, oci, tt.first, writes(nil))
				var out bytes.Buffer
				reason, err := c.s.saveImage(t.Context(), 2001, c.f.img.id, &out)
				if err != nil || reason != tt.reason {
					t.Fatalf("got %q, %v; want %q", reason, err, tt.reason)
				}
				if !bytes.Equal(out.Bytes(), c.f.img.archive) {
					t.Error("dst did not receive exactly the archive")
				}
				scratch, commands := c.f.saves()
				if !slices.Equal(scratch, []bool{true, false}) || len(commands) != 2 || commands[0] != commands[1] {
					t.Errorf("saves %v %q", scratch, commands)
				}
				if len(c.f.others) != 1 {
					t.Errorf("other commands: %q", c.f.others)
				}
				logged := c.logs.String()
				if strings.Count(logged, "\n") != 1 || !strings.Contains(logged, imageBrief(c.f.img.id)) ||
					!strings.Contains(logged, tt.reason) || strings.Contains(logged, c.f.img.id) ||
					strings.Contains(logged, "/") || strings.Contains(logged, "no space") {
					t.Errorf("logged %q", logged)
				}
			})
		}
	}
}

// The disk attempt is checked as the first would have been, and its
// failure is reported with the reason it was tried.
func TestSaveImageDiskAttemptIsChecked(t *testing.T) {
	other := makeImage(t, "2.0", true)
	for _, tt := range []struct {
		name string
		disk saveStep
		want string
	}{
		{"a failed save", fails(0, enospc, 125, nil), "could not save image"},
		{"a second unavailable scratch", fails(0, "", -1, errImageScratchUnavailable), ""},
		{"another image's archive", writes(other.archive), "not image"},
		{"a truncated archive", func(ctx context.Context, r Run, archive []byte) (int, error) {
			return writes(archive[:len(archive)/2])(ctx, r, archive)
		}, "not image"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			c := newScratchCase(t, true, fails(0, enospc, 125, nil), tt.disk)
			reason, err := c.s.saveImage(t.Context(), 2001, c.f.img.id, io.Discard)
			if reason != "full" || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %q, %v; want full and %q", reason, err, tt.want)
			}
			if tt.want == "" && !errors.Is(err, errImageScratchUnavailable) {
				t.Errorf("the disk attempt's error was lost: %v", err)
			}
			if scratch, _ := c.f.saves(); !slices.Equal(scratch, []bool{true, false}) {
				t.Errorf("saves %v", scratch)
			}
			noLeak(t, err)
		})
	}
}

// rejecting is a dst that refuses everything.
type rejecting struct{}

func (rejecting) Write([]byte) (int, error) { return 0, errors.New("the receiver is gone") }

// No second attempt once anything was offered, on cancellation, or
// when the connection to the zone failed.
func TestSaveImageDoesNotRetry(t *testing.T) {
	other := makeImage(t, "2.0", false)
	for _, tt := range []struct {
		name   string
		dst    io.Writer
		cancel bool
		first  saveStep
		want   string
		is     error
	}{
		{"a full scratch after some output", nil, false, fails(1000, enospc, 125, nil), "could not save image", nil},
		{"not enough memory after some output", nil, false, fails(1000, "", -1, errImageScratchMemory), "", errImageScratchMemory},
		{"no scratch after some output", nil, false, fails(1, "", -1, errImageScratchUnavailable), "", errImageScratchUnavailable},
		{"a receiver that refused the first chunk", rejecting{}, false, fails(1000, enospc, 125, nil), "could not save image", nil},
		{"a receiver that refused, then not enough memory", rejecting{}, false, fails(1000, "", -1, errImageScratchMemory), "", errImageScratchMemory},
		{"an exit after some output", nil, false, fails(1000, "", 137, nil), "could not save image", nil},
		{"a cancelled save", nil, true, fails(0, "", 137, nil), "", context.Canceled},
		{"a machine failure", nil, false, fails(0, "", -1, ErrZoneStopped), "", ErrZoneStopped},
		{"a cancelled full scratch", nil, true, fails(0, enospc, 125, nil), "", context.Canceled},
		{"a cancelled unavailable scratch", nil, true, fails(0, "", -1, errImageScratchUnavailable), "", context.Canceled},
		{"a cancelled lack of memory", nil, true, fails(0, "", -1, errImageScratchMemory), "", context.Canceled},
		{"another image's archive", nil, false, writes(other.archive), "not image", nil},
		{"a truncated archive", nil, false, func(ctx context.Context, r Run, archive []byte) (int, error) {
			return writes(archive[:len(archive)/2])(ctx, r, archive)
		}, "not image", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			first := tt.first
			if tt.cancel {
				first = func(ctx context.Context, r Run, archive []byte) (int, error) {
					cancel()
					return tt.first(ctx, r, archive)
				}
			}
			c := newScratchCase(t, false, first)
			dst := tt.dst
			if dst == nil {
				dst = io.Discard
			}
			reason, err := c.s.saveImage(ctx, 2001, c.f.img.id, dst)
			if reason != "" || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %q, %v; want no reason and %q", reason, err, tt.want)
			}
			if tt.is != nil && !errors.Is(err, tt.is) {
				t.Errorf("%v is not %v", err, tt.is)
			}
			if scratch, _ := c.f.saves(); !slices.Equal(scratch, []bool{true}) {
				t.Errorf("saves %v", scratch)
			}
			if strings.Contains(c.logs.String(), "using disk") {
				t.Errorf("logged a fallback: %q", c.logs.String())
			}
			noLeak(t, err)
		})
	}
}

// An invalid request or a failed inspection saves nothing, anywhere.
func TestSaveImageSavesNothingUninspected(t *testing.T) {
	img := makeImage(t, "1.0", false)
	for _, tt := range []struct {
		name    string
		id      string
		inspect func(r Run) (int, error)
		want    string
	}{
		{"a partial ID", img.id[:12], nil, "invalid"},
		{"another ID", img.id, func(r Run) (int, error) {
			io.WriteString(r.Stdout, hexSum([]byte("other"))+" "+img.manifestType+"\n")
			return 0, nil
		}, "not in the zone's store"},
		{"a failed inspection", img.id, func(r Run) (int, error) {
			io.WriteString(r.Stderr, "Error: "+scratchDir+": no space left on device\n")
			return 125, nil
		}, "not in the zone's store"},
		{"an unavailable zone", img.id, func(r Run) (int, error) { return -1, ErrZoneStopped }, "not running"},
		{"an unknown format", img.id, func(r Run) (int, error) {
			io.WriteString(r.Stdout, img.id+" application/x-other\n")
			return 0, nil
		}, "unsupported"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			saved := 0
			s := &Server{Log: log.New(io.Discard, "", 0), Machine: machineFunc{nil, func(ctx context.Context, uid int, r Run) (int, error) {
				if r.ImageScratch || strings.Contains(strings.Join(r.Command, " "), "save") {
					saved++
					return 125, nil
				}
				if tt.inspect == nil {
					t.Errorf("asked %q", r.Command)
					return 125, nil
				}
				return tt.inspect(r)
			}}}
			reason, err := s.saveImage(t.Context(), 2001, tt.id, io.Discard)
			if reason != "" || err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("got %q, %v; want %q", reason, err, tt.want)
			}
			if saved != 0 {
				t.Errorf("%d saves", saved)
			}
			noLeak(t, err)
		})
	}
}
