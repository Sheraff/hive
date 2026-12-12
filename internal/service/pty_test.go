package service

import (
	"os"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// A shell's session can end while a process that it left behind still
// holds the terminal's other end. The service then closes the master end,
// and that must end its read of it: the read would otherwise wait for as
// long as that process lives.
//
// It does so only while the master end is in Go's hands. File.Fd takes it
// out of them (the file is then in blocking mode, and Close no longer wakes
// a read), which is why pty.go makes its system calls through control.
// This test fails if anything between openTerminal and the read calls Fd
// on the master end.
func TestClosingATerminalEndsItsRead(t *testing.T) {
	if _, err := os.Stat("/dev/ptmx"); err != nil {
		t.Skipf("no terminal can be made here: %v", err)
	}
	master, slave, err := openTerminal()
	if err != nil {
		t.Fatal(err)
	}
	// The other end stays open, as with a process that was left behind.
	defer slave.Close()

	setSize(master, 40, 120)
	var size *unix.Winsize
	if err := control(slave, func(fd int) (err error) {
		size, err = unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if size.Row != 40 || size.Col != 120 {
		t.Errorf("the terminal has %d rows and %d columns, want 40 and 120", size.Row, size.Col)
	}

	read := make(chan error, 1)
	go func() {
		_, err := master.Read(make([]byte, 1))
		read <- err
	}()
	// Let the read begin, so that it is the wait that Close has to end.
	time.Sleep(100 * time.Millisecond)
	if err := master.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-read:
		if err == nil {
			t.Error("the read of a closed terminal returned without an error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("2 seconds after the master end was closed, a read of it still waits")
	}
}
