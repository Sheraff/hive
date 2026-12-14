"""Backup drill. Run only via test/recovery/inputs.sh in a synthetic guest.

One zone holds a SQLite app (open WAL) and a PostgreSQL app with a reader;
both apps view one original shared folder. The config declares [backup]
policies and export hooks. `hive backup prepare` produces two generations
while other clients keep writing; an external capture, driven by each
generation's manifest, takes the original folder, the config folder and the
host settings. The replacement verifies both generations with
`hive backup verify`, refuses tampered ones, matches the preserved config
folder with `hive backup verify --config` before Hive is installed, and
restores the older point from its manifest under another owner UID.
"""
from pathlib import Path
import hashlib
import hmac
import json
import re
import secrets
import shutil
import subprocess
import sys
import time

import guest
import postgres
from guest import APP, CONFIG, HIVE, IDLE, LIVE, SHARE, apply, get, prepare, run, shell, shell_cmd
from postgres import CLIENT, DB, HEALTH, SQL, SUMMARY, ZONE, sql

OUTPUT = Path("/home/owner/exports")  # the owner's output root for hive backup prepare
STORE = Path("store")    # generations plus the external capture, travels as one archive
KEYS = Path("keys")      # secret values, travel separately
SETTINGS = Path("/etc/hive/hive.conf")
# The registry pins each app declares, written out rather than derived:
# (Image= line, the repository@digest Podman runs, the expected pinnedDigest).
# Each is a tag beside a digest, so the plan must record the digest and
# imageArchiveRequired false. A planner that misreads them fails here.
PYTHON_DIGEST = "sha256:6bc28f6cfba85a85d34966da658f646347947ed5b8d39bfc66360dc7c4ea19fd"
POSTGRES_DIGEST = "sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"
PINS = {
    "ledger": ("docker.io/library/python:3.13-alpine@" + PYTHON_DIGEST,
               "docker.io/library/python@" + PYTHON_DIGEST, PYTHON_DIGEST),
    "books-db": ("docker.io/library/postgres:17-trixie@" + POSTGRES_DIGEST,
                 "docker.io/library/postgres@" + POSTGRES_DIGEST, POSTGRES_DIGEST),
    "reader": ("docker.io/library/postgres:17-trixie@" + POSTGRES_DIGEST,
               "docker.io/library/postgres@" + POSTGRES_DIGEST, POSTGRES_DIGEST),
}
IMAGE_FIELDS = ("image", "runningImage", "imageId", "pinnedDigest", "imageArchiveRequired", "localImage")

# Export hooks. Each fragment writes one file into HIVE_BACKUP_DIR. Restore
# recipes: ledger.db streams into the empty volume under a new name, passes
# integrity_check, then takes its name; books.pgdump goes through
# pg_restore --single-transaction into a freshly initialized cluster.
SQLITE_EXPORT = r"""hive shell --app ledger -- python -c '
import sqlite3, sys
src = sqlite3.connect("/data/ledger.db", timeout=30)
mem = sqlite3.connect(":memory:")
src.backup(mem)  # one step: a consistent read while writers continue
assert mem.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
sys.stdout.buffer.write(mem.serialize())' > "$HIVE_BACKUP_DIR/ledger.db"
"""
PG_EXPORT = """hive shell --app books-db -- pg_dump --format=custom --no-owner --no-acl postgres \\
  > "$HIVE_BACKUP_DIR/books.pgdump"
"""
SQLITE_CHECK = """python3 -c 'import sqlite3, sys
db = sqlite3.connect("file:" + sys.argv[1] + "?mode=ro&immutable=1", uri=True)
assert db.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
db.execute("SELECT id FROM checkpoint").fetchone()[0]' "$HIVE_BACKUP_DIR/ledger.db"
"""
PG_CHECK = 'test "$(head -c 5 "$HIVE_BACKUP_DIR/books.pgdump")" = PGDMP\n'
HOOK = "#!/bin/sh\nset -eu\n"

# Clients that keep writing while prepare runs. Each one counts up from the
# last committed row, so a consistent export holds 1..n without a gap.
TICKS = """import os, sqlite3, time
db = sqlite3.connect('/data/ledger.db', timeout=30)
n = db.execute('SELECT coalesce(max(n), 0) FROM ticks').fetchone()[0]
while not os.path.exists('/tmp/stop-writer'):
    n += 1
    db.execute('INSERT INTO ticks VALUES (?)', (n,))
    db.commit()
    time.sleep(0.005)
"""
EVENTS = ("while [ ! -e /tmp/stop-writer ]; do psql -XAtq -v ON_ERROR_STOP=1 "
          "-c 'INSERT INTO events SELECT coalesce(max(n), 0) + 1 FROM events'; done")
OPEN_TX = "BEGIN; INSERT INTO events VALUES (-1); SELECT pg_sleep(3600);"


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def hive_json(*args):
    return json.loads(run(*HIVE, *args, "--json"))


def refused(*cmd):
    """A refusal must exit nonzero; return its JSON error."""
    p = subprocess.run([*cmd, "--json"], capture_output=True, text=True, timeout=300)
    assert p.returncode != 0, (cmd, p.stdout[-800:])
    doc = json.loads(p.stdout)
    assert doc["outcome"] in ("refused", "failed"), doc
    return (doc["outcome"] + ": " + " ".join([doc["error"], *doc.get("problems", [])]))[:240]


def write_hooks(zone_level):
    """Point A uses an app hook per data app, point B one coordinated zone hook."""
    hooks = {"ledger": (SQLITE_EXPORT, SQLITE_CHECK), "books-db": (PG_EXPORT, PG_CHECK)}
    for app in hooks:
        for name in ("backup.sh", "verify.sh"):
            (ZONE / app / name).unlink(missing_ok=True)
    if zone_level:
        (ZONE / "backup.sh").write_text(HOOK + SQLITE_EXPORT + PG_EXPORT)
        (ZONE / "verify.sh").write_text(HOOK + SQLITE_CHECK + PG_CHECK)
    else:
        for app, (export, check) in hooks.items():
            (ZONE / app / "backup.sh").write_text(HOOK + export)
            (ZONE / app / "verify.sh").write_text(HOOK + check)


def policies():
    folder = "[folders]\nlibrary = /srv/library\n"
    (APP / "hive.conf").write_text(folder + "\n[backup]\nledger-db = script\nfolder:library = files\n")
    (ZONE / "reader/hive.conf").write_text(folder + "\n[backup]\nbooks-socket = disposable\nfolder:library = files\n")
    (ZONE / "books-db/hive.conf").write_text("[backup]\nbooks-data = script\nbooks-socket = disposable\n")


def mark(point, values):
    """The drill's point marker, in every store, with nothing else writing it."""
    shell("python", "-c", """import sqlite3,sys
db = sqlite3.connect('/data/ledger.db', timeout=30)
db.execute("DELETE FROM checkpoint")
db.execute("INSERT INTO checkpoint VALUES (?)", (sys.argv[1],))
db.execute("UPDATE entries SET value=?", (sys.argv[2],))
db.commit()""", point, values["ledger"])
    sql(f"DELETE FROM checkpoint; INSERT INTO checkpoint VALUES ('{point}');"
        f"UPDATE books SET title='{values['books']}' WHERE id=1;")
    (SHARE / "checkpoint").write_text(point)
    run("chown", "owner:owner", str(SHARE / "checkpoint"))


def counts():
    ticks = int(shell("python", "-c", "import sqlite3; print(sqlite3.connect('/data/ledger.db', timeout=30)"
                      ".execute('SELECT coalesce(max(n),0) FROM ticks').fetchone()[0])"))
    return ticks, int(sql("SELECT coalesce(max(n),0) FROM events"))


def image_identity(plan):
    """Every app of the drill is unmanaged, declares the tag+digest pin in
    PINS and runs it as Podman does, repository@digest. The plan records the
    pin's digest and needs no image archive for it."""
    out = {}
    assert {PINS["ledger"][0], PINS["books-db"][0]} == {guest.IMAGE, postgres.IMAGE}
    assert sorted(app["name"] for app in plan["apps"]) == sorted(PINS), plan["apps"]
    for app in plan["apps"]:
        image, running, digest = PINS[app["name"]]
        assert app["image"] == image, (app, image)
        assert app["runningImage"] == running, (app, running)
        assert re.fullmatch(r"[0-9a-f]{64}", app.get("imageId") or ""), app
        assert not app.get("localImage"), app
        assert app.get("pinnedDigest") == digest, (app, digest)
        assert app["imageArchiveRequired"] is False, app
        out[app["name"]] = (running, app["pinnedDigest"], app["imageArchiveRequired"])
    return out


def external(point, manifest, config):
    """What the external backup system copies, chosen from the manifest."""
    plan = manifest["plan"]
    files = sorted({m["path"] for m in plan["mounts"] if m.get("policy") == "files"})
    views = {m["view"] for m in plan["mounts"] if m.get("view")}
    assert files == [str(SHARE)], files
    assert views and not any(v == p or v.startswith(p + "/") for v in views for p in files), views
    base = STORE / "external" / point
    base.mkdir(parents=True)
    for path in files + [config]:
        run("tar", "--numeric-owner", "--sort=name", "-cf", str(base / (Path(path).name + ".tar")), "-C", path, ".")
    shutil.copy(SETTINGS, base / "hive.conf")
    sums = "".join(f"{sha256(p.read_bytes())}  {p.name}\n" for p in sorted(base.iterdir()))
    (base / "SHA256SUMS").write_text(sums)


def capture(label, scope, key):
    point = f"{label}-{secrets.token_hex(4)}"
    values = {"ledger": f"ledger-{label}-{secrets.token_hex(4)}", "books": f"title-{label}"}
    mark(point, values)
    https = values["ledger"] + "/" + hmac.new(key, (SHARE / "token").read_bytes(), "sha256").hexdigest()
    assert get() == https
    plan = hive_json("backup", "plan", *scope)
    assert plan["outcome"] == "planned" and not plan["problems"], plan["problems"]
    assert sql("SELECT state FROM pg_stat_activity WHERE query LIKE '%pg_sleep(3600)%' "
               "AND pid <> pg_backend_pid()") == "active"
    before = counts()
    done = hive_json("backup", "prepare", *scope, "--output", str(OUTPUT))
    after = counts()
    assert done["outcome"] == "prepared" and done["configSHA256"] == plan["configSHA256"], done
    generation = Path(done["result"]["directory"])
    assert generation.parent == OUTPUT, generation
    manifest = json.loads((generation / "manifest.json").read_text())
    assert manifest["schema"] == 1 and manifest["plan"]["configSHA256"] == plan["configSHA256"]
    images = image_identity(manifest["plan"])
    assert [{k: x.get(k) for k in ("name", *IMAGE_FIELDS)} for x in plan["apps"]] == \
        [{k: x.get(k) for k in ("name", *IMAGE_FIELDS)} for x in manifest["plan"]["apps"]]
    print(f"point {label} images (runningImage, pinnedDigest, imageArchiveRequired):", images)
    external(point, manifest, done["config"])
    print(f"point {point}: {generation.name}, {done['result']['files']} files, "
          f"{done['result']['bytes']} B, {len(manifest['plan']['jobs'])} job(s); "
          f"ticks {before[0]}..{after[0]}, events {before[1]}..{after[1]} during prepare")
    return {"id": point, "generation": generation.name, "https": https, "summary": sha256(sql(SUMMARY).encode()),
            "during": [before, after]}


def backup():
    prepare(1000)
    key = secrets.token_bytes(32)
    KEYS.mkdir(mode=0o700)
    (KEYS / "verify.key").write_bytes(key)
    shutil.copy(KEYS / "verify.key", "fixture.key")  # guest.provision_key reads it
    SHARE.mkdir(mode=0o700)
    shutil.copy("serve.py", SHARE)
    (SHARE / "token").write_text(secrets.token_hex(16))
    (SHARE / "covers").mkdir()
    (SHARE / "covers" / "雪.bin").write_bytes(secrets.token_bytes(4096))
    run("chown", "-R", "owner:owner", str(SHARE))
    for app in ("ledger", "books-db", "reader"):
        (ZONE / app).mkdir(parents=True)
    shutil.copy("Caddyfile", CONFIG)
    policies()
    write_hooks(zone_level=False)
    (APP / "ledger.container").write_text(IDLE)
    (ZONE / "books-db/books-db.container").write_text(DB + HEALTH)
    (ZONE / "reader/reader.container").write_text(CLIENT + HEALTH)
    run("./candidate", "setup", "--owner", "owner", "--config", str(CONFIG))
    run("install", "-d", "-m", "700", "/etc/hive/secrets/books-db")
    run("install", "-m", "600", "/dev/null", "/etc/hive/secrets/books-db/init")
    Path("/etc/hive/secrets/books-db/init").write_text(secrets.token_hex(16))
    apply()
    shell("python", "-c", """import sqlite3
db = sqlite3.connect('/data/ledger.db')
db.executescript("CREATE TABLE entries(value TEXT); INSERT INTO entries VALUES ('seed');"
                 "CREATE TABLE checkpoint(id TEXT); CREATE TABLE ticks(n INTEGER PRIMARY KEY);")""")
    guest.provision_key()
    (APP / "ledger.container").write_text(LIVE)
    (APP / "proxy.caddy").write_text("ledger.hive.test {\n import site\n reverse_proxy 127.0.0.1:20000\n}\n")
    apply()
    sql(SQL + "CREATE TABLE checkpoint(id text); CREATE TABLE events(n int PRIMARY KEY);")
    writers = [subprocess.Popen([*shell_cmd(app), *cmd], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                                stderr=subprocess.PIPE)
               for app, cmd in [("ledger", ["python", "-c", TICKS]), ("reader", ["sh", "-c", EVENTS]),
                                ("reader", ["psql", "-XAtq", "-c", OPEN_TX])]]
    time.sleep(3)
    assert all(w.poll() is None for w in writers), [w.stderr.read() for w in writers]
    shell("sh", "-ec", "test -s /data/ledger.db-wal")
    points = [capture("a", ["--all"], key)]
    # Both hook levels at once is a conflict; the zone hook then owns the zone.
    write_hooks(zone_level=True)
    (ZONE / "ledger/backup.sh").write_text(HOOK + SQLITE_EXPORT)
    apply()
    conflict = json.loads(subprocess.run([*HIVE, "backup", "plan", "--zone", "books", "--json"],
                                         capture_output=True, timeout=300).stdout)
    assert conflict["problems"] and any("backup.sh" in p for p in conflict["problems"]), conflict
    print("refused hook conflict:", conflict["problems"][0][:200])
    (ZONE / "ledger/backup.sh").unlink()
    apply()
    print("refused --app inside a zone job:",
          refused(*HIVE, "backup", "prepare", "--app", "ledger", "--output", str(OUTPUT)))
    print("refused root:", refused("/usr/local/bin/hive", "backup", "prepare", "--zone", "books", "--output", "/root/x"))
    points.append(capture("b", ["--zone", "books"], key))
    latest = hive_json("backup", "verify", "--input", str(OUTPUT))
    assert Path(latest["result"]["directory"]).name == points[1]["generation"], latest
    shell("touch", "/tmp/stop-writer")
    run(*shell_cmd("reader"), "touch", "/tmp/stop-writer")
    sql("SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE query LIKE '%pg_sleep(3600)%' "
        "AND pid <> pg_backend_pid()")
    for w in writers:
        w.wait(timeout=60)
    mark("later", {"ledger": "later", "books": "later"})
    assert get().startswith("later/")
    run("cp", "-a", str(OUTPUT), str(STORE / "exports"))
    (STORE / "points.json").write_text(json.dumps(points, indent=1) + "\n")
    run("tar", "-cf", "store.tar", str(STORE))
    run("tar", "-cf", "keys.tar", str(KEYS))
    print("PASS two generations prepared under live writers; later writes are outside both")


VERIFY = ["runuser", "-u", "owner", "--", "/home/owner/hive", "backup", "verify", "--input"]


def verify(path):
    return json.loads(run(*VERIFY, str(path), "--json"))


def refuse_tampered(generation, other):
    """Damaged, extra and swapped-in files must each fail verification."""
    data = sorted(p for p in generation.rglob("*") if p.is_file() and p.name != "manifest.json")
    cases = {
        "flipped byte": lambda g: g.joinpath(data[0].relative_to(generation)).write_bytes(
            bytes([data[0].read_bytes()[0] ^ 1]) + data[0].read_bytes()[1:]),
        "extra file": lambda g: (g / "data" / "extra").write_text("x"),
        "edited manifest": lambda g: (g / "manifest.json").write_text(
            (g / "manifest.json").read_text().replace(sha256(data[0].read_bytes()), sha256(b"x"))),
        "file from the other point": lambda g: shutil.copy(
            next(other.rglob(data[0].name)), g / data[0].relative_to(generation)),
    }
    for name, damage in cases.items():
        copy = generation.parent / ("tampered-" + generation.name)
        shutil.copytree(generation, copy, symlinks=True)
        damage(copy)
        run("chown", "-R", "owner:owner", str(copy))
        print(f"refused {name}:", refused(*VERIFY, str(copy)))
        shutil.rmtree(copy)


def verify_config(generation, folder):
    """hive backup verify --config as the owner: exit code and JSON."""
    p = subprocess.run([*VERIFY, str(generation), "--config", str(folder), "--json"],
                       capture_output=True, text=True, timeout=300)
    return p.returncode, json.loads(p.stdout)


def snapshot(path):
    return sorted((str(p.relative_to(path)), p.lstat().st_mode, p.read_bytes() if p.is_file() else b"")
                  for p in path.rglob("*"))


def uninstalled():
    """No Hive settings, service, state or installed executable."""
    for path in (SETTINGS, Path("/var/lib/hive"), Path("/usr/local/bin/hive"),
                 Path("/etc/systemd/system/hive.service")):
        assert not path.exists(), path
    assert run("systemctl", "show", "hive.service", "-p", "LoadState", "--value") == "not-found"


def check_configs(exports, a, b, name):
    """Before setup: A's preserved config folder matches A; B's config and a
    changed hook are mismatches (exit 1, not usage), and no hook runs."""
    uninstalled()
    base = Path("/home/owner/configs")
    folders = {k: base / k for k in ("a", "b", "hook")}
    for k, point in (("a", a), ("b", b)):
        folders[k].mkdir(parents=True)
        run("tar", "--no-same-owner", "-xf", str(STORE / "external" / point["id"] / (name + ".tar")),
            "-C", str(folders[k]))
    shutil.copytree(folders["a"], folders["hook"], symlinks=True)
    ran = {s: Path("/home/owner") / f"{s}-ran" for s in ("backup", "verify")}
    for s, probe in ran.items():
        hook = folders["hook"] / "zones/books/ledger" / f"{s}.sh"
        assert hook.read_text().startswith(HOOK), hook
        hook.write_text(hook.read_text().replace(HOOK, HOOK + f"touch {probe}\n", 1))
        hook.chmod(0o755)
    run("chown", "-R", "owner:owner", str(base))
    before = {k: snapshot(f) for k, f in folders.items()}
    generation = {p["generation"]: exports / p["generation"] for p in (a, b)}
    ga, gb = generation[a["generation"]], generation[b["generation"]]

    for g, f, point in ((ga, folders["a"], a), (gb, folders["b"], b)):
        code, doc = verify_config(g, f)
        assert code == 0 and doc["outcome"] == "verified", doc
        c = doc["configCheck"]
        assert c["match"] is True and c["folder"] == str(f) and c["recordedSHA256"] == c["foundSHA256"], c
        assert c["recordedSHA256"] == doc["result"]["configSHA256"] == json.loads(
            (g / "manifest.json").read_text())["plan"]["configSHA256"], doc
    sha = {k: verify_config(g, f)[1]["configCheck"]["foundSHA256"] for k, g, f in
           (("a", ga, folders["a"]), ("b", gb, folders["b"]))}
    assert sha["a"] != sha["b"], sha

    for label, folder in (("B's config", folders["b"]), ("changed hook", folders["hook"])):
        code, doc = verify_config(ga, folder)
        assert code == 1 and doc["outcome"] == "mismatch", (code, doc)
        c = doc["configCheck"]
        assert c["match"] is False and c["recordedSHA256"] == sha["a"] and c["foundSHA256"] not in ("", sha["a"]), c
        assert doc["directory"] == str(ga) and doc["error"], doc
        if label == "B's config":
            assert c["foundSHA256"] == sha["b"], c
        print(f"refused {label} for point A:", (doc["outcome"] + ": " + doc["error"])[:200])
    # The reverse pairing is a mismatch too.
    code, doc = verify_config(gb, folders["a"])
    assert code == 1 and doc["outcome"] == "mismatch" and doc["configCheck"]["foundSHA256"] == sha["a"], doc
    # A missing folder fails without a digest; it is no mismatch and no usage error.
    code, doc = verify_config(ga, base / "absent")
    assert code == 1 and doc["outcome"] == "failed" and not doc["configCheck"].get("foundSHA256"), (code, doc)
    # Usage stays distinct: no --input is exit 2.
    p = subprocess.run([*VERIFY[:-1], "--config", str(folders["a"]), "--json"],
                       capture_output=True, text=True, timeout=60)
    assert p.returncode == 2, (p.returncode, p.stdout, p.stderr)

    assert not any(probe.exists() for probe in ran.values()), ran
    assert {k: snapshot(f) for k, f in folders.items()} == before
    uninstalled()
    shutil.rmtree(base)
    print("PASS --config matches A's preserved config; B's config and a changed hook are mismatches "
          "(exit 1); nothing ran or changed")
    return sha["a"]


def restore():
    assert not CONFIG.exists() and not SHARE.exists() and not Path("/var/lib/hive").exists()
    prepare(1001)  # The replacement's owner has another UID.
    run("tar", "-xf", "store.tar")
    run("tar", "-xf", "keys.tar")
    points = json.loads((STORE / "points.json").read_text())
    a, b = points
    exports = Path("/home/owner/restore")
    run("cp", "-a", str(STORE / "exports"), str(exports))
    run("chown", "-R", "owner:owner", str(exports))
    run("install", "-m", "755", "candidate", "/home/owner/hive")
    # No service and no settings yet: verify works from the package alone.
    for p in points:
        assert verify(exports / p["generation"])["result"]["directory"] == str(exports / p["generation"])
        ext = STORE / "external" / p["id"]
        for line in (ext / "SHA256SUMS").read_text().splitlines():
            digest, name = line.split("  ", 1)
            assert sha256((ext / name).read_bytes()) == digest, name
    assert Path(verify(exports)["result"]["directory"]).name == b["generation"]
    refuse_tampered(exports / a["generation"], exports / b["generation"])
    print("PASS both generations and external captures verified, tampering refused")

    generation = exports / a["generation"]
    manifest = json.loads((generation / "manifest.json").read_text())
    plan = manifest["plan"]
    assert not plan["problems"]
    ext = STORE / "external" / a["id"]
    host = {k.strip(): v.strip() for k, v in (l.split("=", 1) for l in guest.settings(ext / "hive.conf"))}
    recorded = check_configs(exports, a, b, Path(host["config"]).name)
    folder = next(m["path"] for m in plan["mounts"] if m.get("policy") == "files")
    # Original sources only; Hive regenerates the views on apply.
    for path, tar in ((folder, Path(folder).name), (host["config"], Path(host["config"]).name)):
        Path(path).mkdir(mode=0o700)
        run("tar", "--no-same-owner", "-xf", str(ext / (tar + ".tar")), "-C", path)
        run("chown", "-R", "owner:owner", path)  # single owner, mapped by name
    assert (SHARE / "checkpoint").read_text() == a["id"]
    # The config restored in place is the one A recorded, before anything runs.
    code, doc = verify_config(generation, CONFIG)
    assert code == 0 and doc["configCheck"]["match"] and doc["configCheck"]["foundSHA256"] == recorded, doc
    uninstalled()
    unit, proxy = APP / "ledger.container", APP / "proxy.caddy"
    live, route = unit.read_bytes(), proxy.read_bytes()
    unit.write_text(IDLE)
    proxy.unlink()
    run("./candidate", "setup", "--owner", host["owner"], "--config", host["config"])
    for app in plan["apps"]:
        for name in app.get("secrets", []):
            folder = Path("/etc/hive/secrets") / app["name"]
            run("install", "-d", "-m", "700", str(folder))
            if (KEYS / name).exists():  # out of band
                run("install", "-m", "600", str(KEYS / name), str(folder / name))
            else:  # bootstrap-only: a fresh value
                run("install", "-m", "600", "/dev/null", str(folder / name))
                (folder / name).write_text(secrets.token_hex(16))
    apply()

    files = {Path(f["path"]).name: generation / f["path"] for f in manifest["files"]}
    db = files["ledger.db"].read_bytes()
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
""", sha256(db), data=db)
    ledger = next(x for x in plan["apps"] if x["name"] == "ledger")
    assert shell("stat", "-c", "%u:%g", "/data/ledger.db") == ledger.get("user"), ledger
    assert sql("SELECT to_regclass('books') IS NULL") == "t"
    run(*shell_cmd("books-db"), "pg_restore", "--single-transaction", "--no-owner", "--no-acl",
        "--exit-on-error", "--dbname=postgres", data=files["books.pgdump"].read_bytes())
    check_data(a)
    unit.write_bytes(live)
    proxy.write_bytes(route)
    apply()
    check(a, manifest)
    Path("restored").touch()
    print("PASS replacement serves point", a["id"], "not", b["id"])


def check_data(point):
    (ticks_lo, events_lo), (ticks_hi, events_hi) = point["during"]
    ticks = shell("python", "-c", "import sqlite3; db = sqlite3.connect('/data/ledger.db'); print("
                  "db.execute('SELECT id FROM checkpoint').fetchone()[0], "
                  "*db.execute('SELECT count(*), max(n) FROM ticks').fetchone())").split()
    assert ticks[0] == point["id"] and ticks[1] == ticks[2], ticks
    assert ticks_lo < int(ticks[2]) <= ticks_hi, (ticks, point["during"])
    events = sql("SELECT count(*), max(n), count(*) FILTER (WHERE n < 0) FROM events").split("|")
    assert events[0] == events[1] and events[2] == "0", events
    assert events_lo < int(events[1]) <= events_hi, (events, point["during"])
    assert sql("SELECT id FROM checkpoint") == point["id"]
    assert sha256(sql(SUMMARY).encode()) == point["summary"]
    print(f"PASS point {point['id']}: SQLite {ticks[2]} and PostgreSQL {events[1]} gapless rows "
          "from the live writers, no uncommitted row, same books summary")


def wait(manifest):
    for app in manifest["plan"]["apps"]:
        digest = app["image"].split("@", 1)[1]
        run(*HIVE, "wait", "--app", app["name"], "--digest", digest, "--timeout", "180s")


def check(point, manifest):
    """Compare the rebuilt machine with the manifest's plan."""
    recorded = manifest["plan"]
    wait(manifest)
    assert get() == point["https"]
    now = hive_json("backup", "plan", "--all")
    assert now["outcome"] == "planned" and not now["problems"], now["problems"]
    assert now["configSHA256"] == recorded["configSHA256"], (now["configSHA256"], recorded["configSHA256"])
    same = ("zone", "name", "zoneUid", "image", "imageId", "user", "secrets", "job", *IMAGE_FIELDS)
    for was, app in zip(recorded["apps"], now["apps"], strict=True):
        assert {k: was.get(k) for k in same} == {k: app.get(k) for k in same}, (was, app)
        assert was["containerId"] != app["containerId"]
    fields = ("zone", "app", "kind", "key", "name", "path", "target", "view", "access", "policy")
    assert [{k: m.get(k) for k in fields} for m in recorded["mounts"]] == \
        [{k: m.get(k) for k in fields} for m in now["mounts"]]
    assert [(j["zone"], j.get("app"), j["prepareSHA256"]) for j in recorded["jobs"]] == \
        [(j["zone"], j.get("app"), j["prepareSHA256"]) for j in now["jobs"]]
    for m in now["mounts"]:
        if m["kind"] == "shared":
            error = run(*shell_cmd(m["app"]), "touch", m["target"] + "/probe", deny=True)
            assert "Read-only" in error, error
    assert image_identity(now) == image_identity(recorded)
    code, doc = verify_config(Path("/home/owner/restore") / point["generation"], CONFIG)
    assert code == 0 and doc["configCheck"]["match"], doc
    assert "Nothing to change." in run(*HIVE, "apply", "--all", "--dry-run")
    print(run(*HIVE, "check").splitlines()[-1])
    print("PASS config digest and folder, images and image metadata, zone IDs, users, mounts and jobs "
          "match the manifest; new container IDs")


def reboot():
    a = json.loads((STORE / "points.json").read_text())[0]
    manifest = json.loads((Path("/home/owner/restore") / a["generation"] / "manifest.json").read_text())
    for _ in range(90):
        try:
            if get() == a["https"]:
                break
        except RuntimeError:
            pass
        time.sleep(2)
    wait(manifest)
    check_data(a)
    check(a, manifest)
    print("PASS replacement after reboot")


if __name__ == "__main__":
    if not __debug__ or Path.cwd() != Path("/root/drill"):
        sys.exit("Run via test/recovery/inputs.sh")
    phase, = sys.argv[1:]
    marker = Path("restored" if phase == "reboot" else "/run/hive-recovery-guest")
    if not marker.is_file():
        sys.exit("Missing disposable guest marker")
    start = time.monotonic()
    {"backup": backup, "restore": restore, "reboot": reboot}[phase]()
    print(f"{phase} inside guest took {time.monotonic() - start:.1f} s")
