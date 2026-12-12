"""Guest-only helpers for run.sh. Run on disposable fixtures only."""
from concurrent.futures import ThreadPoolExecutor
import hashlib
import hmac
import json
from pathlib import Path
import secrets
import shutil
import statistics
import subprocess
import sys
import threading
import time

CONFIG = Path("/srv/hive")
APP = CONFIG / "zones" / "books" / "ledger"
SHARE = Path("/srv/library")
HIVE = ["runuser", "-u", "owner", "--", "/usr/local/bin/hive"]
SERVER = "https://ledger.hive.test/"
IMAGE = "docker.io/library/python:3.13-alpine@sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd"
BASIC = f"""[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/ledger/library

[Container]
ContainerName=ledger
Image={IMAGE}
User=1000:1000
ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true
Volume=ledger-db:/data:U
Volume=/var/lib/hive/folders/ledger/library:/library:ro
"""
IDLE = BASIC + """Network=none
Exec=sleep infinity

[Service]
TimeoutStartSec=180

[Install]
WantedBy=default.target
"""
LIVE = BASIC + """Secret=ledger:verify.key,target=/verify.key,uid=1000,gid=1000,mode=0400
PublishPort=127.0.0.1:20000:8080
Exec=python -B /library/serve.py
HealthCmd=python -c 'from urllib.request import urlopen; urlopen("http://127.0.0.1:8080/",timeout=2)'
HealthInterval=10s
HealthTimeout=4s
HealthStartupCmd=python -c 'from urllib.request import urlopen; urlopen("http://127.0.0.1:8080/",timeout=2)'
HealthStartupInterval=2s
HealthStartupTimeout=4s

[Service]
TimeoutStartSec=120
Restart=on-failure
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5

[Install]
WantedBy=default.target
"""


def run(*cmd, data=b"", binary=False, deny=False):
    p = subprocess.run(cmd, input=data, capture_output=True, timeout=300)
    if bool(p.returncode) != deny:
        raise RuntimeError(f"{cmd} returned {p.returncode}\n{p.stdout[-800:]!r}\n{p.stderr[-800:]!r}")
    if deny:
        return p.stderr.decode()
    return p.stdout if binary else p.stdout.decode().strip()


def shell_cmd(app, previous=False):
    # The pinned previous CLI takes a positional app and forwards the rest.
    if previous:
        return [*HIVE, "shell", app]
    return [*HIVE, "shell", "--app", app, "--"]


def shell(*cmd, previous=False, **kwargs):
    return run(*shell_cmd("ledger", previous), *cmd, **kwargs)


def get():
    return run("curl", "-fsS", "--noproxy", "*", "--max-time", "3",
               "--resolve", "ledger.hive.test:443:127.0.0.1", SERVER)


def prepare(uid):
    run("useradd", "-u", str(uid), "-m", "owner")
    with open("/etc/hosts", "a") as out:
        print("127.0.0.1 ledger.hive.test", file=out)


def provision_key():
    run("install", "-d", "-m", "700", "/etc/hive/secrets/ledger")
    run("install", "-m", "600", "fixture.key", "/etc/hive/secrets/ledger/verify.key")


def apply(previous=False):
    run("chown", "-R", "owner:owner", str(CONFIG))
    cmd = [*HIVE, "apply"] if previous else [*HIVE, "apply", "--all"]
    run(*cmd, "--dry-run")
    run(*cmd)


def identity(previous=False):
    selector = ["ledger"] if previous else ["--app", "ledger"]
    app = json.loads(run(*HIVE, "status", *selector, "--json"))["zones"][0]["apps"][0]
    assert app["state"] == "running" and app["health"] == "healthy", app["state"]
    ids = (app["systemd"]["invocation"], app["container"]["id"], app["imageId"])
    assert all(ids), ids
    return ids


def verify(binary, expected):
    installed = Path("/usr/local/bin/hive")
    pid = run("systemctl", "show", "hive.service", "-p", "MainPID", "--value")
    assert installed.read_bytes() == Path(binary).read_bytes() == Path(f"/proc/{pid}/exe").read_bytes()
    if binary == "candidate":
        versions = json.loads(run(*HIVE, "version", "--service", "--json"))
        assert versions["match"] is True
        assert versions["client"]["sha256"] == versions["service"]["sha256"] == hashlib.sha256(installed.read_bytes()).hexdigest()
    assert get() == expected
    previous = binary == "previous"
    preview = ["apply", "--dry-run"] if previous else ["apply", "--all", "--dry-run"]
    assert "Nothing to change." in run(*HIVE, *preview)
    print(binary, run(*HIVE, "check").splitlines()[-1])
    return identity(previous)


def measure(count, zones):
    # Time process execution as the owner, inside the guest, after runuser.
    for args in [("list",), ("status", "--json"), ("apply", "--all", "--dry-run"), ("check",)]:
        durations = json.loads(run(*HIVE[:-1], "python3", "-c", """
import json, subprocess, sys, time
durations = []
for _ in range(3):
    start = time.monotonic()
    subprocess.run(sys.argv[1:], stdout=subprocess.PIPE, check=True, timeout=90)
    durations.append(round(1000 * (time.monotonic() - start)))
print(json.dumps(durations))
""", HIVE[-1], *args))
        print("hive", *args, "ms", durations, "median", statistics.median(durations))
    status = json.loads(run(*HIVE, "status", "--json"))
    apps = [app for z in status["zones"] for app in z["apps"]]
    assert len(apps) == count and len(status["zones"]) == zones
    assert all(app["state"] == "running" for app in apps)
    samples = [app["memoryBytes"] for app in apps if app["memoryBytes"] is not None]
    service = int(run("systemctl", "show", "hive.service", "-p", "MemoryCurrent", "--value"))
    print(f"apps={count} zones={zones}, Hive service {service/2**20:.1f} MiB, "
          f"containers {sum(samples)/2**20:.1f} MiB ({len(samples)} measured)")


def upgrade():
    prepare(1000)
    key = secrets.token_bytes(32)
    Path("fixture.key").write_bytes(key)
    SHARE.mkdir(mode=0o700)
    shutil.copy("serve.py", SHARE)
    (SHARE / "token").write_text(secrets.token_hex(16))
    run("chown", "-R", "owner:owner", str(SHARE))
    APP.mkdir(parents=True)
    shutil.copy("Caddyfile", CONFIG)
    (APP / "hive.conf").write_text("[folders]\nlibrary = /srv/library\n")
    unit = APP / "ledger.container"
    unit.write_text(IDLE)
    run("./previous", "setup", "--owner", "owner", "--config", str(CONFIG))
    apply(previous=True)
    shell("python", "-c", """import sqlite3
db = sqlite3.connect('/data/ledger.db')
db.execute("CREATE TABLE entries(value TEXT)")
db.execute("INSERT INTO entries VALUES ('seed')")
db.commit()""", previous=True)
    provision_key()
    unit.write_text(LIVE)
    (APP / "proxy.caddy").write_text("ledger.hive.test {\n import site\n reverse_proxy 127.0.0.1:20000\n}\n")
    apply(previous=True)
    record = secrets.token_hex(16)
    shell("python", "-c", """import sqlite3,sys
db = sqlite3.connect('/data/ledger.db')
db.execute("UPDATE entries SET value=?", (sys.argv[1],))
db.commit()""", record, previous=True)
    expected = record + "/" + hmac.new(key, (SHARE / "token").read_bytes(), "sha256").hexdigest()
    original = verify("previous", expected)
    settings = Path("/etc/hive/hive.conf").read_bytes()
    # A refused attempt must leave both the old service and the workload intact.
    assert "--change" in run("./candidate", "setup", "--config", "/srv/library", deny=True)
    assert verify("previous", expected) == original
    done = threading.Event()

    def sample():
        count = 0
        while not done.is_set():
            assert get() == expected
            count += 1
            done.wait(0.1)
        return count

    with ThreadPoolExecutor(max_workers=1) as pool:
        probe = pool.submit(sample)
        try:
            for binary in ["candidate", "previous", "candidate"]:
                run("./" + binary, "setup")
                assert verify(binary, expected) == original
                assert Path("/etc/hive/hive.conf").read_bytes() == settings
        finally:
            done.set()
        count = probe.result()
        assert count >= 3
        print(f"PASS upgrade, rollback and re-upgrade, {count} successful HTTPS probes, same app IDs")
    measure(1, 1)
    # Capture a consistent database from the live WAL fixture without copying
    # Podman internals. This app has no background writers to coordinate.
    shell("python", "-c", """import sqlite3
src = sqlite3.connect('/data/ledger.db')
assert src.execute("PRAGMA journal_mode").fetchone()[0] == "wal"
backup = sqlite3.connect('/data/snapshot.db')
src.backup(backup)
backup.execute("PRAGMA journal_mode=delete")
backup.close()""")
    Path("snapshot.db").write_bytes(shell("cat", "/data/snapshot.db", binary=True))
    Path("expected").write_text(expected)
    run("tar", "-cf", "export.tar", "snapshot.db", "expected", "-C", "/srv", "hive", "library")
    # Prove which side of the recovery point was captured.
    shell("python", "-c", """import sqlite3
db = sqlite3.connect('/data/ledger.db')
db.execute("UPDATE entries SET value='later'")
db.commit()""")
    assert get().startswith("later/")


def restore():
    assert not CONFIG.exists() and not SHARE.exists() and not Path("/var/lib/hive").exists()
    prepare(1001)  # Host IDs may differ on the replacement machine.
    run("tar", "-xf", "export.tar", "snapshot.db", "expected")
    run("tar", "-xf", "export.tar", "-C", "/srv", "hive", "library")
    run("chown", "-R", "owner:owner", str(SHARE))
    unit, proxy = APP / "ledger.container", APP / "proxy.caddy"
    live, route = unit.read_bytes(), proxy.read_bytes()
    unit.write_text(IDLE)
    proxy.unlink()
    run("./candidate", "setup", "--owner", "owner", "--config", str(CONFIG))
    apply()
    db = Path("snapshot.db").read_bytes()
    shell("python", "-c", """import hashlib,sqlite3,sys
from pathlib import Path
assert not Path('/data/ledger.db').exists()
with open('/data/restore.db', 'xb') as f:
    f.write(sys.stdin.buffer.read())
assert hashlib.sha256(Path('/data/restore.db').read_bytes()).hexdigest() == sys.argv[1]
db = sqlite3.connect('/data/restore.db')
assert db.execute('PRAGMA integrity_check').fetchall() == [('ok',)]
db.close()
Path('/data/restore.db').rename('/data/ledger.db')
""", hashlib.sha256(db).hexdigest(), data=db)
    assert shell("id", "-u") == "1000"
    assert shell("stat", "-c", "%u:%g", "/data/ledger.db") == "1000:1000"
    shell("sh", "-ec", "test -r /library/token; if touch /library/probe; then exit 1; fi")
    provision_key()
    unit.write_bytes(live)
    proxy.write_bytes(route)
    apply()
    verify("candidate", Path("expected").read_text())
    print("PASS fresh-machine restore, volume ownership, SQLite integrity, separate secret and read-only share")
    Path("/root/drill/restored").touch()


def reboot():
    expected = Path("expected").read_text()
    for _ in range(90):
        try:
            if get() == expected and identity():
                break
        except (RuntimeError, AssertionError):
            pass
        time.sleep(1)
    else:
        raise RuntimeError("Recovered app did not return after reboot")
    verify("candidate", expected)
    print("PASS unattended restart of recovered machine")


def scale():
    original = identity()
    existing = 1
    for count in (6, 24):
        for i in range(existing, count):
            zone = ("books", "north", "south")[i % 3]
            name = f"worker-{i}"
            directory = CONFIG / "zones" / zone / name
            directory.mkdir(parents=True)
            (directory / (name + ".container")).write_text(f"""[Container]
ContainerName={name}
Image={IMAGE}
Network=none
Exec=sleep infinity
ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true

[Service]
TimeoutStartSec=120

[Install]
WantedBy=default.target
""")
        start = time.monotonic()
        apply()
        print(f"Growing to {count} apps including dry run took {time.monotonic()-start:.1f} s")
        assert verify("candidate", Path("expected").read_text()) == original
        measure(count, 3)
        existing = count


if __name__ == "__main__":
    if not __debug__ or Path.cwd() != Path("/root/drill"):
        sys.exit("Run via test/recovery/run.sh")
    start = time.monotonic()
    phase = sys.argv[1]
    marker = Path("restored" if phase in ("reboot", "scale") else "/run/hive-recovery-guest")
    if not marker.is_file():
        sys.exit("Missing disposable guest marker")
    {"upgrade": upgrade, "restore": restore, "reboot": reboot, "scale": scale}[phase]()
    print(f"{phase} inside guest took {time.monotonic() - start:.1f} s")
