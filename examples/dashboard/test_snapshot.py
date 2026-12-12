"""Offline checks. No system commands, Hive instance or running viewer needed."""
import json
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch

from host import collect
from snapshot import LIMIT, read


APP = dict(zone="media", name="music", state="running", health="healthy",
           memoryBytes=321, restarts=2)
HOST = dict(name="caddy.service", state="active", substate="running")


class SnapshotTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.folder = Path(directory.name)
        self.file = self.folder / "hive.json"

    def test_only_allowed_fields_reach_disk_and_http(self):
        app = dict(APP, hostnames=["private"], image="internal",
                   detail=dict(secrets=["private"], recent=["private"]))
        raw = dict(config="/private", zones=[dict(name="media", state="running",
                                                 apps=[app], note="private")])
        with patch.object(collect, "command", return_value=json.dumps(raw)) as command:
            collect.publish(self.folder, "hive", collect.hive)
            command.assert_called_once_with("/usr/local/bin/hive", "status", "--json")
        self.assertEqual(self.file.stat().st_mode & 0o777, 0o600)
        self.assertNotIn("private", self.file.read_text())
        data = json.loads(self.file.read_text())
        self.assertEqual(data["rows"], [APP])
        data["rows"][0]["unexpected"] = "private"
        self.file.write_text(json.dumps(data))
        self.assertEqual(read(self.folder, "hive", data["observedAt"])["rows"], [APP])

    def test_missing_unknown_and_empty_are_valid_observations(self):
        with patch.object(collect, "command", return_value='{"zones":null}'):
            self.assertEqual(collect.hive(), [])
        for state in ("unknown", "missing", "stopped"):
            app = dict(APP, state=state, health="", restarts=0, memoryBytes=None)
            raw = dict(zones=[dict(name="media", state=state, apps=[app])])
            with patch.object(collect, "command", return_value=json.dumps(raw)):
                self.assertEqual(collect.hive(), [dict(app, health=None, restarts=None)])

    def test_host_unit_allowlist(self):
        raw = "\n\n".join(f"Id={unit}\nActiveState=active\nSubState=running\nExtra=private"
                          for unit in collect.UNITS)
        with patch.object(collect, "command", return_value=raw):
            self.assertEqual(collect.host()[0], HOST)
        with patch.object(collect, "command", return_value=raw.replace("ssh.", "other.")):
            with self.assertRaises(ValueError):
                collect.host()

    def test_age_without_collector(self):
        with patch("time.time", return_value=100):
            collect.publish(self.folder, "hive", lambda: [APP])
        for now, expected in [(99, "unavailable"), (139, "fresh"), (140, "stale"),
                              (189, "stale"), (190, "expired")]:
            data = read(self.folder, "hive", now)
            self.assertEqual(data["status"], expected)
            self.assertEqual(data["rows"], [APP] if expected in ("fresh", "stale") else [])

    def test_failure_does_not_refresh_or_leak_data(self):
        def timeout():
            raise subprocess.TimeoutExpired("private", 10)
        with patch("time.time", return_value=100):
            collect.publish(self.folder, "hive", lambda: [APP])
        with patch("time.time", return_value=110), patch("sys.stderr"):
            collect.publish(self.folder, "hive", timeout)
        self.assertEqual(read(self.folder, "hive", 110),
                         dict(status="stale", observedAt=100, rows=[APP]))
        self.assertNotIn("private", self.file.read_text())
        with patch("time.time", return_value=120):
            collect.publish(self.folder, "hive", lambda: [])
        self.assertEqual(read(self.folder, "hive", 120),
                         dict(status="fresh", observedAt=120, rows=[]))

    def test_missing_malformed_oversized_and_wrong_types(self):
        for raw in [None, b"broken", b" " * (LIMIT + 1), b"[]", b"null",
                    b'{"ok":1,"observedAt":10,"rows":[]}',
                    b'{"ok":true,"observedAt":10,"rows":[{}]}',
                    json.dumps(dict(ok=True, observedAt=10, rows=[dict(APP, restarts=True)])).encode()]:
            if raw is not None:
                self.file.write_bytes(raw)
            self.assertEqual(read(self.folder, "hive", 100),
                             dict(status="unavailable", observedAt=None, rows=[]))
