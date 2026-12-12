"""Integration checks inside the disposable guest. No real credentials or peers."""
import json
from pathlib import Path
import subprocess
import sys
import time
from urllib.request import Request, urlopen

WORKER = "automation-worker"
SITE = "inngest-automation.home.example.com"


def run(*args, expected=0, timeout=300):
    result = subprocess.run(args, text=True, stdin=subprocess.DEVNULL,
                            capture_output=True, timeout=timeout)
    if result.returncode != expected:
        raise RuntimeError(f"{args} returned {result.returncode}, expected {expected}\n"
                           f"{result.stdout[-1200:]}\n{result.stderr[-400:]}")
    return result.stdout.strip()


def hive(*args, **kwargs):
    return run("runuser", "-u", "owner", "--", "hive", *args, **kwargs)


def worker(*args):
    return json.loads(hive("shell", "--app", WORKER, "--", "node", "cli.mjs", *args, timeout=12))


def wait(job_id, state="completed", timeout=180):
    end = time.monotonic() + timeout
    while time.monotonic() < end:
        try:
            job = worker("status", job_id)
        except RuntimeError as err:
            # During restart the worker may be down or not have received the event yet.
            last = str(err)
        else:
            last = job
            if job["status"] == "failed":
                raise RuntimeError(job)
            if job["status"] == state:
                print(job)
                assert job["attempts"] >= 2
                if state in ("completed", "applying"):
                    assert job["effects"] == 1
                return job
        time.sleep(1)
    raise RuntimeError(f"{job_id} did not reach {state}: {last}")


def queue(job_id):
    # This producer can submit while the sole consumer is offline.
    key = Path("/root/event-key").read_text().strip()
    body = {"name": "hive/job.requested", "id": job_id,
            "data": {"id": job_id, "seconds": 2, "mode": "normal"}}
    request = Request("http://127.0.0.1:20400/e/" + key, json.dumps(body).encode(),
                      {"Content-Type": "application/json"})
    with urlopen(request, timeout=5) as response:
        assert json.load(response)["ids"]
    print("Accepted without a worker:", job_id)


def reachability():
    # The guest uses Caddy's local CA. Check TLS first so that a broken
    # certificate or an unreachable guest cannot count as a private site.
    for peer, addr in [("tail", "100.64.0.2"), ("lan", "192.168.77.2"),
                       ("outside", "198.51.100.2")]:
        cmd = ["ip", "netns", "exec", peer]
        for path in ["/", "/health"]:
            private = peer == "tail"
            code = run(*cmd, "curl", "-sS", "-m", "5", "--http1.1", "--resolve",
                       SITE + ":443:" + addr, "-o", "/dev/null", "-w", "%{http_code}",
                       "https://" + SITE + path, expected=0 if private else 52)
            assert code == ("200" if private else "000"), (peer, path, code)
        for port in ("20400", "8288", "8289", "50052", "50053", "6379", "3000"):
            assert run(*cmd, "probe", addr, port) == "refused", (peer, port)
    # A request routed to the tailnet address over the LAN must be dropped.
    assert run("ip", "netns", "exec", "lan", "probe", "100.64.0.2", "443") == "timeout"
    ip = run("in-zone", "automation", "podman", "inspect", "--format",
             "{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}", "automation-inngest")
    assert ip
    # Check the zone user's firewall as well as a request inside its app.
    for addr, port in [(ip, "8288"), (ip, "8289"), (ip, "50052"), (ip, "50053"),
                       ("127.0.0.1", "20400"), ("10.0.2.15", "20400"),
                       ("100.64.0.2", "443")]:
        assert run("in-zone", "visitor", "probe", addr, port) == "prohibited", (addr, port)
    hive("shell", "--app", "web", "--", "sh", "-ec", """
        command -v wget >/dev/null
        for address in inngest:8288 "$1:8288" 10.0.2.15:20400; do
            if wget -T 3 -q -O /dev/null "http://$address/health"; then exit 1; fi
        done
    """, "sh", ip)
    assert hive("shell", "--app", "automation-redis", "--", "redis-cli", "-s", "/socket/redis.sock",
                "CONFIG", "GET", "appendonly").splitlines()[-1] == "yes"
    hive("shell", "--app", "automation-inngest", "--", "test", "-s", "/data/main.db")
    print("Private HTTPS, direct ports, routed LAN, other zone, Redis AOF and SQLite checked")


def services():
    def automation(command):
        zones = json.loads(hive(command, "--json"))["zones"]
        return next(z["apps"] for z in zones if z["name"] == "automation")

    names = {WORKER, "automation-inngest", "automation-redis"}
    assert {a["name"] for a in automation("list")} == names
    deadline = time.monotonic() + 45
    while True:
        apps = automation("status")
        if {a["name"] for a in apps} == names and all(
            a["state"] == "running" and a["health"] == "healthy" and
            a["quadlet"] == "matching" for a in apps
        ):
            break
        if time.monotonic() >= deadline:
            raise AssertionError(apps)
        time.sleep(1)
    print("All three automation services are healthy and match their Quadlets")


def revision():
    app = json.loads(hive("status", "--app", WORKER, "--json"))["zones"][0]["apps"][0]
    assert app["state"] == "running" and app["health"] == "healthy"
    return app["detail"]["revision"]


def deploy():
    assert revision() == "first"
    # Make the two checks below deterministic.
    run("systemctl", "stop", "hive-update.timer")
    worker("submit", "deployment", "20")
    wait("deployment", "sleeping")
    run("bash", "vm/build.sh", "second")
    print(hive("release", "update", "--app", WORKER))
    assert revision() == "second"
    run("bash", "vm/build.sh", "broken")
    # The automatic path can fall back. An owner update is explicit
    # and would wait for a recovery decision on a failed startup.
    def check_worker(expected):
        report = json.loads(hive("release", "update", "--zone", "automation", "--json", expected=expected))
        apps = report["zones"][0]["apps"]
        return next(a["outcome"] for a in apps if a["app"] == WORKER)

    assert check_worker(1) == "rolled_back"
    assert revision() == "second"
    assert check_worker(0) == "rejected"
    assert revision() == "second"
    run("bash", "vm/build.sh", "second")
    run("systemctl", "start", "hive-update.timer")
    print("Worker replacement and rollback verified")
    wait("deployment")


def offline(suffix):
    worker("submit", "sleep-" + suffix, "20")
    wait("sleep-" + suffix, "sleeping")
    time.sleep(2)  # let the SDK acknowledge the sleep
    run("in-zone", "automation", "systemctl", "--user", "stop", WORKER + ".service")
    queue("queue-" + suffix)
    time.sleep(3)


def before():
    services()
    reachability()
    deploy()
    worker("submit", "replay", "2", "interrupt")
    assert wait("replay", "applying")["applications"] == 1
    run("in-zone", "automation", "podman", "kill", WORKER)
    assert wait("replay", timeout=360)["applications"] >= 2
    # Leave the worker connected. Only bring Redis back ourselves.
    worker("submit", "redis-gap", "25")
    wait("redis-gap", "sleeping")
    time.sleep(2)
    run("in-zone", "automation", "systemctl", "--user", "stop", "automation-redis.service")
    redis = json.loads(hive("status", "--app", "automation-redis", "--json"))["zones"][0]["apps"][0]
    assert redis["name"] == "automation-redis" and redis.get("state") != "running"
    print("Status caught the stopped Redis socket service")
    time.sleep(15)
    run("in-zone", "automation", "systemctl", "--user", "start", "automation-redis.service")
    wait("redis-gap")
    worker("health")
    offline("restart")
    print(hive("restart", "--app", "automation-redis"))
    print(hive("restart", "--app", "automation-inngest"))
    run("in-zone", "automation", "systemctl", "--user", "start", WORKER + ".service")
    wait("sleep-restart")
    wait("queue-restart")
    offline("boot")


def after():
    wait("sleep-boot")
    wait("queue-boot")
    assert wait("replay")["effects"] == 1
    reachability()
    services()
    print(hive("status"))
    print(hive("check").splitlines()[-1])
    assert "Nothing to change." in hive("apply", "--all", "--dry-run")
    print("PASS: Inngest Connect reference zone")


if __name__ == "__main__":
    if not Path("/root/example/vm/check.py").is_file() or not __debug__:
        sys.exit("Run the example via test-vm.sh")
    {"before": before, "after": after}[sys.argv[1]]()
