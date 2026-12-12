"""Small, fixed contract shared by the host exporter and private viewer."""
import json
import re

UNITS = ("caddy.service", "ssh.service", "hive-update.timer")
SOURCES = ("hive", "host")
LIMIT = 256 * 1024
STALE, EXPIRE = 40, 90  # seconds


def check(ok):
    if not ok:
        raise ValueError("Invalid snapshot")


def counter(value):
    check(value is None or (type(value) is int and 0 <= value < 2**53))
    return value


def word(value):
    check(isinstance(value, str) and re.fullmatch(r"[a-z][a-z0-9-]{0,62}", value))
    return value


def project(source, row):
    """Allowlist the output even if a future collector writes more fields."""
    if source == "host":
        check(row["name"] in UNITS)
        return dict(name=row["name"], state=word(row["state"]), substate=word(row["substate"]))
    check(source == "hive")
    check(row["state"] in ("running", "starting", "stopping", "stopped", "failed",
                           "restarting", "missing", "unknown"))
    check(row["health"] in ("healthy", "unhealthy", "starting", "", None))
    return dict(zone=word(row["zone"]), name=word(row["name"]), state=row["state"],
                health=row["health"] or None, restarts=counter(row["restarts"]),
                memoryBytes=counter(row["memoryBytes"]))


def read(folder, source, now):
    try:
        with (folder / (source + ".json")).open("rb") as f:
            raw = f.read(LIMIT + 1)
        check(len(raw) <= LIMIT)
        sample = json.loads(raw)
        observed = sample["observedAt"]
        check(type(observed) is int and 0 < observed <= now)
        check(type(sample["ok"]) is bool and isinstance(sample["rows"], list))
        rows = [project(source, row) for row in sample["rows"]]
        age = now - observed
        if age >= EXPIRE:
            status, rows = "expired", []
        elif not sample["ok"] or age >= STALE:
            status = "stale"
        else:
            status = "fresh"
        return dict(status=status, observedAt=observed, rows=rows)
    except (OSError, ValueError, TypeError, KeyError, RecursionError):
        return dict(status="unavailable", observedAt=None, rows=[])
