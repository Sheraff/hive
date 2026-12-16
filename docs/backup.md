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
| Check a generation offline | `hive backup verify --input GENERATION` |
| Make a fresh machine ready for a restore | `sudo hive setup --recovery` |
| Check, then restore a generation | `hive backup restore --input GENERATION --receipt FILE [--dry-run]` |
| Let the restored apps start | `hive recovery release` |

All these commands except `setup` accept `--json`. `plan` and `prepare` take
`--app APP`, `--zone ZONE` or `--all`, but a restore needs an `--all`
generation.

Hive reads only schema 2. Remove old `backup.sh` and `verify.sh` files
and replace `script` policies before taking a new generation. Keep the
old backups and the software that reads them until you have tested a
restore with the new format.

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

1. The command plans again and checks the output and free space.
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

In JSON, `result` describes the generation. The `handoff` object gives
your backup system the exact `directory`, its `generation`, the
`manifestSHA256` and the `configSHA256`. Each entry in `handoff.external`
names the `id` and original `path` of a host input to capture in the same run.

| Outcome | Exit | Meaning |
| --- | --- | --- |
| `prepared` | 0 | A complete generation is published |
| `refused` | 1 | Problems, missing `--allow-stop` or a bad output. Nothing stopped |
| `failed` or `interrupted` | 1 | Nothing was published, except as below. Earlier generations are kept |

If the directory sync or `LATEST` update fails after the final rename,
the error and JSON `directory` identify the generation left on disk.
Treat that run as failed and prepare again. A
`.staging-*` folder left after a power loss is never used. Review and
remove it when no prepare runs. Hive never deletes a generation.

## Verify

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

The [inventory example](../examples/backup-inventory/README.md) checks
the handoff against the list you reviewed and stops on any difference. A
scheduled owner job should stop at the first failed step.

1. Run `prepare --all --allow-stop --json`. Accept only `prepared`.
2. Check the handoff against your reviewed list of external IDs and
   paths. A new or changed external path needs your review first.
3. Run `hive backup verify --input` on the exact directory.
4. Copy that directory and each external path, tagged with the
   generation and its manifest SHA-256.
5. Read the copy back from the protected store, independently of the
   host, and check it, for example by restoring it elsewhere and running
   `hive backup verify` there.
6. Only after the readback succeeds, remove the private run directory
   the job created for this capture. Keep it on failure for diagnosis
   or retry. When sharing an output root, leave its `LATEST` target in
   place and remove only older generations confirmed off host.

Never use `LATEST` in a backup job. A later run of any scope moves it.

## Restore

A restore rebuilds all Hive zones from one `--all` generation, on an
isolated machine with empty storage. It never replaces live data.

1. **Prepare the target.** Keep the machine off the network your users
   reach. Install the system, the owner account and the Hive version that
   prepared the generation. Restore the protected copy, the config folder
   and the pinned generation directory. Check them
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
7. **Release.** `hive recovery release` applies the config and starts the
   apps with their usual systemd ordering. Hive lifts the hold once the
   apps run their recorded images and pass their health checks. Inspect
   `hive status` and test a representative read. Run `hive check` once
   outbound networking is available for its Internet probes. Only then
   admit user traffic.

The hold survives reboots and service restarts. Use `hive status` to see
the phase, also available as `recoveryPhase` in JSON.

| Phase | What to do |
| --- | --- |
| `held` | Fix any reported prerequisites and run the preview again. |
| `importing` | Let the import finish. If interrupted, start again on a fresh target. Hive never imports over a partial restore. |
| `ready` | Review the data before release. If a release failed, some apps may have started. Keep the host isolated and inspect their status and logs. |
| `unknown` | Hive could not read the hold. Check the service log before taking further action. |

Before starting any app, release checks the volume directories, external
paths, shared-folder views and local image references again. If a check
or an app fails, restore the missing prerequisite and retry
`hive recovery release`. For example, a health check may need outbound
access to another service even while user traffic stays blocked. Keep
the recorded configuration unchanged. A successful release removes
`recoveryPhase` from status and enables normal changes.

| Command | Outcome | Exit |
| --- | --- | --- |
| `restore --dry-run` | `checked`: nothing changed | 0 |
| `restore` | `restored`: every store imported, apps held | 0 |
| `recovery release` | `released`: apps start | 0 |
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
