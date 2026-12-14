# Application updates and recovery

Hive updates one app at a time in each zone. Choose an update policy in
the app's `hive.conf`. Use an ordinary digest pin for a fixed image.

| Policy | Timer and deploy signal | `hive release update --app notes` as owner |
| --- | --- | --- |
| `automatic` | Unless held, check the tag and try to restore the verified build on a confirmed startup failure | Explicit trial, even on hold |
| `manual` | Skip | Explicit trial |
| No policy | Skip | Refuse |

An explicit trial that fails startup leaves the choice of recovery to you.
Use `manual` when starting old code automatically after a migration would
be unsafe. A successful owner update preserves any hold. The timer never
retries a rejected build, even if it is published again.

**Image rollback preserves all writes.** A candidate can serve requests
and migrate data before it passes the health gate. Review the backup,
migration and maintenance plan before changing images.

## Protect the data before the rollout

Have request handlers, scheduled work and background consumers use the
same readiness condition. Until ready, return HTTP 503 before processing
writes and leave queued work unclaimed. Keep data changes compatible with
the previous version or use a maintenance window and a tested restore.
If a candidate must never receive traffic, stage it separately first
and keep the production route closed during the switch.

In a two-service guest trial,
we deliberately broke the startup endpoint of an app behind private
Caddy. In one run, the failing candidate accepted 279 distinct writes
before the old image returned. The writes remained after rollback.
With the handler checking readiness first, the client saw 281 HTTP 503
responses and zero writes from the failing build. Both runs took about
129 seconds for that update. These counts depend on the probe rate.
Another build passed startup and returned the wrong content. Test a
representative operation after promotion, even when health passes.

## Enable it

`hive new` defaults to automatic updates for a fully qualified registry tag.
Add `--updates manual` for owner-only changes. A digest pin has no policy.

For an existing registry app, keep its fully qualified `Image=` with an
explicit tag. Check `ContainerName=`, `HealthCmd=` and both
[standard startup checks](reference.md#when-an-app-counts-as-started).
Remove `AutoUpdate=`, `Notify=` and any `Pull=` from the Quadlet. Add this
section to the app's `hive.conf`, choosing `manual` instead if appropriate.

```ini
[updates]
policy = automatic
```

**Upgrade behavior.** Install a matching client, service and timer together.
This version no longer invokes a zone-wide Podman auto-update pass.
An old `AutoUpdate=registry` line alone leaves that app outside Hive's
checks. Validation warns about it. Plan enrollment before the upgrade and
confirm every intended app afterward. Disable any separately configured
native auto-update timers for the zone. Do not mix a managed and unmanaged
consumer of the same upstream tag in a zone.

Review the whole config change and the scoped preview as the owner.

```sh
hive version --service
hive status --app notes
hive validate
hive apply --app notes --dry-run
```

The preview does not pull or run a candidate. Applying replaces the
container, so plan for downtime. Stop if the scope refuses another action.

* **Existing tagged app.** Hive verifies and adopts the running build, even
  if the cached tag moved. It checks the unit, health command and image
  before replacing the native unit. Keep the same tag during adoption.
* **Existing digest pin.** Choose a tag from that same repository. Hive
  verifies the running pin and starts on hold. A pin naming a registry
  index keeps that exact digest in `currentDigest`. For automatic updates,
  review the upstream build before resuming.
* **New registry app.** Apply pulls the first image, even for a manual
  app, and records the baseline after startup and verification. There is
  no rollback target until a later successful promotion.

```sh
hive apply --app notes
hive release status --app notes
hive diagnose --app notes
```

After a successful rollout, test a representative operation. Automatic
updates are eligible immediately unless held. To choose the exact moment
when an app first becomes eligible, start with a manual policy and apply
a reviewed switch to automatic later.

## Local builds

Follow [the first deployment](../README.md#build-on-the-host) as the
configured owner. Hive reads that user's rootless Podman store on the
host. Use `--port 3100` to choose the HTTP port explicitly when the image
exposes several TCP ports, none, or the wrong one. For a worker, name
the command that exits successfully when ready and omit the HTTP options.

```sh
hive new --app indexer --zone shared --local-image localhost/indexer:dev \
  --health-command 'node check.mjs'
```

The first configured apply preview checks the owner tag. The real apply
looks it up again, selects one full image ID and copies that build into the
zone if needed. The tag can change between commands. Keep it steady during
review. Reboots, restarts and later config changes use the verified zone
copy even if the owner has deleted the original.

To change the image, rebuild the same tag. Review the ID before updating.

```sh
podman build -t localhost/notes:dev .
hive release update --app notes --dry-run
hive release update --app notes
hive release status --app notes
```

Compare the saved pin with the full image ID from the build. An identical
ID needs no restart. Podman can change the manifest digest during transfer.
Use the **zone's verified digest** from release status for
`hive wait --app notes --release-digest "$VERIFIED_DIGEST"`, then test the
app. A failed transfer leaves the running build alone. A failed startup
requires an [explicit recovery decision](#if-a-promotion-is-interrupted).

After a successful promotion, [roll back](#rollback-resume-and-retry)
using the saved previous digest. Retry uses the exact rejected ID in the
zone, or tries to copy that ID again from the owner. It fails if the
verified identity cannot be recovered. The timer and deployment signals
always skip local builds.

### Back up a local build

A backup records the build that runs, not the owner tag. After a rebuild
the tag can name a newer image while the zone still runs the old one. The
manifest row then has `localImage: true`, `imageArchiveRequired: true` and
`imageId` set to the full running ID. A `releaseDigest` of a local build
names the zone copy. No registry can serve it, so never pull by it. As the
owner, save that exact ID as an OCI archive and test the archive in a
fresh, private store. Archives go in their own folder: verify refuses
extra files inside a generation.

Pass `--format oci-archive` and check the result by image ID. Hive
copies a local build into a zone as an OCI archive. An archive in
Podman's default `docker-archive` format can load back into the owner
store with the right ID and still reach the zone under another ID. A
fresh install from such an archive then fails with
`cannot verify local image`. This does not happen to every image. The script below checks both the format and
the ID, and publishes the archive only after both pass.

```sh
#!/bin/sh
# run as the owner
set -eu
images=$HOME/hive-images
work=$(mktemp -d)
# The test store holds files owned by subordinate IDs.
trap 'podman unshare rm -rf "$work"' EXIT

hive backup prepare --app notes --output "$HOME/hive-exports" --json \
  > "$work/prepare.json"
gen=$(jq -er .result.directory "$work/prepare.json")
hive backup verify --input "$gen"
id=$(jq -er '.plan.apps[] | select(.name == "notes") | .imageId' \
  "$gen/manifest.json")
if ! printf '%s\n' "$id" | grep -Eqx '[0-9a-f]{64}'; then
  echo "unexpected image ID: $id" >&2
  exit 1
fi

mkdir -p -m 700 "$images"
archive=$images/$(basename -- "$gen")-notes.tar
part=$archive.part
if [ -e "$archive" ] || [ -e "$part" ]; then
  echo "$archive or $part already exists" >&2
  exit 1
fi
if ! podman image exists "$id"; then
  echo "image $id is unavailable in the owner store" >&2
  exit 1
fi
podman save --format oci-archive -o "$part" "$id"
if ! tar -tf "$part" | grep -Eqx '(\./)?oci-layout'; then
  echo "$part is not an OCI archive" >&2
  exit 1
fi

# Load it into a throwaway store and check the ID.
podman --root "$work/store" --runroot "$work/run" load -q -i "$part" \
  > /dev/null
loaded=$(podman --root "$work/store" --runroot "$work/run" \
  image inspect --format '{{.Id}}' "$id")
if [ "$loaded" != "$id" ]; then
  echo "$part loads as $loaded, not $id" >&2
  exit 1
fi
# ln refuses an existing name, so a checked archive never replaces another.
ln -- "$part" "$archive"
rm -- "$part"
printf '%s\n' "$archive"
```

A failed run leaves `$part` for review. Delete it before the next run.

Back up the archive together with its generation. Never save the tag or a
rebuild instead: a rebuild rarely has the same ID. If the image is
unavailable in the owner store, Hive's verified copy may still be in the
zone, but Hive offers no owner export from a zone. Mark that generation
as lacking its image, keep the next build until it is archived, and treat
a restore of this one as a reviewed new build.

### Restore a local build

Restore the image before the app. As the owner, verify the restored
generation, load the archive into the owner store, check the ID recorded
in the manifest and put back the declared tag, the row's `image`. Hive
then copies that exact ID into the zone on the first apply, as for any
local build.

```sh
#!/bin/sh
# run as the owner: GENERATION-DIR ARCHIVE
set -eu
gen=${1:?generation directory} archive=${2:?archive}
hive backup verify --input "$gen"
row=$(jq -ec '[.plan.apps[] | select(.name == "notes")]
  | if length == 1 then .[0] else error("one notes row expected") end' \
  "$gen/manifest.json")
id=$(printf '%s' "$row" | jq -er .imageId)
tag=$(printf '%s' "$row" | jq -er .image)
if ! printf '%s\n' "$id" | grep -Eqx '[0-9a-f]{64}'; then
  echo "unexpected image ID: $id" >&2
  exit 1
fi
# Never move a tag that already names another image.
if podman image exists "$tag" &&
  [ "$(podman image inspect --format '{{.Id}}' "$tag")" != "$id" ]; then
  echo "$tag already names another image" >&2
  exit 1
fi
podman load -q -i "$archive" > /dev/null
loaded=$(podman image inspect --format '{{.Id}}' "$id")
if [ "$loaded" != "$id" ]; then
  echo "$archive loads as $loaded, not $id" >&2
  exit 1
fi
podman tag "$id" "$tag"
podman image inspect --format '{{.Id}}' "$tag"
```

Compare the printed ID with `imageId`, then restore the config and run
`hive apply --dry-run` for the app. The preview must name that ID. After
the apply, `hive release status --app notes` must show it as the pin. If
the archive is missing or loads as another ID, stop: Hive refuses a
missing tag, and a rebuild is a new build, not this backup.

## Operate one app

Use a matching client and service. The following owner commands support
`--json`. `hive release update --zone apps` and `hive release update --all` request automatic
checks, including automatic fallback. A named update always targets just
that app. Other requests, the timer and systemd dependencies can still
affect siblings.

| Command | Effect |
| --- | --- |
| `hive release update --app notes --dry-run` | Show the declared target and policy. For local builds, also inspect the owner tag. No registry or running app check. |
| `hive release update --app notes` | Try the eligible build from the registry or owner store. |
| `hive release status --app notes` | Inspect saved builds, rejections, hold and any pending change. Compare with `hive status --app notes` and `hive history --app notes`. |
| `hive release hold --app notes` | Pause automatic checks. The verified app boots normally. |
| `hive release resume --app notes` | Verify the current release and allow future automatic checks. No immediate deployment. |
| `hive release rollback --app notes` | Restore the previous verified image locally, reject the build you left and hold automation. Another rollback refuses a rejected target. |
| `hive release retry --app notes` | Explicitly try the most recently rejected build once, even on hold. Use `--release-digest` to select an older rejection. |

Hold and resume apply only to automatic apps. A manual app can still have
`held: true` after adoption of a pin, rollback or recovery. If you later
switch to automatic, that hold persists until you resume.

A failed pull before any trial leaves the running build alone.
A failed automatic startup followed by a confirmed restoration
counts as a failed deployment. Later checks skip that build but can
promote a different one. A rejected build is recognized by its saved
local image ID or digest. Only a successful explicit retry clears its
rejection.

### Rollback, resume and retry

Suppose B replaced A and passed startup but broke search. Record
`previousDigest` from `hive release status --app notes --json` and check that A can
read the current data. Keep that value even if you lose the reply.

```sh
hive release rollback --app notes --release-digest "$A"
hive wait --app notes --release-digest "$A"
hive release status --app notes
```

After a lost reply check the record, history and live status. Wait for
an active operation to finish. If A is now verified and held, repeating
the same digest-qualified rollback verifies it without restarting.
Never take the new previous digest as the original target. Test search
separately.

* **B is broken and C is building.** For an automatic app, `hive release resume --app notes`
  leaves A running. Checks skip B. A later check can deploy C. For a manual
  app, use `hive release update --app notes` when C is ready.
* **B was fine.** Use `hive release retry --app notes --release-digest "$B"`. It uses
  B locally or fetches its exact build again. It never follows the tag to C.
  Verify B and resume automatic checks when ready. Older rejected images
  may no longer be available. Hive retains one previous verified image
  locally per app.

### Which digest should I check?

| Question | Expected value | Check |
| --- | --- | --- |
| Is the published build running? | The publisher's push result | `hive wait --app notes --digest "$PUSH_DIGEST"` |
| Did the rollback restore the release I chose? | Saved `previousDigest` from before rollback | `hive wait --app notes --release-digest "$A"` |
| Did the expected source commit run? | Full application Git SHA from the builder | `hive wait --app notes --revision "$APP_SHA"` |

A registry index can reference multiple platform manifests. Podman may
report the index for a running container while Hive saves the selected
platform digest. An adopted pin may name the index. A release wait checks
the verified record and the running local image ID. A digest wait compares
the observed container digest. A revision relies on the builder's label,
and two builds can share it. Multiple conditions must match in one sample.
An interrupted deployment cannot pass a release wait.

## If apply is interrupted

Inspect `hive status --app notes` and `hive release status --app notes` before repeating the
same scoped preview. With no pending trial, a repeat apply can finish
the adoption of the same verified image. If a first install stopped after
writing the Quadlet but before systemd reloaded it, the release record
can still be empty. When the scoped preview is empty or shows only a
start for that app, review `hive apply --app notes --refresh --dry-run`.
To reload the zone's units and restart this app, keep both flags on
`hive apply --app notes --refresh`. Resolve a pending release explicitly
before completing any remaining changes.

## If a promotion is interrupted

A disconnected client can leave a deployment running. Check status and
history before acting. A pending trial whose writer has gone away requires
an owner decision. The app might still serve traffic. A new start, including
a reboot, leaves that app stopped. Other apps with settled records boot
normally. A restart, apply, timer tick, update notification or resume
cannot settle the pending release.

```sh
hive status --app notes --json
hive release status --app notes --json
hive history --app notes
hive logs --app notes --since=-30m
```

Review live traffic, data compatibility and the recovery target. Choose
**one** of these commands.

| Command | When to use it |
| --- | --- |
| `hive release restore --app notes` | The verified recovery target can read the data. A failed forward trial restores the last verified build. An interrupted rollback to A still restores A, even if recovery itself was interrupted. |
| `hive release replace --app notes` | The old code is unsafe and the tag now points to a different, corrected build. |
| `hive release retry --app notes` | Retry the exact pending candidate after addressing its failure. Unavailable during interrupted rollback or restoration. |

A failed first installation has no previous build to restore. Choose a
corrected build or retry the pending one. After recovery, verify the live
digest, test the app and check the hold. Resume automatic updates only
when ready. The [migration drill](../examples/recovery-policy/README.md)
demonstrates recovery without starting incompatible old code.

## A pull succeeded but the local image cannot be verified

A restart or another pull can leave the same failure. After a forced virtual machine
reset, the app kept serving its verified image while Podman listed the
new tag and returned success for another pull. Inspecting that image still
failed because a local layer was damaged. An inspection failure alone
cannot tell you whether the cause was damage, a timeout or missing metadata.

1. Check `hive release status --app notes`, `hive diagnose --app notes` and the normal client
   route. Verify the saved release with `hive wait --app notes --release-digest "$EXPECTED_RELEASE"`.
   A healthy app says nothing about the new image. If the record shows a
   pending trial, follow [interrupted promotion](#if-a-promotion-is-interrupted)
   instead.
2. With a verified release and no pending trial, use `hive release hold --app notes` for
   an automatic app. Manual apps already skip automatic checks. Keep the
   working app running. Save the release details and failure time.
   Check other apps in the same zone.
   Review host storage errors and free space. `hive storage --live` lists
   volume references and mounted views. Verify application backups separately.
3. Preserve the release record and local images. Avoid pruning, deleting
   layers or forcing repairs. For persistent failures, rehearse recovery on
   [a disposable replacement](../test/recovery/README.md#restoring-a-real-app)
   with a trusted image digest and verified backups. Resume only after the
   store, published build and data are safe. Resume permits automatic
   updates again.

## Leave release management

### Switch a local app to a registry

Plan for downtime. Keep the existing app files, route and volumes. At
each step run `hive validate`, review `hive apply --app notes --dry-run`,
then use `hive apply --app notes` and verify the app before continuing.

1. Copy the full `pin` from `hive release status --app notes --json` into
   `Image=`. Add `Pull=never` under `[Container]` and remove `[updates]`.
   After applying and verifying the pinned app, run
   `hive release retire --app notes` to archive the local record.
2. Set `Image=` to the fully qualified registry tag and `Pull=always`.
   Leave `[updates]` absent. Keep the tag steady. If Podman reports the
   running platform's manifest, verify it after apply with
   `hive wait --app notes --digest "$PLATFORM_DIGEST"`. If Podman reports
   the enclosing index, use the [published index digest](automation.md#confirm-a-release)
   instead.
3. Remove `Pull=always` and add `[updates]` with `policy = manual` or
   `policy = automatic`. Hive adopts the running registry image as a new
   baseline. Earlier rollback targets and rejections stay in the archive.

### Pin a registry image

1. For an automatic app, hold it. Copy the full `pin` from `hive release status --app notes --json`. Verify that the registry still serves this digest if an exact local reference is unavailable.
2. Replace `Image=` with that immutable reference. Remove the app's `[updates]` section and leave `AutoUpdate=` absent. Keep the startup checks. Review `hive apply --app notes --dry-run`, apply and verify the app.
3. Run `hive release retire --app notes`. Hive verifies the running pinned image and archives the record. The app stays pinned.

A locally retained image ID can still lack the exact repository digest reference after an update. Preview does not fetch it. Before replacing the unit, apply checks that exact reference as the zone user and pulls it by digest if missing. If the image ID or manifest cannot be verified, the unit stays in place. Restore registry access and retry, or restore the original managed declaration. This check covers the pin transition for this app. Other approved changes in the same apply can still run.

To return from the pin, restore the original tagged Quadlet and policy
together. The pin becomes the verified image on hold. A retired record
does not restore earlier targets or rejections.

For an unmanaged mutable tag, the local cache can still contain a rejected
image even after the registry publishes a fix. Follow the [two-step return
to a tag](image-recovery.md). Removing an app preserves its record and
local tags. Re-adding the same app, zone and source reuses its decisions.
Retire the release before changing its source. Restore the original app
definition to retire a removed release. Explicit deletion of an entire
zone with `hive prune` also removes its records and data.

## Before downgrading Hive

Every managed Quadlet runs `/usr/local/bin/hive select-release` as the zone
user. Replacing the binary with a version lacking the selector blocks
the next start, even on hold. Keep a compatible executable available
during the transition. Verify the app data backups, apply the exact
immutable pins, verify the running apps and retire the records first.
See the [downgrade rehearsal](../test/recovery/README.md#managed-apps-and-older-hive-versions).

## Costs and boundaries

* The installed unit selects a per-app local boot tag, `Pull=never` and
  an empty native auto-update label. The authored Quadlet keeps its source.
  Two managed apps can share an upstream tag without changing each other's
  selected image on a later restart.
* Hive records each pending decision before starting the candidate.
  The root-owned record under `/var/lib/hive/recovery` is readable by
  that zone. A live writer and one-use permission admit a trial start.
  An ordinary start selects the verified image. Podman and systemd user
  commands for the app run in the zone. For local builds, Hive inspects
  and exports the selected image as the configured owner. This does not
  authenticate the publisher.
* Hive flushes the filesystem containing the Podman store before a trial
  and before committing its outcome. Shared filesystems can delay this.
  A reset during a pull, disk failure or damaged image can still prevent
  a later start. Back up application data independently.
* Current, previous and boot tags share layers. The upstream tag can keep
  another candidate. A successful machine-wide check can prune dangling
  images in an idle managed zone. Other tags or interrupted operations
  can retain images. Leave room for a full pull.
* The existing timer checks every half hour. Changes are serialized per
  zone. Hive asks systemd to restart the named app and checks the live
  image and health. Only a confirmed automatic startup failure starts a
  fallback. See [what to reconsider with Podman 6.2](podman-6.2.md).
