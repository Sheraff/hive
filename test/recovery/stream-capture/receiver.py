#!/usr/bin/env python3
"""Receive one synthetic Hive backup stream. Test harness only: see README.md.

python3 -I receiver.py --fd N --restic PATH --hive PATH --output DIR [--config DIR]
"""
import argparse
import contextlib
import hashlib
import json
import os
from pathlib import Path
import re
import secrets
import shutil
import signal
import socket
import struct
import subprocess
import sys
import tarfile
import tempfile
import time

CHUNK = 128 << 10
MANIFEST = 32 << 20
# The largest payload of each frame, checked before it is read.
LIMITS = {"H": 16 << 10, "B": 16 << 10, "D": CHUNK, "E": 16 << 10,
          "L": 16 << 20, "Z": 16 << 20, "C": 16 << 20, "M": MANIFEST, "K": 256}
GOOD_END = struct.pack("!I", 0)  # to the relay: the group is whole

# Seconds.
FRAME = 300  # for the sender to deliver its next frame, or take a reply
STALL = 60  # for Restic to take one chunk
COMMAND = 120  # for a Restic command, or for an upload to finish
READBACK = 600  # for one pass over everything stored
GRACE = 5  # for a program to exit before it is killed, and again after
RUN = 1800  # for everything before cleanup
RUN_ENDS = time.monotonic() + RUN

HASH = re.compile(r"[0-9a-f]{64}")
IMAGE = re.compile(r"image/[0-9a-f]{64}")
GENERATION = re.compile(r"[0-9]{8}T[0-9]{6}Z-[0-9a-f]{8}")


class Failed(Exception):
    pass


def require(ok, message):
    if not ok:
        raise Failed(message)


@contextlib.contextmanager
def limit(seconds, what):
    """Fail if the body takes too long, also in a blocking call. Do not nest."""

    def late(*_):
        raise Failed(f"out of time: {what}")

    left = min(seconds, RUN_ENDS - time.monotonic())
    if left <= 0:
        late()
    signal.signal(signal.SIGALRM, late)
    signal.setitimer(signal.ITIMER_REAL, left)
    try:
        yield
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)


def write_all(fd, data):
    view = memoryview(data)
    while view:
        view = view[os.write(fd, view):]


def relay(fd):
    """The command Restic runs: pass on chunks, and fail without a good end."""
    with os.fdopen(fd, "rb", buffering=CHUNK) as source:
        while True:
            prefix = source.read(4)
            if len(prefix) != 4:
                return 22
            size = struct.unpack("!I", prefix)[0]
            if size == 0:
                return 23 if source.read(1) else 0
            if size > CHUNK:
                return 24
            data = source.read(size)
            if len(data) != size:
                return 25
            write_all(1, data)


# What the sender says.


def document(payload):
    def unique(pairs):
        require(len(dict(pairs)) == len(pairs), "a JSON document repeats a key")
        return dict(pairs)

    try:
        value = json.loads(payload.decode("utf-8"), object_pairs_hook=unique)
    except ValueError:
        raise Failed("a JSON document is not valid") from None
    require(isinstance(value, dict), "a JSON document is not an object")
    return value


def expect(what, got, want):
    """Compare whole documents. Unlike ==, this tells 1 from true and 1.0."""
    text = lambda d, k: json.dumps(d[k], sort_keys=True) if k in d else None
    wrong = sorted(k for k in got.keys() | want.keys() if text(got, k) != text(want, k))
    require(not wrong, f"{what} is wrong in {wrong}")


def valid_id(value):
    """The rules of wire.ValidArtifactID."""
    return (isinstance(value, str) and value.isprintable() and "\\" not in value
            and len(value.encode()) <= 1024 and not {"", ".", ".."} & set(value.split("/")))


def valid_zone(value):
    return valid_id(value) and "/" not in value


class Sender:
    """Frames on the inherited socket."""

    def __init__(self, sock):
        self.sock = sock
        sock.setblocking(True)

    def read(self, size):
        data = bytearray(size)
        view = memoryview(data)
        while view:
            n = self.sock.recv_into(view)
            require(n, "the sender closed the channel too early")
            view = view[n:]
        return data

    def next(self, *kinds):
        with limit(FRAME, f"waiting for one of {kinds}"):
            kind, size = struct.unpack("!cI", self.read(5))
            kind = kind.decode("latin-1")
            if kind == "X":
                require(size == 0, "an abort has a payload")
                raise Failed("the sender aborted")
            require(kind in kinds, f"frame {kind!r} came instead of one of {kinds}")
            # An empty chunk would also look like a good end to the relay.
            require(0 < size <= LIMITS[kind], f"frame {kind} has a payload of {size} bytes")
            return kind, self.read(size)

    def accept(self, kind, payload):
        digest = hashlib.sha256(kind.encode() + payload).hexdigest()
        with limit(FRAME, f"replying to {kind}"):
            self.sock.sendall(struct.pack("!cI", b"A", len(digest)) + digest.encode())

    def check_silent(self):
        """Nothing may follow K. The sender may have closed by now."""
        with contextlib.suppress(BlockingIOError):
            require(not self.sock.recv(1, socket.MSG_DONTWAIT), "the sender went on after the checksum")


# Programs.


class Child:
    """A program in its own process group. Its messages go to unnamed files."""

    def __init__(self, label, argv, work, env, stdin=subprocess.DEVNULL, stdout=None, pass_fds=(), feed=None):
        self.label = label
        self.feed = feed  # the write end of a pipe that it reads
        self.err = tempfile.TemporaryFile(dir=work)
        self.out = tempfile.TemporaryFile(dir=work) if stdout is None else None
        self.process = subprocess.Popen(argv, cwd=work, env=env, stdin=stdin, stdout=stdout or self.out, stderr=self.err,
                                        pass_fds=pass_fds, bufsize=0, start_new_session=True)

    def put(self, data):
        try:
            write_all(self.feed, data)
        except BrokenPipeError:
            self.finish()  # says why, if it failed
            raise Failed(f"{self.label} stopped reading early") from None

    def close(self):
        if self.feed is not None:
            fd, self.feed = self.feed, None
            os.close(fd)

    def finish(self):
        """Require a successful exit. Return what it printed, unless piped."""
        self.close()
        code = self.process.wait()
        printed = []
        for log in filter(None, (self.out, self.err)):
            log.seek(0)
            printed.append(log.read())
        said = b" ".join(p[-1000:].strip() for p in printed).decode(errors="replace")
        require(code == 0, f"{self.label} exited {code}: {said}")
        return printed[0]

    def kill(self):
        if self.process.poll() is None:
            os.killpg(self.process.pid, signal.SIGKILL)


def header(name, size=0, directory=False):
    info = tarfile.TarInfo(name)
    info.size, info.mode = size, 0o700 if directory else 0o600
    info.type = tarfile.DIRTYPE if directory else tarfile.REGTYPE
    return info.tobuf(tarfile.PAX_FORMAT)


def padding(size):
    return bytes(-size % tarfile.BLOCKSIZE)


def artifact_path(id):
    """Where Hive keeps an artifact. Nothing the sender says names a file."""
    return "data/" + hashlib.sha256(id.encode()).hexdigest() + ".tar"


class Receiver:
    def __init__(self, sock, options, work):
        self.sender = Sender(sock)
        self.options = options
        self.work = work
        self.children = []
        self.env = {"HOME": str(work), "TMPDIR": str(work), "PATH": "/usr/bin:/bin", "LC_ALL": "C", "GOMAXPROCS": "2"}
        self.password = {"RESTIC_PASSWORD": secrets.token_hex(24)}
        self.run_id = {}  # what every control frame repeats
        self.seq = 0
        self.zones = set()
        self.opened = {}  # ID -> its B document
        self.archives = {}  # ID -> its checked E document
        self.groups = []  # (name, full snapshot ID, archives in stored order)

    # Children.

    def start(self, label, argv, env=None, **how):
        child = Child(label, argv, self.work, self.env | (env or {}), **how)
        self.children.append(child)
        return child

    def restic(self, label, *args, **how):
        argv = [self.options.restic, "--no-cache", "--quiet", "--repo", str(self.work / "repo"), *args]
        return self.start(f"restic {label}", argv, self.password, **how)

    def restic_now(self, *args):
        with limit(COMMAND, f"restic {args[0]}"):
            return self.restic(args[0], *args).finish()

    def stop(self):
        """Release the sender first, then collect every exit in bounded time."""
        self.sender.sock.close()
        for child in self.children:
            child.close()  # without a good end, so an open upload fails
            if child.process.stdout:
                child.process.stdout.close()
        ends = time.monotonic() + GRACE
        for child in self.children:
            with contextlib.suppress(subprocess.TimeoutExpired):
                child.process.wait(timeout=max(0, ends - time.monotonic()))
            child.kill()
        ends = time.monotonic() + GRACE
        for child in self.children:
            child.process.wait(timeout=max(0, ends - time.monotonic()))

    # Uploads. The archives' bytes only ever pass through pipes.

    def open_upload(self, group):
        source, feed = os.pipe()
        try:
            return self.restic(f"backup of hive.{group}", "backup", "--json", "--force", "--host", "hive-test", "--tag", "hive-test",
                               "--stdin-filename", f"hive.{group}", "--stdin-from-command", "--",
                               sys.executable, "-I", str(Path(__file__).resolve()), "--relay", str(source),
                               pass_fds=(source,), feed=feed)
        finally:
            os.close(source)

    def commit(self, group, upload, archives):
        with limit(COMMAND, f"finishing hive.{group}"):
            upload.put(GOOD_END)
            lines = [json.loads(line) for line in upload.finish().splitlines()]
        ids = [line.get("snapshot_id", "") for line in lines if line.get("message_type") == "summary"]
        require(len(ids) == 1 and HASH.fullmatch(ids[0]), f"Restic gave no full snapshot ID for hive.{group}")
        self.groups.append((group, ids[0], archives))

    # The protocol.

    def hello(self):
        _, payload = self.sender.next("H")
        got = document(payload)
        generation, plan, nonce = (got.get(k) for k in ("generation", "planSHA256", "nonce"))
        require(isinstance(generation, str) and GENERATION.fullmatch(generation), "H names no valid generation")
        require(isinstance(plan, str) and HASH.fullmatch(plan), "H has no valid planSHA256")
        require(isinstance(nonce, str) and 0 < len(nonce) <= 256, "H has no valid nonce")
        size = got.get("bufferBytes")
        require(type(size) is int and size > 0, "H has no valid bufferBytes")
        self.run_id = {"generation": generation, "planSHA256": plan}
        self.nonces = {nonce}
        expect("H", got, self.run_id | {"version": 1, "bufferBytes": size, "nonce": nonce})
        self.sender.accept("H", payload)

    def begin(self, payload, group, zone):
        got = document(payload)
        id, kind = got.get("id"), got.get("kind")
        require(valid_id(id), "B has no valid id")
        require(id not in self.opened, f"{id!r} came twice")
        want = {"id": id, "group": group, "kind": kind}
        if kind == "image":
            require(group == "live" and IMAGE.fullmatch(id), f"{id!r} is not a live image")
        else:
            require(kind == "volume" or kind == "shared" and group == "cold", f"{id!r} has kind {kind!r} in group {group}")
            want["zone"] = got.get("zone") if group == "live" else zone
            require(valid_zone(want["zone"]), f"{id!r} has no valid zone, or no cold zone is open")
            require(id.startswith(f"{want['zone']}/{kind}/"), f"{id!r} is not a {kind} of zone {want['zone']}")
        expect(f"B of {id!r}", got, want)
        self.opened[id] = got
        return id

    def receive(self, group, zone, upload, *ends):
        """Store archives up to the control frame that closes them."""
        archives = []
        while True:
            kind, payload = self.sender.next("B", *ends)
            if kind != "B":
                return kind, payload, archives, upload
            id = self.begin(payload, group, zone)
            upload = upload or self.open_upload(group)
            digest, size = hashlib.sha256(), 0
            while True:
                kind, payload = self.sender.next("D", "E")
                if kind == "E":
                    break
                digest.update(payload)
                size += len(payload)
                with limit(STALL, f"{upload.label} taking data"):
                    upload.put(struct.pack("!I", len(payload)) + payload)
            require(size > 0, f"{id!r} is empty")
            archive = {"id": id, "size": size, "sha256": digest.hexdigest()}
            expect(f"E of {id!r}", document(payload), archive)
            self.archives[id] = archive
            archives.append(archive)

    def control(self, kind, payload, archives, zone=None):
        """Check an L, Z or C against what arrived. Return its next zone."""
        got = document(payload)
        self.seq += 1
        nonce = got.get("nonce")
        require(isinstance(nonce, str) and 0 < len(nonce) <= 256 and nonce not in self.nonces,
                f"{kind} needs a fresh nonce")
        self.nonces.add(nonce)
        want = self.run_id | {"seq": self.seq, "archives": archives, "nonce": nonce}
        if kind == "Z":
            want["zone"] = zone
        following = None
        if kind == "Z" or kind == "L" and "nextZone" in got:
            following = want["nextZone"] = got.get("nextZone")
            require(valid_zone(following) and following not in self.zones, f"{kind} has an invalid or repeated nextZone")
            self.zones.add(following)
        expect(kind, got, want)
        return following

    def capture(self):
        self.hello()
        _, payload, live, upload = self.receive("live", None, None, "L")
        zone = self.control("L", payload, live)
        if upload:
            self.commit("live", upload, live)
        # Have the cold upload ready before the first zone may stop.
        upload = self.open_upload("cold") if zone else None
        self.sender.accept("L", payload)

        cold, kind = [], "Z"
        while kind != "C":
            kind, payload, archives, upload = self.receive("cold", zone, upload, *("ZC" if zone else "C"))
            require(archives or not zone, f"zone {zone} has no archive")
            cold += archives
            if kind == "Z":
                zone = self.control("Z", payload, archives, zone)
                # Local acceptance only: the pipe took it all, nothing died.
                require(upload.process.poll() is None, "the cold upload ended early")
                self.sender.accept("Z", payload)
        self.control("C", payload, cold)
        if upload:
            self.commit("cold", upload, cold)
        self.sender.accept("C", payload)

        _, manifest = self.sender.next("M")
        _, line = self.sender.next("K")
        self.check_manifest(manifest, line)
        self.sender.accept("K", line)

    def check_manifest(self, data, line):
        self.pin = hashlib.sha256(data).hexdigest()
        self.metadata = [("manifest.json", data), ("manifest.sha256", line)]
        require(line == f"{self.pin}  manifest.json\n".encode(), "the checksum line is not the manifest's")
        manifest = document(data)
        require(manifest["schema"] == 2 and manifest["generation"] == self.run_id["generation"],
                "the manifest is for another schema or generation")
        self.artifacts = manifest["artifacts"] or []
        ids = [a["id"] for a in self.artifacts]
        require(len(ids) == len(set(ids)) and set(ids) == set(self.archives), "the manifest and the stream hold different archives")
        stores = {s["id"]: s for s in manifest["plan"]["stores"] or []}
        for a in self.artifacts:
            id, opened = a["id"], self.opened[a["id"]]
            expect(f"the manifest's {id!r}", {k: a[k] for k in ("id", "size", "sha256", "path")},
                   self.archives[id] | {"path": artifact_path(id)})
            if opened["kind"] != "image":
                policy = "cold" if opened["group"] == "cold" else "files"
                expect(f"the planned store {id!r}", {k: stores[id][k] for k in ("zone", "kind", "policy")},
                       {"zone": opened["zone"], "kind": opened["kind"], "policy": policy})

    # Independent readback.

    def stored(self):
        """Read every archive back by full snapshot ID, in stored order.

        Yield its description and its checked chunks, to be used up first.
        """

        def chunks(source, archive):
            digest, left = hashlib.sha256(), archive["size"]
            while left:
                data = source.read(min(left, CHUNK))
                require(data, f"the stored {archive['id']!r} is cut short")
                digest.update(data)
                left -= len(data)
                yield data
            require(digest.hexdigest() == archive["sha256"], f"the stored {archive['id']!r} has another checksum")

        for group, snapshot, archives in self.groups:
            dump = self.restic(f"dump of hive.{group}", "dump", snapshot, f"/hive.{group}", stdout=subprocess.PIPE)
            for archive in archives:
                yield archive, chunks(dump.process.stdout, archive)
            require(not dump.process.stdout.read(1), f"the stored hive.{group} has more than its archives")
            dump.finish()

    def hive(self, source, *flags, **how):
        config = ["--config", self.options.config] if self.options.config else []
        argv = [self.options.hive, "backup", "verify", "--input", source, *flags, *config, "--json"]
        return self.start(f"hive backup verify --input {source}", argv, **how)

    def verdict(self, hive, source, directory):
        got = json.loads(hive.finish())
        result = got["result"]
        want = {"generation": self.run_id["generation"], "manifestSHA256": self.pin, "directory": directory, "artifacts": self.artifacts}
        expect(hive.label, {k: got[k] for k in ("ok", "outcome", "input", "viaLatest")},
               {"ok": True, "outcome": "verified", "input": source, "viaLatest": False})
        expect(hive.label, {k: result[k] for k in want}, want)
        require(not self.options.config or got["configCheck"]["match"] is True, "Hive did not match the config folder")
        return {k: v for k, v in result.items() if k != "directory"}

    def verify_stream(self):
        """Give Hive one tar, the manifest first. No archive lands on disk."""
        source, feed = os.pipe()
        try:
            hive = self.hive("-", "--expect-manifest-sha256", self.pin, stdin=source, feed=feed)
        finally:
            os.close(source)
        for name, data in self.metadata:
            hive.put(header(name, len(data)) + data + padding(len(data)))
        hive.put(header("data", directory=True))
        for archive, chunks in self.stored():
            hive.put(header(artifact_path(archive["id"]), archive["size"]))
            for data in chunks:
                hive.put(data)
            hive.put(padding(archive["size"]))
        hive.put(bytes(2 * tarfile.BLOCKSIZE))
        return self.verdict(hive, "-", "")

    def restore(self):
        """Write the ordinary generation folder, and have Hive verify it."""
        folder = self.work / "restore" / self.run_id["generation"]
        (folder / "data").mkdir(parents=True)
        for name, data in self.metadata:
            (folder / name).write_bytes(data)
        for archive, chunks in self.stored():
            with open(folder / artifact_path(archive["id"]), "xb") as out:
                for data in chunks:
                    out.write(data)
        return folder, self.verdict(self.hive(str(folder)), str(folder), str(folder))

    def run(self):
        """Return the verified folder, still in the work folder, and a report."""
        self.restic_now("init")
        self.capture()
        ids = [snapshot for _, snapshot, _ in self.groups]
        listed = [s["id"] for s in json.loads(self.restic_now("snapshots", "--json")) or []]
        require(sorted(listed) == sorted(ids) and len(set(ids)) == len(ids), "the repository holds other snapshots than one per group")
        with limit(READBACK, "the streamed readback"):
            streamed = self.verify_stream()
        with limit(READBACK, "the restore"):
            folder, restored = self.restore()
        expect("the restored generation, compared with the streamed one,", restored, streamed)
        self.sender.check_silent()
        return folder, {
            "ok": True, "outcome": "verified", "generation": self.run_id["generation"],
            "planSHA256": self.run_id["planSHA256"], "manifestSHA256": self.pin,
            "groups": {name: {"snapshot": snapshot, "ids": [a["id"] for a in archives]} for name, snapshot, archives in self.groups},
        }


def arguments():
    parser = argparse.ArgumentParser(description="Receive one synthetic Hive backup stream. Test harness only.", allow_abbrev=False)
    parser.add_argument("--fd", type=int, required=True)
    for name in ("--restic", "--hive", "--output"):
        parser.add_argument(name, required=True)
    parser.add_argument("--config")
    options = parser.parse_args()
    if os.geteuid() == 0:
        parser.error("run it as an ordinary user")
    # First of all, before this process opens anything under that number.
    if options.fd < 3:
        parser.error("--fd needs an inherited descriptor, 3 or higher")
    try:
        os.set_inheritable(options.fd, False)
        sock = socket.socket(fileno=options.fd)
    except OSError as error:
        parser.error(f"--fd {options.fd} is not an inherited socket: {error}")
    if sock.family != socket.AF_UNIX or sock.type != socket.SOCK_STREAM:
        parser.error("--fd is not a Unix stream socket")
    for name in ("restic", "hive", "output", "config"):
        value = getattr(options, name)
        if value is not None and not os.path.isabs(value):
            parser.error(f"--{name} needs an absolute path")
    return sock, options


def main():
    if len(sys.argv) == 3 and sys.argv[1] == "--relay":
        return relay(int(sys.argv[2]))
    sock, options = arguments()
    os.umask(0o077)
    try:
        # Hive reports real paths. Only ever write below a folder made here.
        output = Path(options.output).parent.resolve(strict=True) / Path(options.output).name
        output.mkdir()
    except OSError as error:
        print(f"receiver: --output must be a new folder: {error}", file=sys.stderr)
        return 1

    def interrupted(number, _):
        raise Failed(f"interrupted by {signal.Signals(number).name}")

    signals = (signal.SIGINT, signal.SIGTERM, signal.SIGHUP)
    for number in signals:
        signal.signal(number, interrupted)
    work = output / ".receiver"
    receiver, problems = None, []
    try:
        work.mkdir()
        receiver = Receiver(sock, options, work)
        folder, report = receiver.run()
    except Exception as error:
        problems.append(f"{type(error).__name__}: {error}")
    # From here on every step is short and must not be cut off.
    for number in signals:
        signal.signal(number, signal.SIG_IGN)
    try:
        if receiver:
            receiver.stop()
        if not problems:
            final = output / report["generation"]
            folder.rename(final)
            shutil.rmtree(work)
            require(os.listdir(output) == [final.name], "the output holds something else")
            print(json.dumps(report | {"directory": str(final)}), flush=True)
            return 0
    except Exception as error:
        problems.append(f"cleanup: {type(error).__name__}: {error}")
    try:
        shutil.rmtree(output)
    except OSError as error:
        problems.append(f"cannot remove {output}: {error}")
    for problem in problems:
        print(f"receiver: {problem}", file=sys.stderr)
    return 1


if __name__ == "__main__":
    sys.exit(main())
