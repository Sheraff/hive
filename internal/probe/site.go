package probe

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// What follows asks the web proxy, as a visitor's browser would: "hive
// check" and "hive apply" use it to see that every hostname answers with a
// valid certificate. Unlike the rest of this package, it is run by hive's
// service itself, as root, never inside a zone. The explicit local path
// check for "hive diagnose" runs as the calling user in the CLI.

// Resolve asks the machine's resolver for the addresses of a name. They come
// back sorted.
func Resolve(host string) ([]string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), patience)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupHost(ctx, host)
	if err != nil {
		var dns *net.DNSError
		if errors.As(err, &dns) && dns.IsNotFound {
			return nil, errors.New("no such name")
		}
		return nil, err
	}
	slices.Sort(addresses)
	return addresses, nil
}

// Closed is the status of Site when the proxy took the connection, with
// its certificate when that was asked for, and then ended it without an
// HTTP answer: what Caddy's "abort" does. The problem says it in words.
const Closed = -1

// Site asks the web proxy for one hostname and returns the HTTP status of
// its answer, or what went wrong in one sentence.
//
// It connects to address, a place on this machine, and asks for the hostname
// by name: the server name of the TLS connection and the Host of the request.
// With withTLS, the certificate must be valid for that name, now, and signed
// by an authority that this machine trusts: the same test a browser makes.
// Nothing is switched off for certificates of Caddy's own authority; a
// machine that wants them accepted trusts that authority.
func Site(address, host string, withTLS bool) (status int, problem string) {
	return site(address, host, withTLS, "/")
}

var simplePath = regexp.MustCompile(`^/[a-zA-Z0-9._~/-]*$`)

// SimplePath accepts an origin path without query, fragment, credentials,
// escapes or dot segments. Keep the explicit probe to one canonical path.
func SimplePath(path string) bool {
	if len(path) > 2048 || !simplePath.MatchString(path) || strings.Contains(path, "//") {
		return false
	}
	for _, segment := range strings.Split(path, "/") {
		if segment == "." || segment == ".." {
			return false
		}
	}
	return true
}

// LocalHTTPS dials only this machine. The name is for Host and SNI, never
// DNS. Never follow a redirect or fall back from a private route to loopback.
func LocalHTTPS(host, path string, private bool) (int, string) {
	address := "127.0.0.1"
	if private {
		device, err := net.InterfaceByName("tailscale0")
		if err != nil {
			return 0, "No local tailscale0 interface for this private hostname."
		}
		addrs, err := device.Addrs()
		if err != nil {
			return 0, "Cannot read the local Tailscale addresses."
		}
		address = tailAddress(addrs)
		if address == "" {
			return 0, "No local Tailscale address for this private hostname."
		}
	}
	return site(net.JoinHostPort(address, "443"), host, true, path)
}

func tailAddress(addrs []net.Addr) string {
	var v6 string
	for _, addr := range addrs {
		prefix, err := netip.ParsePrefix(addr.String())
		if err != nil {
			continue
		}
		ip := prefix.Addr()
		if netip.MustParsePrefix("100.64.0.0/10").Contains(ip) {
			return ip.String()
		}
		if netip.MustParsePrefix("fd7a:115c:a1e0::/48").Contains(ip) {
			v6 = ip.String()
		}
	}
	return v6
}

func site(address, host string, withTLS bool, path string) (status int, problem string) {
	if !SimplePath(path) || strings.ContainsAny(host, " \t\n\r") {
		return 0, "Invalid hostname or path."
	}
	deadline := time.Now().Add(2 * patience)
	conn, err := net.DialTimeout("tcp", address, patience)
	if err != nil {
		return 0, fmt.Sprintf("the proxy does not accept a connection on %s: %s.", address, plain(err))
	}
	defer conn.Close()
	conn.SetDeadline(deadline)
	if withTLS {
		secure := tls.Client(conn, &tls.Config{ServerName: host, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12})
		if err := secure.Handshake(); err != nil {
			return 0, certificateProblem(host, err)
		}
		conn = secure
	}
	request := "GET " + path + " HTTP/1.1\r\nHost: " + host + "\r\nUser-Agent: hive-check\r\nAccept: */*\r\nConnection: close\r\n\r\n"
	if _, err := conn.Write([]byte(request)); err != nil {
		return 0, fmt.Sprintf("the request could not be sent: %s.", plain(err))
	}
	line, err := bufio.NewReader(io.LimitReader(conn, 8192)).ReadString('\n')
	if err != nil && line == "" {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			status = Closed
		}
		return status, fmt.Sprintf("the proxy gave no HTTP answer: %s.", plain(err))
	}
	// "HTTP/1.1 200 OK"
	fields := strings.Fields(line)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "HTTP/") {
		return 0, "the proxy's answer is not HTTP."
	}
	status, err = strconv.Atoi(fields[1])
	if err != nil {
		return 0, "the proxy's answer is not HTTP."
	}
	return status, ""
}

// certificateProblem says in words why a TLS connection was not made.
func certificateProblem(host string, err error) string {
	var unknown x509.UnknownAuthorityError
	var invalid x509.CertificateInvalidError
	var wrongName x509.HostnameError
	switch {
	case errors.As(err, &wrongName):
		return fmt.Sprintf("the proxy's certificate is not for %s: %s.", host, plain(err))
	case errors.As(err, &unknown):
		return fmt.Sprintf("the certificate for %s is signed by an authority that this machine does not trust (Caddy's own authority, when the site has \"tls internal\" or its certificate could not be obtained).", host)
	case errors.As(err, &invalid) && invalid.Reason == x509.Expired:
		return fmt.Sprintf("the certificate for %s has expired, or is not valid yet.", host)
	case strings.Contains(err.Error(), "remote error: tls: "):
		// "internal error" is what Caddy answers when it has no certificate
		// for the name.
		return fmt.Sprintf("the proxy has no certificate for %s (it ended the TLS handshake: %s). If the hostname is new, Caddy may still be obtaining it. See: journalctl -u caddy -n 50", host, plain(err))
	}
	return fmt.Sprintf("no TLS connection for %s: %s.", host, plain(err))
}

// plain is an error without the addresses and the verbs that Go puts before
// the reason.
func plain(err error) string {
	said := err.Error()
	var op *net.OpError
	if errors.As(err, &op) && op.Err != nil {
		said = op.Err.Error()
	}
	for _, prefix := range []string{"connect: ", "remote error: ", "tls: "} {
		said = strings.TrimPrefix(said, prefix)
	}
	return said
}
