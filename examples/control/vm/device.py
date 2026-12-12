"""Two harmless operations on one simulated LAN device and one TCP port."""
from socketserver import TCPServer, StreamRequestHandler
from pathlib import Path


class Device(StreamRequestHandler):
    def handle(self):
        self.connection.settimeout(5)
        for line in self.rfile:
            if line not in (b"light on\n", b"light off\n"):
                return
            Path("/run/demo-light").write_bytes(line)
            self.wfile.write(b"ok\n")


with TCPServer(("192.168.77.3", 8080), Device) as device:
    device.serve_forever()
