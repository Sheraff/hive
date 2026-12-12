"""A read-only viewer. All host access is through the snapshot directory."""
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
import os
from pathlib import Path
import time

from snapshot import SOURCES, read

HOST = os.environ["DASHBOARD_HOST"]
FOLDER = Path("/status")
ASSETS = {"/": ("text/html", "index.html"), "/app.js": ("text/javascript", "app.js"),
          "/style.css": ("text/css", "style.css")}


class Handler(BaseHTTPRequestHandler):
    timeout = 5

    def reply(self, status, body=b"", content_type="text/plain"):
        self.send_response(status)
        self.send_header("Content-Type", content_type + "; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        self.send_header("Content-Security-Policy", "default-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
        self.send_header("X-Content-Type-Options", "nosniff")
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def do_GET(self):
        if self.path == "/internal/health" and self.client_address[0] == "127.0.0.1":
            return self.reply(200, b"ok")
        if self.headers.get_all("Host") not in ([HOST], [HOST + ":443"]):
            return self.reply(403)
        if self.headers.get_all("Origin", []) not in ([], ["https://" + HOST]):
            return self.reply(403)
        if self.path == "/api/snapshot":
            now = int(time.time())
            sources = {key: read(FOLDER, key, now) for key in SOURCES}
            return self.reply(200, json.dumps(dict(now=now, sources=sources)).encode(), "application/json")
        if self.path in ASSETS:
            mime, filename = ASSETS[self.path]
            return self.reply(200, Path(filename).read_bytes(), mime)
        self.reply(404)

    do_HEAD = do_GET

    def do_POST(self):
        self.reply(405)

    def log_message(self, fmt, *args):
        # Caddy logs ingress. Skip health checks and repeated polling here.
        pass


if __name__ == "__main__":
    ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()
