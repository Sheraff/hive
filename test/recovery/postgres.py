"""Run only via test/recovery/run.sh postgres in a synthetic guest."""
from pathlib import Path
import hashlib
import json
import secrets
import shutil
import sys
import time

from guest import CONFIG, HIVE, SHARE, apply, prepare, run, shell_cmd

# Same public image on both machines. No listener on TCP, even during setup.
IMAGE = "docker.io/library/postgres:17-trixie@sha256:97fb53376be3e4fb1a8a61421daa69dcc3bf2fa39bda3259f5245f9a455af1a9"
ZONE = CONFIG / "zones" / "books"
BASE = f"""
Image={IMAGE}
User=999:999
Network=none
ReadOnly=true
DropCapability=ALL
NoNewPrivileges=true
Environment=PGHOST=/var/run/postgresql PGUSER=postgres PGDATABASE=postgres
"""
DB = """[Container]
ContainerName=books-db
""" + BASE + """Volume=books-data:/var/lib/postgresql/data:U
Volume=books-socket:/var/run/postgresql:U
Environment=POSTGRES_PASSWORD_FILE=/run/secrets/init
Secret=books-db:init,target=/run/secrets/init,uid=999,gid=999,mode=0400
Exec=postgres -c listen_addresses=
"""
CLIENT = """[Unit]
After=books-db.service
Wants=books-db.service
AssertPathIsMountPoint=/var/lib/hive/folders/reader/library

[Container]
ContainerName=reader
""" + BASE + """Volume=books-socket:/var/run/postgresql:ro
Volume=/var/lib/hive/folders/reader/library:/library:ro
Exec=sleep infinity
"""
HEALTH = """HealthCmd=pg_isready -q
HealthInterval=10s
HealthTimeout=4s
HealthStartupCmd=pg_isready -q
HealthStartupInterval=2s
HealthStartupTimeout=4s

[Service]
Restart=on-failure
TimeoutStartSec=90
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5

[Install]
WantedBy=default.target
"""
SQL = """
CREATE TABLE authors(id int PRIMARY KEY);
INSERT INTO authors SELECT generate_series(1,100);
CREATE TABLE books(
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    author int NOT NULL REFERENCES authors,
    title text NOT NULL,
    cover bytea NOT NULL
);
INSERT INTO books(author, title, cover)
SELECT (i % 100)+1, '雪 — ' || i, decode(string_agg(md5(i::text || ':' || j), '' ORDER BY j), 'hex')
FROM generate_series(1,80000) i, generate_series(1,24) j GROUP BY i ORDER BY i;
"""
SUMMARY = """
SELECT count(*), max(books.id), md5(string_agg(md5(title || encode(cover,'hex') || author::text),'' ORDER BY books.id))
FROM books JOIN authors ON authors.id=books.author;
SELECT last_value, is_called FROM books_id_seq;
SELECT count(*) FROM pg_constraint WHERE conrelid='books'::regclass AND contype='f' AND convalidated;
"""


def sql(text, previous=False):
    return run(*shell_cmd("reader", previous), "psql", "-XAtq", "-v", "ON_ERROR_STOP=1",
               "-c", text)


def provision(binary, uid):
    assert not CONFIG.exists() and not SHARE.exists()
    prepare(uid)
    SHARE.mkdir(mode=0o700)
    shutil.copy("fixture", SHARE)
    run("chown", "-R", "owner:owner", str(SHARE))
    (ZONE / "books-db").mkdir(parents=True)
    (ZONE / "reader").mkdir()
    shutil.copy("Caddyfile", CONFIG)
    (ZONE / "reader/hive.conf").write_text("[folders]\nlibrary = /srv/library\n")
    (ZONE / "books-db/books-db.container").write_text(DB + HEALTH)
    (ZONE / "reader/reader.container").write_text(CLIENT + HEALTH)
    run("./" + binary, "setup", "--owner", "owner", "--config", str(CONFIG))
    run("install", "-d", "-m", "700", "/etc/hive/secrets/books-db")
    run("install", "-m", "600", "/dev/null", "/etc/hive/secrets/books-db/init")
    Path("/etc/hive/secrets/books-db/init").write_text(secrets.token_hex(16))
    previous = binary == "previous"
    apply(previous)
    print("PostgreSQL", sql("SHOW server_version", previous))
    assert sql("SHOW server_version_num", previous).startswith("17")


def inspect(previous=False):
    apps = json.loads(run(*HIVE, "status", "--json"))["zones"][0]["apps"]
    assert sorted(a["name"] for a in apps) == ["books-db", "reader"]
    assert all(a["systemd"]["invocation"] and a["container"]["id"] and a["imageId"] for a in apps)
    assert all(a["state"] == "running" and a["health"] == "healthy" for a in apps)
    assert sql("SELECT inet_client_addr() IS NULL", previous) == "t" and sql("SHOW listen_addresses", previous) == ""
    assert run(*shell_cmd("reader", previous), "cat", "/library/fixture") == Path("fixture").read_text()
    error = run(*shell_cmd("reader", previous), "touch", "/library/must-not-write", deny=True)
    assert "Read-only file system" in error, error
    return {a["name"]: (a["systemd"]["invocation"], a["container"]["id"], a["imageId"]) for a in apps}


def check_data(previous=False):
    assert sql(SUMMARY, previous) == Path("expected").read_text()
    assert sql("SELECT count(*) FROM authors", previous) == "100"
    print("PASS matching data, foreign key, sequence and library view")


def upgrade():
    Path("fixture").write_text(secrets.token_hex(16))
    provision("previous", 1000)
    sql(SQL, previous=True)
    original = inspect(previous=True)
    baseline = sql(SUMMARY, previous=True)
    assert baseline.startswith("80000|80000|") and baseline.endswith("80000|t\n1"), baseline
    Path("expected").write_text(baseline)
    for binary in ("candidate", "previous", "candidate"):
        run("./" + binary, "setup")
        previous = binary == "previous"
        assert inspect(previous) == original
        check_data(previous)
        if binary == "candidate":
            run(*HIVE, "version", "--service")
            assert not json.loads(run(*HIVE, "apply", "--all", "--dry-run", "--json"))["changes"]
    print("PASS upgrade, downgrade, upgrade with same container IDs and invocations")
    dump = run(*shell_cmd("books-db"), "pg_dump", "--format=custom", "--no-owner",
               "--no-acl", "postgres", binary=True)
    assert dump.startswith(b"PGDMP") and len(dump) > 25_000_000, len(dump)
    Path("books.dump").write_bytes(dump)
    print("PASS pg_dump", len(dump), "bytes", hashlib.sha256(dump).hexdigest())
    sql("UPDATE books SET title='after dump' WHERE id=1")
    assert sql(SUMMARY) != baseline


def restore():
    provision("candidate", 1001)
    original = inspect()
    dump = Path("books.dump").read_bytes()
    restore_cmd = [*shell_cmd("books-db"), "pg_restore", "--single-transaction",
                   "--no-owner", "--no-acl", "--exit-on-error", "--dbname=postgres"]
    assert sql("SELECT to_regclass('books') IS NULL") == "t"
    error = run(*restore_cmd, data=dump[:len(dump)//2], deny=True)
    assert "pg_restore:" in error, error[-300:]
    assert sql("SELECT to_regclass('books') IS NULL, to_regclass('authors') IS NULL") == "t|t"
    print("PASS truncated restore failed and left neither table")
    # Load the same backup into the same empty database, without a reset.
    run(*restore_cmd, data=dump)
    assert inspect() == original
    check_data()
    Path("restored").touch()


def reboot():
    for app in ("books-db", "reader"):
        run(*HIVE, "wait", "--app", app, "--digest", IMAGE.split("@")[1], "--timeout", "120s")
    inspect()
    check_data()
    assert sql("INSERT INTO books(author,title,cover) VALUES (1,'new','') RETURNING id") == "80001"
    print("PASS replacement boot and subsequent write")


if __name__ == "__main__":
    if not __debug__ or Path.cwd() != Path("/root/drill"):
        sys.exit("Run via test/recovery/run.sh postgres")
    phase, = sys.argv[1:]
    marker = Path("restored" if phase == "reboot" else "/run/hive-recovery-guest")
    if not marker.is_file():
        sys.exit("Missing disposable guest marker")
    start = time.monotonic()
    {"upgrade": upgrade, "restore": restore, "reboot": reboot}[phase]()
    print(f"{phase} inside guest took {time.monotonic() - start:.1f} s")
