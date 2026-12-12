"""Defensive checks against the disposable sign-in fixtures only."""
import json
from pathlib import Path
import select
import subprocess
import sys
import tempfile
import time

SITES = ("signin", "atlas", "notes")
HIVE = ["runuser", "-u", "owner", "--", "hive"]
SPOOF = ("X-Hive-User: impostor", "x-hive-user: duplicate", "X-Hive-Role: editor",
         "Authorization: Bearer synthetic")


def run(*cmd, expect=0):
    p = subprocess.run(cmd, text=True, stdin=subprocess.DEVNULL, capture_output=True, timeout=120)
    if p.returncode != expect:
        if cmd[-1] == "check":
            print("\n".join(line for line in p.stdout.splitlines() if not line.startswith("ok ")))
        raise RuntimeError(f"{cmd[:6]} returned {p.returncode}\n{p.stdout[-1200:]}\n{p.stderr[-300:]}")
    return p.stdout.strip()


def request(site, path="/", *, status=200, jar=None, follow=False, headers=(), body=None):
    fmt = "%{redirect_url}%{http_code}" if status == 303 else "%{http_code}"
    cmd = ["ip", "netns", "exec", "tail", "curl", "--max-time", "8", "--http1.1",
           "--proto", "=https", "--max-redirs", "5", "-sS", "-w", fmt]
    for name in SITES:
        cmd += ["--resolve", name + ".home.example.com:443:100.64.0.2"]
    if jar:
        cmd += ["--cookie", jar, "--cookie-jar", jar]
    if follow:
        cmd += ["--location"]
    for header in headers:
        cmd += ["--header", header]
    if body is not None:
        cmd += ["--data-raw", body]
    response = run(*cmd, f"https://{site}.home.example.com{path}")
    assert response[-3:] == str(status), (site, path, status, response[-3:])
    return json.loads(response[:-3]) if status == 200 else response[:-3]


def browser(folder, scope):
    # Simulate one completed login at the identity origin only. curl then
    # follows real redirects and stores separate host-only application cookies.
    jar = folder / scope
    jar.write_text("# Netscape HTTP Cookie File\n"
                   f"#HttpOnly_signin.home.example.com\tFALSE\t/\tTRUE\t0\t__Host-signin\t{scope}\n")
    return jar


def sessions(folder):
    for site in ("atlas", "notes"):
        request(site, status=302, headers=SPOOF)
        request(site, status=401, follow=True)
    request("signin", "/verify/atlas", status=404)
    request("atlas", "/public", status=302)
    request("notes", "/public/subpath", status=302)
    request("notes", "/public", body="write", status=302)
    request("notes", "/_callback?code=invalid", status=403)
    for invalid in ("no-user", "no-role"):
        request("notes", status=502, headers=(*SPOOF, "Cookie: __Host-session=" + invalid))

    for site, other in (("atlas", "notes"), ("notes", "atlas")):
        jar = browser(folder, site + "-only")
        assert request(site, jar=jar, follow=True)["app"] == site
        request(other, jar=jar, follow=True, status=401)
        token, = [line.split("\t")[-1] for line in jar.read_text().splitlines()
                  if "\t__Host-session\t" in line]
        # Even a manually copied session belongs to exactly one site.
        request(other, status=302, headers=("Cookie: __Host-session=" + token,))

    # A handoff is tied to exactly one site and can only be used once.
    jar = browser(folder, "atlas-only")
    for destination in ("notes", "atlas"):
        redirect = request("signin", "/issue/atlas", jar=jar, status=303)
        assert redirect.startswith("https://atlas.home.example.com/_callback?code=")
        callback = redirect.removeprefix("https://atlas.home.example.com")
        request(destination, callback, status=303 if destination == "atlas" else 403)
        request("atlas", callback, status=403)

    jar = browser(folder, "team")
    for site, role in (("atlas", "editor"), ("notes", "reader")):
        request(site, jar=jar, follow=True)
        result = request(site, "/new-path?x=1", jar=jar, headers=SPOOF)
        assert result == dict(app=site, user="alice", role=role, path="/new-path?x=1",
                              credentials=False, body=""), result
    assert request("atlas", "/edit", jar=jar, body="document")["body"] == "document"
    request("notes", "/edit", jar=jar, headers=SPOOF, body="document", status=403)
    public = request("notes", "/public?query=discard", jar=jar, headers=SPOOF)
    assert public == dict(app="notes", user=None, role=None, path="/public",
                          credentials=False, body=""), public
    # Validating a request must also work without the issuer cookie. The
    # verifier gets only the host-specific session on subsequent requests.
    for site in ("atlas", "notes"):
        assert request(site, jar=jar)["app"] == site
    print("Default protection, public GET only, header stripping, separate and grouped sign-in, roles and POST checked")
    return jar


def isolation():
    for peer, addr in (("lan", "192.168.77.2"), ("outside", "198.51.100.2")):
        for site in SITES:
            run("ip", "netns", "exec", peer, "curl", "-sS", "--max-time", "5", "--http1.1",
                "--resolve", site + ".home.example.com:443:" + addr,
                f"https://{site}.home.example.com/", expect=52)
    # A different zone cannot use the private HTTPS address or the sockets.
    for zone in ("visitor", "apps"):
        assert run("in-zone", zone, "probe", "100.64.0.2", "443") == "prohibited"
        run("in-zone", zone, "test", "!", "-w", "/srv/auth/gate/http.sock")
    for app in ("atlas", "notes", "gate"):
        path = "/srv/auth/" + app + "/http.sock"
        assert run("stat", "-c", "%U:%G:%a", path) == "owner:caddy:660"
        run("in-zone", "visitor", "test", "!", "-w", path)
    print("Private HTTPS ingress, zone isolation and socket ownership checked")


def bridge():
    # The test temporarily serves exactly one request via the same handler
    # on the named bridge, without publishing any host port.
    source = """
from http.client import HTTPConnection
c = HTTPConnection("notes", 8888, timeout=4)
try:
    c.request("POST", "/edit", headers={"X-Hive-User":"peer", "X-Hive-Role":"editor"})
except ConnectionRefusedError:
    print("refused")
else:
    print(c.getresponse().read().decode())
"""
    peer = [*HIVE, "shell", "--app", "atlas", "--", "python", "-c", source]
    assert run(*peer) == "refused"
    with subprocess.Popen([*HIVE, "shell", "--app", "notes", "--", "python", "-IBu", "server.py", "peer-test"],
                          text=True, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE) as p:
        assert select.select([p.stdout], [], [], 15)[0] and p.stdout.readline().strip() == "ready"
        assert json.loads(run(*peer))["user"] == "peer"
        assert p.wait(timeout=15) == 0
    assert run(*peer) == "refused"
    print("Bridge peer reached the temporary TCP listener directly. The socket-only app refused TCP.")


def outage(jar):
    run("in-zone", "identity", "systemctl", "--user", "stop", "gate.service")
    for site in ("atlas", "notes"):
        request(site, jar=jar, status=502)
    assert request("notes", "/public", jar=jar, headers=SPOOF)["user"] is None
    run("in-zone", "identity", "systemctl", "--user", "start", "gate.service")
    request("atlas", status=302, jar=jar)
    assert request("atlas", jar=jar, follow=True)["role"] == "editor"
    print("Verifier outage closed both protected routes. The public route stayed anonymous. Recovery checked.")

    run("in-zone", "apps", "systemctl", "--user", "stop", "atlas.service")
    request("atlas", status=302)
    request("atlas", jar=jar, status=502)
    run("in-zone", "apps", "systemctl", "--user", "start", "atlas.service")
    assert request("atlas", jar=jar)["role"] == "editor"
    print("A stopped Atlas still redirected anonymous requests. Signed-in requests failed until restart.")


if __name__ == "__main__":
    if not __debug__ or not Path("/root/example/vm/check.py").is_file():
        sys.exit("Run via test-vm.sh")
    phase = sys.argv[1]
    if phase == "after":
        for _ in range(60):
            try:
                request("atlas", status=302)
                request("notes", "/public")
                break
            except (RuntimeError, AssertionError):
                time.sleep(1)
        else:
            raise RuntimeError("No complete site response after boot")
    with tempfile.TemporaryDirectory() as folder:
        session = sessions(Path(folder))
        isolation()
        if phase == "before":
            bridge()
            outage(session)
    print(run(*HIVE, "check").splitlines()[-1])
    assert "Nothing to change." in run(*HIVE, "apply", "--all", "--dry-run")
    print("PASS:", phase, "reboot")
