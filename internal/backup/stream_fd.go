package backup

import (
	"errors"
	"fmt"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// streamSocket takes over a private Unix stream socket inherited by the
// owner. Hive never opens a destination. Make the socket pollable before
// wrapping it, so cancellation can always interrupt a blocked write.
func streamSocket(fd int) (*os.File, error) {
	if fd < 3 {
		return nil, errors.New("the stream needs its own file descriptor")
	}
	kind, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil || kind != unix.SOCK_STREAM {
		return nil, errors.New("the receiver must supply a stream socket")
	}
	peer, err := unix.Getpeername(fd)
	if _, ok := peer.(*unix.SockaddrUnix); err != nil || !ok {
		return nil, errors.New("the receiver must supply a connected Unix socket")
	}
	unix.CloseOnExec(fd)
	if err := unix.SetNonblock(fd, true); err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), "backup receiver")
	if err := f.SetDeadline(time.Time{}); err != nil {
		f.Close()
		return nil, fmt.Errorf("cannot interrupt the receiver: %w", err)
	}
	return f, nil
}

// Check the inherited allowance before exporting any images. The actual
// reservation can still fail, so lock the pool before allowing the first
// cold stop. Hive never raises the caller's limit.
func lockAllowance(n int) error {
	var limit unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_MEMLOCK, &limit); err != nil {
		return err
	}
	if uint64(n) > limit.Cur {
		return fmt.Errorf("the stream buffer needs %d bytes of locked memory, but this job allows only %d", n, limit.Cur)
	}
	return nil
}

// Keep just the cold backlog on its own anonymous pages, separate from the
// Go heap. Mlock faults in and pins the whole region. Unmapping releases
// the lock along with the pages.
func lockPool(n int) ([]byte, error) {
	pool, err := unix.Mmap(-1, 0, n, unix.PROT_READ|unix.PROT_WRITE, unix.MAP_PRIVATE|unix.MAP_ANON)
	if err != nil {
		return nil, err
	}
	if err = unix.Mlock(pool); err != nil {
		unix.Munmap(pool)
		return nil, fmt.Errorf("cannot lock %d bytes for the stream buffer: %w", n, err)
	}
	return pool, nil
}

func freePool(pool []byte) error {
	return unix.Munmap(pool)
}
