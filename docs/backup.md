# Back up and restore app data

Hive copies the data of your apps and every image they run into one
checked folder, a **generation**. Your own backup system copies that
folder off the host, along with the host paths Hive names for it, and
keeps the history. To restore, Hive reads one generation back into a new,
empty machine. The apps stay stopped until you release them.

An ordinary app needs no backup settings. Hive copies each named volume
while the apps of its zone are stopped. How long they stay offline depends
on the amount of data and the speed of local storage. You only need to
classify shared folders, plain bind mounts and exceptions to the default.

| Step | Command |
| --- | --- |
| What would a backup copy and stop? | `hive backup plan --all` |
| Copy everything into a new generation | `hive backup prepare --all --allow-stop --output DIR` |
| [Stream a capture to a backup program (prototype)](#stream-a-capture-prototype) | `hive backup prepare --all --allow-stop --expect-plan-sha256 HEX --stream-fd N` |
| Check a generation offline | `hive backup verify --input GENERATION` |
| [Check a tar stream](#verify-a-stream) | `hive backup verify --input - --expect-manifest-sha256 HEX [--manifest FILE]` |
| Make a fresh machine ready for a restore | `sudo hive setup --recovery` |
| Check, then restore a generation | `hive backup restore --input GENERATION --receipt FILE [--dry-run]` |
| Check, then let the restored apps start | `hive recovery release [--dry-run]` |

All these commands except `setup` accept `--json`. `plan` and `prepare` take
`--app APP`, `--zone ZONE` or `--all`, but a restore needs an `--all`
generation.

## Compatibility

Hive reads and writes schema 2. New Hive releases must continue to verify
earlier schema 2 generations and restore whole-host generations with their
original configuration. This includes the receipt, archive formats, store
IDs, config digest and saved choices of images and rollback targets.
Incompatible changes require a new schema. New CLI output such as timings
stays outside the manifest.

The manifest records the SHA-256 of the Hive command that prepared it and,
when available, its Git revision in `hive.revision`. That revision identifies
the Hive source. The separate `plan.configRevision` identifies the app
configuration, when the config is in Git. Use a clean, committed
[release build](automation.md#verify-an-upgrade) and keep the original
configuration. A rebuild from the same commit can have a different binary
checksum.

Hive includes each [zone.conf](reference.md#zone-memory) in the config
digest, including comments and empty files. Configurations without that
file keep their existing digest. For a backup made by a version that
ignored `zone.conf`, set those previously ignored files aside in the
recovery copy before verifying the config. Restore the machine default
separately with the rest of `/etc/hive/hive.conf`.

An older Hive may be unable to read a newer configuration. If your recovery
system pins an executable, check its compatibility before upgrading or
using a new feature. Rehearse a restore on the intended system, including
Podman, the shared folders, the external inputs and the apps themselves.
Once a restore starts, finish it with the same Hive build. A recovery in
progress can depend on that build's record of which apps have started.

Schema 1 requires its original recovery procedure. Remove old `backup.sh`
and `verify.sh` files and replace `script` policies before making a schema 2
generation. Test a restore before retiring the earlier backups.

## Who does what

| Role | Does | Never |
| --- | --- | --- |
| The owner, running `hive backup` | Plans from the installed config, chooses the output, writes and verifies the generation, copies cold shared folders | Needs sudo to prepare or restore data |
| Hive's service | Stops and restarts zones, exports volumes and images inside each zone, imports them on restore | Executes an owner-supplied command or uses a manifest path as a privileged destination |
| Your backup system | Schedules, copies the pinned generation and the external paths off the host, encrypts, keeps history, writes the receipt on restore | Takes a path from Hive that you did not review |

Only the configured owner may run `backup prepare`, `backup restore` or
`recovery release`. Hive refuses those operations as root or through an
app's socket. The service checks the installed config and live state and
streams data through the owner's command by logical ID. `backup plan`
uses the live inventory. `backup verify` works offline with read access
to the generation.

## Policies

Each mount gets one policy. A named volume defaults to `cold`. A shared
folder and a plain bind mount need a line in the app's `hive.conf`.

| Policy | Means |
| --- | --- |
| `cold` | Hive copies the data while every active app of its zone is stopped. Use it for databases and anything that must match on disk. |
| `files` | Hive archives a named volume while its app runs. Your backup system captures a shared folder or bind source at its original path. Never use this for a live database. |
| `disposable` | Hive skips this data and recreates named volumes empty. For a shared folder or bind mount, provide an empty source at the configured path before the restore. |

| Mount | Key | Without a line | Allowed |
| --- | --- | --- | --- |
| Named volume | its exact name | `cold` | `cold`, `files`, `disposable` |
| Shared folder | `folder:NAME`, as under `[folders]` | problem | `cold`, `files`, `disposable` |
| Plain bind mount | `bind:` and the container target | problem | `files`, `disposable` |

```ini
# zones/shared/notes/hive.conf
[backup]
notes-cache = disposable
folder:inbox = files
bind:/srv/cache = disposable
```

The Hive socket under `/run/hive` is runtime state and needs no line. A
zone that keeps a volume no app mounts acknowledges it in `backup.conf`
with `cold` or `disposable`. For example, this zone keeps an old database.

```ini
# zones/shared/backup.conf
[retained]
old-notes-data = cold
```

Each distinct piece of data is one **store**. The plan, generation and
receipt use the same ID for that store.

| Store | ID |
| --- | --- |
| Named volume | `ZONE/volume/NAME` |
| Shared folder | `ZONE/shared/NAME` |
| Bind mount | `ZONE/bind/APP/TARGET`, the target without its leading `/` |

## Add an app with a volume

```sh
hive new --app notes --zone shared --image ghcr.io/team/notes:main \
  --port 3100 --volume /data
hive apply --app notes
hive backup plan --zone shared
```

The plan lists the store `shared/volume/notes-data` as `cold` and, under
**Stops**, every active app of zone `shared`. If the zone runs other apps,
Hive refuses an `--app` plan because a cold copy would stop them too.
Plan and prepare with `--zone shared` or `--all`. The next
scheduled `prepare --all --allow-stop` includes the new volume.

Hive restarts the stopped apps through systemd, as at boot. When one app
needs another first, say so in its unit, for example with
`hive new --after APP` or `After=` and `Requires=` in its `.container`
file. Hive keeps no backup-specific start order.

## Plan

`hive backup plan` reads the installed config, live storage and app
status without changing anything. Review the image IDs, the apps that
would stop and the policy of each store. Check the mounts to see which
apps use the same data.

A problem blocks `prepare` and makes the plan exit with 1. Common causes
include missing or conflicting policies, stale declarations, anonymous
volumes, unaccounted storage and an incomplete inventory. A cold store
cannot span zones or overlap another source. Wait for any pending starts,
stops and releases to finish before capturing the affected zone.
An app that is down, starting or unhealthy can block the plan. In JSON,
`code`, `phase`, `zone` and `app` identify it. Hive briefly retries a
state it could not read. A retry gets at most five extra seconds. A failed
health check, a check still starting or a confirmed change of image or
container stops preparation immediately. Hive never repeats a capture.

A plan without problems has a SHA-256, `planSHA256` in JSON. It covers the
scope, config contents, mounts, stores, stops, images and running
containers. A Git commit that leaves the config contents unchanged has no
effect on this hash. The suggested one-off `prepare` command includes
the hash so it can run only what you just reviewed.

Hive must be able to start the same image locally. A short image name
needs a full name in the running container's metadata. For unmanaged
apps, use the default pull policy, `Pull=missing` or `Pull=never`.
`Pull=always`, `Pull=newer` and pull overrides in `PodmanArgs=` can
change the image during a restart and block the plan. Hive also checks
the local image references before interrupting a zone.

## Prepare

```sh
hive backup prepare --all --allow-stop --output ~/hive-backups --json
```

Run it as the owner, from your scheduler. `--allow-stop` is the one
consent for the stops the plan shows. Without it, a plan with stops is
refused before anything happens. Review the plan when you add the flag.

To bind a run to the plan you reviewed, add `--expect-plan-sha256` with its
`planSHA256`. If the current plan has problems, Hive reports them. If the
current plan is valid but has a different hash, Hive exits with 1 and
`code: plan_changed`. Both checks happen before Hive stops an app or writes
to the output. Review a new plan before retrying. Even a container restart
changes the hash, so use it right away and never save it in a schedule.
You still need `--allow-stop` whenever the plan includes stops.

A backup program can
[receive the archives as a stream](#stream-a-capture-prototype).
With `--output`, Hive builds and publishes the generation locally.

1. The command plans again and checks the output and free space. The
   estimate counts each distinct image once along with the data and a
   margin. It is not an exact size. Every app Hive will stop, in every
   zone, must be running and ready before the first export. The service
   checks each zone again immediately before attempting to stop it.
2. Hive archives the images and `files` volumes while the apps run.
3. The service handles one cold zone at a time. It stops the zone's
   active apps together, confirms they stopped cleanly, copies the cold
   stores and requests a restart for those same apps. It attempts the
   restart even if the copy fails or the command goes away. It checks
   that the apps are healthy before moving on.
4. The command reads every archive back and plans once more. Only the
   restart of the stopped apps may differ. Any other change to config,
   images, containers or storage fails the run.
5. The generation is renamed into place and `LATEST` names it.

Hive stops only its own apps. The cold stores in a zone stay consistent
with one another if nothing else writes to them. Keep external writers
idle during the copy. Different zones, `files` data and external paths
are copied at other times.

Hive requires a clean exit for each unit it stops and for a cold writer
that was already down. A forced kill, a failed unit or a new start
observed during the copy fails the capture. The copy window per zone is
ten minutes plus one second per estimated 4 MiB, up to four hours.
Normal copies finish as soon as the data is staged.

If Hive cannot request a restart, it keeps the original running set in
`/var/lib/hive/capture.json` and retries with backoff. Check `hive status`
and the service log for a pending restart. A failed health check after a
start request needs attention too. The log names the affected apps.

The output folder must be yours, writable only by you, and outside the
config, the settings and all app storage. One prepare runs at a time per
output folder.

```text
DIR/LATEST                        the newest generation, of any scope
DIR/GENERATION/manifest.json      plan, release records, artifacts, checksums
DIR/GENERATION/manifest.sha256    for sha256sum -c
DIR/GENERATION/data/*.tar         one archive per store and per image
```

Every running image is archived by its full ID, local builds included,
and so is each previous image a release record keeps for rollback. A
generation needs no registry to restore. The image IDs must match after
import. Registry releases keep their saved digests. For local builds,
Podman can write a different manifest on import, so Hive records the
new store's manifest digest for each verified image ID.

**Temporary space for images.** For both output modes, Hive saves one
image at a time before any app stops. Podman may need space for the
uncompressed image and another copy of the layer it is processing.
The size of an app's database or media volumes has no bearing on this.

Each zone has a private, non-swapping tmpfs for image saves. Its 1.5 GiB
limit reserves no RAM. Each save has its own temporary folder, removed
when the command ends. The save can use up to 1,792 MiB including
Podman itself. Hive checks for 2 GiB of headroom under the zone's memory
limit and on the machine before using RAM. The image store and volumes
stay in their usual locations.

The limit applies to temporary files, so an image smaller than 1.5 GiB
can still fill the space. In a Debian 13 guest with Podman 5.4.2, a
single-layer OCI image with a 512 MiB test file used about 1,029 MiB
at peak. The same test with an 832 MiB file filled the tmpfs.

Hive uses Podman's usual temporary storage on disk if the mount or
memory is unavailable. If the save command fails before it sends any
archive bytes, Hive retries that image once on disk. Podman assembles
OCI images before sending them. For Docker images, Hive finishes the
archive on the same tmpfs first, so a large second layer can still
trigger a safe retry. Cancellation, a failed archive check or an error
after output starts ends the capture. The next image gets its own check.

On upgrade, review `hive apply --all --dry-run` before applying the
new mount. The first apply that installs it restarts the affected
zone managers and their apps. Until then, image saves can use disk.

In a terminal, progress messages go to stderr. With `--json`, progress
messages are suppressed and Hive prints one document on stdout.

In JSON, `result` describes the generation. The `handoff` object gives
your backup system the exact `directory`, its `generation`, the
`manifestSHA256` and the `configSHA256`. Each entry in `handoff.external`
names the `id` and original `path` of a host input to capture in the same run.

The top-level `timings` object describes this attempt, including a failed
one. Durations are elapsed milliseconds. They can be zero for skipped
steps or work that took less than a millisecond.

| Fields | What Hive measured |
| --- | --- |
| `totalMs`, `planMs` | Command duration and the time spent planning before capture |
| `estimatedBytes` | Estimated archive space, including distinct images and shared folders. With `--output`, Hive also reserves 64 MiB on the output disk. |
| `imagesMs`, `imageBytes` | Saving current images and any previous images needed for rollback |
| `diskImages[]` | Images saved using disk for temporary files, with `imageId` and `reason`. Omitted when none needed disk. |
| `filesMs`, `fileBytes` | Copying named volumes with the `files` policy while apps run |
| `zones[]` | One entry per attempted interruption, with `zone`, `apps`, `stopMs`, `copyMs`, `copyBytes`, `startMs` and `healthMs` |
| `verifyMs`, `recheckMs` | Reading the archives back and checking the final plan. On a stream, verification runs during the copy and `verifyMs` measures time waiting for those checks. |

In `timings.diskImages`, the reason is `unavailable` for a missing or
unsuitable mount or unit limit, `memory` for insufficient headroom,
`full` when Podman reported no space left, or `failed` for another
unsuccessful save before the first byte. Older clients and services
omit this field even when Podman uses disk.

`timings.zones: []` means Hive requested no stops. A zone's `apps` lists the
apps asked to stop. A `confirmed` stop means Hive saw them down, even if they
exited uncleanly. An `unconfirmed` stop may have left some or all of them
running. A `confirmed` restart means they are running and ready on the
expected images. A `pending`, `failed` or `unknown` restart needs attention.

If Hive lost contact with the service, `timings.zones` is `null`. The
service's measurements are unavailable and zeros in those fields do not
prove that no work took place. Check `hive status` and the service log.

| Outcome | Exit | Meaning |
| --- | --- | --- |
| `prepared` | 0 | A complete generation is published |
| `streamed` | 0 | The receiver accepted the complete stream. It must still verify the stored copy. |
| `refused` | 1 | Problems, a changed plan, missing `--allow-stop` or a bad output. Nothing stopped |
| `failed` or `interrupted` | 1 | Nothing was published, except as below. Earlier generations are kept |

When the reason is known, a failure also has a `code` and the `phase` it
happened in, with the `zone`, `app` or `artifact` when one applies. A
`restart_failed` or `restart_pending` code comes first even if the copy
failed too, because apps may still be down.

| Common codes | Next step |
| --- | --- |
| `app_unhealthy`, `app_starting`, `app_not_running` | Check `hive status --app APP` and the app's logs. Wait for a healthy app before taking a new plan. |
| `observation_failed` | Hive could not establish the state. Check the service log and the command in `next` before assuming an app is down. |
| `plan_changed`, `container_changed`, `image_changed` | Inspect the changed app or config, then review a new plan. |
| `insufficient_space` | Check the free space and quota on the output disk. Use `timings.zones` to see whether a stop was attempted. |
| `invalid_stream`, `stream_unsupported` | Check the inherited socket and confirm that the CLI and service both support streaming. |
| `buffer_unavailable` | Check the job's locked memory allowance or choose a smaller buffer. No zone stopped. |
| `buffer_wait_exceeded` | Check the affected zone's restart and investigate the receiver's throughput before another run. |
| `receiver_failed`, `receiver_stalled`, `checkpoint_refused`, `checkpoint_timeout` | Check the receiving process and destination. Treat the upload as incomplete. |
| `stop_failed`, `unclean_stop` | Check the unit's shutdown result and whether its app came back. A cold backup requires a clean shutdown. |
| `restart_failed`, `restart_pending` | Check the affected zone immediately. Hive retries a pending start request. A failed start needs investigation. |
| `transfer_stalled`, `connection_lost` | Check the client, the service and the running apps before attempting another capture. |

Use the exit status and `outcome` to decide whether to accept a generation.
For an unfamiliar failure code, stop the job and keep the error and
`next` suggestions for inspection. Never assume that a failed attempt
left every zone untouched.

If the directory sync or `LATEST` update fails after the final rename,
the error and JSON `directory` identify the generation left on disk.
Treat that run as failed and prepare again. A
`.staging-*` folder left after a power loss is never used. Review and
remove it when no prepare runs. Hive never deletes a generation.

### Stream a capture (prototype)

Use this only with a backup program that implements the
[prototype protocol](../test/recovery/stream-capture/README.md#protocol).
The program passes an open Unix stream socket on a descriptor numbered
3 or higher. For example, with the socket on descriptor 3, it could run

```sh
hive backup prepare --all --allow-stop --expect-plan-sha256 "$plan" \
  --stream-fd 3 --buffer-mib 64 --json
```

The approved plan hash is required. Hive sends every archive on the
socket, including images, live volumes, cold volumes and cold shared
folders. The stream carries the same schema 2 manifest used by
`--output`. Hive creates no local generation and leaves `LATEST`
alone. External inputs still belong to the backup program.

The receiver must confirm storage of the images and live data before
the first interruption. It must read cold data as it arrives, even
while apps are stopped. Hive checks each archive during the copy and
requests a restart as soon as the zone's copy and final stopped-state
checks finish. It can send the last buffered bytes while the apps
start. Before stopping the next zone, Hive requires a healthy restart
and confirmation that the receiver accepted the previous zone's data.
During capture Hive refuses competing changes such as an apply, update
or restart. A slow upload can extend that period even while apps run.

**A stopped zone has five seconds in total to wait for buffer space.**
The clock runs only while Hive has more bytes to enqueue and the buffer
is full. A trickle of progress or another archive in the same zone
cannot reset it. At the limit Hive abandons the copy, requests a
restart and skips all later zones. Ordinary reading, verification,
shutdown, startup and health checks take their own time. The existing
per-zone copy deadline still applies.

The buffer is reusable across zones. Choose 1 to 512 MiB with
`--buffer-mib` (default 512). A larger store can stream through a
smaller buffer if the receiver keeps up. To avoid waiting even when
the receiver pauses, size the buffer for the largest zone's combined
cold archives. A recent folder backup's `timings.zones[].copyBytes`
gives a starting point. Allow for growth. If a larger zone repeatedly
exhausts the wait allowance, investigate throughput before retrying.

Even a healthy destination can be too slow. For example, suppose Hive
can read and check 500 MiB/s and the receiver takes 100 MiB/s. A 2 GiB
cold zone takes about four seconds to read. With a 512 MiB buffer the
receiver must take at least 1,536 MiB before the copy can finish, which
takes over 15 seconds. That leaves over 11 seconds of waiting, so Hive
will abort. Use a faster destination or choose `--output` for that run.
This limit does not apply to images or live `files` volumes.

Check the locked memory allowance of the job that launches Hive.
For example, a systemd job with an 8 MiB allowance needs
`LimitMEMLOCK=512M` to use the default, or a smaller buffer that fits.
Hive checks the inherited limit early and locks the buffer before the
first cold zone. If the memory is unavailable, Hive refuses the run.
This buffer never spills cold data to disk. The earlier image saves
have their own temporary space. The rest of the job also needs memory.
A live-only run skips this pool.

In `timings.zones[]`, `bufferWaitMs` measures the part of `copyMs`
spent waiting for space. `peakBufferedBytes` is the maximum backlog.
Both fields are omitted when zero. A missing service report leaves
`zones` unknown as above.

On success look for `streamed` and an empty `directory`. Check the
receiver's exit, the generation, plan and manifest digests, and all
external inputs. Independently [verify the stored bytes](#verify-a-stream)
before publishing a recovery point. Treat any interrupted or failed
attempt as incomplete, even if the storage program saved a snapshot.
On the recovery host, rebuild and verify the ordinary generation
folder before `backup restore`.

## Verify

`prepare` already verified what it wrote. Use this command on a copy, on an
older generation, or before a restore.

```sh
hive backup verify --input ~/hive-backups/GENERATION
hive backup verify --input GENERATION --config CONFIG
```

Verify needs no service, settings or root, and runs nothing. It checks
the manifest and its checksum, that every archive is there, unchanged and
well formed, and that nothing else is. Given the output root, it checks
the one generation `LATEST` names and says so. With `--config`, it also
compares a config folder with the recorded digest. A `mismatch` names
both digests. Back up external paths, secrets and host settings separately.
Checksums detect damage. Authenticate copies with your backup system.

### Verify a stream

For an independent readback, pipe one uncompressed tar into Hive. It
checks each archive as it arrives, without writing a second copy of the
generation. Supply the 64 lowercase hex digits of `handoff.manifestSHA256`
from a trusted record of the selected point. A checksum supplied by the
stream itself cannot establish which point you selected.

In Bash, use `pipefail` and require both commands to succeed. Here
`GENERATION` is the folder to read back and `SUM` is the saved checksum.

```bash
set -euo pipefail
tar -C "$GENERATION" -cf - manifest.json manifest.sha256 data |
  hive backup verify --input - --expect-manifest-sha256 "$SUM" --json
```

The tar must contain exactly the generation's files, either at the top
level or inside one folder with the generation's name. Put `manifest.json`
before the archives so Hive knows which image ID or store to check.
If the sender puts `data/` first, fetch the same manifest separately
and add `--manifest FILE`. Hive checks that regular file against the
expected digest before reading stdin. The tar must still include the
identical manifest. See the [Restic example](../test/recovery/stream-verify/README.md).

Both forms accept `--config CONFIG` and `--json`. A successful stream
check has `input: "-"`, `viaLatest: false` and an empty `result.directory`.
Hive checks the complete tar ending. A sender can still fail after writing
the final byte, so check the pipeline's exit status as well as Hive's JSON.

A stream describes the bytes sent. It cannot reveal a hard link outside
the generation or a renamed folder when the sender omits that folder's
name. Check external inputs separately. For recovery, restore the
generation to disk. `hive backup restore` requires the exact folder and
verifies the files and layout there before import.

## Feed your backup system

Give each piece of data one place in the backup.

| Data | Captured by | Restored by |
| --- | --- | --- |
| The pinned generation directory | your backup system, from `handoff.directory` | your recovery, then `hive backup restore` |
| Each `handoff.external` path | your backup system, at that path, in the same run | your recovery, before the receipt |
| `/etc/hive/hive.conf`, `/etc/hive/secrets`, `/etc/hive/registry` | a separate protected copy | your recovery, before `hive setup` |
| The config folder | Git or your backup system | your recovery, at the recorded digest |

Prevent a system restore from also bringing back live copies of the data
or starting units against empty storage.

- Exclude the output root apart from the pinned generation. Leave out
  disposable paths and cold shared folders. Hive restores the latter
  from the generation and refuses a folder that already holds files.
- Exclude `/var/lib/hive` (zone homes, container storage and shared
  folder views) and `/run/hive`. Have the rescue system skip the views
  when it recreates mount points or replays ownership.
- For each Hive zone, omit its `/etc/containers/systemd/users/UID`
  directory, `/var/lib/systemd/linger/hive-ZONE` and the generated
  `user@UID.service.d` settings under `/etc/systemd/system`. Keep unrelated
  users' files.
- Omit the generated units and their enablement links under
  `/etc/systemd/system`. These include `hive.socket`, `hive.service`,
  `hive-update.timer`, `hive-update.service`, `hive-zones-firewall.service`
  and the mount units for views under `/var/lib/hive`. Hive recreates
  them. Keep traffic blocked even if the system restore brings back
  the reverse proxy.

The [backup job example](../examples/backup-inventory/README.md) does all of
this and stops on any difference. A scheduled owner job should stop at the
first failed step.

1. Run `plan --all --json`. Check that it stops only zones you approved and
   names only external paths you reviewed. New ones need your review first.
2. Run `prepare --all --allow-stop --json` with `--expect-plan-sha256` and
   the `planSHA256` of that plan. Accept only `prepared`.
3. Check the handoff against the plan and your reviewed external paths.
   Another full verification here would only repeat what `prepare` did.
4. Copy that directory and each external path, tagged with the
   generation and its manifest SHA-256.
5. Read the copy back from the protected store, independently of the
   host. Restore it elsewhere and run `hive backup verify` there, or
   [verify a stream](#verify-a-stream). Also check every external input.
6. Only after the readback succeeds, remove the private run directory
   the job created for this capture. Keep it on failure for diagnosis
   or retry. When sharing an output root, leave its `LATEST` target in
   place and remove only older generations confirmed off host.

Never use `LATEST` in a backup job. A later run of any scope moves it.

## Restore

A restore rebuilds all Hive zones from one `--all` generation, on an
isolated machine with empty storage. It never replaces live data.

1. **Prepare the target.** Keep the machine off the network your users
   reach. Install the system, the owner account and a trusted Hive release
   that supports this generation and its configuration. Finish the whole
   recovery with that build. Restore the protected copy, the config folder
   and the pinned generation directory. Check the generation and config
   with `hive backup verify --input GENERATION --config CONFIG`.
2. **Restore external paths.** Your recovery authenticates the point,
   restores each external path at its original place, and writes a
   receipt listing exactly those store IDs. A single external library
   would give a receipt like this one.

   ```json
   {"schema": 2, "generation": "20261215T020000Z-0a1b2c3d",
    "manifestSHA256": "<64 hex>", "external": ["media/shared/library"]}
   ```

   The receipt is one JSON object of at most 1 MiB in a plain file.
   Include each key exactly once. Use `"external": []` when the generation
   has no external paths. The
   [inventory example](../examples/backup-inventory/README.md#write-the-receipt)
   writes it from the record kept with the point. For any disposable
   shared folder or bind mount, provide an empty source at its configured
   path. Leave disposable named volumes to Hive.
3. **Hold Hive.** `sudo hive setup --recovery` installs Hive in recovery
   using the restored owner and config settings. On a fresh install,
   provide `--owner USER --config DIR` as well.
   When restoring settings, preserve root ownership and the usual modes
   of `/etc/hive` (0755) and `/etc/hive/hive.conf` (0644). Keep the
   secrets and registry directories private.
   It refuses existing zone homes, views and zone Quadlets. If a system
   restore brought back Linux accounts for zones, Hive checks them
   against the configuration before importing. While the hold lasts,
   Hive refuses apply and other changes, and the update timer skips its
   runs.

   For an unattended first boot, the rescue system can stage the hold
   offline. In the empty target, create `/var/lib/hive` as root with mode
   0755 and a single new, root-owned file `restore.json` there with mode
   0600. Write `{"phase":"held"}` followed by a newline and sync the
   file and directory before booting. Run `sudo hive setup --recovery`
   on first boot to adopt it. Never overwrite an existing hold. This
   marker blocks Hive operations. It cannot stop units restored by
   another tool.
4. **Dry run.** Run the preview as the owner.

   ```sh
   hive backup restore --input /restore/GENERATION --receipt receipt.json --dry-run
   ```

   The command verifies the generation and the receipt, compares the
   stores with the installed config and checks each destination. It
   checks write access to cold shared folders and estimates space for
   folders, volumes and image loads. Leave extra room for filesystem
   overhead and Podman's temporary files. Nothing changes.
5. **Restore.** Run the same command without `--dry-run`. Hive recreates
   the zones without starting any app, creates each volume new and empty,
   imports and checks every archive, loads every image offline and
   restores the release records. The owner's command imports cold shared
   folders into their original, absent or empty paths. Disposable stores
   start empty.
6. **Check.** Inspect the restored data and host. The result shows
   recovery `ready` (`.result.phase` in JSON).
7. **Release.** Preview it first, as the owner.

   ```sh
   hive recovery release --dry-run
   ```

   The preview checks what release needs and changes nothing. It lists the
   shared folders to mount for each app, as `APP/FOLDER`, also in
   `.result.mounts` in JSON. `hive recovery release` then mounts them,
   applies the config and starts the apps with their usual systemd
   ordering. Hive lifts the hold once the apps run their recorded images
   and pass their health checks. Inspect
   `hive status` and test a representative read. Run `hive check` once
   outbound networking is available for its Internet probes. Only then
   admit user traffic.

The hold survives reboots and service restarts. Use `hive status` to see
the phase, also available as `recoveryPhase` in JSON. A failed release
reports `recoveryPhase` too when the service could read the hold.

| Phase | What to do |
| --- | --- |
| `held` | Fix any reported prerequisites and run the preview again. |
| `importing` | Let the import finish. If interrupted, start again on a fresh target. Hive never imports over a partial restore. |
| `ready` | Every store is imported and checked, and no release has started an app. Review the data before release. |
| `releasing` | A release began and some apps may be running. Keep the host isolated, inspect their status and logs, fix the cause and run `hive recovery release` again. |
| `unknown` | Hive could not read the hold. Check the service log before taking further action. |

Before starting any app, release checks the volume directories, external
paths, shared-folder views and local image references again. It mounts a
missing view only if the source folder is there, the installed mount unit is
the expected one and the app is stopped. A wrong mount or an overridden
unit blocks release even when the view is already mounted. Hive records
`releasing` before the first app can start. If
a check or an app fails, restore the missing prerequisite and retry the same
command. For example, a health check may need outbound
access to another service even while user traffic stays blocked. Keep
the recorded configuration unchanged. A successful release removes
`recoveryPhase` from status and enables normal changes.

| Command | Outcome | Exit |
| --- | --- | --- |
| `restore --dry-run` | `checked`: nothing changed | 0 |
| `restore` | `restored`: every store imported, apps held | 0 |
| `recovery release --dry-run` | `checked` with no changes. `.result.phase` is `ready` or `releasing` on a retry | 0 |
| `recovery release` | `released` once the apps run their recorded images and pass their checks | 0 |
| any | `refused`, `failed` or `interrupted` | 1 |

A database copied cold comes back as the same files, for the same
database version. Upgrade it afterwards with the app's own tools.

## Limits

- One zone at a time is stopped. Cold data shared between zones is
  refused.
- No snapshot is atomic across zones, `files` data, external paths or
  programs outside Hive.
- Archives hold folders, regular files, symbolic links inside the store
  and hard links. Devices, pipes, sockets, extended attributes and ACLs
  are refused. Sparse files take their full logical size.
- Named volumes preserve numeric owners inside the zone's user namespace.
  A cold shared folder must belong to the owner and their primary group
  throughout. It follows the owner if their numeric ID changes on restore.
- A restore is whole-host only, onto an empty target. There is no
  selective restore and no restore over existing data.
- Health checks show that an app answers. Check that its data is right.
- An archive is as sensitive as the app data. Protect it like the data,
  and keep secrets in their own copy.
