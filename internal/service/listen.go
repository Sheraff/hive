package service

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"syscall"
)

// Listener returns the socket that systemd made and handed to the service
// (hive.socket). systemd owns the socket file: it is there before the
// service starts and stays when the service restarts, so nothing that has
// the socket's folder in view ever loses it.
func Listener() (net.Listener, error) {
	if os.Getenv("LISTEN_PID") != strconv.Itoa(os.Getpid()) || os.Getenv("LISTEN_FDS") != "1" {
		return nil, errors.New("hive's service is started by systemd, which hands it its socket (hive.socket). Set hive up with: sudo hive setup")
	}
	// systemd passes the sockets from file descriptor 3 on.
	const first = 3
	syscall.CloseOnExec(first)
	file := os.NewFile(first, "hive.socket")
	defer file.Close()
	l, err := net.FileListener(file)
	if err != nil {
		return nil, fmt.Errorf("what systemd handed over is not a socket to listen on: %w", err)
	}
	if _, ok := l.(*net.UnixListener); !ok {
		l.Close()
		return nil, errors.New("what systemd handed over is not a local socket")
	}
	return l, nil
}

// PeerUID asks the kernel which user is at the other end of a connection
// on a local socket. The answer is the user who opened the connection, as
// it was at that moment; the caller has no say in it.
func PeerUID(c net.Conn) (int, error) {
	unix, ok := c.(*net.UnixConn)
	if !ok {
		return 0, errors.New("not a connection on a local socket")
	}
	raw, err := unix.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return int(cred.Uid), nil
}
