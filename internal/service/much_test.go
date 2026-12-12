package service

import (
	"bytes"
	"context"
	"errors"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/testkit"
)

// The tests of this file are about a zone that prints more than the service
// reads. The service is root and has no limit of memory, and a zone decides
// what its commands print: whatever reads them keeps so much, and no more.

// printsWithoutEnd is the machine of w with one zone, shared, whose every
// command prints chunk again and again until it is stopped. printed counts
// the bytes.
func printsWithoutEnd(w *world, chunk []byte, printed *atomic.Int64) {
	inner := w.zones
	w.server.Machine = machineFunc{inner, func(ctx context.Context, uid int, r Run) (int, error) {
		if uid != sharedID {
			return inner.InZone(ctx, uid, r)
		}
		for ctx.Err() == nil {
			n, _ := r.Stdout.Write(chunk)
			printed.Add(int64(n))
		}
		return -1, ctx.Err()
	}}
}

var withoutEnd = map[string][]byte{
	"with line breaks":   []byte(strings.Repeat("a line that a zone prints\n", 2000)),
	"with no line break": bytes.Repeat([]byte("x"), 64<<10),
}

// A zone whose answer to a question does not end is stopped where the
// service stops reading, and the owner is told so: in "hive status", where
// the other zones are shown as ever, and in "hive check", which fails for
// that zone.
func TestAZoneThatAnswersWithoutEndIsStopped(t *testing.T) {
	for name, chunk := range withoutEnd {
		t.Run(name, func(t *testing.T) {
			w := start(t)
			var printed atomic.Int64
			printsWithoutEnd(w, chunk, &printed)
			const sentence = "the zone printed more than hive reads of an answer (1048576 bytes), and its command was stopped there"

			began := time.Now()
			out, errOut, status := w.hive("status")
			if status != 0 {
				t.Fatalf("status %d:\n%s%s", status, out, errOut)
			}
			testkit.Wants(t, "hive status", out, "shared", "unknown", sentence, "sso", "running")
			// The command was stopped at the limit, give or take what was on
			// its way: it did not print for the 30 seconds that an answer
			// may take.
			if took := time.Since(began); took > 10*time.Second {
				t.Errorf("hive status took %s", took)
			}
			if n := printed.Load(); n > 16*askLimit {
				t.Errorf("the zone printed %d bytes before it was stopped", n)
			}

			out, errOut, status = w.hive("check")
			if status == 0 {
				t.Errorf("hive check holds:\n%s", out)
			}
			testkit.Wants(t, "hive check", out+errOut, sentence)
		})
	}
}

// heapMiB is what the program holds now, in MiB.
func heapMiB() int64 {
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc >> 20)
}

// What each reader of a zone's output holds while the zone prints 64 MiB:
// its limit, not what was printed. A run of an update, the looks at the
// zone, which an update and "hive check" make too, and "systemctl restart"
// are read as one answer; the logs are read line by line and passed on.
func TestWhatAZonePrintsIsNotKept(t *testing.T) {
	const mib = 64
	z := &plan.Zone{Name: "shared", UID: sharedID, Apps: []plan.App{{Name: "demo-clock", Unit: "demo-clock.service"}}}
	for name, chunk := range withoutEnd {
		for reader, read := range map[string]func(s *Server){
			"a run of an update": func(s *Server) {
				if _, _, status, err := s.askFor(context.Background(), updateLimit, z.UID, false, "podman", "pull", "--quiet", "registry.example/app:main"); !errors.Is(err, errTooMuch) || status != -1 {
					t.Errorf("the run of a zone that printed too much: %d %v", status, err)
				}
			},
			"a look at the zone": func(s *Server) {
				s.appsOf(context.Background(), &looker{s: s, unmeasured: true}, z)
			},
			"a restart": func(s *Server) {
				s.askLong(context.Background(), z.UID, restartCommand("demo-clock.service")...)
			},
		} {
			t.Run(reader+", "+name, func(t *testing.T) {
				var during int64
				before := heapMiB()
				s := &Server{base: context.Background(), Now: func() time.Time { return now }, Machine: machineFunc{inZone: func(ctx context.Context, uid int, r Run) (int, error) {
					for written := 0; written < mib<<20; written += len(chunk) {
						r.Stdout.Write(chunk)
						if r.Stderr != nil {
							r.Stderr.Write(chunk)
						}
					}
					during = heapMiB()
					runtime.KeepAlive(r)
					return 0, nil
				}}}
				read(s)
				if kept := during - before; kept > 8 {
					t.Errorf("the zone printed %d MiB, and the service held %d MiB more than before", mib, kept)
				}
			})
		}
	}
}

// A line is passed on whole up to a length, and cut there: what a zone
// prints without a line break is not kept until one comes.
func TestLinesAreCutAtALength(t *testing.T) {
	var got []string
	l := &lines{each: func(line string) { got = append(got, line) }}
	long := strings.Repeat("y", lineLimit+5000)
	for _, part := range []string{"one\ntw", "o\n", "\n", long[:70000], long[70000:], "\nthree\nfour"} {
		if n, err := l.Write([]byte(part)); n != len(part) || err != nil {
			t.Fatalf("writing %d bytes: %d, %v", len(part), n, err)
		}
		if len(l.rest) > lineLimit {
			t.Fatalf("%d bytes of a line are kept, more than %d", len(l.rest), lineLimit)
		}
	}
	l.Close()
	want := []string{"one", "two", "", long[:lineLimit], "three", "four"}
	if len(got) != len(want) {
		t.Fatalf("got %d lines, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("line %d: %d bytes %.20q, want %d bytes %.20q", i, len(got[i]), got[i], len(want[i]), want[i])
		}
	}
}

// The journal of a zone, read for "hive logs": a zone that prints without a
// line break gets nothing passed on and nothing kept, and one that prints
// lines without end is read for as long as the caller stays.
func TestLogsOfAZoneThatPrintsWithoutEnd(t *testing.T) {
	w := start(t)
	inner := w.zones
	var rest atomic.Int64
	w.server.Machine = machineFunc{inner, func(ctx context.Context, uid int, r Run) (int, error) {
		if r.Command[0] != "journalctl" {
			return inner.InZone(ctx, uid, r)
		}
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		for range 16 << 20 / len(chunk) {
			r.Stdout.Write(chunk)
		}
		rest.Store(int64(len(r.Stdout.(*lines).rest)))
		return 0, nil
	}}
	out, errOut, status := w.hive("logs", "--app", "demo-clock")
	if status != 0 || out != "" {
		t.Errorf("status %d, %d bytes of output:\n%s", status, len(out), errOut)
	}
	if rest.Load() > lineLimit {
		t.Errorf("%d bytes of one line were kept, more than %d", rest.Load(), lineLimit)
	}
}
