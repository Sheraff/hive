package probe

import (
	"bytes"
	"net"
	"path/filepath"
	"reflect"
	"strconv"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// What can be tried without a firewall: a port that listens, one that does
// not, and a path. "prohibited", the firewall's own answer, is tried for
// real in the test machine (test/vm).
func TestTry(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listener.Addr().(*net.TCPAddr).Port
	if got := Try(TCP("127.0.0.1", port)); got != Open {
		t.Errorf("a port that listens: %s", got)
	}
	listener.Close()
	if got := Try(TCP("127.0.0.1", port)); got != Refused {
		t.Errorf("a port where nothing listens: %s", got)
	}
	packets, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	// TCP and UDP have separate port spaces. A TCP listener tells us
	// nothing about the UDP port with the same number.
	udp := UDP("127.0.0.1", packets.LocalAddr().(*net.UDPAddr).Port)
	if got := Try(udp); got != Silent {
		t.Errorf("a UDP port that takes packets and says nothing: %s", got)
	}
	if err := packets.Close(); err != nil {
		t.Fatal(err)
	}
	if got := Try(udp); got != Refused {
		t.Errorf("a UDP port where nothing listens: %s", got)
	}

	dir := t.TempDir()
	if got := Try(Path(dir)); got != Present {
		t.Errorf("a folder that is there: %s", got)
	}
	if got := Try(Path(filepath.Join(dir, "none"))); got != Absent {
		t.Errorf("a path that is not there: %s", got)
	}
	if got := Try(DNS("localhost")); got != Resolved {
		t.Errorf("localhost: %s", got)
	}
	for _, target := range []string{"", "tcp", "tcp/127.0.0.1", "ping/127.0.0.1"} {
		if got := Try(target); len(got) < 6 || got[:6] != "error:" {
			t.Errorf("the target %q gave %q", target, got)
		}
	}
}

// A listener without a firewall: a knock gets its connection, and the
// listener says so. That nobody gets one on a port that is not the zone's,
// and what a knock says then ("timeout"), is tried for real in the test
// machine (test/vm).
func TestListenAndKnock(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := taken.Addr().(*net.TCPAddr).Port
	if got := Try(Listen("127.0.0.1", port)); len(got) < 6 || got[:6] != "error:" {
		t.Errorf("a listener on a port that is taken: %s", got)
	}
	taken.Close()

	if got := Knock("127.0.0.1", port); got != Refused {
		t.Errorf("a knock where nothing listens: %s", got)
	}
	began := time.Now()
	if got := Try(Listen("127.0.0.1", port)); got != Unreached {
		t.Errorf("a listener that nobody knocks at: %s", got)
	}
	if took := time.Since(began); took < listenWait || took > listenWait+time.Second {
		t.Errorf("the listener waited %s, want %s", took, listenWait)
	}

	said := make(chan string)
	go func() { said <- Try(Listen("127.0.0.1", port)) }()
	knock := Refused
	for deadline := time.Now().Add(5 * time.Second); knock == Refused && time.Now().Before(deadline); {
		knock = Knock("127.0.0.1", port)
	}
	if got := <-said; knock != Open || got != Reached {
		t.Errorf("a knock at a listener: the knock says %s and the listener %s", knock, got)
	}
}

func TestRunAndParse(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	open := TCP("127.0.0.1", listener.Addr().(*net.TCPAddr).Port)
	absent := Path(filepath.Join(t.TempDir(), "none"))
	var out bytes.Buffer
	Run(&out, []string{absent, open})
	if want := absent + " absent\n" + open + " open\n"; out.String() != want {
		t.Errorf("got %q, want %q", out.String(), want)
	}
	if got := Parse(out.String()); !reflect.DeepEqual(got, map[string]string{absent: Absent, open: Open}) {
		t.Errorf("read back as %v", got)
	}
}

func TestStaggerIPProbes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		targets := []string{
			TCP("127.0.0.1", 22), UDP("::1", 22), Path("/run/hive"),
			TCP("192.0.2.1", 80), UDP("2001:db8::1", 22),
			DNS("example.org"), TCP("example.org", 443), Listen("127.0.0.1", 61000),
		}
		want := map[string]time.Duration{
			targets[1]: 16 * time.Millisecond,
			targets[3]: 32 * time.Millisecond,
			targets[4]: 48 * time.Millisecond,
		}
		began := time.Now()
		got := run(targets, func(target string) string {
			if at := time.Since(began); at != want[target] {
				t.Errorf("%s started after %s, want %s", target, at, want[target])
			}
			if target == targets[0] {
				time.Sleep(patience) // A slow first attempt must not hold up the others.
			}
			return target
		})
		if !reflect.DeepEqual(got, targets) || time.Since(began) != patience {
			t.Errorf("results %v after %s", got, time.Since(began))
		}
	})
}

func TestProhibitedRequiresPromptRejection(t *testing.T) {
	for _, err := range []error{syscall.EHOSTUNREACH, syscall.EACCES, syscall.EPERM} {
		if verdict(err, time.Second-time.Nanosecond) != Prohibited || verdict(err, time.Second) != Unreachable {
			t.Errorf("wrong rejection timing for %v", err)
		}
	}
	if verdict(syscall.ENETUNREACH, 0) != Unreachable {
		t.Error("a missing route is not a firewall rejection")
	}
}

func TestTargets(t *testing.T) {
	for got, want := range map[string]string{
		TCP("192.0.2.1", 22):       "tcp/192.0.2.1/22",
		UDP("::1", 53):             "udp/::1/" + strconv.Itoa(53),
		DNS("example.org"):         "dns/example.org",
		Path("/run/hive"):          "path//run/hive",
		Listen("127.0.0.1", 61000): "listen/127.0.0.1/61000",
	} {
		if got != want {
			t.Errorf("got %q, want %q", got, want)
		}
	}
}
