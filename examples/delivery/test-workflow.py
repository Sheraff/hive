"""Run the workflow's shell steps offline with fake Docker, curl and credentials."""

import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import unittest

import yaml


workflow = Path(__file__).resolve().parents[2] / ".github/workflows/deploy.yml"
config = yaml.load(workflow.read_text(), Loader=yaml.BaseLoader)
image = config["jobs"]["image"]
tell = config["jobs"]["tell"]
sha = "0123456789abcdef" * 2 + "01234567"

# Fail unexpected calls. No runner environment, Docker daemon or network required.
stubs = r"""
gh() {
    test "$1 $2" = "api repos/Team/Demo/branches/$ENCODED_BRANCH" || return 1
    if [[ -f checked ]]; then echo "$HEAD_AFTER"; else echo "$HEAD_BEFORE"; fi
    touch checked
}
docker() {
    echo "$*" >> docker.log
    case "$1" in
      run) echo probe-id ;;
      exec) test "$STARTS" = yes ;;
      login) test "$(cat)" = registry-token ;;
      push)
        if [[ "$2" == *:main ]]; then
          printf '%s\n' "${PUSH_REPORT-main: digest: $PUSH_DIGEST size: 345}"
          test "$PUSH_RESULT" = ok
        fi ;;
      build|rm) return 0 ;;
      *) return 1 ;;
    esac
}
sleep() { echo "$1" >> sleeps; }
curl() {
    echo "$*" >> curl.log
    case "${!#}" in
      https://issuer.example/request) echo "$TOKEN_REPLY" ;;
      https://receiver.example/update)
        if [[ "$STATUS" == offline ]]; then return 7; fi
        if [[ -s sleeps && "$NEXT" == updated ]]; then
          echo '{"outcome":"updated"}' > reply.json
          echo 200
        else
          printf '%s' "$BODY" > reply.json
          echo "$STATUS $DELAY"
        fi ;;
      *) return 1 ;;
    esac
}
"""


class Workflow(unittest.TestCase):
    def setUp(self):
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        self.root = Path(folder.name)

    def step(self, step, success=True, **overrides):
        head = '{"name":"main","commit":{"sha":"' + sha + '"}}'
        env = dict(BRANCH="main", ENCODED_BRANCH="main", GITHUB_REF="refs/heads/main",
                   HEAD_BEFORE=head, HEAD_AFTER=head, PATH=os.defpath, GITHUB_REPOSITORY="Team/Demo", GITHUB_SHA=sha,
                   GITHUB_ACTOR="owner", GITHUB_SERVER_URL="https://github.com",
                   GITHUB_ENV="env", GITHUB_STEP_SUMMARY="summary", GH_TOKEN="registry-token",
                   GITHUB_OUTPUT="outputs", GITHUB_RUN_ATTEMPT="1", PUBLISHED_ATTEMPT="1",
                   PUSH_DIGEST="sha256:" + "d" * 64, PUSH_RESULT="ok",
                   APP="demo", FILE="Containerfile", PROBE="8080/internal/health", STARTS="yes",
                   UPDATER="https://receiver.example", SELF_UPDATE="false",
                   ACTIONS_ID_TOKEN_REQUEST_TOKEN="request-token",
                   ACTIONS_ID_TOKEN_REQUEST_URL="https://issuer.example/request",
                   TOKEN_REPLY='{"value":"oidc-token"}', STATUS="200", DELAY="", NEXT="", BODY='{"outcome":"updated"}')
        env.update(overrides)
        result = subprocess.run(["bash", "-e", "-c", stubs + step["run"]], env=env,
                                cwd=self.root, capture_output=True, text=True, timeout=5)
        self.assertEqual(result.returncode == 0, success, result.stdout + result.stderr)
        return result.stdout

    def draft(self, *args, valid=True):
        script = Path(__file__).resolve().with_name("draft.py")
        result = subprocess.run([sys.executable, script, "Team/Demo", "--port", "8080",
                                 "--zone", "apps", *args], cwd=self.root, env={"PATH": os.defpath},
                                capture_output=True, text=True, timeout=5)
        if not valid:
            self.assertEqual(result.returncode, 2, result)
            self.assertEqual(result.stdout, "")
            return
        self.assertEqual(result.returncode, 0, result.stderr)
        out = Path(result.stdout.splitlines()[0])
        self.assertRegex(str(out), r"^/tmp/hive-delivery-[a-zA-Z0-9_-]+$")
        self.addCleanup(shutil.rmtree, out)
        files = out / ".github/workflows"
        caller = yaml.load((files / "image.yml").read_text(), Loader=yaml.BaseLoader)
        return files, caller, result.stdout

    def test_local_draft(self):
        (self.root / "Containerfile").touch()
        existing = self.root / ".github/workflows/image.yml"
        existing.parent.mkdir(parents=True)
        existing.write_text("unchanged")
        files, caller, output = self.draft("--private", "demo.home.example.org")
        self.assertEqual(existing.read_text(), "unchanged")
        self.assertEqual((files / "deploy.yml").read_bytes(), workflow.read_bytes())
        demo = Path(__file__).with_name("image.yml")
        reference = yaml.load(demo.read_text(), Loader=yaml.BaseLoader)
        reference["jobs"]["deploy"]["with"]["branch"] = "main"
        self.assertEqual(caller, reference)
        self.assertIn("hive new --app demo --zone apps --image ghcr.io/team/demo:main --port 8080 "
                      "--health /internal/health --host demo.home.example.org --private", output)
        self.assertIn("hive apply --app demo --dry-run", output)
        self.assertIn("both commit and digest", output)
        self.assertNotEqual(files, self.draft()[0])

    def test_shared_draft(self):
        (self.root / "Dockerfile").touch()
        files, caller, output = self.draft("--shared", "Team/hive@" + sha, "--branch", "release/a",
                                           "--health", "/ready", "--app", "on")
        self.assertEqual(list(files.iterdir()), [files / "image.yml"])
        self.assertIn("Public callers need a public workflow", output)
        self.assertEqual(caller["on"], {"push": {"branches": ["release/a"]}})
        job = caller["jobs"]["deploy"]
        self.assertEqual(job["uses"], "Team/hive/.github/workflows/deploy.yml@" + sha)
        self.assertEqual(job["with"], dict(app="on", branch="release/a", file="Dockerfile", probe="8080/ready"))
        self.assertIn("hive new --app on --zone apps --image ghcr.io/team/demo:main --port 8080 --health /ready", output)
        self.assertNotIn("--host", output)
        self.step(image["steps"][1], FILE=job["with"]["file"], APP=job["with"]["app"])
        self.step(image["steps"][2], PROBE=job["with"]["probe"], IMAGE="ghcr.io/team/demo")
        log = (self.root / "docker.log").read_text()
        self.assertIn("build -f Dockerfile", log)
        self.assertIn("http://127.0.0.1:8080/ready", log)

    def test_manual_updates(self):
        (self.root / "Dockerfile").touch()
        for mode in [(), ("--shared", "Team/hive@" + sha)]:
            with self.subTest(mode=mode):
                _, caller, output = self.draft("--updates", "manual", *mode)
                self.assertEqual(caller["jobs"]["deploy"]["with"]["notify"], "false")
                self.assertIn("publish without notifying Hive", output)
                self.assertIn("--health /internal/health --updates manual", output)

    def test_draft_refusals(self):
        self.draft(valid=False)
        (self.root / "Containerfile").touch()
        for option, value in [("--branch", "a*"), ("--branch", "x'\nother: y"), ("--shared", "Team/hive@main"),
                              ("--health", "/$HOME"), ("--port", "70000"), ("--private", "https://example.org")]:
            with self.subTest(option=option, value=value):
                self.draft(option, value, valid=False)
        (self.root / "Dockerfile").symlink_to("Containerfile")
        self.draft(valid=False)
        self.draft("--file", "Dockerfile", valid=False)
        self.draft("--file", "Containerfile")

    def install(self, url, *args, valid=True, root=None, tracked="", staged=""):
        (self.root / "Dockerfile").touch()
        git = self.root / "git"
        git.write_text("""#!/bin/sh
case "$*" in
    'rev-parse --show-toplevel') echo "$ROOT" ;;
    'ls-files -- .github/workflows') printf '%s' "$TRACKED" ;;
    'diff --cached --name-only -- .github/workflows') printf '%s' "$STAGED" ;;
    'remote get-url --push --all origin') echo "$PUSH_URL" ;;
    *) exit 1 ;;
esac
""")
        git.chmod(0o755)
        env = dict(PATH=str(self.root), ROOT=str(root or self.root), PUSH_URL=url, TRACKED=tracked, STAGED=staged)
        script = Path(__file__).with_name("draft.py").resolve()
        result = subprocess.run([sys.executable, script, "--install", "--port", "8080", "--zone", "apps", *args],
                                cwd=self.root, env=env, capture_output=True, text=True, timeout=5)
        self.assertNotIn("sensitive", result.stdout + result.stderr)
        self.assertEqual(result.returncode, 0 if valid else 2, result.stderr)
        return result.stdout

    def test_install(self):
        url = "git@github.com:Team/Demo.git"
        output = self.install(url)
        self.assertIn("hive new --app demo --zone apps --image ghcr.io/team/demo:main", output)
        files = self.root / ".github/workflows"
        expected = self.draft()[0]
        for name in ["deploy.yml", "image.yml"]:
            self.assertEqual((files / name).read_bytes(), (expected / name).read_bytes())
        (files / "image.yml").write_text("existing")
        self.install(url, valid=False)
        self.assertEqual((files / "image.yml").read_text(), "existing")

    def test_install_shared(self):
        self.install("https://github.com/Team/Demo/", "team/demo", "--shared", "Team/hive@" + sha)
        files = self.root / ".github/workflows"
        self.assertEqual(list(files.iterdir()), [files / "image.yml"])
        self.assertIn("Team/hive/.github/workflows/deploy.yml@" + sha, (files / "image.yml").read_text())

    def test_install_refusals(self):
        url = "ssh://git@github.com/Team/Demo.git"
        self.install(url, "Team/Demos", valid=False)
        self.install(url, root=self.root.parent, valid=False)
        for wrong in ["", url + "\n" + url, "https://sensitive@github.com/Team/Demo", "git@github.com.evil:Team/Demo"]:
            self.install(wrong, valid=False)
        self.install(url, tracked=".github/workflows/image.yml", valid=False)
        self.install(url, staged=".github/workflows/other.yml", valid=False)
        github = self.root / ".github"
        self.assertFalse(github.exists())
        github.symlink_to(self.root)
        self.install(url, valid=False)
        self.assertFalse((self.root / "workflows").exists())

    def test_permissions(self):
        self.assertEqual(list(config["on"]), ["workflow_call"])
        self.assertEqual(image["permissions"], {"contents": "read", "packages": "write"})
        self.assertEqual(image["steps"][0]["with"]["persist-credentials"], "false")
        self.assertEqual(tell["permissions"], {"id-token": "write"})
        self.assertEqual(tell["needs"], "image")
        notify = config["on"]["workflow_call"]["inputs"]["notify"]
        self.assertEqual((notify["type"], notify["default"]), ("boolean", "true"))
        self.assertEqual(tell["if"], "inputs.notify && vars.HIVE_UPDATER_URL != ''")
        self.assertEqual(len(tell["steps"]), 1)
        self.assertNotIn("uses", tell["steps"][0])

    def test_publish(self):
        _, build, probe, publish = image["steps"]
        self.step(build)
        name = "ghcr.io/team/demo"
        self.assertEqual((self.root / "env").read_text(), f"IMAGE={name}\n")
        self.step(probe, IMAGE=name)
        self.step(publish, IMAGE=name)
        calls = (self.root / "docker.log").read_text()
        self.assertIn(f"--label org.opencontainers.image.revision={sha}", calls)
        self.assertIn("--label org.opencontainers.image.source=https://github.com/Team/Demo", calls)
        self.assertIn(f"-t {name}:{sha} -t {name}:main", calls)
        self.assertIn("http://127.0.0.1:8080/internal/health", calls)
        self.assertIn(f"push {name}:{sha}\npush {name}:main\n", calls)
        digest = "sha256:" + "d" * 64
        summary = (self.root / "summary").read_text()
        self.assertIn(f"{name}@{digest}", summary)
        self.assertIn(f"hive wait --app demo --revision {sha} --digest {digest} --timeout", summary)
        self.assertNotIn("imagetools", calls)
        self.assertEqual((self.root / "outputs").read_text(), "attempt=1\n")

    def test_only_the_current_branch_head_can_publish(self):
        publish = image["steps"][-1]
        self.assertIn("github.ref_name == inputs.branch", image["if"])
        self.assertEqual(config["on"]["workflow_call"]["inputs"]["branch"]["default"], "main")
        self.step(publish, False, IMAGE="demo", GITHUB_REF="refs/heads/Main")
        self.step(publish, False, IMAGE="demo", HEAD_BEFORE="{}")
        self.assertFalse((self.root / "docker.log").exists())
        (self.root / "checked").unlink()
        self.step(publish, False, IMAGE="demo", HEAD_AFTER="{}")
        self.assertIn(f"push demo:{sha}", (self.root / "docker.log").read_text())
        self.assertNotIn("push demo:main", (self.root / "docker.log").read_text())
        self.assertFalse((self.root / "summary").exists())
        head = '{"name":"release/a","commit":{"sha":"' + sha + '"}}'
        self.step(publish, IMAGE="demo", BRANCH="release/a", ENCODED_BRANCH="release%2Fa",
                  GITHUB_REF="refs/heads/release/a", HEAD_BEFORE=head, HEAD_AFTER=head)

    def test_publication_requires_one_digest_from_the_main_push(self):
        publish = image["steps"][-1]
        summary = self.root / "summary"
        self.step(publish, False, IMAGE="demo", PUSH_RESULT="failed")
        self.assertFalse(summary.exists())
        report = "main: digest: sha256:" + "f" * 64 + " size: 123"
        for raw in ["", report.replace("main:", "other:"), report.replace("sha256:", "sha256:1"),
                    report + "\n" + report]:
            with self.subTest(report=raw):
                self.step(publish, False, IMAGE="demo", PUSH_REPORT=raw)
                self.assertFalse((self.root / "outputs").exists())
                self.assertIn("scheduled update", summary.read_text())
                self.assertNotIn("hive wait", summary.read_text())
                summary.unlink()
        self.step(publish, IMAGE="demo", PUSH_REPORT="layer: Pushed\n" + report)
        self.assertIn(f"--revision {sha} --digest sha256:" + "f" * 64, summary.read_text())

    def test_bad_inputs_and_unhealthy_image(self):
        self.step(image["steps"][1], False, APP="bad/name")
        self.assertFalse((self.root / "docker.log").exists())
        self.step(image["steps"][2], False, IMAGE="demo", STARTS="no")
        self.assertTrue((self.root / "docker.log").read_text().endswith("rm -f probe-id\n"))
        self.step(tell["steps"][0], False, UPDATER="http://receiver.example")
        self.assertFalse((self.root / "curl.log").exists())
        self.step(tell["steps"][0], False, TOKEN_REPLY='{"value":null}')
        self.assertNotIn("/update", (self.root / "curl.log").read_text())

    def test_signal(self):
        self.step(tell["steps"][0])
        token, post = (self.root / "curl.log").read_text().splitlines()
        self.assertIn("--data-urlencode audience=https://receiver.example", token)
        self.assertIn("Authorization: Bearer oidc-token", post)
        self.assertIn('--json {"app":"demo"}', post)
        self.assertNotIn("--retry", post)
        self.assertIn("%header{retry-after}", post)

    def test_only_retry_explicit_refusals(self):
        step = tell["steps"][0]
        for status, outcome, delay, retries in [
            ("503", "busy", "10", 1), ("503", "hive_busy", "10", 1),
            ("503", "keys_unavailable", "30", 1), ("503", "unknown", "10", 0),
            ("503", "busy", "121", 0), ("503", "busy", "", 0), ("503", "busy", "09", 0),
            ("504", "no_answer", "10", 0), ("409", "rolled_back", "10", 0),
            ("502", "hive_unreachable", "10", 0), ("offline", "", "", 0),
        ]:
            with self.subTest(status=status, outcome=outcome, delay=delay):
                self.step(step, bool(retries), STATUS=status, BODY='{"outcome":"%s"}' % outcome,
                          DELAY=delay, NEXT="updated")
                calls = self.root / "curl.log"
                self.assertEqual(calls.read_text().count("/update"), 1 + retries)
                calls.unlink()
                if retries:
                    self.assertEqual((self.root / "sleeps").read_text().strip(), delay)
                    (self.root / "sleeps").unlink()
        self.step(step, False, STATUS="503", BODY='{"outcome":"busy"}', DELAY="10")
        self.assertEqual((self.root / "curl.log").read_text().count("/update"), 9)

    def test_only_signal_current_publication(self):
        step = tell["steps"][0]
        self.assertEqual(image["steps"][-1]["id"], "publish")
        self.assertEqual(image["outputs"]["published_attempt"], "${{ steps.publish.outputs.attempt }}")
        self.assertEqual(step["env"]["PUBLISHED_ATTEMPT"], "${{ needs.image.outputs.published_attempt }}")
        for previous in ["", "1"]:
            self.step(step, False, GITHUB_RUN_ATTEMPT="2", PUBLISHED_ATTEMPT=previous)
        self.assertFalse((self.root / "curl.log").exists())
        self.step(step, GITHUB_RUN_ATTEMPT="2", PUBLISHED_ATTEMPT="2")

    def test_responses(self):
        for status, outcome, expected in [
            ("200", "ok", False), ("200", "up_to_date", True), ("200", "failed", False),
            ("202", "accepted", False), ("302", "updated", False),
            ("409", "rolled_back", False), ("409", "failed", False), ("503", "busy", False),
        ]:
            with self.subTest(status=status, outcome=outcome):
                self.step(tell["steps"][0], expected, STATUS=status, BODY='{"outcome":"%s"}' % outcome)
        self.step(tell["steps"][0], SELF_UPDATE="true", STATUS="202", BODY='{"outcome":"accepted"}')
        for body in ["", "<html>", '{}', '{"outcome":"failed"}\n{"outcome":"ok"}',
                     '{"outcome":"updated\\n"}', '{"outcome":"updated","app":"other"}']:
            self.step(tell["steps"][0], False, BODY=body)


if __name__ == "__main__":
    unittest.main()
