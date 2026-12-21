# Reading Hive from scripts

Use the installed command’s help to check its capabilities. A newly built client can still reach an older installed service. Upgrade the client and service together before relying on new live checks or output fields. Prefer exit status and JSON over the wording of tables. Capture stderr separately. Check the exit code and require a complete response before using its fields. Exit 2 indicates incorrect usage. Exit 1 requires attention, including refused changes or failed checks.

Commands that accept `--json` write one object with `ok` and `outcome` to
stdout. A usage error has `outcome: usage`, `code: invalid_arguments` and
`changed: false`. When present, each item in `next` pairs a `purpose` with
a `command` for operator review. Never execute these strings automatically.
If the reply is missing, incomplete or reports `unknown`, inspect the
running state and saved release before repeating a change.

`hive status --watch --json` writes one object per line. A successful
observation has `outcome: observed` and can show a stopped app. A terminal
error can follow successful samples. Check each sample and the exit code.

In `hive status --app APP --json`, `next` lists checks for issues that need
attention. Optional commands appear in `explore` with the same `purpose`
and `command` fields. Hive omits either field when its list is empty.

For `list`, `ports`, `storage` and `status`, choose `--app APP`, `--zone ZONE`
or omit both for the whole host. A zone name can equal an app name.

| Command with `--json` | What it reads | Useful fields |
|---|---|---|
| `hive version [--service]` | Current executable and optionally the running service | `client.sha256`, optional `service.sha256`, `match`, revision and modified flag when available |
| `hive list` | Declarations, including Caddy and account checks | `source: declared`, `hostnamesComplete`, `portsProvisional`, `zones[].apps[]`, `notes` |
| `hive storage` | [Declared storage](storage.md), filtered after checking other apps | `mounts[].path`, `target`, `access`, `viewAccess`, `alsoUsedBy[]`, `removal`, `notes[]` |
| `hive storage --live` | [Podman volumes and host views](storage.md#check-mounted-shared-views) | `complete`, `zones[].problem`, `zones[].volumes[].comparison`, `claims[]`, `references[]`, `viewSource`, `viewProblem`, `views[]` |
| `hive backup plan --all` | [Storage coverage and planned interruptions](backup.md#plan) | `planSHA256`, `stores[]`, `mounts[].store`, `stops[].apps`, `problems[]`, `configSHA256`, on a refusal optional `code`, `zone` and `app` |
| `hive backup verify --input GEN --config DIR` | [Offline check of the selected generation](backup.md#verify) | `viaLatest`, `result.generation`, `result.manifestSHA256`, `configCheck.match` |
| `hive backup verify --input - --expect-manifest-sha256 HEX [--manifest FILE]` | [Read a generation from a tar stream](backup.md#verify-a-stream) | Require both processes to succeed, `outcome: verified`, `input: "-"`, `viaLatest: false`, empty `result.directory` and the expected generation and manifest SHA-256. |
| `hive backup restore --input GEN --receipt FILE --dry-run` | [Recovery inputs and the empty destination](backup.md#restore) | `outcome: checked`, `dryRun: true`, `stores[]`, `result.phase`, `result.apps[]` |
| `hive recovery release --dry-run` | [What a release would mount and start](backup.md#restore), owner only | `outcome: checked`, `dryRun: true`, `result.phase` (`ready`, or `releasing` on a retry), optional `result.mounts[]`, `result.apps[]` |
| `hive new --app APP --zone ZONE … [--dry-run]` | Draft one app | `outcome`, `config`, `zone`, `files[].path`, preview-only `files[].content`, `privateGuard`, `hostPort`, `portsProvisional`, `createsNetwork`, `volumes[].name`, `volumes[].target`, `notes[]` |
| `hive share --app APP SOURCE --at /NAME [--writable] [--dry-run]` | Draft an owner folder mount | `outcome`, `config`, `app`, `zone`, `zoneApps[]`, `access` (`ro` or `rw`), `edits[]`, `notes[]` |
| `hive ports` | Config and local account assignments | `zones[].first`, `last`, `next` (null if full), `used[]` |
| `hive validate` | Local config and Caddy routes | `valid`, `problems[]`, `notes[]` |
| `hive apply --zone ZONE --dry-run` | [Check the whole plan against one zone](#restrict-a-change-to-a-zone) | `scope`, `target`, `guard`, `preflight`, `changes[]`, `refusals[]`, `notes[]` |
| `hive apply --all --dry-run` | Comparison with this host | `preflight`, `changes[]`, `refusals[]`, `notes[]` |
| `hive release update --app notes --dry-run` | Owner update scope and, for [local builds](recovery.md#local-builds), the owner tag | `only: true`, `target`, one entry in `zones[].apps[]`, `localImageId` when inspected |
| `hive release update --zone shared --dry-run` | Declared update scope | `scope`, `target`, `zones[].apps[].autoUpdate` |
| `hive status` | Installed Quadlets and runtime observations alongside declarations | `configError`, optional [`recoveryPhase`](backup.md#restore), `zones[].apps[].quadlet`, `state`, `health`, `release`, [`metrics.prometheus`](#find-prometheus-metrics) |
| `hive release status --app APP` | Saved release and update decisions | `state`, `currentDigest`, `previousDigest`, `held`, `rejected[]`, `pending` |
| `hive release status --zone ZONE` | Saved records for installed apps | `zone`, `apps[].state`, `apps[].ok`, `apps[].pending` |
| `hive history --app APP` or `--zone ZONE` | Recorded deployments | `app` or `zone`, `entries[].outcome`, `entries[].attemptedDigest`, `entries[].verifiedDigest` |
| `hive wait --app APP --revision SHA` | Live observations until the requested build passes its checks or times out | `matched`, `revision`, `imageDigest`, `verifiedDigest`, `health` |
| `hive diagnose --app APP` | App state, file comparisons, optional local HTTPS request | `ok`, `state`, `health`, `quadlet`, `checks[]`, `route.status` |
| `hive diagnose --zone ZONE` | Individual observations without HTTPS | `zone`, `apps[].ok`, `apps[].checks[]` |
| `hive wait --zone ZONE` | Readiness of all declared members in one sample | `zone`, `matched`, `apps[].matched`, `apps[].problem` |
| `hive check` | Host, zones, workloads and routes | `ok`, `checks[]` |
| `hive check --failures` | Same checks and exit status, only failed rows | `total`, `failed`, `checks[].part`, `checks[].problem` |

For file checks away from the target, see [isolated drafts](development.md#draft-a-config-offline). They cannot establish live state or whether an installed volume is in use.

## Review a generated app

```sh
hive new --app notes --zone shared --image registry.example/team/notes:main \
  --port 3100 --host notes.home.example.com --private --volume /data \
  --config ./config --dry-run --json
```

A successful preview returns `outcome: preview`. Review the contents and notes before repeating without `--dry-run`. The write recomputes assignments while holding the editor lock. Check the returned `outcome: written` and review the actual files relative to `config`. If a write loses its reply, inspect the folder before retrying. Neither command starts an app. A null `hostPort` means no host publication. `privateGuard` records a generated `import private`. It cannot verify ingress. A draft cannot establish whether the port is live or data already exists.

Read the ordered `volumes` array for all named mounts. The older
`volumeName` field holds the name for a single mount and an empty string
for zero or multiple mounts.
[Multiple mounts and environment settings](storage.md#mount-several-volumes)
are visible in the preview. Keep secrets out of `--env`.

## Verify an upgrade

For a production release, build from a clean Git checkout. Confirm
`git status --porcelain` is empty, run `go build -trimpath -buildvcs=true -o hive .`
and check `./hive version --json`. Require `client.revision` to equal the full
commit ID from `git rev-parse HEAD` and `client.modified` to be absent or
false. Record the commit and the executable's SHA-256. Verify any pins
in the backup and recovery system before replacing the installed build.

Run `./hive version` on a candidate for its SHA-256 and embedded Git revision when present. After upgrading, as owner run `./hive version --service --json` and require exit 0 with `match: true`. The two executable hashes must agree even if the Git revisions match. The check reads the live executable of each process, so replacing a file without restarting the service can be detected. A mismatch returns the two hashes and exit 1. If the service cannot report its hash, stop the upgrade check. Check `hive version` on the normal command path as well.

## Before applying

```sh
hive validate --json
hive apply --all --dry-run --json
hive release update --zone shared --dry-run --json
```

`list` describes the config. Require `hostnamesComplete == true` before relying on `hostnames` or `privateHostnames`. Offline or after a Caddy problem, these lists can be empty or partial even on exit 0. Check `notes`. An app with `hasProxyFile: true` declares a `proxy.caddy` file. The table shows `?` when its names are unknown. Verify DNS, TLS and actual access for each [private suffix](reference.md#private-hostnames) on the target.

`portsProvisional: true` means the draft skipped local account checks. Even when false, `ports` describes declarations. Use `hive ports` on the target to check assignments and test connectivity separately.

A configured preview runs native nft, Quadlet and Caddy checks. For the first deployment of a local build it also checks the configured owner’s tag. An alternate `--config` is comparison only. Hive never feeds that folder to privileged native validators during a preview. The `preflight` field is `passed`, `failed`, `skipped` or `blocked` (an earlier failure prevented checks). Each proposed change has `kind`, `scope`, `text` and, for a zone operation, `zone`. A name like `proxy` can also be a zone. Check the zone field. Changes contain descriptions, never raw plans or file contents. A refusal can have an empty changes array, so require a successful exit before treating an empty plan as convergence.

Both `list` and the preview report each app's declared `autoUpdate`.
`automatic` and `manual` are Hive policies. Native `AutoUpdate=` values
(`registry`, `local` or `unknown`) and the empty string stay outside Hive's
checks. Preview `eligible` describes the selection under that command.
It cannot see installed drift, registry changes, live holds or rejections.

## Choosing an update scope

| Command | Target | What success means |
| --- | --- | --- |
| `hive release update --app notes` | Explicit owner request for this one managed app, including a manual or held app | Updated or already current |
| `hive release update --zone shared` | Automatic checks for eligible apps in shared | Checks completed without a failed deployment |
| `hive release update --all` | Automatic checks across zones, like the timer | No zone reported a failure |
| `hive release update --signal --app notes` | A receiver with the installed update right, automatic policy only | Updated or already current |

A named owner request does not trigger a zone check or prune. A failed
owner trial needs a recovery choice. Automatic checks can restore a failed
startup. Held and rejected builds are skipped without restarting. Only a
successful machine-wide check in an idle managed zone can clean up dangling
images. Check sibling dependencies, other callers and the independent timer.

**Upgrading.** Install the program, service and timer together with
`sudo ./hive setup` from the reviewed build. Confirm `hive version --service`
matches and `systemctl cat hive-update.service` shows `hive release update --all`.
Compare both hashes with the reviewed build. An older client can widen
a positional name to the whole zone. Update scripts and the installed
binary together. Stop on refusal and keep the original target.
See [enrollment](recovery.md#enable-it) before migrating legacy
`AutoUpdate=registry` declarations. They no longer schedule Hive checks.

**Receivers.** [The installed right](reference.md#a-right-on-hive-for-an-app)
permits one named automatic check per signal. Before upgrading Hive,
verify that both the current receiver and any build retained for rollback
use the v2 routes. Send a bodyless `POST /v2/update/signal?app=APP` for text
or `POST /v2/update/signal/result?app=APP` for JSON over the Hive socket.
Owner commands use separate routes. Keep the same scope on retry.

## Recovering an interrupted apply

A matching Quadlet describes the installed file. A process can still be
running with old settings, mounts or secrets after an interruption.
An empty preview, `outcome: unchanged` and passing health checks cannot
establish which settings it adopted. A plain restart reuses the loaded unit.

Preview again with the original guards. Resolve outstanding changes and
check storage, especially after a first use of a volume. If only a start
of the affected app remains or the plan is empty, preview the recovery.

```sh
hive apply --app notes --refresh --dry-run --json
```

Check for success, `preflight: passed`, `guard.refresh`, `guard.allowed`
and two actions in order. The shared `zone-reload` rereads the zone's
units. The target `zone-restart` recreates the app even if healthy.
Review dependencies, downtime and the installed files before repeating
without `--dry-run`. The service checks the whole plan again. It accepts
only one app, the installed configuration and ordinary native checks.
An older service refuses this request. Never retry a refused app change with `--all`.

Verify the changed behavior directly for each affected app. Never print
secrets to verify adoption. A refresh leaves Caddy, system mounts and
the zone manager process alone. If the service died during a shared change,
review the whole affected component separately.

### Interrupted Caddy reload

An interrupted or failed reload can leave the old routes answering despite
matching files and healthy apps. Check `hive check` and review the **whole**
`hive apply --all --dry-run` plan. A pending reload is outside every app
and zone scope, even when the target's site also changed. Never switch to `--all` in
automation to work around a refusal. After owner review, a full `hive apply --all`
asks Caddy to reload and checks the result. Verify the affected routes
directly, including the private address and the refusal on other addresses.

Hive records the pending phase in `/etc/hive/caddy-reload.pending` before
writing files for a reload. Leave that root-owned file in place for recovery.
A failed reload normally restores the previous files. A crash can prevent
that restore. During recovery Hive checks the route policy again, including
the intermediate set when removing sites. If the set is invalid, restore the
approved files and permissions before retrying. An interruption after
Caddy accepted the reload can cause one extra reload. This record covers
Hive operations begun with this version. It cannot detect manual edits to
Caddy's live configuration or a crash predating the upgrade. In either
case, review all installed routes. A comment change in the configured
Caddyfile forces a fresh reload through the usual full preview and apply.

## During a broken edit

```sh
hive status --app notes --json
hive logs --app notes -n 50
hive check --json
```

Status shows observed state and health. Ports, hostnames, volume declarations and secret names come from config. `quadlet` compares the installed file with the plan. `matching` and `changed` compare bytes only. `desired-only` and `installed-only` mean one side is missing. `unverified` means the configuration could not be loaded. A matching file cannot tell you whether systemd has reloaded it.

When available, trusted installed files let the owner ask for status, logs or a shell despite a broken config. Look for `configError` even after a successful status request. Ambiguous duplicate installations require intervention. Mutations still require valid config. A shell can change data. Use it only when the intended command is authorized.

Check the Hive exit code before parsing stdout. Empty output from a failed command cannot establish that the host has no apps.

## Diagnose one app

```sh
hive diagnose --app notes --json
hive diagnose --app notes --path /ready --json
hive diagnose --app notes --host notes.example.org --path /login --expect 302 --json
```

The first command sends no app request. It combines the owner's status snapshot with comparisons of the installed Quadlet, the app's site file and the shared Caddyfile. The snapshot can still describe a running app during a broken edit. A failed check exits 1 and leaves a report on stdout. Inspect `checks[].part`, `ok` and `problem` for the cause. The optional revision is the container image's label. If inspection cannot confirm the earlier health sample, diagnosis omits `health` and reports the failed runtime check.

For a managed app the status row and diagnosis include `release`.
Inspect `policy`, `held`, `verifiedDigest`, `previousDigest` and `rejected`.
An active attempt may report `inProgress`. If `recoveryRequired` is true,
read `restoreDigest` if present and review the [recovery choices](recovery.md#if-a-promotion-is-interrupted).
A held app or rejected build can coexist with a healthy running image.
A missing or unreadable record, an unresolved trial or a running image ID
different from the verified release blocks readiness and diagnosis.
Installed metadata can still be available through a broken draft.
A missing field alone cannot establish update policy. Check client and
service versions, the declaration and any config errors.

Choose a path where an anonymous GET is safe. `--path` sends one request as the caller, outside Hive's privileged service. It requires a concrete hostname declared for this app. Select `--host` when several are available. Hive verifies TLS for that name on local port 443, using loopback for public names or a local Tailscale address on `tailscale0` for private names (IPv4 preferred). No DNS lookup, environment proxy, credentials, response body inspection or redirect following. Use a simple absolute path with no query, fragment, escapes or dot segments.

An exact HTTP 200 is required by default. A route can return 500 even when the container probe passes and `hive check` confirms TLS. Use `--expect` for a different expected code from 200 to 499. Missing `route.status` means no HTTP status was obtained. Config errors, pending file changes and older services that cannot check proxy files prevent the request. This snapshot cannot prove that Caddy reloaded, the intended backend handled a response, the body is correct or clients can reach the site externally.

## Find Prometheus metrics

An app can advertise a Prometheus endpoint with a Hive label in the
final stage of its Dockerfile.

```dockerfile
LABEL dev.sheraff.hive.prometheus=":3000/internal/metrics"
```

To add or override the label for an existing image, use the app's Quadlet.

```ini
[Container]
Label=dev.sheraff.hive.prometheus=:9090/metrics
```

Use `Label=dev.sheraff.hive.prometheus=off` to suppress the image's label.

The value `:CONTAINER_PORT/path` can be up to 256 bytes. Write the port in
decimal from 1 to 65535 without leading zeros. Use ASCII letters, digits,
`.`, `_`, `~` and `-` in path segments, separated by single slashes.
Hive accepts `/` and a trailing slash. It rejects `.` and `..` segments,
schemes, queries, fragments and escapes.

Hive reads the effective label and port bindings from the same running
container. The container port needs exactly one TCP mapping to
`127.0.0.1` in [the zone's port block](reference.md#three-rules-of-the-config).
With `PublishPort=127.0.0.1:20100:3000` the Dockerfile example yields
`http://127.0.0.1:20100/internal/metrics`. An unapplied edit can change the
declared `ports` field while this URL still reflects the live binding.

```sh
hive status --json | jq -r '.zones[]?.apps[]? | select(.name == "notes") | .metrics.prometheus // empty'
```

The field appears in every `hive status --json` scope and with `--watch`.
Hive omits the entire `metrics` object for an absent, invalid or disabled
label, a stopped container or an unsuitable binding. This leaves health,
exit status, terminal tables and `hive list` unchanged.

Hive neither opens ports nor probes the endpoint. The scraper runs on the
Hive host. Choose which apps to scrape explicitly, use a fresh status
sample and disable redirects.

On public sites Hive's [Caddy guard](reference.md#internal-paths-on-public-sites)
covers `/internal/*`. A label adds no access controls. Check the proxy rules
before serving `/metrics` on a public site's port.

## Restrict a change to an app

```sh
hive apply --app notes --dry-run --json
hive apply --app notes --json
```

The second command is a real apply. Use it only after review. The first command shows the complete plan. When the scope guard runs, `guard.target` names the app and `guard.allowed` is the verdict. Every proposed action has an `effect` of `target`, `shared-reload` or `outside`. Outside changes cause exit 1 while leaving the plan visible. Always check exit status and refusals. An invalid config or failed preflight can prevent classification entirely.

The top-level `scope` is `app`, `share`, `zone` or `all`. The `target` is
the app name, `APP/NAME` or zone name, and is omitted for `all`.
On a lost reply, `requestedRefresh`, `requestedNewVolume` or
`requestedNewVolumes` can describe options the client sent. Only a response
from the service can confirm which checks ran. A refusal with
`code: outside_target` means the plan included other actions. Resolve those
separately and repeat the same guarded preview.

The guard permits installing the named app’s Quadlet and Caddy site, starting or restarting that unit, and the associated zone manager and proxy reloads. New zones, changes to other apps, secrets, mounts, rights, global files, cleanup and unrecognized actions require broader review. Every apply requires exactly one selector, including a preview. A real apply computes its plan again under the normal change lock. This prevents a second app’s pending edit from slipping in after preview. It does not freeze the target file or predict indirect dependencies, runtime scripts or effects of a shared reload. A reload is still shared. Review config in Git.

For a first deployment into an existing zone, add
`--require-new-volume notes-data` to both scoped commands if the data
must be fresh. The service repeats the [volume check](storage.md#require-an-unused-name-on-first-deploy)
after native validation. Repeat the flag for each name that must be fresh.
The guard echoes a single name as `newVolume` or multiple names in order
as `newVolumes`. Look for a successful result as well as the expected guard.
A successful check records an observation and does not reserve the names.

For one new read-only mount use [`--share reader/library`](storage.md#what-changes-in-the-draft)
on both requests. An ordinary app scope rejects all system mounts.

## Restrict a change to a zone

On a configured host, use `hive apply --zone media --dry-run --json` to
create the `media` zone or change several of its resources together.
Require exit 0, `scope: zone`, `target: media`, `guard.target: zone:media`
and `guard.allowed: true`. Inspect **all** proposed actions, including other
apps in `media`. After a successful review, keep the same checkout and
run `hive apply --zone media --json`. Hive checks the entire plan again
before writing. Any outside action blocks the entire request.

The zone can include its account, network, app units, secrets, declared
folder mounts (including [writable ones](storage.md#share-a-writable-folder)),
sites and required reloads. Shared reloads can affect other apps. Changes
to other zones, global files, rights and cleanup of undeclared resources
block the request. Review these separately. A zone target accepts neither
`--require-new-volume` nor `--refresh`.

## Verify several services

Use `hive list --zone ZONE --json` for declarations and check that all
expected app names are present. Run `hive wait --zone ZONE --json` to
require all declared members to be ready together. Installed-only apps
are visible in `hive status --zone ZONE --json` and `hive diagnose --zone ZONE`.
Verify specific builds with `hive wait --app APP` and a build identifier. Exercise the connection between the apps as in the
[feed and indexer example](../examples/catalog/README.md).

## Read the result of a real operation

Use the installed client and service together. The following commands **make changes**. JSON results go to stdout. Capture stderr separately for human diagnostics. A lost connection can leave the outcome unknown. Inspect current state before retrying.

| Command | How to interpret a completed response |
|---|---|
| `hive backup prepare --all --allow-stop --expect-plan-sha256 HEX --output DIR --json` | Allows the stops of the plan with that `planSHA256`. The guard is optional. On `code: plan_changed`, plan and review again. On `prepared`, every archive is already verified. Pin `handoff.directory` and `handoff.manifestSHA256` and compare `handoff.external` with the paths you reviewed. On a failure, check `code`, `phase`, `zone`, `app` and the `stop` and `restart` status in `timings.zones[]`. See the [backup job example](../examples/backup-inventory/README.md). |
| `hive backup prepare --all --allow-stop --expect-plan-sha256 HEX --stream-fd N --json` | [Streaming prototype](backup.md#stream-a-capture-prototype) for a cooperating receiver. Require `streamed`, matching digests and independent readback. A stopped zone that waits five seconds in total for buffer space ends the attempt with `buffer_wait_exceeded`. Check its restart before retrying. |
| `hive backup restore --input GEN --receipt FILE --json` | `restored` with `result.phase: ready` means the import finished and the apps remain held. If interrupted, inspect `hive status --json` and follow the [phase instructions](backup.md#restore). |
| `hive recovery release --json` | `released` means Hive confirmed the recorded images and app health. It also mounts the views listed in `result.mounts[]`. On failure, `recoveryPhase: releasing` means some apps may already be running. Check `hive status` if the phase is absent. Fix the cause and retry. Keep the host isolated until you check the data. |
| `hive apply --all --json` | `ok` covers the entire request. `outcome` reports `refused`, `failed`, `partial`, `applied` or `unchanged`. With `partial` some changes succeeded. With `code: verification_failed` the host matches the files but final checks failed or were unavailable. Inspect `planned`, `made`, `failed`, `unattempted`, optional `remaining` and `checks`. For attempted changes that failed, inspect `failures[]` for `kind`, `scope` and optional `zone` and `app`. A failed group of Caddy changes uses `proxy-batch` and an app that failed to start with a zone manager uses `zone-not-up`. Native errors remain on stderr. A successful reconciliation can still fail its final checks. |
| `hive restart --app notes --json` | `app`, `zone`, `ok` and `outcome`. Observations include `state` and, if present, `health`. A running app can still have `starting` health. Recheck after interruption. |
| `hive restart --zone shared --json` | Require exit 0, `ok`, the requested `zone`, `outcome: restarted` and the expected installed members in `apps`. Each has `app`, `outcome`, `state` and optional `health`. On failure check each app and its `next` steps. A refusal precedes the restart. An unknown outcome requires a fresh status check. |
| `hive release update --app notes --json` | Owner release result. Only `updated` and `up_to_date` succeed. Check `rejected`, `failed`, `refused` or `unknown` before proceeding. |
| `hive release update --zone shared --json` | Check `ok`, `zone` and `zones[0].apps[]`. A successful sweep can include `manual`, `unmanaged`, `held` and `rejected` outcomes. |
| `hive release update --all --json` | Inspect each zone. Its outcome is `skipped`, `completed` or `failed`. An automatic `rolled_back` counts as a failure. |
| `hive release update --signal --app notes --json` | Receiver response for the named app only. A held or rejected build cannot report deployment success. |

For the owner's [saved release state](recovery.md), run `hive release status --app notes --json`.
Here `ok: true` means the inspection succeeded. Check `state` before acting.
An `in_progress` operation may still finish. A `pending` operation requires
a recovery decision. `version: 0` means no
release is recorded yet. `currentDigest` and `previousDigest` describe
verified releases. Each entry in `rejected[]` has `id` and `digest`.
A nonempty `pending` is an image ID. In `hive status --app notes --json` the
app's `release.pending` is a boolean and `release.rejected[]` holds digests.
Wait for `inProgress` to clear and recheck before acting. If status shows
`recoveryRequired`, review the [recovery target](recovery.md#if-a-promotion-is-interrupted).

Save the target digest before rollback or retry. A successful rollback
returns `reverted`, or `up_to_date` when the requested digest is already
verified and held. A successful `release restore` returns `recovered`.
A successful `release retry` or `release replace` returns `updated`. On an
`unknown` outcome or a lost reply, inspect the saved and running releases
before issuing another command. The first request can still finish.

A caller with only the update right receives the named app, success flag and outcome. No sibling list or image information is supplied. The [receiver test](../test/vm/update_only_test.go) exercises both response formats. Direct socket clients can receive an HTTP status and message when a request is refused before a run. If an apply or prune takes priority after the response stream opens, the queued check can return `ok: false` and `outcome: busy`. Retry after the configuration change finishes. A preview uses a different response schema.

## Confirm a release

```sh
hive wait --app notes --revision "$APP_SHA" --digest "$IMAGE_DIGEST" --timeout 120s --json
hive history --app notes -n 10 --json
```

`wait` watches the named container. It requires a running unit and container and successful health when configured. For `--revision`, it checks the image label `org.opencontainers.image.revision`. The label must be a full 40- or 64-digit Git ID. Supply the entire expected SHA for an exact match. A prefix of at least seven hex digits can collide. On timeout, exit 1 and `matched: false` include the last available observation. When the build differs, `problem` can explain a broken config, a hold or rejection of the requested digest. These conditions alone do not invalidate a matching live build. A conflicting inspection clears the earlier health sample. No wait triggers an update.

`--digest` checks the exact `sha256:` digest with 64 lowercase hex characters, even on an unlabeled build. Supply both flags to require both in one observation. The JSON result has `requested` for the expected revision, optional `requestedDigest`, and the last observed `revision` and `imageDigest` when available. Use the digest returned by the push of the served tag. In a Debian 13 guest, Podman 5.4.2 reported the image index for both a one-platform index and an amd64/arm64 index. Using the amd64 child digest timed out. Repacking identical platform content under a different index left the earlier digest visible after an automatic check. Treat a mismatch as unverified. Keep the application SHA and expected digest from the publishing job instead of resolving a moving tag again. See [image recovery](image-recovery.md) before returning a pinned app to automatic updates.

For [managed recovery](recovery.md#which-digest-should-i-check), save `previousDigest` before rollback. Use `hive wait --app notes --release-digest "$PREVIOUS_DIGEST" --json` afterwards. This compares the saved release digest and checks the running local image against the release record. JSON includes `requestedReleaseDigest` and, when available, `verifiedDigest`. This check can succeed offline even when the registry index and platform have different digests. Combine it with `--digest` or `--revision` to require all supplied values in one sample.

`history --json` returns an object with `app` and an `entries` array, newest
first. An empty array means no retained observations were found.
`history` reads per-app deployment observations from the service journal,
including automatic attempts. A coalesced check generates one record for
the attempted change. `durationMs` covers the app operation.
`containerRevision`, when available, comes from the container observed
**after** that operation. `attemptedDigest` identifies the selected release
and `verifiedDigest` the release recorded after the attempt. They can differ
on failure or automatic restoration. Either can be absent, including in
older entries. A killed process may leave no final event. Journal retention,
initial installs, restarts, skipped checks and preflight refusals limit
what history can explain. Use `status` and `wait` for the current build.
