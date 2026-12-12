package probe

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The tests below ask a small proxy of their own, on the loopback, with
// certificates made here. Site checks a certificate against the authorities
// that the machine trusts, and has no way to be told otherwise; so the tests
// make an authority and have this process, and only it, trust that one: Go
// reads the trusted authorities from the file SSL_CERT_FILE names, once.

type authority struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pem  []byte
}

func newAuthority(t interface{ Fatal(...any) }, name string) authority {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: name},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return authority{cert, key, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})}
}

// issue makes a certificate for one name, valid from an hour ago for the
// given time.
func (a authority) issue(t *testing.T, name string, valid time.Duration) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: name},
		DNSNames:  []string{name},
		NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-2 * time.Hour).Add(valid),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, a.cert, &key.PublicKey, a.key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

var trusted authority

type fatal struct{}

func (fatal) Fatal(args ...any) { panic(fmt.Sprint(args...)) }

func TestMain(m *testing.M) {
	trusted = newAuthority(fatal{}, "the authority this test trusts")
	dir, err := os.MkdirTemp("", "hive-probe-")
	if err != nil {
		panic(err)
	}
	roots := filepath.Join(dir, "roots.pem")
	if err := os.WriteFile(roots, trusted.pem, 0o644); err != nil {
		panic(err)
	}
	os.Setenv("SSL_CERT_FILE", roots)
	os.Setenv("SSL_CERT_DIR", dir)
	status := m.Run()
	os.RemoveAll(dir)
	os.Exit(status)
}

// proxyOf serves https with the certificates given, chosen by the name that
// is asked for, as Caddy does: a name it has no certificate for ends the
// handshake. It answers every request with the status given.
func proxyOf(t *testing.T, status int, certificates map[string]tls.Certificate) string {
	t.Helper()
	listener, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		GetCertificate: func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
			if cert, has := certificates[hello.ServerName]; has {
				return &cert, nil
			}
			return nil, fmt.Errorf("no certificate for %s", hello.ServerName)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	return listener.Addr().String()
}

// The same test a browser makes: the certificate must be for the name, valid
// now, and signed by an authority that the machine trusts.
func TestSiteChecksTheCertificate(t *testing.T) {
	other := newAuthority(t, "an authority nobody trusts")
	address := proxyOf(t, 404, map[string]tls.Certificate{
		"good.example.com":    trusted.issue(t, "good.example.com", 4*time.Hour),
		"expired.example.com": trusted.issue(t, "expired.example.com", time.Hour),
		"renamed.example.com": trusted.issue(t, "another.example.com", 4*time.Hour),
		"private.example.com": other.issue(t, "private.example.com", 4*time.Hour),
	})
	tests := []struct {
		host    string
		status  int
		problem string
	}{
		// Any HTTP answer will do: the app decides what "/" is.
		{host: "good.example.com", status: 404},
		{host: "expired.example.com", problem: "the certificate for expired.example.com has expired, or is not valid yet."},
		{host: "renamed.example.com", problem: "the proxy's certificate is not for renamed.example.com: "},
		{host: "private.example.com", problem: "the certificate for private.example.com is signed by an authority that this machine does not trust"},
		{host: "unknown.example.com", problem: "the proxy has no certificate for unknown.example.com (it ended the TLS handshake: internal error)."},
	}
	for _, tt := range tests {
		status, problem := Site(address, tt.host, true)
		if status != tt.status || !strings.HasPrefix(problem, tt.problem) || (tt.problem == "") != (problem == "") {
			t.Errorf("%s: status %d, problem %q; want status %d, problem %q", tt.host, status, problem, tt.status, tt.problem)
		}
	}
}

// Over plain http the answer's status is all there is, and the hostname is
// the one that was asked for, whatever the address.
func TestSiteOverHTTP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{ErrorLog: log.New(io.Discard, "", 0), Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Host {
		case "plain.example.com":
			w.WriteHeader(204)
		case "aborted.example.com":
			// The connection is ended without an answer, as Caddy's
			// "abort" ends it.
			panic(http.ErrAbortHandler)
		default:
			w.WriteHeader(403)
		}
	})}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })
	address := listener.Addr().String()

	if status, problem := Site(address, "plain.example.com", false); status != 204 || problem != "" {
		t.Errorf("a site: status %d, problem %q", status, problem)
	}
	if status, problem := Site(address, "nobody.example.com", false); status != 403 || problem != "" {
		t.Errorf("a hostname that no site has: status %d, problem %q", status, problem)
	}
	if status, problem := Site(address, "aborted.example.com", false); status != Closed || problem != "the proxy gave no HTTP answer: EOF." {
		t.Errorf("a site that ends the connection: status %d, problem %q", status, problem)
	}
	// Something that is not a web server.
	if _, problem := Site(address, "plain.example.com", true); !strings.HasPrefix(problem, "no TLS connection for plain.example.com: ") {
		t.Errorf("https asked of a plain server: %q", problem)
	}
	server.Close()
	if status, problem := Site(address, "plain.example.com", false); status != 0 || problem != "the proxy does not accept a connection on "+address+": connection refused." {
		t.Errorf("nothing listens: status %d, problem %q", status, problem)
	}
}

func TestLocalRouteAddress(t *testing.T) {
	prefix := func(cidr string) net.Addr {
		ip, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		n.IP = ip
		return n
	}
	v4, v6 := prefix("100.64.0.2/24"), prefix("fd7a:115c:a1e0::2/128")
	if addr := tailAddress([]net.Addr{v6, v4}); addr != "100.64.0.2" {
		t.Fatal(addr)
	}
	if addr := tailAddress([]net.Addr{v6}); addr != "fd7a:115c:a1e0::2" {
		t.Fatal(addr)
	}
	if addr := tailAddress([]net.Addr{prefix("192.0.2.1/32"), prefix("127.0.0.1/8")}); addr != "" {
		t.Fatalf("unexpected private fallback %q", addr)
	}
}
