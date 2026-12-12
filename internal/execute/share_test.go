package execute

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/config"
	"golang.org/x/sys/unix"
)

func TestWriteShareChecksBothInputsBeforePublishing(t *testing.T) {
	for _, test := range []string{"modified", "link", "hardlink", "appeared", "read-only"} {
		t.Run(test, func(t *testing.T) {
			dir := t.TempDir()
			write := func(name, stringValue string) {
				if err := os.WriteFile(filepath.Join(dir, name), []byte(stringValue), 0600); err != nil {
					t.Fatal(err)
				}
			}
			write("app.container", "before")
			write("other", "keep")
			p := &config.SharePlan{Container: config.DraftEdit{File: "app.container", Before: []byte("before"), After: []byte("after")}, Conf: config.DraftEdit{File: "hive.conf", Before: []byte("keep"), After: []byte("merge")}}
			conf := filepath.Join(dir, "hive.conf")
			switch test {
			case "modified":
				write("hive.conf", "else")
			case "link":
				if err := os.Symlink("other", conf); err != nil {
					t.Fatal(err)
				}
			case "hardlink":
				if err := os.Link(filepath.Join(dir, "other"), conf); err != nil {
					t.Fatal(err)
				}
			case "appeared":
				p.Conf.Before = nil
				write("hive.conf", "keep")
			case "read-only":
				write("hive.conf", "keep")
				if err := os.Chmod(conf, 0400); err != nil {
					t.Fatal(err)
				}
			}
			if err := WriteShare(dir, p); err == nil {
				t.Fatal("accepted changed or unsafe input")
			}
			for _, name := range []string{"app.container", "other", "hive.conf"} {
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil || string(b) == "after" || string(b) == "merge" {
					t.Fatalf("overwrote %s", name)
				}
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 3 {
				t.Fatal(files, err)
			}
		})
	}
}

// A named user limited by the ACL mask could gain access if a staged
// file inherited that ACL and the editor subsequently called chmod(0640).
func TestShareRefusesExtendedACL(t *testing.T) {
	// Linux POSIX ACL xattr, version 2. File owner, named user, owning
	// group, group class mask, others. No external ACL program required.
	data := binary.LittleEndian.AppendUint32(nil, 2)
	for _, e := range [][3]uint32{{1, 6, 0xffffffff}, {2, 4, uint32(os.Getuid())}, {4, 4, 0xffffffff}, {16, 4, 0xffffffff}, {32, 0, 0xffffffff}} {
		data = binary.LittleEndian.AppendUint16(data, uint16(e[0]))
		data = binary.LittleEndian.AppendUint16(data, uint16(e[1]))
		data = binary.LittleEndian.AppendUint32(data, e[2])
	}
	for _, kind := range []string{"access", "default"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			unit := filepath.Join(dir, "app.container")
			if err := os.WriteFile(unit, []byte("before"), 0640); err != nil {
				t.Fatal(err)
			}
			target := unit
			if kind == "default" {
				target = dir
			}
			if err := unix.Setxattr(target, "system.posix_acl_"+kind, data, 0); err != nil {
				if errors.Is(err, unix.EOPNOTSUPP) {
					t.Skip("no ACL support")
				}
				t.Fatal(err)
			}
			p := &config.SharePlan{Container: config.DraftEdit{File: "app.container", Before: []byte("before"), After: []byte("after")}, Conf: config.DraftEdit{File: "hive.conf", After: []byte("new")}}
			if err := WriteShare(dir, p); err == nil || !strings.Contains(err.Error(), "ACL") {
				t.Fatalf("expected ACL refusal, got %v", err)
			}
			if b, err := os.ReadFile(unit); err != nil || string(b) != "before" {
				t.Fatal("unit changed", err)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
				t.Fatal(files, err)
			}
		})
	}
}
