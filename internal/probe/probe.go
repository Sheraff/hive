// Package probe tries to reach things and says in one word how that went.
// "hive check" runs it inside a zone, as the zone's user and as a user
// inside a container, to see what a zone can reach; it is the hive program
// itself ("hive probe"), so it needs nothing from an app's image.
//
// A target is written in one word:
//
//	tcp/<address or name>/<port>   open, prohibited, refused, timeout, unreachable
//	udp/<address>/<port>           prohibited, refused, silent
//	dns/<name>                     resolved, failed
//	path/<path>                    present, absent
//	listen/<address>/<port>        reached, unreached
//
// "prohibited" is the answer of the zones' firewall table: it refuses with
// an ICMP error ("administratively prohibited"), at once. That cannot be
// mistaken for "refused", the answer of a port where nothing listens, nor
// for a machine that is not there, which takes seconds to find out.
// TCP over IPv6 is the one case the table answers with a reset, "refused";
// so IPv6 is tried with UDP, where the table's answer is its own again.
//
// "listen" is the other way round: the probe waits on a TCP port for a
// moment, and says whether anybody got a connection to it. "hive check"
// knocks there meanwhile, from outside the zone (Knock), on a port that is
// not the zone's: the table drops the zone's answer, so nobody does.
package probe

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"
)

// The verdicts.
const (
	Open        = "open"
	Prohibited  = "prohibited"
	Refused     = "refused"
	Timeout     = "timeout"
	Unreachable = "unreachable"
	Silent      = "silent"
	Resolved    = "resolved"
	Failed      = "failed"
	Present     = "present"
	Absent      = "absent"
	Reached     = "reached"
	Unreached   = "unreached"
)

// How long one attempt may take.
const patience = 4 * time.Second

// A refusal by the firewall comes at once. An address that nobody has also
// ends in "no route to host", but only after the kernel has asked the
// network for it, which takes seconds.
const atOnce = time.Second

// How long a listener waits for a connection, and how long a knock waits
// for its answer. A listener of the same machine answers at once or not at
// all, and whoever knocks does so again and again while the listener waits:
// the listener's time is that of a knock and a margin.
const (
	listenWait = 400 * time.Millisecond
	knockWait  = 250 * time.Millisecond
)

// TCP, UDP, DNS, Path and Listen write a target.
func TCP(host string, port int) string    { return fmt.Sprintf("tcp/%s/%d", host, port) }
func UDP(host string, port int) string    { return fmt.Sprintf("udp/%s/%d", host, port) }
func DNS(name string) string              { return "dns/" + name }
func Path(path string) string             { return "path/" + path }
func Listen(host string, port int) string { return fmt.Sprintf("listen/%s/%d", host, port) }

// Try makes one attempt and returns the verdict. A target it cannot read,
// or an outcome it has no word for, is returned as "error: ...".
func Try(target string) string {
	kind, rest, _ := strings.Cut(target, "/")
	switch kind {
	case "dns":
		ctx, cancel := context.WithTimeout(context.Background(), patience)
		defer cancel()
		addresses, err := net.DefaultResolver.LookupHost(ctx, rest)
		if err != nil || len(addresses) == 0 {
			return Failed
		}
		return Resolved
	case "path":
		if _, err := os.Lstat(rest); err != nil {
			return Absent
		}
		return Present
	case "tcp", "udp", "listen":
		i := strings.LastIndex(rest, "/")
		if i < 0 {
			break
		}
		address := net.JoinHostPort(rest[:i], rest[i+1:])
		switch kind {
		case "tcp":
			return tryTCP(address, patience)
		case "udp":
			return tryUDP(address)
		}
		return listen(address)
	}
	return "error: a target is tcp/<address>/<port>, udp/<address>/<port>, dns/<name>, path/<path> or listen/<address>/<port>"
}

// Knock tries to open a TCP connection to a listener of this machine and
// gives it a moment only: "open", "refused" when nothing listens, "timeout"
// when something listens and its answer does not come.
func Knock(host string, port int) string {
	return tryTCP(net.JoinHostPort(host, fmt.Sprint(port)), knockWait)
}

// listen waits on a TCP port for one connection, for a moment, and says
// whether one came. A port it cannot have is an "error: ...".
func listen(address string) string {
	l, err := net.Listen("tcp", address)
	if err != nil {
		return "error: " + err.Error()
	}
	defer l.Close()
	l.(*net.TCPListener).SetDeadline(time.Now().Add(listenWait))
	conn, err := l.Accept()
	if err != nil {
		return Unreached
	}
	conn.Close()
	return Reached
}

func tryTCP(address string, wait time.Duration) string {
	began := time.Now()
	conn, err := net.DialTimeout("tcp", address, wait)
	if err == nil {
		conn.Close()
		return Open
	}
	return verdict(err, time.Since(began))
}

// tryUDP sends a packet and waits a moment for the error that comes back
// when it was refused.
func tryUDP(address string) string {
	began := time.Now()
	conn, err := net.DialTimeout("udp", address, patience)
	if err != nil {
		return verdict(err, time.Since(began))
	}
	defer conn.Close()
	for range 2 {
		if _, err := conn.Write([]byte("hive")); err != nil {
			return verdict(err, time.Since(began))
		}
		conn.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
		if _, err := conn.Read(make([]byte, 16)); err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			return verdict(err, time.Since(began))
		}
	}
	return Silent
}

func verdict(err error, took time.Duration) string {
	var timeout net.Error
	switch {
	case errors.Is(err, syscall.ECONNREFUSED):
		return Refused
	case errors.Is(err, syscall.EHOSTUNREACH), errors.Is(err, syscall.EACCES), errors.Is(err, syscall.EPERM):
		// IPv4 gives "no route to host" for the table's ICMP error, IPv6
		// "permission denied".
		if took < atOnce {
			return Prohibited
		}
		return Unreachable
	case errors.Is(err, syscall.ENETUNREACH):
		return Unreachable
	case errors.As(err, &timeout) && timeout.Timeout():
		return Timeout
	}
	return "error: " + err.Error()
}

// Run prints one line per target in the order given, even when attempts
// finish out of order.
func Run(w io.Writer, targets []string) {
	verdicts := run(targets, Try)
	for i, target := range targets {
		fmt.Fprintf(w, "%s %s\n", target, verdicts[i])
	}
}

// Each zone runs its own probe. A burst across zones can exhaust Linux's
// ICMP reply budget and delay a firewall rejection past atOnce. Space the
// starts of IP probes, leaving DNS, registry names, paths and listeners
// free to run immediately. Each attempt still gets its full timeout.
func run(targets []string, try func(string) string) []string {
	const spacing = 16 * time.Millisecond
	verdicts := make([]string, len(targets))
	var wg sync.WaitGroup
	start := func(i int) {
		wg.Go(func() { verdicts[i] = try(targets[i]) })
	}
	var spaced []int
	for i, target := range targets {
		kind, rest, _ := strings.Cut(target, "/")
		host, _, _ := strings.Cut(rest, "/")
		if (kind == "tcp" || kind == "udp") && net.ParseIP(host) != nil {
			spaced = append(spaced, i)
		} else {
			start(i)
		}
	}
	for n, i := range spaced {
		if n > 0 {
			time.Sleep(spacing)
		}
		start(i)
	}
	wg.Wait()
	return verdicts
}

// Parse reads what Run printed: the verdict of each target.
func Parse(text string) map[string]string {
	out := map[string]string{}
	for line := range strings.SplitSeq(text, "\n") {
		if target, verdict, found := strings.Cut(line, " "); found {
			out[target] = verdict
		}
	}
	return out
}
