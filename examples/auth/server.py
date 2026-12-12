"""Disposable fixtures. The pre-seeded sign-in cookies are test inputs, not credentials."""
from http.client import HTTPConnection
from http.cookies import SimpleCookie
from http.server import BaseHTTPRequestHandler
import json
import os
from pathlib import Path
import secrets
import socket
from socketserver import TCPServer, UnixStreamServer
import sys
import time
from urllib.parse import parse_qs, urlsplit

APP = os.environ["APP"]
SOCKET = Path("/http/http.sock")
ROLES = {"atlas": "editor", "notes": "reader"}
# Each record represents one pre-existing sign-in. Sharing requires an explicit group.
ALLOWED = {"atlas-only": {"atlas"}, "notes-only": {"notes"}, "team": {"atlas", "notes"}}
codes, sessions = {}, {}


class Handler(BaseHTTPRequestHandler):
    timeout = 5

    def log_message(self, fmt, *args):
        pass  # Keep the synthetic handoff codes out of the logs.

    def reply(self, status, data=None, **headers):
        body = json.dumps(data).encode() if data is not None else b""
        self.send_response(status)
        self.send_header("Content-Length", str(len(body)))
        self.send_header("Cache-Control", "no-store")
        for key, value in headers.items():
            self.send_header(key.replace("_", "-"), value)
        self.end_headers()
        self.wfile.write(body)

    def cookie(self, name):
        item = SimpleCookie(self.headers.get("Cookie", "")).get(name)
        return item.value if item else None

    def verify(self, path):
        if self.command != "GET" or any(h in self.headers for h in ("X-Hive-User", "X-Hive-Role")):
            return self.reply(400)
        action, _, app = path.path.rpartition("/")
        if app not in ROLES:
            return self.reply(404)
        if action == "/issue":
            if app not in ALLOWED.get(self.cookie("__Host-signin"), set()):
                return self.reply(401)
            code = secrets.token_urlsafe(24)
            codes[code] = (app, time.monotonic() + 30)
            return self.reply(303, Location=f"https://{app}.home.example.com/_callback?code={code}")
        if action == "/redeem":
            query = parse_qs(path.query)
            if set(query) != {"code"} or len(query["code"]) != 1:
                return self.reply(400)
            target, expiry = codes.pop(query["code"][0], (None, 0))
            if target != app or time.monotonic() >= expiry:
                return self.reply(403)
            token = secrets.token_urlsafe(24)
            sessions[token] = app
            return self.reply(303, Location="/", Set_Cookie=f"__Host-session={token}; Path=/; Secure; HttpOnly; SameSite=Lax")
        if action == "/verify":
            token = self.cookie("__Host-session")
            # Inject verifier bugs for the fail-closed checks.
            if token == "no-user":
                return self.reply(204, X_Hive_Role="editor")
            if token == "no-role":
                return self.reply(204, X_Hive_User="alice")
            if sessions.get(token) != app:
                return self.reply(302, Location=f"https://signin.home.example.com/issue/{app}")
            return self.reply(204, X_Hive_User="alice", X_Hive_Role=ROLES[app])
        return self.reply(404)

    def serve(self):
        path = urlsplit(self.path)
        if path.path == "/health":
            return self.reply(204)
        if APP == "gate":
            return self.verify(path)
        # Deliberately trusts the proxy. The lab tests why the route to this
        # listener, including any direct path around Caddy, matters.
        user = self.headers.get("X-Hive-User")
        role = self.headers.get("X-Hive-Role")
        if self.command == "POST" and role != "editor":
            return self.reply(403)
        return self.reply(200, {
            "app": APP, "user": user, "role": role, "path": self.path,
            "credentials": "Cookie" in self.headers or "Authorization" in self.headers,
            "body": self.rfile.read(int(self.headers.get("Content-Length", "0"))).decode(),
        })

    do_GET = do_POST = serve


class Local(HTTPConnection):
    def connect(self):
        self.sock = socket.socket(socket.AF_UNIX)
        self.sock.settimeout(2)
        self.sock.connect(str(SOCKET))


if __name__ == "__main__":
    if sys.argv[1:] == ["health"]:
        conn = Local("localhost")
        conn.request("GET", "/health")
        sys.exit(0 if conn.getresponse().status == 204 else 1)
    if sys.argv[1:] == ["peer-test"]:
        with TCPServer(("0.0.0.0", 8888), Handler) as server:
            print("ready", flush=True)
            server.timeout = 10
            server.handle_request()
        sys.exit(0)
    SOCKET.unlink(missing_ok=True)
    with UnixStreamServer(str(SOCKET), Handler) as server:
        SOCKET.chmod(0o660)
        server.serve_forever()
