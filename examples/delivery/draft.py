"""From the app root, draft a push workflow and print the matching Hive commands."""

import argparse
import os
from pathlib import Path
import re
import subprocess
import tempfile


p = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
p.add_argument("repository", nargs="?", metavar="OWNER/REPO", help="GitHub app repository (inferred with --install)")
p.add_argument("--install", action="store_true", help="create a fresh .github/workflows here using origin's push URL")
p.add_argument("--zone", required=True, help="existing Hive zone")
p.add_argument("--port", required=True, type=int, help="HTTP port in the container")
p.add_argument("--app", help="defaults to lowercase repository name")
p.add_argument("--health", default="/internal/health", help="HTTP path for wget in CI and Hive")
p.add_argument("--branch", default="main", help="served branch (default main, GHCR tag always :main)")
p.add_argument("--updates", choices=("automatic", "manual"), default="automatic",
               help="manual skips notifications and requests owner-only updates in hive new")
recipes = ("Containerfile", "Dockerfile")
p.add_argument("--file", choices=recipes, help="required if both exist")
p.add_argument("--shared", metavar="OWNER/REPO@SHA", help="use a reviewed 40-digit Hive pin instead of a copy")
route = p.add_mutually_exclusive_group()
route.add_argument("--private", metavar="HOST", help="tailnet hostname under the private suffix")
route.add_argument("--public", metavar="HOST", help="public hostname, omitted by default")
args = p.parse_args()

repo = r"[A-Za-z0-9]+(?:-[A-Za-z0-9]+)*/[A-Za-z0-9]+(?:(?:-|__?|\.)[A-Za-z0-9]+)*"
name = r"[a-z][a-z0-9-]{0,26}"
if args.install:
    def git(*args):
        try:
            return subprocess.check_output(
                ["git", *args], stderr=subprocess.DEVNULL, text=True, timeout=5,
                env=dict(os.environ, GIT_NO_LAZY_FETCH="1", GIT_OPTIONAL_LOCKS="0"),
            )
        except (OSError, UnicodeError, subprocess.SubprocessError):
            p.error("cannot read the local Git checkout and origin. For a draft, omit --install and pass OWNER/REPO")

    if git("rev-parse", "--show-toplevel") != str(Path.cwd()) + "\n":
        p.error("--install requires the app repository root")
    # A missing directory can mean sparse checkout or local deletions.
    if (git("ls-files", "--", ".github/workflows")
            or git("diff", "--cached", "--name-only", "--", ".github/workflows")):
        p.error("tracked or staged workflows. For a draft, omit --install and pass OWNER/REPO")
    urls = git("remote", "get-url", "--push", "--all", "origin").splitlines()
    prefix = r"(?:https://github\.com/|git@github\.com:|ssh://git@github\.com/)"
    match = re.fullmatch(prefix + f"({repo})/?", urls[0]) if len(urls) == 1 else None
    if not match:
        p.error("expected one standard GitHub HTTPS or SSH push URL. For a draft, omit --install and pass OWNER/REPO")
    origin = re.sub(r"\.git$", "", match[1])
    if args.repository is not None and args.repository.lower() != origin.lower():
        p.error("OWNER/REPO differs from origin's push URL")
    args.repository = origin
if not re.fullmatch(repo, args.repository or ""):
    p.error("use OWNER/REPO, e.g. Team/Demo")
app = args.app if args.app is not None else args.repository.split("/")[1].lower()
if not re.fullmatch(name, app) or not re.fullmatch(name, args.zone):
    p.error("use --app and --zone with lowercase letters, digits and dashes, letter first, 27 characters max")
if not 1 <= args.port <= 65535 or not re.fullmatch(r"/[A-Za-z0-9_./-]*", args.health):
    p.error("use an HTTP port and simple path, e.g. --port 8080 --health /ready")
if any(not re.fullmatch(r"[A-Za-z0-9_][A-Za-z0-9_.-]*", part) or ".." in part
       or part.endswith((".", ".lock")) for part in args.branch.split("/")):
    p.error("use one literal branch, e.g. main or release/v2")
host = args.private if args.private is not None else args.public
label = r"[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?"
if host is not None and (len(host) > 253 or not re.fullmatch(label + r"(?:\." + label + r")+", host)):
    p.error("use a lowercase hostname without scheme, path or port")

files = [args.file] if args.file else [f for f in recipes if Path(f).exists()]
if len(files) != 1 or not Path(files[0]).is_file() or Path(files[0]).is_symlink():
    p.error("run from the app root with one regular Dockerfile or Containerfile, or choose one with --file")

deploy = ".github/workflows/deploy.yml"
uses = "./" + deploy
if args.shared is not None:
    if not re.fullmatch(repo + r"@[a-f0-9]{40}", args.shared):
        p.error("--shared needs OWNER/REPO@FULL_LOWERCASE_HIVE_COMMIT_SHA")
    source, sha = args.shared.split("@")
    uses = f"{source}/{deploy}@{sha}"

caller = f"""name: image
on:
  push:
    branches: ['{args.branch}']

permissions: {{}}
jobs:
  deploy:
    uses: {uses}
    permissions:
      contents: read
      packages: write
      id-token: write
    with:
      app: '{app}'
      branch: '{args.branch}'
      file: {files[0]}
      probe: '{args.port}{args.health}'
"""
if args.updates == "manual":
    caller += "      notify: false\n"
out = Path.cwd() if args.install else Path(tempfile.mkdtemp(prefix="hive-delivery-", dir="/tmp"))
workflows = (out / deploy).parent
if workflows.parent.is_symlink():
    p.error("refusing a .github symlink")
try:
    contents = {}
    if not args.shared:
        contents["deploy.yml"] = (Path(__file__).resolve().parents[2] / deploy).read_bytes()
    contents["image.yml"] = caller.encode()
    workflows.mkdir(parents=True)
    for filename, data in contents.items():
        with (workflows / filename).open("xb") as f:
            f.write(data)
except FileExistsError:
    p.error("existing .github/workflows or conflicting path. For a draft, omit --install and pass OWNER/REPO")
except OSError as e:
    p.error(f"could not finish the draft. Check {workflows} before retrying ({e.strerror})")

image = f"ghcr.io/{args.repository.lower()}:main"
ingress = f" --host {host}" if host else ""
if args.private:
    ingress += " --private"
print(out)
if args.install:
    print(f"Review .github/workflows for {args.repository} before committing. Nothing was staged or pushed.")
else:
    print(f"Review .github/workflows in this draft and copy into {args.repository}. Check for existing publishers.")
if args.shared:
    print("Public callers need a public workflow. Check access and inputs. Only the pin format was checked.")
if args.updates == "manual":
    print(f"Push to {args.branch} to publish without notifying Hive. Confirm the zone can pull {image}.")
else:
    print(f"Push to {args.branch} with HIVE_UPDATER_URL unset. Confirm the zone can pull {image}.")
print("After publication, run these as the owner on the host for an existing zone.")
updates = " --updates manual" if args.updates == "manual" else ""
print(f"hive new --app {app} --zone {args.zone} --image {image} --port {args.port} --health {args.health}{ingress}{updates}")
print("hive validate")
print(f"hive apply --app {app} --dry-run")
print(f"Review the plan before running hive apply --app {app}. Then run the Actions summary check for both commit and digest.")
