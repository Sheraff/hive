"""Passed to python -c inside the test containers. No owner credentials."""
import http.client
import socket
import sys

kind, request, *options = sys.argv[1:]


def pause():
    if "hold" in options:
        print("ready", flush=True)
        assert input() == "go"


if kind == "host":
    with socket.socket(socket.AF_UNIX, socket.SOCK_SEQPACKET) as conn:
        conn.settimeout(15)
        conn.connect("/control/ask.sock")
        pause()
        conn.sendall(request.encode())
        print(conn.recv(128).decode())
elif kind == "device":
    try:
        conn = socket.create_connection(("192.168.77.3", 8080), timeout=3)
    except OSError:
        print("blocked")
    else:
        with conn:
            for operation in request.split(","):
                conn.sendall(operation.encode() + b"\n")
                assert conn.recv(32) == b"ok\n"
                if "," in request and operation == request.split(",")[0]:
                    pause()
            print("accepted")
elif kind == "hive":
    class Hive(http.client.HTTPConnection):
        def connect(self):
            self.sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
            self.sock.settimeout(45)
            self.sock.connect("/run/hive/hive.sock")

    client = Hive("hive")
    if "hold" in options:
        client.request("GET", "/v1/status")
        response = client.getresponse()
        assert response.status == 403
        response.read()
        held = client.sock
        assert held is not None
        pause()
    method, path = request.split()
    client.request(method, path)
    if "hold" in options:
        assert client.sock is held
    response = client.getresponse()
    content = response.read()
    if response.status in (204, 503):
        assert not content
    print(response.status)
else:
    raise ValueError(kind)
