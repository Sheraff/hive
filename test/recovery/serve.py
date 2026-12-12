"""Synthetic fixture. Return one record and a file from two different mounts."""
import hmac
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
import sqlite3

# Require a pre-existing SQLite database. Keep its WAL open during the backup.
db = sqlite3.connect("file:/data/ledger.db?mode=rw", uri=True)
db.execute("PRAGMA journal_mode=WAL")


class Site(BaseHTTPRequestHandler):
    def do_GET(self):
        record = db.execute("SELECT value FROM entries").fetchone()[0]
        tag = hmac.new(Path("/verify.key").read_bytes(), Path("/library/token").read_bytes(), "sha256")
        body = (record + "/" + tag.hexdigest()).encode()
        self.send_response(200)
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def log_message(self, fmt, *args):
        pass


HTTPServer(("0.0.0.0", 8080), Site).serve_forever()
