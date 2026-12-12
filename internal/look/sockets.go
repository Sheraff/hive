package look

import (
	"encoding/hex"
	"net/netip"
	"strconv"
	"strings"
)

// Listener is one socket that waits for connections (TCP) or for packets
// (UDP) on the machine.
type Listener struct {
	Address netip.Addr
	Port    int
	UID     int // the user who owns it
	UDP     bool
}

// OnlyLocal reports whether the listener can be reached from the machine
// itself only.
func (l Listener) OnlyLocal() bool {
	return l.Address.Unmap().IsLoopback()
}

// Everywhere reports whether the listener waits on every address of the
// machine: 0.0.0.0, or "::", which is how a port that is open to the
// network listens. Podman reads the 0.0.0.0 of a publish line as "no
// address", and its helper (pasta) then opens one socket for IPv4 and IPv6
// together, which the kernel lists as "::".
func (l Listener) Everywhere() bool {
	return l.Address.Unmap().IsUnspecified()
}

// ParseListeners reads /proc/net/tcp, /proc/net/tcp6, /proc/net/udp or
// /proc/net/udp6: the kernel's own list of sockets. udp says that the file
// is one of the last two. From a TCP file only the listening sockets are
// kept; from a UDP file, the sockets that are bound and not connected.
func ParseListeners(text string, udp bool) []Listener {
	var out []Listener
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		if i == 0 || len(f) < 8 {
			continue // the header, or not a socket
		}
		// 1: local address, 2: remote address, 3: state, 7: user ID.
		// The state 0A is "listening"; for UDP, 07 is "not connected".
		if (!udp && f[3] != "0A") || (udp && f[3] != "07") {
			continue
		}
		address, port, ok := procAddress(f[1])
		uid, err := strconv.Atoi(f[7])
		if !ok || err != nil {
			continue
		}
		out = append(out, Listener{Address: address, Port: port, UID: uid, UDP: udp})
	}
	return out
}

// procAddress reads "0100007F:4E20" or the 32 hex digits of an IPv6
// address, as the kernel prints them: each group of four bytes in the
// machine's own byte order.
func procAddress(text string) (netip.Addr, int, bool) {
	hexAddress, hexPort, found := strings.Cut(text, ":")
	port, err := strconv.ParseUint(hexPort, 16, 16)
	raw, err2 := hex.DecodeString(hexAddress)
	if !found || err != nil || err2 != nil || (len(raw) != 4 && len(raw) != 16) {
		return netip.Addr{}, 0, false
	}
	// x86 and arm64 are little-endian: each group of four is reversed.
	for i := 0; i+4 <= len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	address, ok := netip.AddrFromSlice(raw)
	return address, int(port), ok
}

// ParseGateway reads /proc/net/route and returns the IPv4 address that the
// machine sends everything else to, or "" when it has no such route.
func ParseGateway(text string) string {
	for i, line := range strings.Split(text, "\n") {
		f := strings.Fields(line)
		// 1: destination, 2: gateway, 3: flags. The route to everything
		// has the destination 0, and the flag 2 says it has a gateway.
		if i == 0 || len(f) < 4 || f[1] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(f[3], 16, 16)
		if err != nil || flags&2 == 0 {
			continue
		}
		if address, _, ok := procAddress(f[2] + ":0"); ok {
			return address.String()
		}
	}
	return ""
}
