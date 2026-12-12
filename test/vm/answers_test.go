//go:build vm

package vm

import (
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/Sheraff/hive/internal/testkit"
)

// squatScript is a process that has left its container: it opens the sockets it is
// told to and answers on them, as the zone's user on the machine's own
// network. Its first line says how each bind went.
//
//	squat <tcp|udp|sctp>:<address>:<port>...
const squatScript = `#!/usr/bin/python3
import errno, socket, sys, threading, time
kept, said = [], []
for spec in sys.argv[1:]:
    kind, rest = spec.split(":", 1)
    address, port = rest.rsplit(":", 1)
    family = socket.AF_INET6 if address.startswith("[") else socket.AF_INET
    if kind == "sctp":
        s = socket.socket(family, socket.SOCK_STREAM, socket.IPPROTO_SCTP)
    else:
        s = socket.socket(family, socket.SOCK_STREAM if kind == "tcp" else socket.SOCK_DGRAM)
    s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    try:
        s.bind((address.strip("[]"), int(port)))
        if kind != "udp":
            s.listen(8)
        kept.append((kind, s))
        said.append(spec + "=bound")
    except OSError as e:
        said.append(spec + "=" + errno.errorcode.get(e.errno, str(e.errno)))
print(" ".join(said), flush=True)
def tcp(s):
    while True:
        c, _ = s.accept()
        try:
            c.recv(4096)
            c.sendall(b"HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\n\r\nsquatter\n")
        except OSError:
            pass
        c.close()
def udp(s):
    while True:
        _, peer = s.recvfrom(4096)
        try:
            s.sendto(b"squatter\n", peer)
        except OSError:
            pass
for kind, s in kept:
    threading.Thread(target=udp if kind == "udp" else tcp, args=(s,), daemon=True).start()
while True:
    time.sleep(3600)
`

// askScript is someone who comes to a port, and one word for how that went:
// "squatter" when the process above answered, "silent" when nothing came
// back in a second, "refused" when nothing listens.
//
//	ask <tcp|udp|sctp> <address> <port>
const askScript = `#!/usr/bin/python3
import socket, sys
kind, address, port = sys.argv[1], sys.argv[2], int(sys.argv[3])
family = socket.AF_INET6 if ":" in address else socket.AF_INET
if kind == "sctp":
    s = socket.socket(family, socket.SOCK_STREAM, socket.IPPROTO_SCTP)
else:
    s = socket.socket(family, socket.SOCK_STREAM if kind == "tcp" else socket.SOCK_DGRAM)
s.settimeout(1)
try:
    s.connect((address, port))
    s.sendall(b"GET /hostname HTTP/1.0\r\n\r\n")
    answer = s.recv(4096).decode(errors="replace").split("\r\n\r\n")[-1].strip()
    print(answer if answer == "squatter" else "other-answer")
except socket.timeout:
    print("silent")
except ConnectionRefusedError:
    print("refused")
except OSError as e:
    print("error:", e.strerror)
`

// A zone answers from its own ports only: the second wall of the zones'
// table, tried with a process of the zone alpha's user outside any
// container.
//
// Nothing refuses such a process a bind: it has every port that is free.
//
// What is shown:
//   - alpha's process takes the port of the zone beta's app while that app is
//     stopped: the web proxy gets no connection there, so a request for the
//     app's hostname is not answered by alpha's process;
//   - the app then does not start, for as long as its port is held. That is
//     what the wall leaves: it cannot refuse a bind;
//   - a listener of alpha's on every address, on ports that are not alpha's
//     (in another zone's block, below 10000, above 32767), is reached by
//     nobody from another machine, over IPv4 and IPv6, TCP and UDP, apart
//     from UDP on a port of 32768 to 60999, the table's one exception;
//   - a listener of alpha's on a port of its own block answers on all four,
//     alpha's app answers through the proxy, and beta's open port answers;
//   - over SCTP, which no app is published over, a listener of alpha's is
//     reached by nobody, on a port of alpha's own block as on another. (The
//     step loads the kernel's module for SCTP itself, so that it does not
//     turn on who may have it loaded.)
//   - hive check holds, with its own test of the wall for each zone, and
//     says so when the wall is taken out of the loaded table.
func answers(t *testing.T, m *machine) {
	m.must(t, "cat >/usr/local/bin/squat <<'SQUAT'\n"+squatScript+"SQUAT\ncat >/usr/local/bin/ask <<'ASK'\n"+askScript+"ASK\nchmod 755 /usr/local/bin/squat /usr/local/bin/ask")
	const visitor6, machine6 = "fd00:77::2", "fd00:77::1"
	out := m.must(t, asOwner+visitor+`
ip -6 addr add `+machine6+`/64 dev hv-out nodad && ip -n visitor -6 addr add `+visitor6+`/64 dev hv-in nodad
trap 'pkill -f /usr/local/bin/squat; kill $listener 2>/dev/null; ip netns del visitor' EXIT
counters() { nft list chain inet hive_zones answers | grep -o 'counter packets [0-9]*' | tr '\n' ' '; }
site() { echo "$(curl -sk -m 10 -o /root/site.body -w '%{http_code}' --resolve site.hive.test:443:127.0.0.1 https://site.hive.test/hostname) $(head -c 40 /root/site.body | tr -d '\n')"; }
echo "site-before $(site)"

modprobe sctp
in-zone beta systemctl --user stop site.service
rm -f /root/squat.txt
in-zone alpha /usr/local/bin/squat tcp:127.0.0.1:20100 'tcp:[::]:20150' 'udp:[::]:20150' 'tcp:[::]:9999' 'udp:[::]:9999' \
	'tcp:[::]:40000' 'udp:[::]:40000' 'tcp:[::]:20050' 'udp:[::]:20050' 'sctp:[::]:20151' 'sctp:[::]:20051' >/root/squat.txt 2>&1 &
for try in $(seq 1 50); do [ -s /root/squat.txt ] && break; sleep 0.1; done
echo "bound $(head -n 1 /root/squat.txt)"
before=$(counters)

echo "site-squatted $(site)"
echo "port-squatted $(ask tcp 127.0.0.1 20100)"
for address in `+visitorNet+`.1 `+machine6+`; do
	for port in 20150 9999 40000 20050; do
		echo "visitor $address $port $(visitor ask tcp $address $port) $(visitor ask udp $address $port)"
	done
	echo "visitor-sctp $address $(visitor ask sctp $address 20151) $(visitor ask sctp $address 20051)"
done
echo "own-app $(curl -sk -m 5 -o /dev/null -w '%{http_code}' --resolve web.hive.test:443:127.0.0.1 https://web.hive.test/hostname) $(curl -s -m 5 -o /dev/null -w '%{http_code}' http://127.0.0.1:20000/hostname)"
echo "counters|$before|$(counters)"

in-zone beta systemctl --user start site.service >/dev/null 2>&1
echo "site-start $?"
sleep 3
echo "site-status $(owner hive status | grep ' site ')"
echo "site-held $(site)"
pkill -f /usr/local/bin/squat
# systemd has just given the unit up after five starts in a second, and
# refuses another start for ten seconds unless it is told to forget them.
in-zone beta systemctl --user reset-failed site.service
echo "site-restart $(owner hive restart --app site 2>&1 | sed -n 1p)"
echo "site-after $(site)"
echo "open-port $(visitor ask tcp `+visitorNet+`.1 `+strconv.Itoa(openPortNumber)+`) $(visitor ask tcp `+machine6+` `+strconv.Itoa(openPortNumber)+`)"
`)
	t.Log("a process of the zone alpha's user, outside any container:\n" + out)

	var bound string
	for line := range strings.SplitSeq(out, "\n") {
		if rest, found := strings.CutPrefix(line, "bound "); found {
			bound = rest
		}
	}
	if specs := strings.Fields(bound); len(specs) != 11 || strings.Count(bound, "=bound") != 11 {
		t.Fatalf("the process of alpha's user could not open its sockets, so nothing below would show the table at work: %q", bound)
	}
	testkit.Wants(t, "the port of beta's app, held by alpha's process", out,
		// The app answers before, and after its port is free again.
		"site-before 200 ", "site-after 200 ",
		// The proxy gets no connection to alpha's process, and says so; a
		// connection from the machine itself gets none either.
		"site-squatted 502 \n", "port-squatted silent\n",
		// The app does not start while its port is held, and the proxy
		// still has nobody to pass the request to.
		"site-start 1\n", "site-held 502 \n",
		"site-restart RESTARTED   beta/site   Running and healthy after ")
	for _, address := range []string{visitorNet + ".1", machine6} {
		testkit.Wants(t, "a visitor at "+address, out,
			// Not alpha's ports: nobody is answered over TCP, whatever the
			// port, nor over UDP outside the ports 32768 to 60999.
			fmt.Sprintf("visitor %s 20150 silent silent\n", address),
			fmt.Sprintf("visitor %s 9999 silent silent\n", address),
			fmt.Sprintf("visitor %s 40000 silent squatter\n", address),
			// A port of alpha's own block.
			fmt.Sprintf("visitor %s 20050 squatter squatter\n", address),
			// SCTP: on no port, alpha's own block included.
			fmt.Sprintf("visitor-sctp %s silent silent\n", address))
	}
	testkit.Wants(t, "what is the zones' own", out, "own-app 200 200\n", "open-port other-answer other-answer")
	for line := range strings.SplitSeq(out, "\n") {
		fields := strings.Split(line, "|")
		if len(fields) != 3 || fields[0] != "counters" {
			continue
		}
		before, after := counterForm.FindAllStringSubmatch(fields[1], -1), counterForm.FindAllStringSubmatch(fields[2], -1)
		if len(before) != 3 || len(after) != 3 {
			t.Fatalf("the chain \"answers\" does not have the 3 counters this test knows:\n%s", fields[2])
		}
		for i, rule := range []string{"TCP", "UDP", "SCTP, UDP-Lite and DCCP"} {
			was, _ := strconv.Atoi(before[i][1])
			is, _ := strconv.Atoi(after[i][1])
			if is <= was {
				t.Errorf("the counter of the rule for %s went from %d to %d: something else kept the answers back", rule, was, is)
			}
			t.Logf("the rule for %s dropped %d packets", rule, is-was)
		}
	}
	m.healthy(t, "beta", "site")
	m.active(t, "after the port of site was free again", 0, "beta/site")

	// hive check tries the wall itself in every zone, and holds.
	const line = "as the zone's user, a listener on a port that is not the zone's gets no connection: the zones' table drops its answer (listen/127.0.0.1/"
	out, status := m.sh(asOwner + `owner hive check`)
	if status != 0 {
		t.Errorf("hive check: status %d\n%s", status, out)
	}
	testkit.Wants(t, "hive check", out, "ok    alpha: "+line+"61000)\n", "ok    beta: "+line+"61001)\n", " checks, all hold.")

	// Without the chain's rules in the table that is loaded, it says so; the
	// table loaded again from its file, it holds, and no zone was stopped
	// for it.
	web := m.started(t, "alpha", "web")
	out, status = m.sh(asOwner + `nft flush chain inet hive_zones answers; owner hive check; status=$?; systemctl reload hive-zones-firewall.service; exit $status`)
	if status != 1 {
		t.Errorf("hive check without the rules of the chain \"answers\": status %d, want 1\n%s", status, out)
	}
	testkit.Wants(t, "hive check without the rules of the chain \"answers\"", out,
		"FAIL  alpha: "+line+"61000)\n      A CONNECTION WAS MADE to a listener of the zone's user on port 61000, which is not a port of the zone: the listener says reached, and the knock from hive's service open. See: sudo nft list table inet hive_zones\n",
		"FAIL  beta: "+line+"61001)\n", " checks, 2 FAILED.")
	out, status = m.sh(asOwner + `owner hive check`)
	if status != 0 {
		t.Errorf("hive check with the table loaded again: status %d\n%s", status, out)
	}
	if now := m.started(t, "alpha", "web"); now != web {
		t.Error("loading the table again restarted a container of the zone alpha")
	}
}
