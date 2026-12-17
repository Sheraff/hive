"""Run one streamed hive backup prepare in the guest of TestBackupStream.

It stops apps, so it wants that guest's marker. Run it as Hive's owner. The
synthetic receivers discard every byte and check nothing. The mode real
starts receiver.py instead. The only output is one JSON document with
what each program returned.
"""
import argparse
import hashlib
import json
import os
from pathlib import Path
import pwd
import socket
import subprocess
import sys
import tempfile
import time

MARKER = Path("/run/hive-stream-guest")
DEADLINE = 600  # seconds, for any one wait
TRICKLE = 1 << 20  # bytes a second
children = []


def launch(command, end):
    """Start a program that inherits one end of the pair, and only that."""
    out, err = tempfile.TemporaryFile(), tempfile.TemporaryFile()
    child = subprocess.Popen(command, stdin=subprocess.DEVNULL, stdout=out, stderr=err,
                             pass_fds=[end.fileno()])
    children.append(child)
    end.close()
    return child, out, err


def ended(program):
    child, *files = program
    result = {"status": child.wait(DEADLINE)}
    for name, file in zip(("stdout", "stderr"), files):
        file.seek(0)
        result[name] = file.read().decode(errors="replace")
    return result


def read(channel, size):
    """Exactly size bytes, or None when Hive has closed its end."""
    data = bytearray()
    while len(data) < size:
        try:
            part = channel.recv(min(size - len(data), 1 << 16))
        except ConnectionResetError:
            return None
        if not part:
            return None
        data += part
    return bytes(data)


def frames(channel):
    while (head := read(channel, 5)) is not None:
        payload = read(channel, int.from_bytes(head[1:], "big"))
        if payload is None:
            return
        yield head[:1], payload


def synthetic(mode, channel, hive):
    """Take frames until Hive closes. Misbehave only once a zone is cold."""
    channel.settimeout(DEADLINE)
    seen, cold_bytes, cold, shared = [], 0, False, False
    for kind, payload in frames(channel):
        if kind == b"D":
            if cold:
                cold_bytes += len(payload)
                if mode == "crash" and cold_bytes == len(payload):
                    # The guest harness kills the service while this
                    # archive is open. Leave the receiver connected.
                    Path("/home/owner/receiving").touch(exist_ok=False)
                    time.sleep(1.5)
                elif mode in ("resume", "disconnect") and cold_bytes == len(payload):
                    # Let the 1 MiB queue fill, then resume or close well
                    # before the zone's five seconds have been used.
                    time.sleep(1.5)
                    if mode == "disconnect":
                        break
                if mode == "stall" or (mode == "owner" and shared):
                    # Keep the socket open, unread, for as long as Hive runs.
                    hive.wait(DEADLINE)
                    break
                if mode == "trickle":
                    time.sleep(len(payload) / TRICKLE)
            continue
        label = kind.decode("ascii")
        if kind == b"B":
            archive = json.loads(payload)
            label += " " + archive["id"]
            shared = archive["kind"] == "shared"
            if cold and mode == "refuse":
                # Alpha fits entirely in the queue. Its restart must not
                # wait for this read, even beyond the five-second cap.
                time.sleep(7)
        elif kind in (b"L", b"Z"):
            about = json.loads(payload)
            label += f" {about.get('zone', '')}>{about.get('nextZone', '')}"
        seen.append(label)
        cold = cold or kind == b"L"
        if kind in (b"H", b"L", b"Z", b"C", b"K"):
            if mode in ("resume", "refuse") and kind == b"Z":
                answer = b"X" + bytes(4)
            else:
                digest = hashlib.sha256(kind + payload).hexdigest().encode("ascii")
                answer = b"A" + len(digest).to_bytes(4, "big") + digest
            try:
                channel.sendall(answer)
            except (BrokenPipeError, ConnectionResetError):
                break
    return {"frames": seen, "coldBytes": cold_bytes}


def main():
    parser = argparse.ArgumentParser()
    parser.add_argument("mode", choices=["stall", "owner", "trickle", "resume", "disconnect", "crash", "refuse", "real"])
    for name in ("--hive", "--plan", "--buffer-mib"):
        parser.add_argument(name, required=True)
    for name in ("--receiver", "--restic", "--output", "--config"):
        parser.add_argument(name)
    args = parser.parse_args()
    if not MARKER.is_file():
        sys.exit("Missing disposable guest marker")
    # setpriv keeps root's HOME, where the owner has no cache folder.
    os.environ["HOME"] = pwd.getpwuid(os.getuid()).pw_dir

    ours, theirs = socket.socketpair()
    hive = launch([args.hive, "backup", "prepare", "--all", "--allow-stop",
                   "--expect-plan-sha256", args.plan, "--stream-fd", str(ours.fileno()),
                   "--buffer-mib", args.buffer_mib, "--json"], ours)
    if args.mode == "real":
        receiver = launch([sys.executable, "-I", args.receiver, "--fd", str(theirs.fileno()),
                           "--restic", args.restic, "--hive", args.hive,
                           "--output", args.output, "--config", args.config], theirs)
        result = {"hive": ended(hive), "receiver": ended(receiver)}
    else:
        with theirs:
            result = synthetic(args.mode, theirs, hive[0])
        result["hive"] = ended(hive)
    print(json.dumps(result))


if __name__ == "__main__":
    try:
        main()
    finally:
        for child in children:
            if child.poll() is None:
                child.terminate()  # Hive then asks for the restart of what it stopped
                try:
                    child.wait(120)
                except subprocess.TimeoutExpired:
                    child.kill()
                    child.wait()
