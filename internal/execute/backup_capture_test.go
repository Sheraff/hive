package execute

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func captureStop() CaptureStop {
	return CaptureStop{Schema: 1, ID: strings.Repeat("ab", 16), Zone: "notes", UID: 2003, Apps: []CaptureApp{
		{Name: "ledger", ImageID: strings.Repeat("1", 64), ContainerID: strings.Repeat("a", 64)},
		{Name: "sync", ImageID: strings.Repeat("2", 64), ContainerID: strings.Repeat("b", 64)},
	}}
}

func TestCaptureJournalRoundTrip(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0755); err != nil {
		t.Fatal(err)
	}
	j := CaptureJournal{Path: filepath.Join(dir, "capture.json")}
	if _, found, err := j.Read(); found || err != nil {
		t.Fatal("empty journal", found, err)
	}
	if err := j.Clear("whatever"); err != nil {
		t.Fatal("clearing nothing", err)
	}
	want := captureStop()
	if err := j.Begin(want); err != nil {
		t.Fatal(err)
	}
	info, err := os.Lstat(j.Path)
	if err != nil || info.Mode() != 0600 {
		t.Fatal("record mode", info, err)
	}
	got, found, err := j.Read()
	if err != nil || !found || got.ID != want.ID || got.Zone != "notes" || got.UID != 2003 || len(got.Apps) != 2 ||
		strings.Join(got.Units(), " ") != "ledger.service sync.service" {
		t.Fatal(got, found, err)
	}
	other := captureStop()
	other.ID = strings.Repeat("cd", 16)
	if err := j.Begin(other); err == nil || !strings.Contains(err.Error(), "still recorded") {
		t.Fatal("a second interruption must wait for the first", err)
	}
	if err := j.Clear(other.ID); err == nil {
		t.Fatal("cleared another interruption's record")
	}
	if _, found, _ := j.Read(); !found {
		t.Fatal("record lost")
	}
	if err := j.Clear(want.ID); err != nil {
		t.Fatal(err)
	}
	if _, found, err := j.Read(); found || err != nil {
		t.Fatal("not cleared", found, err)
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 0 {
		t.Fatal("left temporary files", entries)
	}
}

func TestCaptureJournalRefusesUnsafeOrInvalidRecords(t *testing.T) {
	valid := `{"schema":1,"id":"` + strings.Repeat("ab", 16) + `","zone":"notes","uid":2003,"apps":[{"name":"ledger","imageId":"` + strings.Repeat("1", 64) + `","containerId":"` + strings.Repeat("a", 64) + `"}]}`
	for name, tc := range map[string]struct {
		content string
		mode    os.FileMode
		link    bool
	}{
		"group readable": {valid, 0640, false},
		"symlink":        {valid, 0600, true},
		"unknown field":  {strings.Replace(valid, `"schema"`, `"extra":1,"schema"`, 1), 0600, false},
		"two documents":  {valid + valid, 0600, false},
		"no apps":        {valid[:strings.Index(valid, `"apps"`)] + `"apps":[]}`, 0600, false},
		"bad zone":       {strings.Replace(valid, `"notes"`, `"../etc"`, 1), 0600, false},
		"not a zone uid": {strings.Replace(valid, `2003`, `0`, 1), 0600, false},
		"short image":    {strings.Replace(valid, strings.Repeat("1", 64), "1111", 1), 0600, false},
		"schema 2":       {strings.Replace(valid, `"schema":1`, `"schema":2`, 1), 0600, false},
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "capture.json")
			target := path
			if tc.link {
				target = filepath.Join(dir, "elsewhere.json")
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(target, []byte(tc.content), tc.mode); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(target, tc.mode); err != nil {
				t.Fatal(err)
			}
			j := CaptureJournal{Path: path}
			if _, found, err := j.Read(); err == nil || found {
				t.Fatal("accepted", found, err)
			}
			// An unreadable record is never "nothing pending", and is
			// never replaced or removed by a new capture.
			if err := j.Begin(captureStop()); err == nil {
				t.Fatal("began over an unreadable record")
			}
			if err := j.Clear(strings.Repeat("ab", 16)); err == nil {
				t.Fatal("cleared an unreadable record")
			}
		})
	}
}

func TestCaptureJournalRefusesAWritableDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0777); err != nil {
		t.Fatal(err)
	}
	j := CaptureJournal{Path: filepath.Join(dir, "capture.json")}
	if err := j.Begin(captureStop()); err == nil || !strings.Contains(err.Error(), "unsafe directory") {
		t.Fatal(err)
	}
	bad := captureStop()
	bad.Apps = append(bad.Apps, bad.Apps[0])
	if err := (CaptureJournal{Path: filepath.Join(t.TempDir(), "capture.json")}).Begin(bad); err == nil {
		t.Fatal("recorded the same app twice")
	}
}
