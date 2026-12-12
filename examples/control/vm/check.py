"""Destructive test of disposable fixtures only. Run through test-vm.sh."""
import json
from pathlib import Path
import select
import subprocess
import sys
import time

HERE = Path(__file__).parent
CLIENT = (HERE / "caller.py").read_text()
HIVE = ["runuser", "-u", "owner", "--", "hive"]
TARGET = "demo-target.service"
OTHER = "demo-neighbor.service"
HOST_REQUEST = "restart " + TARGET
POLICY = Path("/etc/demo-control.allow")
NATIVE = "POST /v1/restart?app=web"
ZONE = Path("/srv/hive/zones/monitoring")


def run(*args, expected=0):
    p = subprocess.run(args, text=True, stdin=subprocess.DEVNULL,
                       capture_output=True, timeout=150)
    if p.returncode != expected:
        raise RuntimeError(f"{args[:6]} returned {p.returncode}\n{p.stdout[-800:]}\n{p.stderr[-500:]}")
    return p.stdout.strip()


def caller(app, kind, message):
    return [*HIVE, "shell", "--app", app, "--", "python", "-c", CLIENT, kind, message]


def ask(app, kind, message, want, while_open=None):
    cmd = caller(app, kind, message)
    if while_open is None:
        result = run(*cmd)
    else:
        with subprocess.Popen([*cmd, "hold"], text=True, stdin=subprocess.PIPE,
                              stdout=subprocess.PIPE) as p:
            try:
                assert select.select([p.stdout], [], [], 12)[0] and p.stdout.readline().strip() == "ready"
                while_open()
                result = p.communicate("go\n", timeout=50)[0].strip()
                assert p.returncode == 0
            finally:
                if p.poll() is None:
                    p.kill()
    assert result == want, (app, kind, message, result, want)


def invocation(unit, zone=None):
    cmd = ["in-zone", zone, "systemctl", "--user"] if zone else ["systemctl"]
    value = run(*cmd, "show", unit, "-p", "InvocationID", "--value")
    assert len(value) == 32
    return value


def host():
    old, other = invocation(TARGET), invocation(OTHER)
    # Even the broker itself must lack adjacent rights.
    for verb, unit in [("stop", TARGET), ("restart", OTHER)]:
        run("runuser", "-u", "demo-broker", "--", "systemctl", "--no-ask-password",
            verb, unit, expected=4)
    ask("dashboard", "host", HOST_REQUEST, "denied")
    POLICY.write_text("monitoring\n")
    ask("outsider", "host", HOST_REQUEST, "denied")
    for message in ["stop " + TARGET, "restart " + OTHER, HOST_REQUEST + " extra"]:
        ask("dashboard", "host", message, "denied")
    assert invocation(TARGET) == old
    ask("dashboard", "host", HOST_REQUEST, "done")
    current = invocation(TARGET)
    assert current != old
    ask("dashboard", "host", HOST_REQUEST, "busy")
    ask("peer", "host", HOST_REQUEST, "busy")
    ask("dashboard", "host", HOST_REQUEST, "denied", POLICY.unlink)
    assert invocation(TARGET) == current and invocation(OTHER) == other
    POLICY.write_text("monitoring\n")
    print("Host service changed once. Peer shared the grant. Wrong caller, verb, target and revoked request denied.")


def network():
    # Simulated LAN device, with no route to a physical device.
    run("systemd-run", "--quiet", "--unit=demo-light", "ip", "netns", "exec", "lan",
        "python3", str(HERE.resolve() / "device.py"))
    for _ in range(30):
        if run("probe", "192.168.77.3", "8080") == "open":
            break
        time.sleep(0.2)
    else:
        raise RuntimeError("Simulated LAN device did not start")
    ask("dashboard", "device", "light on", "blocked")
    uid = run("id", "-u", "hive-monitoring")
    run("nft", "insert", "rule", "inet", "hive_zones", "zones", "meta", "skuid", uid,
        "ip", "daddr", "192.168.77.3", "tcp", "dport", "8080", "counter", "accept")
    rules = json.loads(run("nft", "-j", "list", "chain", "inet", "hive_zones", "zones"))
    handle, = [str(x["rule"]["handle"]) for x in rules["nftables"]
               if "rule" in x and "192.168.77.3" in json.dumps(x)]
    state = Path("/run/demo-light")
    ask("outsider", "device", "light on", "blocked")
    ask("peer", "device", "light off", "accepted")
    assert state.read_text() == "light off\n"

    def revoke():
        assert state.read_text() == "light on\n"
        run("nft", "delete", "rule", "inet", "hive_zones", "zones", "handle", handle)

    ask("dashboard", "device", "light on,light off", "accepted", revoke)
    assert state.read_text() == "light off\n"
    ask("dashboard", "device", "light on", "blocked")
    print("One port allowed both actions and both zone peers. Existing session survived withdrawal, new connections blocked.")


def grant(target):
    for app in ("dashboard", "peer"):
        folder = ZONE / app
        unit = folder / (app + ".container")
        mount = "Volume=/run/hive:/run/hive:ro\n"
        text = unit.read_text()
        if mount not in text:
            unit.write_text(text.replace("[Container]\n", "[Container]\n" + mount))
        config = folder / "hive.conf"
        before = config.read_text().split("[rights]")[0] if config.exists() else ""
        config.write_text(before + "[rights]\nmay = restart:" + target + "\n")
    run("chown", "-R", "owner:owner", str(ZONE))
    assert "restart web" in run(*HIVE, "apply", "--all", "--dry-run")
    run(*HIVE, "apply", "--all")


def native():
    run(*HIVE, "shell", "--app", "dashboard", "--", "test", "!", "-S", "/run/hive/hive.sock")
    grant("visitor/web")
    run(*HIVE, "shell", "--app", "outsider", "--", "test", "!", "-S", "/run/hive/hive.sock")
    old, other = invocation("web.service", "visitor"), invocation("outsider.service", "visitor")
    for message in ["POST /v1/restart?app=outsider", NATIVE + "&app=outsider",
                    "POST /v1/restart/result?app=web", "POST /v2/update/app?app=web",
                    "POST /v2/update/signal?app=web", "GET /v1/status", "GET /v1/logs?app=web",
                    "POST /v1/shell?app=web", "POST /v2/apply?intent=all", "POST /v2/preview?intent=all"]:
        ask("dashboard", "hive", message, "403")
    assert invocation("web.service", "visitor") == old
    ask("dashboard", "hive", NATIVE, "204")
    current = invocation("web.service", "visitor")
    assert current != old
    ask("peer", "hive", NATIVE, "429")
    assert invocation("web.service", "visitor") == current
    # Change just the target zone to revoke the existing operation without
    # removing the socket, restarting either client or closing its connection.
    ask("dashboard", "hive", NATIVE, "403", lambda: grant("wrong/web"))
    ask("peer", "hive", NATIVE, "403")
    assert invocation("web.service", "visitor") == current
    assert invocation("outsider.service", "visitor") == other
    grant("visitor/web")
    print("Hive restarted only visitor/web. Other operations denied. Withdrawal held on the same connection.")


def after():
    for _ in range(60):
        if run("systemctl", "show", "demo-target", "-p", "ActiveState", "--value") == "active":
            data = json.loads(run(*HIVE, "status", "--json"))
            apps = [a for z in data["zones"] for a in z["apps"]]
            if len(apps) == 4 and all(a["state"] == "running" for a in apps):
                break
        time.sleep(1)
    else:
        raise RuntimeError("Test services did not start")
    for kind, message, unit, zone, expected in [
        ("host", HOST_REQUEST, TARGET, None, "done"),
        ("hive", NATIVE, "web.service", "visitor", "204"),
    ]:
        old = invocation(unit, zone)
        ask("peer", kind, message, expected)
        assert invocation(unit, zone) != old
    ask("outsider", "host", HOST_REQUEST, "denied")
    ask("dashboard", "device", "light on", "blocked")
    print(run(*HIVE, "check").splitlines()[-1])
    assert "Nothing to change." in run(*HIVE, "apply", "--all", "--dry-run")
    print("PASS: both delegated actions work from a same-zone peer after reboot")


if __name__ == "__main__":
    if not __debug__ or not Path("/root/example/control/vm/check.py").is_file():
        sys.exit("Use test-vm.sh")
    if sys.argv[1] == "before":
        network()
        host()
        native()
    elif sys.argv[1] == "after":
        after()
    else:
        sys.exit("Unknown phase")
