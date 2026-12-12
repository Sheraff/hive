"""Embedded in TestOperatorLoad. Only run in its synthetic guest."""
from collections import defaultdict
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
import json
import math
import subprocess
import sys
import time

number, duration = map(int, sys.argv[1:])
owner = ["setpriv", "--reuid", "owner", "--regid", "owner", "--init-groups", "--", "hive"]
started = time.monotonic()
timings = defaultdict(list)


def run(name, *args):
    command = list(args) if name == "HTTPS" else [*owner, *args]
    begin = time.monotonic()
    process = subprocess.run(command, capture_output=True, timeout=70,
                             stdin=subprocess.DEVNULL, check=True)
    timings[name].append(round(1000 * (time.monotonic() - begin)))
    if "--json" in args:
        return json.loads(process.stdout)
    return process.stdout


def sample(interval, action):
    tick = started
    while tick < started + duration:
        time.sleep(max(0, tick - time.monotonic()))
        action()
        tick += interval
        if tick < time.monotonic():
            tick = time.monotonic()


def status():
    state = run("status", "status", "--app", "web", "--json")
    app, = state["zones"][0]["apps"]
    assert app["name"] == "web" and app["state"] == "running" and app["health"] == "healthy"
    assert app["quadlet"] == "matching" and app["imageId"]


def route():
    result = run("diagnose", "diagnose", "--app", "web", "--path", "/hostname", "--json")
    assert result["ok"] and result["route"]["status"] == 200


def https():
    assert run("HTTPS", "curl", "--max-time", "3", "--fail", "--silent",
               "--resolve", "web.hive.test:443:127.0.0.1",
               "https://web.hive.test/hostname").strip()


def inventory():
    assert run("storage", "storage", "--live", "--json")["complete"]
    history = run("history", "history", "--app", "web", "-n", "5", "--json")
    assert history["ok"] and history["outcome"] == "completed" and history["app"] == "web"
    assert isinstance(history["entries"], list)
    run("logs", "logs", "--app", "web", "-n", "5")


def change():
    base = Path("/srv/hive-config/zones/beta/site")
    for tick, filename in [(0, "proxy.caddy"), (duration / 2, "site.container")]:
        time.sleep(max(0, started + tick - time.monotonic()))
        with (base / filename).open("a") as out:
            print(f"\n# Operator test {number}", file=out)
        plan = run("preview", "apply", "--app", "site", "--dry-run", "--json")
        assert plan["changes"], filename
        run("apply", "apply", "--app", "site")


def snapshot():
    pid = subprocess.check_output(["systemctl", "show", "hive.service",
                                   "-p", "MainPID", "--value"], text=True).strip()
    proc = Path("/proc") / pid
    rss = next(line for line in (proc / "status").read_text().splitlines() if line.startswith("VmRSS:"))
    print("pid", pid, "fds", len(list((proc / "fd").iterdir())), rss, flush=True)
    return pid


initial = snapshot()
with ThreadPoolExecutor(5) as pool:
    jobs = [pool.submit(change)]
    jobs += [pool.submit(sample, rate, action) for rate, action in
             [(1, https), (5, status), (10, route), (20, inventory)]]
    for job in jobs:
        job.result()
assert initial == snapshot()
for name, values in sorted(timings.items()):
    values.sort()
    percentiles = [values[math.ceil(q * len(values)) - 1] for q in [.50, .95, 1]]
    print(name, "n", len(values), "p50/p95/max (ms)", *percentiles)
