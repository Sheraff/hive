# Ship an HTTP app from GitHub

A push to the app's selected branch builds the app commit, optionally checks startup and publishes to GHCR. Hive checks eligible automatic apps every half hour. A separate job can request an immediate check of this app through a receiver you operate.

## Set up the workflows from the app root

From a trusted GitHub app checkout with a regular Dockerfile or Containerfile, point Python 3 at the [draft helper](draft.py) in a trusted Hive checkout.

For a new app with no `.github/workflows` yet, create the files directly. The helper also refuses workflows tracked by Git or staged for deletion, even when the directory is absent.

```sh
python3 ~/github/hive/examples/delivery/draft.py --install --zone apps --port 8080 \
  --private demo.home.example.com
```

`--install` reads the local Git push URL for `origin` to derive the image. It accepts a single standard GitHub HTTPS or SSH URL. If you also supply `OWNER/REPO`, it must match. Review the new files and confirm they appear in `git status` before committing. The helper never stages, pushes, contacts GitHub or runs Hive.

For existing workflows, custom remotes or a preview without app edits, request a separate draft.

```sh
python3 ~/github/hive/examples/delivery/draft.py Team/Demo --zone apps --port 8080 \
  --private demo.home.example.com
```

The first line names a fresh directory under `/tmp`. Review its `.github/workflows/` and copy the files into the app repository. Resolve existing publishers first. **Check the repository name.** Draft mode skips Git entirely. The printed image uses the argument while Actions publishes under the actual calling repository.

Both modes print the matching `hive new` command and a scoped preview.

- For owner-only updates, pass `--updates manual`. The caller publishes images without notifying Hive, and the printed `hive new` command sets the manual policy on the host. For a shared workflow choose a revision that accepts `notify`.
- By default it copies Hive's current `deploy.yml`. Add `--shared "Team/hive@$HIVE_SHA"` for only the caller. Supply a reviewed, pushed 40-character commit. The helper checks the pin format. Check access and workflow inputs separately.
- Use `--app notes` if the lowercase repository name is unsuitable. `--branch release/v2` sets both the trigger and served branch. The tag stays `:main`. Choose `--file Dockerfile` if both build files exist. The helper selects root build files. A manual caller can set `file: server/Dockerfile`. The build context stays at the repository root, including for `COPY` paths.
- Omit the hostname option for no ingress. Use `--public demo.example.com` for public routing or `--private` with a configured private hostname. The startup check defaults to `/internal/health`. If CI fails there, check `wget`, UID 1000 and the read-only root. Set `--health /ready` to change the path in both places. Apps requiring runtime secrets or other services need a tailored check.

Push the reviewed workflows with `HIVE_UPDATER_URL` unset for the first build. If the zone cannot pull the image, check the package name, visibility and zone access. Run the printed commands on the host after publication, then [verify the running commit](#check-the-live-revision).

## Manual setup in the app repository

For the working demo, copy [Containerfile](Containerfile) and [server.py](server.py) to the app root. Put the [caller](image.yml) in `.github/workflows/image.yml` and choose one implementation.

- **Local copy** works in public and private app repos. Put [deploy.yml](../../.github/workflows/deploy.yml) beside the caller. Refresh the copy when adopting changes.
- **Shared** keeps only the caller. Set `uses: OWNER/hive/.github/workflows/deploy.yml@FULL_COMMIT_SHA`. A public caller needs a public workflow. A private caller can also use a private one with [sharing enabled and permitted by Actions policy](https://docs.github.com/en/actions/reference/workflows-and-actions/reusing-workflow-configurations#access-to-reusable-workflows). Review and update the pin to adopt changes.

The [caller permissions](https://docs.github.com/en/actions/reference/workflows-and-actions/reusing-workflow-configurations#supported-keywords-for-jobs-that-call-a-reusable-workflow) set the ceiling for both jobs. Keep `contents: read`, `packages: write` and `id-token: write` on the calling job. No inherited secrets are required. Repository visibility, GHCR read access and the app's public or private hostname are separate choices.

The workflow compares the push with the [branch head](https://docs.github.com/en/rest/branches/branches#get-a-branch) before each push. A stale rerun or failed branch lookup stops publication. If the branch advances between checks, the commit tag may already exist. [Concurrency](https://docs.github.com/en/actions/how-tos/write-workflows/choose-when-workflows-run/control-workflow-concurrency) and these checks reduce stale deployments. The branch and registry can still change independently. Pause all publishers for recovery. Disabling the optional notification alone leaves scheduled updates active.

The build runs at the repository root. It receives the app commit as the `REVISION` build argument and sets the OCI source and revision labels. The same image gets two tags, `ghcr.io/<owner>/<repo>:<full-commit>` and `:main`, using lowercase names. For an existing [GHCR package](https://docs.github.com/en/packages/working-with-a-github-packages-registry/working-with-the-container-registry), check that the app repository can write it with its own `GITHUB_TOKEN`.

| Caller input | Meaning |
| --- | --- |
| `app` | Required Hive app name. The package name comes from the calling repository. |
| `branch` | Defaults to `main`. Set this and the caller’s push filter to the same served branch. |
| `file` | Defaults to `Dockerfile`. The demo uses `Containerfile`. |
| `probe` | Optional `port/path` for a startup check before pushing. The example uses `8080/internal/health`. |
| `fetch-depth` | Defaults to one commit. Use `0` for a build using the full Git history. |
| `notify` | Defaults to true. Set `notify: false` under `with` to skip the update request even when `HIVE_UPDATER_URL` is set. |
| `self-update` | Defaults to false. Enable only for the receiver itself, which replies before restarting. |

The probe starts the image as UID and GID 1000 with a read-only root and no capabilities. It uses `wget` inside the container. Keep the probe and Hive's `--port` and `--health` aligned. For an app that requires a database or mounted secrets at startup, omit the probe and run suitable tests in the caller before the deploy job.

## Refresh an existing caller

Keep the caller's triggers, tests and build inputs. For a shared workflow, review the new implementation and change only the full commit pin in `uses`. For a local copy, record the Hive commit when adopting it. From a clean app root, set `OLD_HIVE_SHA` to that commit and `NEW_HIVE_SHA` to the next reviewed commit.

```bash
(
set -euo pipefail
file=.github/workflows/deploy.yml
git -C ~/github/hive show "$OLD_HIVE_SHA:$file" | cmp - "$file"
git -C ~/github/hive diff "$OLD_HIVE_SHA" "$NEW_HIVE_SHA" -- "$file" | git apply --check
)
```

If the copy differs or the baseline is unknown, review the files side by side. Otherwise inspect the diff without the pipe to `git apply`. After review, repeat the block without `--check`. Lint the resulting workflows and review the caller against any changed inputs. For a public caller, confirm the new implementation is safe to publish.

## On the Hive host, once

Use an existing zone with [registry access](../../docs/reference.md#secrets-and-the-registry-login). A new zone or new login needs a separate review of the full plan. As the owner, substitute your package, zone and hostname. This example assumes [private routing](../../docs/reference.md#private-hostnames), including the host firewall restriction on traffic to tailnet addresses, wildcard TLS, DNS and Caddy’s `private` snippet. For a public site, use a public hostname and omit `--private`. Omit both hostname flags for an app without ingress.

```sh
hive new --app demo --zone apps --image ghcr.io/team/demo:main --port 8080 \
  --host demo.home.example.com --private
hive validate
hive apply --app demo --dry-run
```

Review the generated files and the **whole** plan. When ready, run `hive apply --app demo`, check `hive status --app demo`, request `/` as a client and commit the config. The app itself needs no access to the Hive socket.

## Optional immediate updates

After installation, set one [Actions variable in the calling repository](https://docs.github.com/en/actions/reference/workflows-and-actions/variables), `HIVE_UPDATER_URL`. Its value is the receiver's HTTPS origin and configured OIDC audience, such as `https://updater.example.com` without a trailing slash. GitHub's runner must be able to reach it. Leaving the variable unset skips notification. The caller supplies the app name directly.

The receiver must trust the app repository's GitHub owner. Only the publishing job reads the checkout and writes packages. The separate `tell` job has only [OIDC permission](https://docs.github.com/en/actions/reference/security/oidc#required-permission). It runs no checkout or app code.

With [`may = update`](../../docs/reference.md#a-right-on-hive-for-an-app),
a receiver can request one automatic app check at a time. Both
[text and structured responses](../../test/vm/update_only_test.go) cover that app only. HTTP 200 confirms
that check. The timer and unrelated deployments run independently.
For its own update the receiver returns `202 accepted` before asking Hive.
The job can pass even if the app is held or the update later fails.
[Verify the running build](#check-the-live-revision) separately.

Verify the installed service first. Older implementations could update the
whole zone. For `manual`, pinned or unmanaged apps set `notify: false`.
This skips the notification job. The host's update policy still determines
what its timer can install. To keep an automatic release out of the timer and signals,
[hold the app](../../docs/recovery.md) before publication. An explicit
owner request (`hive release update --app demo`) can deploy even while held.

## Check the live revision

Copy the command from the publishing job's summary to the host. **Only a matching observation verifies the running build.** Hive checks both the full app commit and the digest from the `main` [push result](https://docs.docker.com/reference/cli/docker/image/push/) in the same running container.

```sh
hive wait --app demo --revision "$APP_SHA" --digest "$IMAGE_DIGEST" --timeout 120s
hive status --app demo --json
```

Use the top-level digest even when Docker adds [attestations in an index](https://docs.docker.com/build/metadata/attestations/). Substituting a platform digest or local image ID can fail on Debian 13. A rebuild can reuse a commit. If only the index changed and its platform image stayed identical, Podman 5.4.2 can still report the original index after an update. Compare both published indexes before diagnosing a failed rollout. Keep a mismatch unverified.

If the push result has no unique digest, CI fails after publication and skips notification. Check the original push log. A later tag lookup cannot establish what this run pushed. On older hosts compare both fields manually if available. Missing or conflicting identity leaves the build unverified.

**If the receiver is offline, the image can already be live.** A lost reply,
HTTP 504 or even `502 hive_unreachable` after a connection reset can leave
the outcome unknown. Check `hive status --app demo`, `hive history --app demo` and the
summary command before trying again. Allow for the next half-hour check
if the notification never arrived.

Retry only explicit HTTP 503 refusals with `busy`, `hive_busy` or
`keys_unavailable` and a bounded `Retry-After`, as the workflow does.
Avoid blanket `curl --retry` on this request. The workflow refuses to rerun
just the notification. A full rerun can publish a different build of the
same commit.

On a confirmed automatic startup failure, Hive tries to restore the
verified image. Later checks skip rejected builds. Inspect `hive release status --app demo` and
`hive history --app demo`. After a later regression, check data compatibility
and [roll back locally](../../docs/recovery.md#rollback-resume-and-retry).
Image rollback leaves data changes in place.

## Test without publishing

From the Hive root, run `actionlint .github/workflows/deploy.yml examples/delivery/image.yml` and `python3 examples/delivery/test-workflow.py` (PyYAML, Bash and jq). The tests check both generated caller modes and exercise the shell steps with stand-ins for Docker and curl. They check request arguments and response handling without contacting GitHub, a registry or a receiver.

With the [VM prerequisites](../inngest/README.md#run-the-integration-test), run `examples/delivery/test-vm.sh`. It builds four versions with both bare and indexed manifests, publishes to a guest-only registry and checks private HTTPS, exact build identity, local rollback, a held timer tick, rejected-build suppression and a later promotion. The VM uses Podman and a simulated tailnet. It requires no GitHub account and does not exercise GitHub Actions, GHCR or the receiver.
