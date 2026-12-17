"""Two-machine cold recovery drill. Run only via test/recovery/inputs.sh, in
its disposable guests, or as `inputs.py fixture DIR` to write the config
folder alone. See inputs.md.

Machine A runs three unmodified third-party images in two zones: ntfy
(managed release), PostgreSQL 17 (digest pin) and a peer (managed local
build with a previous release). Their named volumes, a cold owner folder
and an external files folder hold real data while clients keep writing.
`hive backup prepare --all --allow-stop` captures two points. Machine B
has no Podman state, another owner UID and no network. It refuses wrong
inputs, holds every app through an interrupted import and reboots, imports
the older point with `hive backup restore`, releases only then, finishes a
release that failed halfway and proves the older point's data, rollback,
reboot and a new capture.
"""
from pathlib import Path
import hashlib
import http.client
import json
import os
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time

DRILL = Path("/root/drill")
CONFIG = Path("/srv/hive")
HOME = Path("/home/owner")
VAULT = HOME / "vault"          # cold owner folder: Hive archives and restores it
MEDIA = HOME / "media"          # files: the external backup captures and restores it
GENERATIONS = HOME / "generations"
RESTORE = HOME / "restore"
RECEIPTS = HOME / "receipts"
OUT = DRILL / "out"             # what machine A hands to the host
IN = DRILL / "in"               # what machines B receive
SETTINGS = Path("/etc/hive/hive.conf")
SECRET = Path("/etc/hive/secrets/books-db/init")
HIVE = ["runuser", "-u", "owner", "--", "/usr/local/bin/hive"]
EARLY = ["runuser", "-u", "owner", "--", str(HOME / "bin/hive")]  # before setup

# Unmodified upstream images. The ntfy image ID is its config digest.
NTFY = "docker.io/binwiederhier/ntfy:v2.38.4"
NTFY_ID = "0e8aefa37cfe06908a7657896c0a19c643bfd12f74dcfa2cc260a2aa225fb927"
POSTGRES = ("docker.io/library/postgres:17-trixie@"
            "sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9")
PYTHON = ("docker.io/library/python:3.13-alpine@"
          "sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd")
PEER_TAG = "localhost/peer:dev"

APPS = [("alerts", "notify"), ("books", "books-db"), ("books", "peer")]
STOPS = {"alerts": ["notify"], "books": ["books-db", "peer"]}
# Store ID: (policy, external, original path)
STORES = {
    "alerts/volume/notify-data": ("cold", False, None),
    "books/volume/books-data": ("cold", False, None),
    "books/volume/books-socket": ("disposable", False, None),
    "books/volume/peer-data": ("cold", False, None),
    "books/shared/vault": ("cold", False, str(VAULT)),
    "books/shared/media": ("files", True, str(MEDIA)),
}
ARCHIVED = sorted(k for k, (p, ext, _) in STORES.items() if p == "cold" and not ext)
EXTERNAL = sorted(k for k, (_, ext, _) in STORES.items() if ext)
VOLUMES = {"alerts": ["notify-data"], "books": ["books-data", "books-socket", "peer-data"]}

HEALTH_TAIL = """
[Service]
Restart=on-failure
TimeoutStartSec=120
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5

[Install]
WantedBy=default.target
"""
NOTIFY_UNIT = f"""[Unit]
Description=notify

[Container]
ContainerName=notify
Image={NTFY}
Exec=serve
PublishPort=127.0.0.1:20000:8080
Volume=notify-data:/data:U
Environment=NTFY_LISTEN_HTTP=:8080
Environment=NTFY_CACHE_FILE=/data/cache.db
Environment=NTFY_ATTACHMENT_CACHE_DIR=/data/attachments
Environment=NTFY_BASE_URL=http://127.0.0.1:20000
Environment=NTFY_VISITOR_REQUEST_LIMIT_BURST=10000
Environment=NTFY_VISITOR_ATTACHMENT_DAILY_BANDWIDTH_LIMIT=2G
User=1000:1000
ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true
RunInit=true
HealthCmd=wget -q -O /dev/null http://127.0.0.1:8080/v1/health
HealthInterval=30s
HealthTimeout=5s
HealthStartupCmd=wget -q -O /dev/null http://127.0.0.1:8080/v1/health
HealthStartupInterval=1s
HealthStartupTimeout=5s
""" + HEALTH_TAIL
DB_UNIT = f"""[Unit]
Description=books-db

[Container]
ContainerName=books-db
Image={POSTGRES}
User=999:999
Network=none
ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true
Environment=PGHOST=/var/run/postgresql PGUSER=postgres PGDATABASE=postgres
Volume=books-data:/var/lib/postgresql/data:U
Volume=books-socket:/var/run/postgresql:U
Environment=POSTGRES_PASSWORD_FILE=/run/secrets/init
Secret=books-db:init,target=/run/secrets/init,uid=999,gid=999,mode=0400
Exec=postgres -c listen_addresses=
HealthCmd=pg_isready -q
HealthInterval=30s
HealthTimeout=4s
HealthStartupCmd=pg_isready -q
HealthStartupInterval=1s
HealthStartupTimeout=4s
""" + HEALTH_TAIL
# Root in its container (no User=), so its volume can hold mixed owners.
PEER_UNIT = f"""[Unit]
Description=peer
After=books-db.service
AssertPathIsMountPoint=/var/lib/hive/folders/peer/vault
AssertPathIsMountPoint=/var/lib/hive/folders/peer/media

[Container]
ContainerName=peer
Image={PEER_TAG}
Network=none
ReadOnly=true
NoNewPrivileges=true
RunInit=true
Volume=peer-data:/data
Volume=/var/lib/hive/folders/peer/vault:/vault:rw
Volume=/var/lib/hive/folders/peer/media:/media:ro
Exec=python -B /app/peer.py
HealthCmd=test -s /data/journal
HealthInterval=30s
HealthTimeout=4s
HealthStartupCmd=test -s /data/journal
HealthStartupInterval=1s
HealthStartupTimeout=4s
""" + HEALTH_TAIL
FILES = {
    "zones/alerts/notify/notify.container": NOTIFY_UNIT,
    "zones/alerts/notify/hive.conf": "[updates]\npolicy = manual\n",
    "zones/books/books-db/books-db.container": DB_UNIT,
    "zones/books/books-db/hive.conf": "[backup]\nbooks-socket = disposable\n",
    "zones/books/peer/peer.container": PEER_UNIT,
    "zones/books/peer/hive.conf": f"""[folders]
vault = {VAULT}
media = {MEDIA}

[updates]
policy = manual

[backup]
folder:vault = cold
folder:media = files
""",
}

# The peer's whole program. It appends a numbered, fsynced line every
# 50 ms, continuing from the last one, so a consistent copy is gapless.
# The token tells this process's lines from those of earlier starts.
PEER_PY = r"""import os, signal, time
VERSION = open("/app/version").read().strip()
TOKEN = os.urandom(6).hex()
stopping = []
signal.signal(signal.SIGTERM, lambda *_: stopping.append(1))
signal.signal(signal.SIGINT, lambda *_: stopping.append(1))
n = 0
try:
    data = open("/data/journal", "rb").read()
    assert not data or data.endswith(b"\n"), "torn journal"
    if data:
        n = int(data.splitlines()[-1].split()[0])
except FileNotFoundError:
    pass
fd = os.open("/data/journal", os.O_WRONLY | os.O_APPEND | os.O_CREAT, 0o640)
while not stopping:
    n += 1
    os.write(fd, f"{n} {VERSION} {TOKEN}\n".encode())
    os.fsync(fd)
    time.sleep(0.05)
os.close(fd)
"""
CONTAINERFILE = f"""FROM {PYTHON}
COPY peer.py version /app/
CMD ["python", "-B", "/app/peer.py"]
"""

# A listing of a tree, identical inside a container and on the host:
# [path, kind, uid, gid, mode, size, sha256, mtime, links] or a link target.
TREE = r"""import hashlib, json, os, stat, sys
root, skip, out = sys.argv[1], set(sys.argv[2:]), []
def walk(rel):
    p = os.path.join(root, rel) if rel else root
    st = os.lstat(p)
    kind = "d" if stat.S_ISDIR(st.st_mode) else "l" if stat.S_ISLNK(st.st_mode) else "f" if stat.S_ISREG(st.st_mode) else "?"
    row = [rel or ".", kind, st.st_uid, st.st_gid, oct(stat.S_IMODE(st.st_mode))]
    if kind == "f":
        with open(p, "rb") as f:
            row += [st.st_size, hashlib.sha256(f.read()).hexdigest(), int(st.st_mtime), st.st_nlink]
    elif kind == "l":
        row.append(os.readlink(p))
    out.append(row)
    if kind == "d":
        for name in sorted(os.listdir(p)):
            r = os.path.join(rel, name) if rel else name
            if r not in skip:
                walk(r)
walk("")
print(json.dumps(out, ensure_ascii=False))
"""
# Mixed owners in the peer's volume, as root in the container. Container
# IDs 0, 1000, 50000 and 65534 map to different host IDs of the zone.
PEER_SEED = r"""import os
def put(p, data, uid, gid, mode, mtime=None):
    with open(p, "wb") as f:
        f.write(data)
    os.chown(p, uid, gid)
    os.chmod(p, mode)
    if mtime:
        os.utime(p, (mtime, mtime))
os.makedirs("/data/owners")
put("/data/owners/root.bin", os.urandom(1 << 20), 0, 0, 0o644, 1700000000)
put("/data/owners/app.bin", os.urandom(300000), 1000, 1000, 0o600)
put("/data/owners/nobody.txt", b"nobody\n", 65534, 65534, 0o640)
put("/data/owners/high.txt", b"high ids\n", 50000, 50001, 0o400)
os.makedirs("/data/雪/深い")
put("/data/雪/深い/名前.txt", "雪\n".encode(), 1000, 0, 0o664)
os.chown("/data/雪", 1000, 1000)
put("/data/.hidden", b"hidden\n", 0, 0, 0o600)
put("/data/run.sh", b"#!/bin/sh\necho peer\n", 0, 0, 0o755)
put("/data/empty", b"", 1000, 1000, 0o644)
os.symlink("owners/app.bin", "/data/link")
os.lchown("/data/link", 1000, 1000)
os.symlink("nowhere/at/all", "/data/dangling")
os.link("/data/owners/root.bin", "/data/hard.bin")
os.mkdir("/data/shared")
os.chown("/data/shared", 0, 1000)
os.chmod("/data/shared", 0o2770)
os.mkdir("/data/private")
os.chown("/data/private", 65534, 65534)
os.chmod("/data/private", 0o700)
"""
PEER_EDIT = r"""import os
os.rename("/data/owners/nobody.txt", "/data/owners/renamed.txt")
os.unlink("/data/.hidden")
os.chmod("/data/run.sh", 0o700)
with open("/data/after-p1", "w") as f:
    f.write("written after the first point\n")
"""
# The owner's own files, written as the owner on the host.
OWNER_SEED = r"""import os, sys
root, label = sys.argv[1], sys.argv[2]
def put(p, data, mode):
    p = os.path.join(root, p)
    os.makedirs(os.path.dirname(p), exist_ok=True)
    with open(p, "wb") as f:
        f.write(data)
    os.chmod(p, mode)
put("notes/2026/plan.md", f"# plan {label}\n".encode(), 0o644)
put("notes/2026/draft.md", b"draft\n", 0o600)
put(".index", b"hidden index\n", 0o600)
put("雪/記録.txt", "記録\n".encode(), 0o644)
put("scripts/run.sh", b"#!/bin/sh\n", 0o755)
put("blob.bin", os.urandom(1 << 20), 0o640)
os.symlink("notes/2026/plan.md", os.path.join(root, "plan"))
os.link(os.path.join(root, "blob.bin"), os.path.join(root, "blob-again.bin"))
os.mkdir(os.path.join(root, "inbox"), 0o700)
os.chmod(os.path.join(root, "notes"), 0o750)
"""
OWNER_EDIT = r"""import os, sys
root = sys.argv[1]
with open(os.path.join(root, "notes/2026/plan.md"), "a") as f:
    f.write("edited after the first point\n")
os.unlink(os.path.join(root, "notes/2026/draft.md"))
os.rename(os.path.join(root, "雪/記録.txt"), os.path.join(root, "雪/old.txt"))
with open(os.path.join(root, "later.md"), "w") as f:
    f.write("later\n")
"""

BOOKS_SQL = """
CREATE TABLE authors(id int PRIMARY KEY, name text NOT NULL);
INSERT INTO authors SELECT i, 'author ' || i FROM generate_series(1,200) i;
CREATE TABLE books(
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    author int NOT NULL REFERENCES authors,
    title text NOT NULL,
    cover bytea NOT NULL
);
INSERT INTO books(author, title, cover)
SELECT (i % 200)+1, '雪 — ' || i, decode(string_agg(md5(i::text || ':' || j), '' ORDER BY j), 'hex')
FROM generate_series(1,40000) i, generate_series(1,24) j GROUP BY i ORDER BY i;
CREATE INDEX books_author ON books(author);
CREATE TABLE checkpoint(id text);
CREATE TABLE events(n int PRIMARY KEY);
"""
SUMMARY = """
SELECT count(*), max(books.id), md5(string_agg(md5(title || encode(cover,'hex') || author::text),'' ORDER BY books.id))
FROM books JOIN authors ON authors.id=books.author;
SELECT last_value, is_called FROM books_id_seq;
SELECT count(*) FROM pg_constraint WHERE conrelid='books'::regclass AND contype='f' AND convalidated;
"""
PG_WRITER = ("while [ ! -e /tmp/stop-writer ]; do psql -XAtq -v ON_ERROR_STOP=1 "
             "-c 'INSERT INTO events SELECT coalesce(max(n), 0) + 1 FROM events RETURNING n' || exit 1; "
             "sleep 0.02; done")
OPEN_TX = "BEGIN; INSERT INTO events VALUES (-1); SELECT pg_sleep(3600);"

# No outbound traffic except to the guest itself and QEMU's resolver; SSH
# from the harness is inbound. Loaded at every boot before Hive.
OFFLINE_NFT = """table inet drill_offline
delete table inet drill_offline
table inet drill_offline {
  chain output {
    type filter hook output priority filter - 10; policy accept;
    oifname "lo" accept
    ct state established,related accept
    ip daddr 10.0.2.3 meta l4proto { tcp, udp } th dport 53 accept
    counter reject
  }
}
"""
OFFLINE_UNIT = """[Unit]
Description=Disposable recovery drill: no outbound network
DefaultDependencies=no
Before=network-pre.target hive.service hive.socket
Wants=network-pre.target

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/sbin/nft -f /etc/drill-offline.nft

[Install]
WantedBy=sysinit.target
"""


# ---------------------------------------------------------------- helpers

def run(*cmd, data=b"", ok=True, timeout=900):
    p = subprocess.run(cmd, input=data, capture_output=True, timeout=timeout)
    if (p.returncode == 0) != ok:
        raise RuntimeError(f"{cmd} returned {p.returncode}\n{p.stdout[-1500:]!r}\n{p.stderr[-1500:]!r}")
    return p.stdout.decode().strip() if ok else (p.stdout + p.stderr).decode()


def owner(*args, **kw):
    return run(*HIVE, *args, **kw)


def owner_json(*args, cmd=HIVE):
    return json.loads(run(*cmd, *args, "--json"))


def refused(what, *args, cmd=HIVE, reason=None):
    """A refusal exits nonzero, changes nothing that the caller then checks."""
    p = subprocess.run([*cmd, *args, "--json"], capture_output=True, text=True, timeout=900)
    assert p.returncode == 1, (what, p.returncode, p.stdout[-1000:], p.stderr[-500:])
    doc = json.loads(p.stdout)
    msg = f"{doc.get('outcome')}: {doc.get('error', '')}"
    assert reason is None or reason.lower() in msg.lower(), (what, reason, msg)
    print(f"refused {what}: {' '.join(msg.split())[:300]}")
    return p


def shell(app, *cmd, data=b"", ok=True):
    return run(*HIVE, "shell", "--app", app, "--", *cmd, data=data, ok=ok)


def psql(text):
    return shell("books-db", "psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-c", text)


def sha256(path):
    with open(path, "rb") as f:
        return hashlib.file_digest(f, "sha256").hexdigest()


def as_owner_py(code, *args):
    return run("runuser", "-u", "owner", "--", "python3", "-I", "-c", code, *args)


def owner_ids():
    return int(run("id", "-u", "owner")), int(run("id", "-g", "owner"))


def host_tree(root):
    """A host folder's listing, with the owner's IDs as "owner"."""
    uid, gid = owner_ids()
    rows = json.loads(run("python3", "-I", "-c", TREE, str(root)))
    for r in rows:
        assert r[2] == uid and r[3] == gid, ("not the owner's", r)
        r[2] = r[3] = "owner"
    return rows


def app_tree(app, root, *skip):
    return json.loads(shell(app, "python", "-I", "-c", TREE, root, *skip))


def status():
    doc = owner_json("status")
    return {(a["zone"], a["name"]): a for z in doc["zones"] for a in z["apps"]}


def wait_healthy(timeout=300, apps=APPS):
    deadline = time.monotonic() + timeout
    while True:
        try:
            st = status()
            if all(st.get(k, {}).get("state") == "running" and st[k].get("health") == "healthy" for k in apps):
                return st
        except (RuntimeError, json.JSONDecodeError, KeyError):
            st = None
        if time.monotonic() > deadline:
            raise RuntimeError(f"apps not healthy: {st}")
        time.sleep(2)


def containers(st):
    return {k: st[k]["container"]["id"] for k in APPS}


def offline():
    Path("/etc/drill-offline.nft").write_text(OFFLINE_NFT)
    Path("/etc/systemd/system/drill-offline.service").write_text(OFFLINE_UNIT)
    run("systemctl", "daemon-reload")
    run("systemctl", "enable", "--now", "drill-offline.service")
    assert_offline()


def assert_offline():
    run("nft", "list", "table", "inet", "drill_offline")
    out = run("curl", "-sS", "--noproxy", "*", "--max-time", "8", "https://registry-1.docker.io/v2/", ok=False)
    print("offline:", " ".join(out.split())[:120])


def guard(first):
    if not __debug__ or Path.cwd() != DRILL or os.geteuid() != 0 or not (DRILL / "disposable").is_file():
        sys.exit("Run only via test/recovery/inputs.sh in its disposable guests")
    if first and not Path("/run/hive-recovery-guest").is_file():
        sys.exit("Missing disposable guest marker")


def step(name, *after):
    """Phases run in order, once each, on one machine."""
    for prior in after:
        if not (DRILL / f"done-{prior}").is_file():
            sys.exit(f"{name} needs {prior} first")
    if (DRILL / f"done-{name}").exists():
        sys.exit(f"{name} already ran")


def booted():
    subprocess.run(["systemctl", "is-system-running", "--wait"], capture_output=True, timeout=300)


def done(name):
    (DRILL / f"done-{name}").touch()


# ------------------------------------------------------------- ntfy client

def req(path, body=None, headers=None, timeout=10):
    c = http.client.HTTPConnection("127.0.0.1", 20000, timeout=timeout)
    try:
        c.request("GET" if body is None else "PUT", path, body=body, headers=headers or {})
        r = c.getresponse()
        data = r.read()
        if r.status != 200:
            raise RuntimeError(f"{path} HTTP {r.status} {data[:160]!r}")
        return data
    finally:
        c.close()


def payload(label):
    return hashlib.shake_256(label.encode()).digest(4 << 20 if label.startswith("large") else 256 << 10)


def send(label, binary=False):
    headers = {"X-Firebase": "no"}
    if binary:
        headers |= {"Filename": label + ".bin", "Message": label, "Content-Type": "application/octet-stream"}
    r = json.loads(req("/synthetic", payload(label) if binary else label.encode(), headers))
    assert r["message"] == label, r
    if binary:
        assert r["attachment"]["size"] == len(payload(label)), r
    return r["id"]


def history():
    rows = [json.loads(line) for line in req("/synthetic/json?poll=1&since=all").splitlines()]
    assert all(r["event"] == "message" and r["topic"] == "synthetic" for r in rows), rows
    d = {r["message"]: r for r in rows}
    assert len(d) == len(rows)
    return d


def downloads(d):
    """Every attachment, fetched and compared with its deterministic bytes."""
    out = {}
    for label, row in d.items():
        a = row.get("attachment")
        if a:
            content = req(a["url"][len("http://127.0.0.1:20000"):])
            assert content == payload(label) and a["size"] == len(content), label
            out[label] = hashlib.sha256(content).hexdigest()
    return out


def ntfy_wait(timeout=120):
    deadline = time.monotonic() + timeout
    while True:
        try:
            if json.loads(req("/v1/health"))["healthy"]:
                return
        except (OSError, http.client.HTTPException, RuntimeError, ValueError):
            pass
        if time.monotonic() > deadline:
            raise RuntimeError("ntfy is not healthy")
        time.sleep(1)


# --------------------------------------------------------------- writers

class Writers:
    """Clients that keep writing while a capture stops their apps."""

    def __init__(self):
        self.stop = threading.Event()
        self.acked = []      # ntfy (label, id, t)
        self.attempted = []  # every ntfy label sent
        self.events = []     # PostgreSQL (n, t)
        self.procs = []
        self.errors = []
        self.threads = [threading.Thread(target=self.guarded, args=(f,), daemon=True) for f in (self.notify, self.books)]
        for t in self.threads:
            t.start()
        self.open_tx = subprocess.Popen([*HIVE, "shell", "--app", "books-db", "--", "psql", "-XAtq", "-c", OPEN_TX],
                                        stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)

    def guarded(self, loop):
        try:
            loop()
        except Exception as err:  # surfaced by finish()
            self.errors.append(repr(err))

    def notify(self):
        i = 0
        while not self.stop.is_set():
            i += 1
            label = f"w{i}"
            self.attempted.append(label)
            try:
                self.acked.append((label, send(label), time.monotonic()))
                self.stop.wait(0.1)
            except (OSError, http.client.HTTPException, RuntimeError, ValueError):
                self.stop.wait(0.2)

    def books(self):
        while not self.stop.is_set():
            p = subprocess.Popen([*HIVE, "shell", "--app", "books-db", "--", "sh", "-c", PG_WRITER],
                                 stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True)
            self.procs.append(p)
            for line in p.stdout:
                if line.strip().isdigit():
                    self.events.append((int(line), time.monotonic()))
            p.wait()
            self.stop.wait(1)

    def finish(self):
        self.stop.set()
        subprocess.run([*HIVE, "shell", "--app", "books-db", "--", "touch", "/tmp/stop-writer"],
                       capture_output=True, timeout=120)
        for t in self.threads:
            t.join(timeout=120)
        for p in self.procs + [self.open_tx]:
            if p.poll() is None:
                p.kill()
            p.wait(timeout=60)
        assert not any(t.is_alive() for t in self.threads) and not self.errors, self.errors


def journal(app="peer"):
    """The peer's journal: gapless, whole lines, as (n, version, token)."""
    text = shell(app, "cat", "/data/journal")
    rows = [line.split() for line in text.splitlines()]
    assert all(len(r) == 3 for r in rows), rows[-3:]
    ns = [int(r[0]) for r in rows]
    assert ns == list(range(1, len(ns) + 1)), "journal has a gap"
    return [(int(n), v, t) for n, v, t in rows]


# --------------------------------------------------------------- machine A

def build_peer(version):
    podman = ["systemd-run", "--quiet", "--collect", "--wait", "--pipe", "--uid=owner",
              "--setenv=XDG_RUNTIME_DIR=/run/user/1000", "--", "systemd-run", "--user", "--quiet",
              "--collect", "--wait", "--pipe", "--", "/usr/bin/podman", "--remote=false"]
    ctx = HOME / "peer-build"
    ctx.mkdir(exist_ok=True)
    (ctx / "Containerfile").write_text(CONTAINERFILE)
    (ctx / "peer.py").write_text(PEER_PY)
    (ctx / "version").write_text(version + "\n")
    run("chown", "-R", "owner:owner", str(ctx))
    if version == "v1":
        run(*podman, "pull", "-q", PYTHON)
    run(*podman, "build", "--pull=never", "-q", "-t", PEER_TAG, str(ctx))
    return run(*podman, "image", "inspect", "--format", "{{.Id}}", PEER_TAG)


def write_config(root):
    for rel, text in FILES.items():
        path = root / rel
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(text)
    shutil.copy(DRILL / "Caddyfile" if root == CONFIG else Path(__file__).parents[2] / "testdata/vm/Caddyfile",
                root / "Caddyfile")


def setup(*extra):
    run("sh", "-c", 'umask 022; exec "$@"', "_", "./candidate", "setup", "--owner", "owner",
        "--config", str(CONFIG), *extra)


def apply():
    run("chown", "-R", "owner:owner", str(CONFIG))
    owner("apply", "--all", "--dry-run")
    owner("apply", "--all")


def release_record(app):
    r = owner_json("release", "status", "--app", app)
    assert r["ok"], r
    return {k: r.get(k) for k in ("source", "current", "currentDigest", "previous", "previousDigest", "held", "rejected")}


def check_plan(plan):
    assert plan["outcome"] == "planned" and not plan["problems"], plan.get("problems")
    stores = {s["id"]: s for s in plan["stores"]}
    assert sorted(stores) == sorted(STORES), sorted(stores)
    for sid, (policy, external, path) in STORES.items():
        s = stores[sid]
        assert (s["policy"], bool(s.get("external")), s.get("path")) == (policy, external, path), s
    assert {s["zone"]: sorted(s["apps"]) for s in plan["stops"]} == STOPS, plan["stops"]
    assert sorted((a["zone"], a["name"]) for a in plan["apps"]) == sorted(APPS), plan["apps"]
    for m in plan["mounts"]:
        assert not m.get("store") or m["store"] in stores, m
    return plan


def check_generation(gen, manifest, apps, previous):
    """Every archived store once, every running and promised image."""
    arts = {a["id"]: a for a in manifest["artifacts"]}
    stores = sorted(k for k in arts if not k.startswith("image/"))
    assert stores == ARCHIVED, stores
    images = {k.removeprefix("image/") for k in arts if k.startswith("image/")}
    want = {apps[k]["imageId"] for k in APPS} | {previous}
    assert want <= images, (want, images)
    for a in arts.values():
        p = gen / a["path"]
        assert p.is_file() and p.stat().st_size == a["size"], a
        assert a["path"].startswith("data/"), a
    for sid in ARCHIVED:
        assert arts[sid].get("tree"), arts[sid]
    tree = {sid: arts[sid]["tree"] for sid in ARCHIVED}
    assert tree["alerts/volume/notify-data"]["uid"] == 1000, tree  # :U
    assert tree["books/volume/books-data"]["uid"] == 999, tree      # :U
    assert tree["books/volume/peer-data"]["uid"] == 0, tree
    return tree


def capture(label, writers, previous):
    """Mark every store, then one cold capture of the whole host."""
    marker = f"{label}-{secrets.token_hex(4)}"
    send(f"marker-{label}")
    psql(f"DELETE FROM checkpoint; INSERT INTO checkpoint VALUES ('{marker}')")
    shell("peer", "sh", "-c", f"echo {marker} > /data/marker")
    as_owner_py("import sys; open(sys.argv[1], 'w').write(sys.argv[2])", str(VAULT / "marker"), marker)
    plan = check_plan(owner_json("backup", "plan", "--all"))
    before = containers(wait_healthy())
    expect = {
        "label": label, "marker": marker, "summary": psql(SUMMARY),
        "peer": app_tree("peer", "/data", "journal"), "vault": host_tree(VAULT), "media": host_tree(MEDIA),
        "notifyData": shell("notify", "stat", "-c", "%u:%g %a %n", "/data", "/data/attachments", "/data/cache.db"),
        "booksData": shell("books-db", "stat", "-c", "%u:%g %a %n", "/var/lib/postgresql/data"),
        "releases": {a: release_record(a) for a in ("notify", "peer")},
    }
    if label == "p1":
        assert psql("SELECT state FROM pg_stat_activity WHERE query LIKE '%pg_sleep(3600)%' "
                    "AND pid <> pg_backend_pid()") == "active"
    lo = journal()[-1][0]
    t0 = time.monotonic()
    doc = owner_json("backup", "prepare", "--all", "--allow-stop", "--output", str(GENERATIONS))
    t1 = time.monotonic()
    st = wait_healthy()
    ntfy_wait()
    rows = journal()
    hi = rows[-1][0]
    after = containers(st)
    assert all(after[k] != before[k] for k in APPS), (before, after)  # each zone was stopped
    assert doc["outcome"] == "prepared" and doc["configSHA256"] == plan["configSHA256"], doc
    assert {s["zone"]: sorted(s["apps"]) for s in doc["stops"]} == STOPS, doc["stops"]
    r, h = doc["result"], doc["handoff"]
    gen = Path(r["directory"])
    assert gen == GENERATIONS / r["generation"] and h["directory"] == str(gen), (r, h)
    assert r["external"] == EXTERNAL and [e["id"] for e in h["external"]] == EXTERNAL, h
    assert {e["id"]: e["path"] for e in h["external"]} == {k: STORES[k][2] for k in EXTERNAL}
    assert sha256(gen / "manifest.json") == r["manifestSHA256"] == h["manifestSHA256"]
    subprocess.run(["sha256sum", "-c", "--strict", "manifest.sha256"], cwd=gen, check=True, capture_output=True)
    manifest = json.loads((gen / "manifest.json").read_text())
    assert manifest["schema"] == 2 and manifest["generation"] == r["generation"], manifest["schema"]
    assert manifest["configSHA256"] == plan["configSHA256"]
    p = manifest["plan"]
    assert p["stores"] == plan["stores"] and p["stops"] == plan["stops"], "manifest plan differs"
    expect["tree"] = check_generation(gen, manifest, st, previous)
    v = owner_json("backup", "verify", "--input", str(gen))
    assert v["outcome"] == "verified" and v["result"]["manifestSHA256"] == r["manifestSHA256"], v
    # What the external backup captures in the same run, beside the generation.
    ext = OUT / "external" / label
    ext.mkdir(parents=True)
    run("tar", "--numeric-owner", "--sort=name", "-cf", str(ext / "config.tar"), "-C", str(CONFIG), ".")
    run("tar", "--numeric-owner", "--sort=name", "-cf", str(ext / "media.tar"), "-C", str(MEDIA), ".")
    shutil.copy(SETTINGS, ext / "hive.conf")
    expect |= {"generation": r["generation"], "manifestSHA256": r["manifestSHA256"],
               "configSHA256": plan["configSHA256"], "t0": t0, "t1": t1, "journal": [lo, hi],
               "tokens": sorted({t for _, _, t in rows}),
               "apps": {f"{z}/{n}": {"imageId": st[(z, n)]["imageId"], "container": after[(z, n)]} for z, n in APPS}}
    print(f"point {label}: {gen.name} {r['manifestSHA256'][:12]} {r['files']} files {r['bytes']} B, "
          f"{len(manifest['artifacts'])} artifacts, prepare {t1 - t0:.1f} s, journal {lo}..{hi}")
    return expect


def source():
    guard(True)
    step("source")
    run("useradd", "-u", "1000", "-m", "owner")
    write_config(CONFIG)
    for d in (VAULT, MEDIA, GENERATIONS):
        run("install", "-d", "-m", "700", "-o", "owner", "-g", "owner", str(d))
    as_owner_py(OWNER_SEED, str(VAULT), "vault")
    as_owner_py("import os, sys\nfor i in range(3):\n    open(f'{sys.argv[1]}/cover-{i}.bin', 'wb').write(os.urandom(2 << 20))",
                str(MEDIA))
    setup()
    run("install", "-d", "-m", "700", str(SECRET.parent))
    run("install", "-m", "600", "/dev/null", str(SECRET))
    SECRET.write_text(secrets.token_hex(16))
    run("loginctl", "enable-linger", "owner")
    run("systemctl", "start", "user@1000.service")
    first = build_peer("v1")
    apply()
    st = wait_healthy()
    assert st[("alerts", "notify")]["imageId"] == NTFY_ID, st[("alerts", "notify")]
    assert st[("books", "peer")]["imageId"] == first
    second = build_peer("v2")
    assert second != first
    assert "UPDATED" in owner("release", "update", "--app", "peer")
    st = wait_healthy()
    assert st[("books", "peer")]["imageId"] == second
    peer = release_record("peer")
    assert peer["current"] == second and peer["previous"] == first, peer
    # Every prerequisite is local now: images, builds and packages.
    offline()
    ntfy_wait()
    send("text-seed")
    send("small-upload", True)
    for i in range(2):
        send(f"large{i}", True)
    psql(BOOKS_SQL)
    shell("peer", "python", "-I", "-c", PEER_SEED)
    plan = check_plan(owner_json("backup", "plan", "--all"))
    print("plan stores:", [(s["id"], s["policy"]) for s in plan["stores"]])

    # Stopping needs explicit consent, and only the owner may capture.
    before = containers(st)
    refused("prepare without --allow-stop", "backup", "prepare", "--all", "--output", str(GENERATIONS))
    refused("prepare as root", "backup", "prepare", "--all", "--allow-stop", "--output", "/root/x",
            cmd=["/usr/local/bin/hive"])
    assert containers(wait_healthy()) == before and not list(GENERATIONS.iterdir())

    writers = Writers()
    time.sleep(3)
    assert writers.acked and writers.events and writers.open_tx.poll() is None
    p1 = capture("p1", writers, first)
    # Edits that only the newer point holds.
    send("after-p1-text")
    send("after-p1-upload", True)
    psql("UPDATE books SET title='edited after p1' WHERE id=1; DELETE FROM books WHERE id=2")
    shell("peer", "python", "-I", "-c", PEER_EDIT)
    as_owner_py(OWNER_EDIT, str(VAULT))
    as_owner_py("import sys; open(sys.argv[1] + '/after-p1.bin', 'wb').write(b'later')", str(MEDIA))
    with (CONFIG / "zones/books/books-db/hive.conf").open("a") as f:
        f.write("# reviewed after the first point\n")
    # A config comment must change the recorded digest without a deploy.
    # A real apply would also run the host's public connectivity probes.
    assert "Nothing to change." in owner("apply", "--all", "--dry-run")
    time.sleep(2)
    p2 = capture("p2", writers, first)
    deadline = time.monotonic() + 120
    while not any(t > p2["t1"] for _, t in writers.events) and time.monotonic() < deadline:
        time.sleep(1)
    writers.finish()
    send("later-text")
    psql("DELETE FROM checkpoint; INSERT INTO checkpoint VALUES ('later')")

    # Bounds for each point, from what the clients saw acknowledged.
    for p in (p1, p2):
        t0, t1 = p.pop("t0"), p.pop("t1")
        p["ntfyMust"] = {l: i for l, i, t in writers.acked if t < t0}
        p["ntfyAfter"] = sorted(l for l, _, t in writers.acked if t > t1)
        p["events"] = [max([n for n, t in writers.events if t < t0], default=0),
                       min([n for n, t in writers.events if t > t1], default=10**9) - 1]
        assert p["events"][0] > 0 and p["events"][0] <= p["events"][1] < 10**9, p["events"]
    h = history()
    seeded = ["text-seed", "small-upload", "large0", "large1", "marker-p1"]
    p1["ntfyMust"] |= {l: h[l]["id"] for l in seeded}
    p1["ntfyAfter"] += ["after-p1-text", "after-p1-upload", "marker-p2", "later-text"]
    p1["ntfyAllowed"] = sorted(set(writers.attempted) | set(seeded))
    p1["downloads"] = downloads({l: h[l] for l in seeded})
    assert set(p1["ntfyAfter"]) <= set(h) and not set(p1["ntfyAfter"]) & set(p1["ntfyMust"])
    print(f"writers: {len(writers.acked)} ntfy acked of {len(writers.attempted)}, "
          f"{len(writers.events)} PostgreSQL rows; p1 events {p1['events']}, p2 events {p2['events']}")

    # Hand off the older point only, with the newer manifest and config for
    # the refusals. Secrets travel separately.
    gen = GENERATIONS / p1["generation"]
    run("tar", "--numeric-owner", "-cf", str(OUT / "point.tar"), "-C", str(GENERATIONS), gen.name)
    shutil.copy(GENERATIONS / p2["generation"] / "manifest.json", OUT / "p2-manifest.json")
    run("tar", "-cf", str(OUT / "external.tar"), "-C", str(OUT), "external")
    run("tar", "-cf", str(OUT / "secrets.tar"), "-C", "/etc/hive", "secrets")
    (OUT / "expect.json").write_text(json.dumps({"p1": p1, "p2": p2}, indent=1, ensure_ascii=False) + "\n")
    shutil.rmtree(OUT / "external")
    assert_offline()
    done("source")
    print("PASS two cold points of three apps under live writers; the newer one holds later edits")


# --------------------------------------------------------------- machine B

def load_expect():
    return json.loads((IN / "expect.json").read_text())


def fresh(uid):
    """A blank machine: no Hive, no Podman state, another owner UID."""
    for path in (CONFIG, Path("/var/lib/hive"), Path("/etc/hive"), Path("/usr/local/bin/hive"), VAULT, MEDIA):
        assert not path.exists(), path
    assert not run("sh", "-c", "getent passwd | grep '^hive-' || true")
    assert not run("podman", "images", "-q")
    run("useradd", "-u", "1000", "-m", "other")  # the old owner UID is someone else here
    run("useradd", "-u", str(uid), "-m", "owner")
    assert owner_ids()[0] == uid
    offline()
    for d in (RESTORE, RECEIPTS, GENERATIONS, HOME / "bin"):
        run("install", "-d", "-m", "700", "-o", "owner", "-g", "owner", str(d))
    run("install", "-m", "755", "-o", "owner", "-g", "owner", "candidate", str(HOME / "bin/hive"))
    run("tar", "-xf", str(IN / "point.tar"), "-C", str(RESTORE))
    (IN / "point.tar").unlink()
    run("chown", "-R", "owner:owner", str(RESTORE))
    run("tar", "-xf", str(IN / "external.tar"), "-C", str(IN))
    e = load_expect()
    gen = RESTORE / e["p1"]["generation"]
    assert sha256(gen / "manifest.json") == e["p1"]["manifestSHA256"]
    return e, gen, json.loads((gen / "manifest.json").read_text())


def rescue(e, *, restored_settings=False):
    """What the external recovery restores before Hive: config, settings,
    secrets and each external input, all from the same point."""
    ext = IN / "external" / "p1"
    CONFIG.mkdir()
    run("tar", "--no-same-owner", "-xf", str(ext / "config.tar"), "-C", str(CONFIG))
    run("chown", "-R", "owner:owner", str(CONFIG))
    run("install", "-d", "-m", "700", "-o", "owner", "-g", "owner", str(MEDIA))
    run("tar", "--no-same-owner", "-xf", str(ext / "media.tar"), "-C", str(MEDIA))
    run("chown", "-R", "owner:owner", str(MEDIA))
    assert host_tree(MEDIA) == e["p1"]["media"]
    settings = {k.strip(): v.strip() for k, v in (l.split("=", 1) for l in active(ext / "hive.conf"))}
    assert settings["owner"] == "owner" and settings["config"] == str(CONFIG), settings
    if restored_settings:
        # A rescue tool may apply its private umask to restored settings.
        # Detect both failures before setup writes a hold or installs Hive.
        SETTINGS.parent.mkdir(mode=0o700)
        run("install", "-m", "600", str(ext / "hive.conf"), str(SETTINGS))
        for path, mode in ((SETTINGS.parent, 0o755), (SETTINGS, 0o644)):
            before = path.stat().st_mode
            msg = run("./candidate", "setup", "--recovery", ok=False)
            assert str(path) in msg and f"{mode:04o}" in msg, msg
            assert path.stat().st_mode == before
            assert not Path("/var/lib/hive/restore.json").exists()
            assert not Path("/usr/local/bin/hive").exists()
            path.chmod(mode)
        run("./candidate", "setup", "--recovery")
    else:
        setup("--recovery")
    assert active(SETTINGS) == active(ext / "hive.conf"), (active(SETTINGS), active(ext / "hive.conf"))
    run("tar", "-xf", str(IN / "secrets.tar"), "-C", "/etc/hive")


def active(path):
    lines = (l.strip() for l in Path(path).read_text().splitlines())
    return [l for l in lines if l and not l.startswith("#")]


def receipt(e, name, **change):
    r = {"schema": 2, "generation": e["p1"]["generation"], "manifestSHA256": e["p1"]["manifestSHA256"],
         "external": EXTERNAL} | change
    path = RECEIPTS / f"{name}.json"
    path.write_text(json.dumps(r) + "\n")
    run("chown", "owner:owner", str(path))
    return path


def restore_args(gen, rec, dry):
    return ["backup", "restore", "--input", str(gen), "--receipt", str(rec), *(["--dry-run"] if dry else [])]


def zone_storage(strict=True):
    """Each existing zone's volumes and images; an absent zone has none.
    Not strict while a zone is being created: what cannot be asked yet is
    taken as empty."""
    found = {}
    for zone in VOLUMES:
        if subprocess.run(["id", f"hive-{zone}"], capture_output=True).returncode:
            continue
        try:
            vols = run("in-zone", zone, "podman", "volume", "ls", "-q", timeout=60).split()
            imgs = [i.removeprefix("sha256:") for i in
                    run("in-zone", zone, "podman", "images", "-q", "--no-trunc", timeout=60).split()]
        except (RuntimeError, subprocess.TimeoutExpired):
            if strict:
                raise
            continue
        if vols or imgs:
            found[zone] = {"volumes": vols, "images": imgs}
    return found


def no_apps(why):
    """Held: no container anywhere, and no app unit can be started."""
    procs = run("ps", "-eo", "comm=").split()
    assert not {"conmon", "ntfy", "postgres", "python"} & set(procs), (why, procs)
    for zone, app in APPS:
        if subprocess.run(["id", f"hive-{zone}"], capture_output=True).returncode:
            continue
        assert not run("in-zone", zone, "podman", "ps", "-aq", timeout=60), (why, zone)
        p = subprocess.run(["in-zone", zone, "systemctl", "--user", "start", f"{app}.service"],
                           capture_output=True, text=True, timeout=120)
        state = subprocess.run(["in-zone", zone, "systemctl", "--user", "is-active", f"{app}.service"],
                               capture_output=True, text=True, timeout=60).stdout.strip()
        assert state not in ("active", "activating", "reloading"), (why, app, state, "started during the hold")
        assert not run("in-zone", zone, "podman", "ps", "-aq", timeout=60), (why, zone)
        if p.returncode == 0:
            print(f"note: {zone}/{app}.service accepted a start during the hold but stayed {state}")
    print(f"held ({why}): no container, no app unit starts")


def tamper(gen, other_manifest):
    """Damage one independent copy, resetting it after each refusal.
    Linking artifacts to the good point would invalidate both copies."""
    manifest = json.loads((gen / "manifest.json").read_text())
    smallest = min(manifest["artifacts"], key=lambda a: a["size"])
    target = smallest["path"]

    def rewrite(copy, rel, data):
        tmp = copy / (rel + ".new")
        tmp.write_bytes(data)
        os.replace(tmp, copy / rel)

    def flip(copy):
        data = bytearray((copy / target).read_bytes())
        data[len(data) // 2] ^= 1
        rewrite(copy, target, bytes(data))

    def edited(copy):
        m = json.loads((copy / "manifest.json").read_text())
        m["artifacts"][0]["size"] += 1
        rewrite(copy, "manifest.json", (json.dumps(m, separators=(",", ":")) + "\n").encode())

    cases = {
        "flipped byte": flip,
        "truncated archive": lambda c: rewrite(c, target, (c / target).read_bytes()[: smallest["size"] // 2]),
        "missing archive": lambda c: (c / target).unlink(),
        "extra file": lambda c: (c / "data" / "extra").write_bytes(b"x"),
        "edited manifest": edited,
        "the newer point's manifest": lambda c: rewrite(c, "manifest.json", other_manifest.read_bytes()),
    }
    copy = RESTORE / "tampered" / gen.name
    copy.parent.mkdir()
    run("cp", "-a", str(gen), str(copy))
    for name, damage in cases.items():
        damage(copy)
        run("chown", "-R", "owner:owner", str(copy.parent))
        yield name, copy
        (copy / "data/extra").unlink(missing_ok=True)
        for rel in (target, "manifest.json"):
            shutil.copy2(gen / rel, copy / rel)
    shutil.rmtree(copy.parent)


def hold():
    """Machine B1: refusals, then an interrupted import that stays held."""
    guard(True)
    step("hold")
    e, gen, manifest = fresh(1001)
    p2 = IN / "p2-manifest.json"
    # The generation verifies offline before Hive is installed; damage fails.
    v = owner_json("backup", "verify", "--input", str(gen), cmd=EARLY)
    assert v["outcome"] == "verified" and v["result"]["manifestSHA256"] == e["p1"]["manifestSHA256"], v
    for name, copy in tamper(gen, p2):
        refused(f"verify of {name}", "backup", "verify", "--input", str(copy), cmd=EARLY)
    assert owner_json("backup", "verify", "--input", str(gen), cmd=EARLY) == v
    assert not Path("/usr/local/bin/hive").exists()

    rescue(e)
    no_apps("recovery setup")
    refused("release before any import", "recovery", "release")
    refused("apply during the hold", "apply", "--all")
    good = receipt(e, "good")
    cases = {
        "receipt without the external input": receipt(e, "no-external", external=[]),
        "receipt of the newer point": receipt(e, "newer", manifestSHA256=e["p2"]["manifestSHA256"],
                                              generation=e["p2"]["generation"]),
        "receipt with another manifest digest": receipt(e, "digest", manifestSHA256=e["p2"]["manifestSHA256"]),
        "receipt of another generation": receipt(e, "generation", generation=e["p2"]["generation"]),
        "schema 1 receipt": receipt(e, "schema", schema=1),
        "receipt with an unknown input": receipt(e, "unknown", external=EXTERNAL + ["books/shared/elsewhere"]),
    }
    for name, rec in cases.items():
        refused(name, *restore_args(gen, rec, True), reason="receipt")
    refused("receipt without the external input (import)", *restore_args(gen, cases["receipt without the external input"], False),
            reason="does not confirm")
    for name, copy in tamper(gen, p2):
        refused(f"restore of {name}", *restore_args(copy, good, False))
    # Missing or populated local inputs.
    MEDIA.rename(HOME / "media-away")
    refused("missing external folder", *restore_args(gen, good, False), reason="media")
    (HOME / "media-away").rename(MEDIA)
    run("install", "-d", "-m", "700", "-o", "owner", "-g", "owner", str(VAULT))
    as_owner_py("import sys; open(sys.argv[1], 'w').write('stale')", str(VAULT / "stale"))
    refused("populated cold folder", *restore_args(gen, good, True), reason="not empty")
    refused("populated cold folder (import)", *restore_args(gen, good, False), reason="not empty")
    shutil.rmtree(VAULT)
    # The newer point's config does not match this generation.
    shutil.move(CONFIG, Path("/srv/hive-p1"))
    CONFIG.mkdir()
    run("tar", "--no-same-owner", "-xf", str(IN / "external/p2/config.tar"), "-C", str(CONFIG))
    run("chown", "-R", "owner:owner", str(CONFIG))
    refused("the newer point's config", *restore_args(gen, good, False), reason="config")
    shutil.rmtree(CONFIG)
    shutil.move(Path("/srv/hive-p1"), CONFIG)
    assert not zone_storage() and not VAULT.exists(), zone_storage()
    no_apps("refused inputs")

    doc = owner_json(*restore_args(gen, good, True))
    check_restore(doc, e, True)
    assert not zone_storage() and not VAULT.exists()

    # Interrupt the real import once something landed in a zone.
    p = subprocess.Popen([*HIVE, *restore_args(gen, good, False), "--json"], start_new_session=True,
                         stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    deadline = time.monotonic() + 900
    partial = {}
    while p.poll() is None and time.monotonic() < deadline:
        partial = zone_storage(strict=False)
        if partial:
            os.killpg(p.pid, signal.SIGKILL)
            break
        time.sleep(0.2)
    p.wait(timeout=60)
    assert partial, ("the import ended before it could be interrupted", p.returncode, p.stdout.read()[-800:])
    time.sleep(5)
    run("pgrep", "-u", "owner", "-f", "backup restore", ok=False)  # no client left
    print("interrupted import left", zone_storage())
    held_partial(gen, good)
    done("hold")


def held_partial(gen, rec):
    no_apps("partial import")
    assert owner_json("status")["recoveryPhase"] == "importing"
    refused("restore over a partial import", *restore_args(gen, rec, False))
    refused("release of a partial import", "recovery", "release")
    refused("apply over a partial import", "apply", "--all")
    no_apps("after refusals")


def hold_reboot():
    guard(False)
    step("hold-reboot", "hold")
    booted()
    assert_offline()
    time.sleep(10)
    e = load_expect()
    held_partial(RESTORE / e["p1"]["generation"], RECEIPTS / "good.json")
    done("hold-reboot")
    print("PASS refused inputs; an interrupted import stays held through a reboot")


def check_restore(doc, e, dry):
    assert doc["outcome"] == ("checked" if dry else "restored") and doc["dryRun"] is dry, doc
    r = doc["result"]
    assert r["generation"] == e["p1"]["generation"] and r["manifestSHA256"] == e["p1"]["manifestSHA256"], r
    assert set(ARCHIVED) <= set(r["stores"]) <= set(STORES), r["stores"]
    assert all(any(a == n or a.endswith("/" + n) for a in r["apps"]) for _, n in APPS), r["apps"]
    assert sorted(s["id"] for s in doc["stores"]) == sorted(STORES), doc["stores"]
    expected = "held" if dry else "ready"
    assert r["phase"] == expected, r
    assert owner_json("status")["recoveryPhase"] == expected
    print(f"restore {'dry run' if dry else 'import'}: phase {r['phase']!r}, stores {r['stores']}, apps {r['apps']}")


def restore():
    """Machine B2: a full import, held until the release."""
    guard(True)
    step("restore")
    e, gen, manifest = fresh(1001)
    rescue(e, restored_settings=True)
    no_apps("recovery setup")
    good = receipt(e, "good")
    check_restore(owner_json(*restore_args(gen, good, True)), e, True)
    t = time.monotonic()
    check_restore(owner_json(*restore_args(gen, good, False)), e, False)
    print(f"import took {time.monotonic() - t:.1f} s")
    found = zone_storage()
    for zone, vols in VOLUMES.items():
        assert sorted(found[zone]["volumes"]) == sorted(vols), found
    apps = {f"{a['zone']}/{a['name']}": a for a in manifest["plan"]["apps"]}
    want = {z: {apps[f"{z}/{n}"]["imageId"] for zz, n in APPS if zz == z} for z in VOLUMES}
    want["books"].add(e["p1"]["releases"]["peer"]["previous"])
    for zone, ids in want.items():
        assert ids <= set(found[zone]["images"]), (zone, ids, found[zone]["images"])
    assert host_tree(VAULT) == e["p1"]["vault"]
    no_apps("imported")
    refused("apply before the release", "apply", "--all")
    refused("a second import", *restore_args(gen, good, False))
    done("restore")
    print("PASS imported the older point; every app stays held")


def stores_made():
    """Each volume with its creation time: a volume made again differs."""
    return {zone: sorted(run("in-zone", zone, "podman", "volume", "inspect", "--format",
                             "{{.Name}} {{.CreatedAt}}", *vols, timeout=60).splitlines())
            for zone, vols in VOLUMES.items()}


def held_journal():
    """The peer's journal while the hold refuses `hive shell`."""
    return run("in-zone", "books", "podman", "exec", "peer", "cat", "/data/journal", timeout=60)


def preview(p1, phase):
    doc = owner_json("recovery", "release", "--dry-run")
    r = doc["result"]
    assert doc["outcome"] == "checked" and doc["dryRun"] is True and r["phase"] == phase, doc
    assert r["generation"] == p1["generation"] and r["manifestSHA256"] == p1["manifestSHA256"], r
    assert not r.get("mounts"), r
    return " ".join(owner("recovery", "release", "--dry-run").split())


def partial_release(p1, gen):
    """One app cannot start: the release fails after the hold has moved to
    releasing, with the other zone's apps running. Returns what the retry
    must leave as it is."""
    marker = Path("/var/lib/hive/restore.json")
    made = stores_made()
    assert "The restored apps remain held." in preview(p1, "ready")
    # Bound and never listening: ntfy cannot publish its port, and whoever
    # connects is refused at once. The port is free again after the block.
    with socket.socket() as taken:
        taken.bind(("127.0.0.1", 20000))
        p = refused("release while ntfy's port is taken", "recovery", "release", reason="alerts/notify")
        fault = json.loads(p.stdout)
        assert fault["outcome"] == "failed" and fault["recoveryPhase"] == "releasing", fault
        assert run("journalctl", "-b", "-q", "-o", "cat", "-g", "address already in use"), "another fault"
        held = marker.read_bytes()
        assert json.loads(held)["phase"] == "releasing"
        st = wait_healthy(apps=APPS[1:])  # books runs
        assert st[APPS[0]].get("health") != "healthy", st[APPS[0]]
        doc = owner_json("status")
        assert doc["recoveryPhase"] == "releasing", doc
        assert any("Some apps may have started" in n for n in doc["notes"]), doc["notes"]
        running = {k: st[k]["container"]["id"] for k in APPS[1:]}
        text = preview(p1, "releasing")
        assert "some apps may already be running" in text and "remain held" not in text, text
        for args in (("apply", "--all"), ("restart", "--app", "peer"), ("release", "rollback", "--app", "peer")):
            msg = " ".join(run(*HIVE, *args, ok=False).split())
            assert "Recovery is held" in msg, (args, msg)
            print(f"refused {' '.join(args)} during a partial release: {msg[:120]}")
        refused("an import over a partial release", *restore_args(gen, RECEIPTS / "good.json", False))
        st = status()
        assert {k: st[k]["container"]["id"] for k in running} == running, (running, st)
        assert marker.read_bytes() == held and stores_made() == made
        lines = held_journal()
    print("partial release: books runs, notify does not, ordinary changes stay blocked")
    return made, running, lines


def held_reboot():
    """Still held after a reboot; a release that fails halfway, its retry,
    then the older point's data."""
    guard(False)
    step("held-reboot", "restore")
    booted()
    assert_offline()
    time.sleep(10)
    no_apps("reboot during the hold")
    assert owner_json("status")["recoveryPhase"] == "ready"
    e = load_expect()
    p1 = e["p1"]
    made, running, lines = partial_release(p1, RESTORE / p1["generation"])
    doc = owner_json("recovery", "release")
    assert doc["outcome"] == "released" and doc["result"]["generation"] == p1["generation"], doc
    assert doc["result"]["phase"] == "released", doc["result"]
    assert "recoveryPhase" not in owner_json("status")
    st = wait_healthy()
    ntfy_wait()
    # The retry went on from there: the same volumes, the apps that ran
    # still run, and the peer only appended to its journal.
    assert stores_made() == made and {k: containers(st)[k] for k in running} == running, (made, running, st)
    assert shell("peer", "cat", "/data/journal").startswith(lines + "\n")
    print("retried release: notify started, books kept its containers, every volume is the restored one")
    check_point(e, st)
    # New writes, then roll the peer back to its previous release offline.
    send("restored-text")
    send("restored-upload", True)
    n = int(psql("INSERT INTO events SELECT max(n) + 1 FROM events RETURNING n"))
    Path("restored-event").write_text(str(n))
    rolled = owner_json("release", "rollback", "--app", "peer")
    assert rolled["held"] is True, rolled
    st = wait_healthy()
    assert st[("books", "peer")]["imageId"] == p1["releases"]["peer"]["previous"]
    assert shell("peer", "cat", "/app/version") == "v1"
    time.sleep(1)
    assert journal()[-1][1] == "v1"
    print("rolled back the peer offline to", st[("books", "peer")]["imageId"][:12])
    done("held-reboot")
    print("PASS released only after the import, through a failed release; older point, new writes and rollback")


def check_point(e, st):
    p1 = e["p1"]
    gen = RESTORE / p1["generation"]
    manifest = json.loads((gen / "manifest.json").read_text())
    for k in APPS:
        a = p1["apps"][f"{k[0]}/{k[1]}"]
        assert st[k]["imageId"] == a["imageId"] and st[k]["container"]["id"] != a["container"], (k, st[k])
    # ntfy: every message acknowledged before the capture, none after.
    h = history()
    got = {l: r["id"] for l, r in h.items() if not l.startswith("restored")}
    assert all(got.get(l) == i for l, i in p1["ntfyMust"].items()), "an acknowledged message is missing"
    assert not set(got) & set(p1["ntfyAfter"]), sorted(set(got) & set(p1["ntfyAfter"]))
    assert set(got) <= set(p1["ntfyAllowed"]), sorted(set(got) - set(p1["ntfyAllowed"]))
    assert downloads({l: h[l] for l in p1["downloads"]}) == p1["downloads"]
    assert shell("notify", "stat", "-c", "%u:%g %a %n", "/data", "/data/attachments", "/data/cache.db") == p1["notifyData"]
    # PostgreSQL: the marker, the summary, a gapless run, no uncommitted row.
    assert psql("SELECT id FROM checkpoint") == p1["marker"]
    assert psql(SUMMARY) == p1["summary"]
    assert psql("SELECT title FROM books WHERE id=1") != "edited after p1"
    count, top, negative = psql("SELECT count(*), max(n), count(*) FILTER (WHERE n < 0) FROM events").split("|")
    assert count == top and negative == "0", (count, top, negative)
    lo, hi = p1["events"]
    restored = int(top) - (1 if Path("restored-event").exists() else 0)
    assert lo <= restored <= hi, (restored, p1["events"])
    assert shell("books-db", "stat", "-c", "%u:%g %a %n", "/var/lib/postgresql/data") == p1["booksData"]
    # Peer: mixed owners, links and modes exactly; a gapless journal.
    assert app_tree("peer", "/data", "journal") == p1["peer"]
    # The point's lines are those of processes that ran on A; this
    # machine's processes write new tokens.
    rows = journal()
    n_point = next((n for n, _, t in rows if t not in p1["tokens"]), rows[-1][0] + 1) - 1
    assert all(t in p1["tokens"] for _, _, t in rows[:n_point])
    lo, hi = p1["journal"]
    assert lo <= n_point <= hi, (n_point, p1["journal"])
    # Owner folders on the host and through the app's views.
    assert host_tree(VAULT) == p1["vault"] and host_tree(MEDIA) == p1["media"]
    strip = lambda rows: [r[:2] + r[4:] for r in rows]
    assert strip(app_tree("peer", "/vault")) == strip(p1["vault"])
    assert strip(app_tree("peer", "/media")) == strip(p1["media"])
    run(*HIVE, "shell", "--app", "peer", "--", "touch", "/media/probe", ok=False)
    # The live plan and release records match the manifest's.
    plan = check_plan(owner_json("backup", "plan", "--all"))
    assert plan["configSHA256"] == manifest["configSHA256"] == p1["configSHA256"]
    assert plan["stores"] == manifest["plan"]["stores"] and plan["stops"] == manifest["plan"]["stops"]
    same = ("zone", "name", "image", "imageId", "previousImageId", "localImage", "pinnedDigest", "releaseDigest", "user", "group",
            "secrets", "network")
    was = {(a["zone"], a["name"]): a for a in manifest["plan"]["apps"]}
    # A local build keeps its exact image ID, but its manifest digest
    # belongs to the target Podman store. Compare both saved slots to
    # that store, and keep the original registry digests unchanged.
    records = {name: dict(rec) for name, rec in p1["releases"].items()}
    for slot in ("current", "previous"):
        image = records["peer"][slot]
        inspected = run("in-zone", "books", "podman", "image", "inspect",
                        "--format", "{{.Id}} {{.Digest}}", image)
        actual, digest = inspected.split()
        assert actual == image and digest.startswith("sha256:") and len(digest) == 71, inspected
        records["peer"][slot + "Digest"] = digest
    was[("books", "peer")]["releaseDigest"] = records["peer"]["currentDigest"]
    for a in plan["apps"]:
        before = was[(a["zone"], a["name"])]
        changed = {k: (before.get(k), a.get(k)) for k in same if before.get(k) != a.get(k)}
        assert not changed, (a["name"], changed)
    for app, rec in records.items():
        got_record = release_record(app)
        assert got_record == rec, (app, got_record, rec)
    assert "Nothing to change." in owner("apply", "--all", "--dry-run")
    assert_offline()
    print(f"PASS point {p1['marker']}: {len(got)} ntfy messages, PostgreSQL rows 1..{restored}, "
          "peer tree, owner folders, images, plan and release records")


def final():
    """After a reboot: the same data, then a new capture of the recovery."""
    guard(False)
    step("final", "held-reboot")
    booted()
    assert_offline()
    e = load_expect()
    p1 = e["p1"]
    st = wait_healthy()
    ntfy_wait()
    h = history()
    assert {"restored-text", "restored-upload"} <= set(h)
    assert all(h[l]["id"] == i for l, i in p1["ntfyMust"].items())
    downloads({l: h[l] for l in ("restored-upload", *p1["downloads"])})
    assert psql("SELECT id FROM checkpoint") == p1["marker"] and psql(SUMMARY) == p1["summary"]
    n = int(Path("restored-event").read_text())
    assert psql(f"SELECT count(*) FROM events WHERE n <= {n}") == str(n)
    assert app_tree("peer", "/data", "journal") == p1["peer"]
    assert shell("peer", "cat", "/app/version") == "v1" and journal()[-1][1] == "v1"
    assert release_record("peer")["held"] is True
    assert host_tree(VAULT) == p1["vault"]
    assert "Nothing to change." in owner("apply", "--all", "--dry-run")
    before = containers(st)
    doc = owner_json("backup", "prepare", "--all", "--allow-stop", "--output", str(GENERATIONS))
    st = wait_healthy()
    assert all(containers(st)[k] != before[k] for k in APPS)
    gen = Path(doc["result"]["directory"])
    v = owner_json("backup", "verify", "--input", str(gen))
    assert v["outcome"] == "verified" and v["result"]["manifestSHA256"] == doc["result"]["manifestSHA256"], v
    m = json.loads((gen / "manifest.json").read_text())
    old = json.loads((RESTORE / p1["generation"] / "manifest.json").read_text())
    assert m["plan"]["stores"] == old["plan"]["stores"] and m["configSHA256"] == old["configSHA256"]
    images = {a["id"].removeprefix("image/") for a in m["artifacts"] if a["id"].startswith("image/")}
    assert {st[k]["imageId"] for k in APPS} <= images
    assert sorted(a["id"] for a in m["artifacts"] if not a["id"].startswith("image/")) == ARCHIVED
    send("after-recapture")
    assert_offline()
    # Only now allow the normal host checks to reach the Internet.
    run("nft", "delete", "table", "inet", "drill_offline")
    print(owner("check").splitlines()[-1])
    done("final")
    print(f"PASS recovered host after reboot; new generation {gen.name} verified")


def fixture(folder):
    """Only the config folder, for checks outside a guest."""
    root = Path(folder)
    assert root.is_dir() and not any(root.iterdir()), "give an empty folder"
    write_config(root)
    print(f"wrote {len(FILES) + 1} files to {root}")


if __name__ == "__main__":
    if len(sys.argv) == 3 and sys.argv[1] == "fixture":
        fixture(sys.argv[2])
        sys.exit()
    phase, = sys.argv[1:]
    phases = {"source": source, "hold": hold, "hold-reboot": hold_reboot, "restore": restore,
              "held-reboot": held_reboot, "final": final}
    if phase not in phases:
        sys.exit(f"phase is one of {', '.join(phases)}")
    start = time.monotonic()
    phases[phase]()
    print(f"{phase} inside guest took {time.monotonic() - start:.1f} s")
