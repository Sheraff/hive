package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/zonevol"
)

// volumeZone is a zone whose helper answers from a function.
type volumeZone struct {
	Machine
	ran    [][]string
	answer func(ctx context.Context, r Run) (int, error)
}

func (z *volumeZone) Self() string { return "/usr/local/bin/hive" }

func (z *volumeZone) InZone(ctx context.Context, uid int, r Run) (int, error) {
	z.ran = append(z.ran, append([]string{"uid", strconv.Itoa(uid)}, r.Command...))
	return z.answer(ctx, r)
}

func TestTheServiceRunsTheFixedHelperInTheZone(t *testing.T) {
	z := &volumeZone{answer: func(ctx context.Context, r Run) (int, error) {
		switch r.Command[4] {
		case zonevol.Size:
			io.WriteString(r.Stdout, "123456\n")
		case zonevol.Export:
			io.WriteString(r.Stdout, "archive")
		case zonevol.Import:
			got, _ := io.ReadAll(r.Stdin)
			if string(got) != "archive" {
				return 89, nil
			}
		case zonevol.Create:
			if r.Stdin != nil {
				return 80, nil
			}
		}
		return 0, nil
	}}
	s := &Server{Machine: z}
	ctx := context.Background()
	n, err := s.volumeBytes(ctx, 2001, "api-data")
	if err != nil || n != 123456 {
		t.Errorf("size %d, %v", n, err)
	}
	var out bytes.Buffer
	if err := s.saveVolume(ctx, 2001, "api-data", true, &out); err != nil || out.String() != "archive" {
		t.Errorf("save %q, %v", out.String(), err)
	}
	if err := s.saveVolume(ctx, 2001, "notes", false, &out); err != nil {
		t.Errorf("save of files: %v", err)
	}
	if err := s.loadVolume(ctx, 2002, "api-data", strings.NewReader("archive")); err != nil {
		t.Errorf("load: %v", err)
	}
	if err := s.loadVolume(ctx, 2002, "sock", nil); err != nil {
		t.Errorf("create: %v", err)
	}
	want := [][]string{
		{"uid", "2001", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "size", "2001", "api-data"},
		{"uid", "2001", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "export", "2001", "api-data", "--cold"},
		{"uid", "2001", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "export", "2001", "notes"},
		{"uid", "2002", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "import", "2002", "api-data"},
		{"uid", "2002", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "create", "2002", "sock"},
	}
	if !slices.EqualFunc(z.ran, want, slices.Equal) {
		t.Errorf("ran\n%q\nwant\n%q", z.ran, want)
	}
}

func TestNothingOfACallerOrOfTheZoneReachesTheHelperOrTheAnswer(t *testing.T) {
	z := &volumeZone{answer: func(ctx context.Context, r Run) (int, error) {
		io.WriteString(r.Stderr, "/var/lib/hive/zones/alpha/secret-file: TOKEN=abc")
		return zonevol.InUse, nil
	}}
	s := &Server{Machine: z}
	ctx := context.Background()
	for _, name := range []string{"", "../x", "/etc/shadow", "-rf", "a b", "--cold"} {
		if err := s.saveVolume(ctx, 2001, name, true, io.Discard); err == nil {
			t.Errorf("%q is saved", name)
		}
		if err := s.loadVolume(ctx, 2001, name, nil); err == nil {
			t.Errorf("%q is loaded", name)
		}
		if _, err := s.volumeBytes(ctx, 2001, name); err == nil {
			t.Errorf("%q is measured", name)
		}
	}
	for _, uid := range []int{0, 1000, 65534, 3000} {
		if err := s.saveVolume(ctx, uid, "api-data", true, io.Discard); err == nil {
			t.Errorf("UID %d is a zone", uid)
		}
	}
	if len(z.ran) != 0 {
		t.Fatalf("the zone ran %q", z.ran)
	}
	err := s.saveVolume(ctx, 2001, "api-data", true, io.Discard)
	if err == nil || strings.Contains(err.Error(), "TOKEN") || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "not stopped") {
		t.Errorf("the answer: %v", err)
	}
}

func TestEachFailureOfTheHelperIsAFailure(t *testing.T) {
	ctx := context.Background()
	for what, answer := range map[string]func(ctx context.Context, r Run) (int, error){
		"stopped zone":   func(context.Context, Run) (int, error) { return -1, ErrZoneStopped },
		"podman error":   func(context.Context, Run) (int, error) { return 125, nil },
		"exists":         func(context.Context, Run) (int, error) { return zonevol.Exists, nil },
		"no archive":     func(context.Context, Run) (int, error) { return 0, nil },
		"a broken write": func(context.Context, Run) (int, error) { return -1, errors.New("write: broken pipe") },
	} {
		s := &Server{Machine: &volumeZone{answer: answer}}
		if err := s.saveVolume(ctx, 2001, "api-data", true, io.Discard); err == nil {
			t.Errorf("save, %s: no error", what)
		}
		if _, err := s.volumeBytes(ctx, 2001, "api-data"); err == nil {
			t.Errorf("size, %s: no error", what)
		}
		if what != "no archive" {
			if err := s.loadVolume(ctx, 2001, "api-data", strings.NewReader("x")); err == nil {
				t.Errorf("load, %s: no error", what)
			}
		}
	}
	for _, printed := range []string{"", "-5\n", "0\n", "12 13\n", "1e9\n", strings.Repeat("9", 40) + "\n"} {
		s := &Server{Machine: &volumeZone{answer: func(ctx context.Context, r Run) (int, error) {
			io.WriteString(r.Stdout, printed)
			return 0, nil
		}}}
		if n, err := s.volumeBytes(ctx, 2001, "api-data"); err == nil {
			t.Errorf("%q is a size of %d", printed, n)
		}
	}
	if err := (&Server{Machine: &volumeZone{}}).saveVolume(ctx, 2001, "api-data", true, nil); err == nil {
		t.Error("no destination is accepted")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	z := &volumeZone{}
	if err := (&Server{Machine: z}).loadVolume(cancelled, 2001, "api-data", nil); !errors.Is(err, context.Canceled) || len(z.ran) != 0 {
		t.Errorf("a cancelled load: %v, ran %q", err, z.ran)
	}
}

func TestACheckRunsTheFixedHelperAndPassesOnlyItsCode(t *testing.T) {
	code := 0
	z := &volumeZone{answer: func(ctx context.Context, r Run) (int, error) {
		if r.Stdin != nil || r.Stdout != nil {
			return zonevol.Usage, nil
		}
		io.WriteString(r.Stderr, "/var/lib/hive/zones/alpha/db/_data/private.txt")
		return code, nil
	}}
	s := &Server{Machine: z}
	ctx := context.Background()
	for _, c := range []struct {
		imported, nonempty bool
	}{{false, false}, {true, false}, {true, true}} {
		if err := s.checkVolume(ctx, 2001, "db", c.imported, c.nonempty); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	want := [][]string{
		{"uid", "2001", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "check", "2001", "db"},
		{"uid", "2001", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "check", "2001", "db", "--imported"},
		{"uid", "2001", "/usr/bin/podman", "unshare", "/usr/local/bin/hive", "__zone-volume", "check", "2001", "db", "--imported", "--nonempty"},
	}
	if !slices.EqualFunc(z.ran, want, slices.Equal) {
		t.Errorf("ran\n%q\nwant\n%q", z.ran, want)
	}
	z.ran = nil
	if err := s.checkVolume(ctx, 2001, "db", false, true); err == nil || len(z.ran) != 0 {
		t.Errorf("nonempty without imported: %v, ran %q", err, z.ran)
	}
	for _, name := range []string{"", "../x", "/etc", "--imported"} {
		if err := s.checkVolume(ctx, 2001, name, true, true); err == nil {
			t.Errorf("%q is checked", name)
		}
	}
	if err := s.checkVolume(ctx, 1000, "db", true, true); err == nil || len(z.ran) != 0 {
		t.Errorf("UID 1000: %v, ran %q", err, z.ran)
	}
	for c, words := range map[int]string{zonevol.Empty: "empty", zonevol.Shape: "options", zonevol.Missing: "does not exist", zonevol.Unsupported: "plain local"} {
		code = c
		err := s.checkVolume(ctx, 2001, "db", true, true)
		if err == nil || !strings.Contains(err.Error(), words) || strings.Contains(err.Error(), "private") {
			t.Errorf("code %d: %v", c, err)
		}
	}
	code = 0
	z.answer = func(context.Context, Run) (int, error) { return -1, ErrZoneStopped }
	if err := s.checkVolume(ctx, 2001, "db", true, false); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Errorf("a stopped zone: %v", err)
	}
}
