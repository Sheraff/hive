"""Acceptance checks run inside the throwaway Debian guest, before and after reboot."""
import json
from pathlib import Path
import subprocess
import sys
import time

SITE = "dashboard.home.example.com"
FOLDER = Path("/srv/hive-status")


def run(*args, expected=0, timeout=90):
    result = subprocess.run(args, stdin=subprocess.DEVNULL, capture_output=True,
                            text=True, timeout=timeout)
    if result.returncode != expected:
        raise RuntimeError(f"{args} returned {result.returncode}\n{result.stdout[-700:]}\n{result.stderr[-300:]}")
    return result.stdout.strip()


def hive(*args):
    return run("runuser", "-u", "owner", "--", "hive", *args)


def request(path="/api/snapshot", *options, status=200, starting=False):
    response = run("ip", "netns", "exec", "tail", "curl", "--max-time", "5", "-sS",
                   "--resolve", SITE + ":443:100.64.0.2", *options,
                   "-w", "%{http_code}", "https://" + SITE + path)
    if starting and response[-3:] == "502":
        raise RuntimeError("Caddy is up before the viewer")
    assert response[-3:] == str(status), (path, response[-3:])
    return response[:-3]


def snapshot():
    return json.loads(request())["sources"]


def ingress():
    assert "Service status" in request("/")
    assert "api/snapshot" in request("/app.js")
    assert "font" in request("/style.css")
    for path in ["/metrics", "/api/series", "/api/snapshot?app=web", "/hive.json",
                 "/internal/health", "/v1/status", "/v1/restart"]:
        request(path, status=404)
    request("/api/snapshot", "-X", "POST", status=405)
    request("/api/snapshot", "-H", "Origin: https://unrelated.example.com", status=403)
    assert run("curl", "-sS", "-o", "/dev/null", "-w", "%{http_code}",
               "http://127.0.0.1:20500/api/snapshot") == "403"
    for peer, addr in [("lan", "192.168.77.2"), ("outside", "198.51.100.2")]:
        run("ip", "netns", "exec", peer, "curl", "--http1.1", "--max-time", "5", "-sS",
            "--resolve", SITE + ":443:" + addr, "https://" + SITE + "/api/snapshot", expected=52)
        assert run("ip", "netns", "exec", peer, "probe", addr, "20500") == "refused"
    assert run("ip", "netns", "exec", "lan", "probe", "100.64.0.2", "443") == "timeout"
    print("Private HTTPS, asset paths, HTTP restrictions and simulated LAN/outside checked")


def access():
    hive("shell", "--app", "dashboard", "--", "sh", "-ec", """
        test ! -e /run/hive/hive.sock
        test ! -e /run/systemd/private
        test ! -e /run/dbus/system_bus_socket
        test -r /status/hive.json
        if touch /status/probe; then exit 1; fi
        if echo invalid >> /status/hive.json; then exit 1; fi
    """)
    view = "/var/lib/hive/folders/dashboard/status"
    run("in-zone", "monitoring", "sh", "-ec", """
        test ! -e /run/hive/hive.sock
        test ! -w "$1"
        test ! -r /srv/hive-status/hive.json
    """, "sh", view)
    run("in-zone", "visitor", "sh", "-ec", """
        test ! -r "$1/hive.json"
        test ! -r /srv/hive-status/hive.json
    """, "sh", view)
    for addr, port in [("127.0.0.1", "20500"), ("100.64.0.2", "443")]:
        assert run("in-zone", "visitor", "probe", addr, port) == "prohibited"
    print("Read-only folder, no host control sockets, second zone isolation checked")


def healthy(data):
    assert all(data[key]["status"] == "fresh" for key in ("host", "hive")), data
    apps = {row["name"]: row for row in data["hive"]["rows"]}
    assert set(apps) == {"web", "dashboard"}
    for row in apps.values():
        assert row["state"] == "running" and row["health"] == "healthy", row
        assert set(row) == {"name", "zone", "state", "health", "restarts", "memoryBytes"}
    units = {row["name"]: row["state"] for row in data["host"]["rows"]}
    assert units == {"ssh.service": "active", "caddy.service": "active",
                     "hive-update.timer": "active"}, units


def collect():
    run("systemctl", "start", "hive-status.service")
    return snapshot()


def before():
    assert all(v["status"] == "unavailable" for v in snapshot().values())
    ingress()
    first = collect()
    healthy(first)
    access()
    old = (FOLDER / "hive.json").stat().st_ino
    run("in-zone", "visitor", "systemctl", "--user", "stop", "web.service")
    stopped = collect()
    assert (FOLDER / "hive.json").stat().st_ino != old
    assert stopped["hive"]["status"] == "fresh"
    assert any(r["name"] == "web" and r["state"] == "stopped" for r in stopped["hive"]["rows"])
    run("in-zone", "visitor", "systemctl", "--user", "start", "web.service")
    good = collect()
    healthy(good)
    # No Hive command works in this interval. Both Caddy and the viewer must
    # keep answering, and a change to an unrelated unit must still appear.
    run("systemctl", "stop", "hive-update.timer", "hive.socket", "hive.service")
    partial = collect()
    assert partial["hive"] == {**good["hive"], "status": "stale"}, partial
    assert partial["host"]["status"] == "fresh"
    assert any(r["name"] == "hive-update.timer" and r["state"] == "inactive"
               for r in partial["host"]["rows"])
    # Backdate only the synthetic sample instead of sleeping through the TTL.
    path = FOLDER / "hive.json"
    old = json.loads(path.read_text())
    old["observedAt"] -= 91
    path.write_text(json.dumps(old))
    expired = snapshot()["hive"]
    assert expired["status"] == "expired" and expired["rows"] == []
    path.write_text("invalid")
    assert snapshot()["hive"]["status"] == "unavailable"
    run("systemctl", "start", "hive.socket", "hive-update.timer")
    healthy(collect())
    print("Stopped app, Hive outage, independent host data, expiry, corruption and recovery checked")
    run("systemctl", "enable", "--now", "hive-status.timer")


def after():
    boot = int(next(line.split()[1] for line in Path("/proc/stat").read_text().splitlines()
                    if line.startswith("btime ")))
    deadline = time.monotonic() + 90
    while time.monotonic() < deadline:
        try:
            data = json.loads(request(starting=True))["sources"]
        except RuntimeError:
            time.sleep(1)
            continue
        if all((v["observedAt"] or 0) >= boot and v["status"] == "fresh" for v in data.values()) and all(
                row["state"] == "running" and row["health"] == "healthy" for row in data["hive"]["rows"]):
            healthy(data)
            break
        time.sleep(1)
    else:
        raise RuntimeError("No complete fresh observations after reboot")
    access()
    ingress()
    # Confirm the recurring timer refreshes both files without any HTTP
    # request or manual invocation triggering a new collection.
    for _ in range(25):
        time.sleep(1)
        if all(json.loads((FOLDER / (key + ".json")).read_text())["observedAt"] > old["observedAt"]
               for key, old in data.items()):
            break
    else:
        raise RuntimeError("No second automatic collection")
    healthy(snapshot())
    print(hive("check").splitlines()[-1])
    assert "Nothing to change." in hive("apply", "--all", "--dry-run")
    print("PASS: private dashboard and collector recovered after reboot")


if __name__ == "__main__":
    if not __debug__ or not Path("/root/example/vm/check.py").is_file():
        sys.exit("Run the example via test-vm.sh")
    {"before": before, "after": after}[sys.argv[1]]()
