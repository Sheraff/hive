"""A demo that shows which build is serving traffic."""

import os
import signal
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


class App(BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == "/internal/health":
            body = b"ok\n"
        elif self.path == "/":
            body = f"Running {os.environ.get('REVISION', 'local')}\n".encode()
        else:
            self.send_error(404)
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/plain; charset=utf-8")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, signal.default_int_handler)
    with ThreadingHTTPServer(("0.0.0.0", 8080), App) as server:
        try:
            server.serve_forever()
        except KeyboardInterrupt:
            pass
