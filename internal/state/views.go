package state

import (
	"errors"
	"io"
	"os"
	"strings"

	"github.com/Sheraff/hive/internal/plan"
	"github.com/Sheraff/hive/internal/zone"
)

const mountTable = "/proc/self/mountinfo"

// ViewMounts is keyed by app/folder. Source paths and unrelated mounts
// never leave the reader.
type ViewMounts map[string]Mount

func (v ViewMounts) add(path string, m Mount) error {
	tail, ok := strings.CutPrefix(path, plan.FoldersDir+"/")
	if !ok || !m.Mounted {
		return nil
	}
	app, name, _ := strings.Cut(tail, "/")
	if !zone.ValidName(app) || !zone.ValidName(name) {
		return nil
	}
	if len(v) >= 1024 || v[tail].Mounted {
		return errors.New("too many or stacked view mounts")
	}
	v[tail] = m
	return nil
}

func (Real) ViewMounts() (ViewMounts, error) {
	file, err := os.Open(mountTable)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	return readViews(file)
}

func (f *Fake) ViewMounts() (ViewMounts, error) {
	if err := f.denied(mountTable); err != nil {
		return nil, err
	}
	views := ViewMounts{}
	for path, m := range f.Mounts {
		if err := views.add(path, m); err != nil {
			return nil, err
		}
	}
	return views, nil
}

// Never report absence on a failed or partial read. The kernel terminates
// each record with a newline and includes the root mount.
func readViews(r io.Reader) (ViewMounts, error) {
	const limit = 4 << 20
	bad := errors.New("incomplete or oversized mount table")
	raw, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil || len(raw) > limit || len(raw) == 0 || raw[len(raw)-1] != '\n' {
		return nil, bad
	}
	views := ViewMounts{}
	root := false
	for line := range strings.Lines(string(raw)) {
		// The separator is an ASCII space. Unicode whitespace may be
		// part of an unrelated mount's root or mount point.
		fields := strings.SplitN(line, " ", 7)
		if len(fields) < 7 || !strings.Contains(line, " - ") {
			return nil, bad
		}
		path := unescapeMount(fields[4])
		if path == "/" {
			root = true
		}
		if !strings.HasPrefix(path, plan.FoldersDir+"/") {
			continue
		}
		mode, _, _ := strings.Cut(fields[5], ",")
		if mode != "ro" && mode != "rw" {
			return nil, bad
		}
		if err := views.add(path, mountOptions(fields[5])); err != nil {
			return nil, err
		}
	}
	if !root {
		return nil, bad
	}
	return views, nil
}
