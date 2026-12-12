"""Run once from a host timer. No arguments or input from the viewer."""
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import time

from snapshot import LIMIT, UNITS, check, project, read

FOLDER = Path("/srv/hive-status")


def command(*args):
    return subprocess.run(args, stdin=subprocess.DEVNULL, capture_output=True,
                          check=True, timeout=10).stdout.decode()


def hive():
    status = json.loads(command("/usr/local/bin/hive", "status", "--json"))
    rows = []
    zones = status["zones"]
    if zones is None:
        return rows
    check(isinstance(zones, list))
    for zone in zones:
        check(isinstance(zone["apps"], list))
        for app in zone["apps"]:
            check(app["zone"] == zone["name"])
            row = project("hive", app)
            if zone["state"] != "running":
                row.update(health=None, memoryBytes=None, restarts=None)
            rows.append(row)
    return rows


def host():
    result = command("/usr/bin/systemctl", "show", "--property=Id,ActiveState,SubState", *UNITS)
    rows = []
    for block in result.strip().split("\n\n"):
        fields = dict(line.split("=", 1) for line in block.splitlines())
        rows.append(project("host", dict(name=fields["Id"], state=fields["ActiveState"],
                                         substate=fields["SubState"])))
    check(sorted(row["name"] for row in rows) == sorted(UNITS))
    return rows


def publish(folder, source, probe):
    # A probe failure marks just its own last good sample stale, retaining
    # the original timestamp. Never export stderr or the raw CLI response.
    try:
        rows = probe()
        raw = json.dumps(dict(ok=True, observedAt=int(time.time()), rows=rows)).encode()
        check(len(raw) <= LIMIT)
    except (subprocess.SubprocessError, OSError, ValueError, TypeError, KeyError, RecursionError):
        print(source + " observation failed", file=sys.stderr)
        sample = read(folder, source, int(time.time()))
        if sample["status"] != "fresh":
            return
        raw = json.dumps(dict(ok=False, observedAt=sample["observedAt"], rows=sample["rows"])).encode()
    # Rename within the shared directory. Only the projected data is ever
    # written here, even during a collection.
    f = tempfile.NamedTemporaryFile(dir=folder, delete=False)
    path = Path(f.name)
    try:
        with f:
            f.write(raw)
        os.replace(path, folder / (source + ".json"))
    finally:
        path.unlink(missing_ok=True)


if __name__ == "__main__":
    for name, probe in (("host", host), ("hive", hive)):
        publish(FOLDER, name, probe)
