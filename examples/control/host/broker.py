"""VM experiment. One fixed request, no caller-supplied command or arguments."""
from pathlib import Path
import pwd
import socket
import struct
import subprocess
import time

REQUEST = b"restart demo-target.service"
POLICY = Path("/etc/demo-control.allow")
COOLDOWN = 15
listener = socket.socket(fileno=3)  # systemd's only listening socket
next_allowed = 0


def permitted(uid):
    # The caller is a whole Hive zone, including all of its mapped sub-IDs.
    # Check after receipt, so an idle client cannot bank permission.
    try:
        if POLICY.read_bytes() != b"monitoring\n":
            return False
        zone = pwd.getpwnam("hive-monitoring").pw_uid
    except (OSError, KeyError):
        return False
    return 2000 <= zone <= 2999 and (uid == zone or uid // 65536 == zone)


def handle(conn, uid):
    global next_allowed
    # SOCK_SEQPACKET preserves message boundaries. Read one extra byte to
    # reject an overlong request even if it starts with the expected text.
    if conn.recv(len(REQUEST) + 1) != REQUEST or not permitted(uid):
        return b"denied"
    if time.monotonic() < next_allowed:
        return b"busy"
    next_allowed = time.monotonic() + COOLDOWN
    try:
        subprocess.run(["/usr/bin/systemctl", "--no-ask-password", "restart", "demo-target.service"],
                       check=True, timeout=10, stdin=subprocess.DEVNULL)
    except (OSError, subprocess.SubprocessError):
        return b"unconfirmed"
    return b"done"


while True:
    conn, _ = listener.accept()
    with conn:
        conn.settimeout(2)
        _, uid, _ = struct.unpack("3i", conn.getsockopt(socket.SOL_SOCKET, socket.SO_PEERCRED, 12))
        try:
            result = handle(conn, uid)
            print(f"uid={uid} action=restart target=demo-target.service result={result.decode()}")
            conn.sendall(result)
        except OSError:
            print(f"uid={uid} connection closed or timed out")
