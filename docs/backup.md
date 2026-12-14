# Back up app data

Hive can describe what a backup must cover, run the owner's export scripts
and check the result. Your own backup system copies the files, moves them
off the host and keeps the history. Hive has no restore command yet.
Rehearse a restore with the [recovery drill](../test/recovery/README.md)
before you rely on it. [Recovery inputs](../test/recovery/inputs.md) maps
each recorded item to the restore step that uses it.

The feature is opt-in. An app without a `[backup]` section deploys as
before. `hive backup plan` reports its mounts as unclassified.

| Step | Command |
| --- | --- |
| What does a backup need, and what is missing? | `hive backup plan --app notes` |
| Run the exports and publish a checked generation | `hive backup prepare --app notes --output ~/hive-exports` |
| Check a generation again later | `hive backup verify --input DIR` |
| Before a restore, check a config checkout against it | `hive backup verify --input DIR --config CONFIG` |

Use `--zone ZONE` or `--all` in place of `--app`. Without a scope,
`hive backup plan` covers the whole host. Add `--json` to any of the three
for automation.

## Classify each mount

Every persistent mount of an app gets exactly one policy in its
`hive.conf`.

- **`files`** means your backup system copies the original files at the
  path the plan reports. Use it for media, documents and data that stays
  consistent while the app runs.
- **`script`** means the app's export covers this data. Use it for
  databases and any store that needs the app's cooperation.
- **`disposable`** means the data is left out on purpose. Use it for
  caches and data the app rebuilds.

A key names one mount.

| Mount | Key |
| --- | --- |
| Named volume | its exact name, for example `notes-data` |
| Shared folder | `folder:NAME`, with the name under `[folders]` |
| Plain bind mount | `bind:` and the target inside the container, for example `bind:/cache` |

```ini
# zones/shared/notes/hive.conf
[backup]
notes-data = script
folder:inbox = files
bind:/cache = disposable
```

Hive treats its own service socket under `/run/hive` as runtime state. It
needs no policy.

### Onboard an existing app

1. Run `hive backup plan --app notes`. Each unclassified mount appears as a
   problem with its key.
2. Add one `[backup]` line per mount. Choose `disposable` only when losing
   the data is acceptable.
3. For `script` data, add `backup.sh` next to the app's files.
4. Run `hive validate`, then `hive backup plan --app notes` until it
   reports no problems. Commit the policy and scripts with the config.
5. Run `hive backup prepare`, rehearse a restore, then point your backup
   system at the generation and the `files` paths.

The plan exits with status 1 while any problem remains. Problems in one
app do not block a plan scoped to an unrelated app.

### Volumes no app mounts any more

A zone can keep a named volume after the app that used it is gone. The plan
reports such a volume until the zone acknowledges it in `backup.conf`.

```ini
# zones/shared/backup.conf
[retained]
old-notes-data = files
scratch = disposable
```

Retained volumes accept `files` or `disposable`. The plan also flags a
`[backup]` key that matches no mount, so remove a line when its mount goes
away.

## Export scripts

A script is a plain shell script that you write and review like any other
part of the config. Hive reads its bytes when it loads the config. Only
`hive backup prepare`, run by the configured owner, executes it with
`/bin/sh`. The Hive service never runs it, Hive never installs it in a
zone, and it never runs as root.

| File | Runs |
| --- | --- |
| `zones/ZONE/APP/backup.sh` | once for the `script` data of that app |
| `zones/ZONE/backup.sh` | once for the `script` data of every app in the zone |
| `verify.sh` next to either | right after its `backup.sh`, on the fresh export |

Use a zone script when several apps must be exported together, for example
an app and its database. A zone `backup.sh` owns every export in the zone,
so an app `backup.sh` beside it is a conflict. Prepare such a zone with
`--zone ZONE`. A `verify.sh` without a `backup.sh` beside it is also a
problem.

Each script starts in a new, empty, private folder with a minimal
environment.

| Variable | Value |
| --- | --- |
| `HIVE_BACKUP_DIR` | the folder for this export, as an absolute path |
| `HIVE_BACKUP_ZONE` | the zone |
| `HIVE_BACKUP_APP` | the app, or empty for a zone script |
| `PATH`, `HOME`, `USER`, `LOGNAME` | the owner's, so `hive shell` works |
| `LANG`, `LC_ALL`, `TZ` | passed on when set |

Nothing else is inherited. Repository passwords and cloud credentials of
the calling shell never reach a script.

The rules of a run follow.

- A script writes its data to files in `HIVE_BACKUP_DIR`. Hive discards
  what it prints, so a stray dump on standard output never lands in a
  terminal or a log. Write your own diagnostics to a file outside the
  export folder.
- Each `backup.sh` must write at least one nonempty file. The folder holds
  only folders and regular files. Links, sockets and devices fail the run.
- `backup.sh` may take 4 hours and `verify.sh` 1 hour. Exceeding the limit,
  a nonzero exit or Ctrl-C fails the whole run.
- A script waits for everything it starts and never daemonizes. Hive runs
  each script in its own process group. A process still in that group
  when the script exits fails the run and is sent SIGKILL. Hive is no
  process supervisor: a process that left the group, for example with
  `setsid`, is neither detected nor guaranteed to be stopped.

### Use the app's own tools

The image usually holds the right database client. Run it through
`hive shell` and redirect its output into the export folder.

```sh
#!/bin/sh
# zones/shared/notes/backup.sh
set -eu
hive shell --app notes -- sqlite3 -readonly /data/notes.db .dump \
  > "$HIVE_BACKUP_DIR/notes.sql"
```

```sh
#!/bin/sh
# zones/shared/notes/verify.sh
set -eu
grep -q '^COMMIT;$' "$HIVE_BACKUP_DIR/notes.sql"
```

A zone script exports a database and records the app version that wrote it.

```sh
#!/bin/sh
# zones/alpha/backup.sh
# Restore: pg_restore 17 or newer into an empty database, with api stopped.
set -eu
hive shell --app api-db -- pg_dump --format=custom --username=api api \
  > "$HIVE_BACKUP_DIR/api.pgdump"
hive shell --app api -- cat /app/VERSION > "$HIVE_BACKUP_DIR/api-version.txt"
```

The dump format must suit the version you plan to restore into. Write the
restore steps for each export as a comment in its script, as above, so they
travel with the config.

### Call a separate owner script

Longer logic can live in a script the owner keeps outside the config. Keep
`backup.sh` as a short, reviewable call.

```sh
#!/bin/sh
# zones/alpha/backup.sh
set -eu
exec "$HOME/bin/export-alpha" "$HIVE_BACKUP_DIR"
```

The manifest records the hash of `backup.sh` only. Version the called
script separately and write its revision into the export if you need that
provenance.

## Plan

`hive backup plan --json` prints the plan fields at the top level with
`outcome` and the config folder.

- `scope` is the selected app or zone, `{}` for the whole host.
- `configSHA256` is a digest of every config file Hive reads, including
  the backup policies and scripts. Secret files are not part of it. It is
  the authority for which config a generation belongs to.
- `configRevision` is the config's Git commit when Hive can read it. It is
  informational and absent otherwise, and it may miss uncommitted edits.
- `apps[]` records the identity a restore needs. It includes the zone and
  its UID, the declared image, the running image ID, whether the image was
  built locally, the container ID, the container user when Hive knows it
  and secret names without values. Three fields say how to get the image
  back.
  - `releaseDigest` is the verified digest of the app's release record,
    when the app follows releases.
  - `pinnedDigest` is the `@sha256:` digest that the `Image=` line of an
    app without a release policy pins, once Hive has checked its form:
    `registry.example/repo@sha256:...` or
    `registry.example/repo:tag@sha256:...`. The registry needs a dot or a
    port, so short names and `localhost/` builds are not pins. A tag must
    be valid, and only the digest identifies the image.
  - `imageArchiveRequired` is false when the registry identity names the
    running image: a settled release from a registry, or a pin whose
    container runs from the same registry, repository and digest. Podman
    runs `registry.example/repo:tag@sha256:...` as
    `registry.example/repo@sha256:...`, which counts as the same image.
    It is true otherwise, as for a local build, an image known only by a
    tag or an image ID, or a container running another repository or
    digest. Save such an image by its full `imageId` with
    `podman save --format oci-archive` and keep the archive with the
    backup. See [Back up a local build](recovery.md#back-up-a-local-build).
- `mounts[]` holds one row per mount. `path` is the original host source
  and `view` the generated Hive view, when there is one. `policy`,
  `access`, `live` and `sharedWith` complete the row. A row without `app`
  is a retained volume.
- `jobs[]` lists each script run with the apps and keys it covers and the
  SHA-256 of its scripts.
- `problems[]` says in plain sentences what blocks preparation and what
  to change.

A refused plan still fills in the rest, so you can see the identities and
paths while you fix it.

The plan refuses data it cannot attribute with confidence. Typical
problems are a mount without a policy, an anonymous volume, an unfamiliar
mount option, a volume that several apps claim with different policies,
an incomplete storage inventory, a stopped or replaced container and a
pending release. A named volume mounted with `:U` is accepted only when
its declarations match the containers, targets and access that use it
live. Hive does not check who owns its files: `:U` is a declaration that
Podman applies, and the plan's `chown` field records it.

## Prepare

```sh
hive backup prepare --zone alpha --output ~/hive-exports --json
```

Run it as the configured owner. It builds the plan, runs each job in turn
with its `verify.sh`, and checks every file. Just before it publishes, it
builds the plan again and stops if anything changed. A plan without
scripts still publishes a generation that holds only the manifest. It
records the identities and paths for that point. It holds no app data,
so it is not a data backup: your backup system still copies the `files`
data.

In JSON, `result` reports the published `directory`, `manifestSHA256`,
the number of `files` and the total `bytes`.

The output folder must belong to the owner, must not be writable by its
group or others, and must sit outside the config folder and app data.
Each successful run adds a private generation and then moves a `LATEST`
marker to it. A run that fails or is cancelled before publication leaves
earlier generations and `LATEST` untouched, and publishes nothing.

Rarely, the generation is complete but moving `LATEST` to it fails. The
run still fails, and its error and the JSON `directory` name that
generation. `LATEST` may then name an older one. Inspect the generation
with `hive backup verify`, find the cause, and run prepare again. Do not
treat a failed run's generation as a backup.

When the output's file system is full or over quota, the error says so.
Free space there or choose another `--output`, then run prepare again.

```text
GENERATION/manifest.json     schema 1, the plan, config digest, Hive version,
                             time, and the size and SHA-256 of each file
GENERATION/manifest.sha256   checksum of manifest.json
GENERATION/data/ZONE/APP/    output of an app script
GENERATION/data/ZONE/        output of a zone script
```

`LATEST` follows the newest run of any scope, so a later `--app` run can
move it away from an `--all` generation. Pin the `directory` from your own
run and check its `.plan.scope` before you hand it on.

Hive never deletes generations. Remove old ones yourself once your backup
system has them. After a power loss or a killed process, a `.staging-*`
folder can remain in the output root. Hive never selects or removes it.
Delete it by hand when no prepare is running.

## Verify

```sh
hive backup verify --input ~/hive-exports/GENERATION
hive backup verify --input ~/hive-exports
```

Verify accepts one generation or the output root, which follows `LATEST`.
After a restore, pass the generation directory itself. A restore that
brings back only the pinned generation has no `LATEST`, so its output
root fails: it is neither a backup generation nor an output root.
It needs neither the service nor the config. It checks the manifest schema
and checksum, and that every file is present, listed once, of the recorded
size and checksum, and that nothing else is there. It never runs a script.

### Compare a config before a restore

On a new machine, check that a config checkout is the one the generation
was prepared from before you install anything.

```sh
hive backup verify --input /restore/GENERATION --config ~/hive-config --json
```

Hive first verifies the generation, then reads the config folder the way
`hive validate` reads a draft and computes its `configSHA256`. The folder
needs no service, installed settings, root or secrets. Backup scripts are
read as bytes and never run. A link inside the folder is refused, and
nothing outside the folder is read.

The command succeeds only when the digests are equal. The text output
then says that the config folder matches. In JSON, `configCheck` holds
the `folder`, the `recordedSHA256`, the `foundSHA256` and `match: true`.

| Outcome | Exit | Meaning |
| --- | --- | --- |
| `verified` | 0 | The generation passed and the config folder holds the same files |
| `mismatch` | 1 | The folder loads, but a file, policy or script differs. `foundSHA256` shows its digest |
| `failed` | 1 | The generation failed its checks, or the folder is missing, unreadable or invalid. `problems` lists what Hive could not load |

A refusal never reports `match: true`. Without `--config`, the output has
no `configCheck` and nothing is compared. The manifest's
`.plan.configRevision` names the Git commit, when one was recorded, to
check out on a mismatch. The digest leaves out secret files and
`/etc/hive/hive.conf`, so check those separately.

A passing verify covers the exported package only. The `files` data your
backup system copies is outside it. A checksum stored beside the data
detects damage and cannot prove who wrote it, so protect and authenticate
the archives with your backup system.

## What a restore needs

The manifest's embedded `.plan` is the record for its generation. Read
identities and paths from it, never from a separate or earlier plan.

| Needed | Where it comes from |
| --- | --- |
| `script` data | the generation |
| App and zone identities, images, mounts, policies, config digest | `manifest.json` |
| `files` data, including retained volumes and shared folders | your backup system, from each `path` |
| Ownership and modes of `files` data | your backup system, with numeric owners |
| The config folder at the recorded `configSHA256` | your backup system or Git remote |
| `/etc/hive/hive.conf` and host settings | your backup system |
| Secret files and the registry login | a separate protected copy |
| Images with `imageArchiveRequired` | `podman save --format oci-archive` archives of each `imageId`, kept with the backup |
| Registry images | the registry, by `pinnedDigest` or `releaseDigest` |
| Disk layout, users and system packages | a system tool such as ReaR |

A registry digest proves which image is needed. It does not keep that
image available, so mirror or save images you cannot afford to lose. A
local build rarely reproduces the same image ID. To fetch a pin, pull the
repository at its digest, `podman pull registry.example/repo@sha256:...`,
and leave the tag out: the tag may have moved since the backup.

Before a restore, check these points.

- The config matches the recorded `configSHA256`. Run
  `hive backup verify --input GENERATION --config CONFIG`, where
  `GENERATION` is the restored generation directory you pinned, not its
  output root.
- Each image matches its recorded digest and image ID.
- Zone names and ports match, so each zone gets its recorded ID, and each
  app runs as its recorded container user.
- The owner account, host settings and secrets are installed separately.
- Original folders and `files` volumes come back with numeric owners and
  modes. Map owners again if the new machine uses other UIDs.
- Each `script` export goes through the app's own tools into an empty
  volume, with the app stopped and offline. Test a representative read
  before you open traffic.

Hive regenerates zones, views, mount units and routes on `hive apply`.
Never restore a view. A whole-system capture brings back the zones and
their units with the system; see
[Restore a whole-system capture](#restore-a-whole-system-capture).

## Feed an external backup tool

The manifest is a checklist for your own backup configuration. The tool's
documentation owns the details, and a path in the manifest grants nothing
by itself. A job running as root should read only paths that you have
reviewed.

The owner script below prepares and verifies a full-host generation,
checks its scope and compares the `files` sources with a list you reviewed
earlier. It prints the generation path and nothing else.

```sh
#!/bin/sh
# ~/bin/hive-backup-stage, run as the owner
set -eu
root=$HOME/hive-exports
reviewed=/etc/hive-backup/sources.reviewed
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

# Each Hive command writes to a file, so set -e sees its exit status.
hive backup prepare --all --output "$root" --json > "$work/prepare.json"
dir=$(jq -er .result.directory "$work/prepare.json")
sum=$(jq -er .result.manifestSHA256 "$work/prepare.json")
hive backup verify --input "$dir" --json > "$work/verify.json"
test "$(jq -er .result.manifestSHA256 "$work/verify.json")" = "$sum"
jq -e '.plan.scope == {}' "$dir/manifest.json" > /dev/null

# Original sources of files data, NUL-delimited.
jq -j '.plan.mounts[] | select(.policy == "files" and (.path // "") != "")
  | .path | if startswith("/") and (contains("\u0000") | not)
    then . + "\u0000" else error("unexpected path") end' \
  "$dir/manifest.json" > "$work/sources"
sort -zu "$work/sources" > "$work/sources.sorted"
if ! cmp -s "$work/sources.sorted" "$reviewed"; then
  echo "files sources changed. Review $work/sources.sorted" >&2
  trap - EXIT
  exit 1
fi
printf '%s\n' "$dir"
```

The root job runs that script, accepts only a generation directly under
the known output root, and gives Restic the reviewed list.

```sh
#!/bin/sh
# run as root
set -eu
dir=$(runuser -u owner -- /home/owner/bin/hive-backup-stage)
test "$(dirname -- "$dir")" = /home/owner/hive-exports
case $(basename -- "$dir") in ''|*[!0-9a-fTZ-]*) exit 1 ;; esac
restic backup --tag "gen=$(basename -- "$dir")" \
  --files-from-raw /etc/hive-backup/sources.reviewed -- "$dir"
```

When a source changes, read the new list, copy it to the reviewed path as
root, and run the job again. Keep generated views and `script` or
`disposable` paths out of the list.

### Data only or the whole system

The job above is a **data-only** capture: an include list of the
`files` sources and the pinned generation. It brings back data, not a
machine. Restore it onto a machine where Hive creates the zones and
volumes, as described in [Restore onto a fresh machine](#restore-onto-a-fresh-machine).

A **whole-system** capture, for example Restic of `/` or ReaR, also
brings back Podman's state in each zone: images, containers, volume
records and the units that start the apps at boot. It needs two more
rules.

- **Leave out each view, exactly.** Read the `view` of every mount row.
  A view is an id-mapped mount on the same device as `/`, so
  `--one-file-system` does not skip it. Without the exclusion, the
  capture holds the original folder a second time under translated
  owners.
- **Keep each volume root, leave out its contents.** A `script` or
  `disposable` named volume's `path` ends in `_data`. Podman needs that
  folder with its owner, group and mode. Without it, every app that
  mounts the volume fails at boot with
  `reading contents of volume "notes-data": open …/_data: no such file or directory`,
  and `hive status` only shows its exit status. Exclude the children of
  the path, dotfiles included, never the path itself. A live database's
  raw files never belong in the capture: the export carries that data.

The root job below derives both lists from the pinned generation. It
accepts only paths made of plain characters, because Restic's
`--exclude-file` takes patterns and expands `$` variables. It also keeps
the owner, group and mode of each volume root, for a restore that must
create the root again.

```sh
#!/bin/sh
# run as root: GENERATION-DIR, from hive-backup-stage
set -eu
dir=${1:?generation directory}
test "$(dirname -- "$dir")" = /home/owner/hive-exports
case $(basename -- "$dir") in ''|*[!0-9a-fTZ-]*) exit 1 ;; esac
lists=/var/lib/hive-backup
umask 077
mkdir -p "$lists"
plain='^/[A-Za-z0-9._@+/-]+$'

# Each jq writes to a file, so set -e sees a refused path.
jq -r --arg re "$plain" '.plan.mounts[] | .view // empty
  | if test($re) then . else error("review view \(.)") end' \
  "$dir/manifest.json" > "$lists/views.all"
jq -r --arg re "$plain" '.plan.mounts[]
  | select(.policy == "script" or .policy == "disposable") | .path // empty
  | if test($re) then . else error("review path \(.)") end' \
  "$dir/manifest.json" > "$lists/emptied.all"
sort -u -o "$lists/views" "$lists/views.all"
sort -u -o "$lists/emptied" "$lists/emptied.all"

# Views whole, volume roots by their children only.
{ cat "$lists/views"; sed 's|$|/*|' "$lists/emptied"; } \
  > "$lists/system.exclude"
xargs -r -d '\n' stat -c '%u:%g %a %n' < "$lists/emptied" \
  > "$lists/volume-roots"

restic backup --one-file-system --exclude-file "$lists/system.exclude" \
  --tag "gen=$(basename -- "$dir")" /
```

A refused path stops the job before Restic runs. After the first run,
list a volume root in the snapshot with `restic ls`: the root must be
there with its owner and no child, dotfiles included. Check the same for any other tool: not
every pattern syntax lets `*` match a leading dot.

### Restore a whole-system capture

Restore the system and the data captures of the same generation, and
refuse a snapshot from another one. Then, before the restored host first
boots:

1. Check each line of `volume-roots`: the folder must exist with that
   numeric owner, group and mode. Create a missing one with
   `install -d -o UID -g GID -m MODE PATH`. The IDs are the host side of
   the zone's mapping, valid only on a host that keeps the source's
   subordinate ID ranges, as a whole-system restore does.
2. Run `hive backup verify --input GENERATION --config CONFIG` on the
   restored generation directory and config. See
   [Verify](#verify).
3. Decide how each `script` export gets loaded. The restored units start
   every app at the first boot, now on an empty volume, and Hive has no
   switch that keeps an app stopped across a boot. Never let an app start
   on empty storage before its export is loaded: some apps then create a
   new, empty database and accept writes into it. An export that is a
   plain copy of the files the app reads, such as an SQLite online backup,
   can be put into `_data` from the recovery environment, with the
   volume root's owner. An export that needs the app's own tools, such as
   a `pg_dump`, cannot be loaded before that boot. For such data,
   restore the machine as a fresh one instead, as described below.

`disposable` volumes start empty, by design. After the first boot,
`hive check` shows whether every view is mounted, and `hive apply --all`
puts back a missing view unit or mount point.

### Leave views out of ReaR

ReaR's backup program excludes the same paths as above, for example
through `BACKUP_PROG_EXCLUDE` or the exclude list of an external backup.
ReaR also records the mount points it finds, the views included, in
`directories_permissions_owner_group`, and during recovery creates any
of those directories that the restored data lacks, with the recorded
owner and mode. ReaR has no setting
that leaves a path out of that list, and `EXCLUDE_MOUNTPOINTS` does not
change it.

ReaR's `PRE_RECOVERY_SCRIPT` runs a script of yours in the rescue system
before recovery. The script below drops only the lines whose first field
is exactly one of the views. Copy `views` from the job above into the
rescue image as `/etc/rear/hive-views` and build the image again when the
views change.

```bash
# /etc/rear/local.conf, excerpt, read by bash
COPY_AS_IS+=( /etc/rear/hive-views /usr/local/sbin/hive-rear-drop-views )
PRE_RECOVERY_SCRIPT=( /usr/local/sbin/hive-rear-drop-views )
```

```sh
#!/bin/sh
# /usr/local/sbin/hive-rear-drop-views
set -eu
list=/var/lib/rear/recovery/directories_permissions_owner_group
views=/etc/rear/hive-views
# An empty views file would make awk drop every line.
if [ ! -s "$views" ] || [ ! -f "$list" ]; then
  exit 0
fi
awk 'NR == FNR { view[$0] = 1; next } !($1 in view)' "$views" "$list" \
  > "$list.new"
mv -- "$list.new" "$list"
```

The filter is hygiene, not a requirement. An unfiltered entry leaves a
directory with the owner seen through the view, or root. Hive mounts the
view over it on `hive apply`, the checks pass, and the wrong owner stays
hidden under the mount. ReaR splits that list on spaces, so a mount
point with a space in its path is recorded wrongly. The job above refuses
such a view.

ReaR recreates partitions, so a `PARTUUID=` in the restored `/etc/fstab`
can be stale and the first boot can stop in emergency mode. Rehearse the
whole recovery on a blank disk before you rely on it.

### Restore onto a fresh machine

A fresh machine is a different case. Install the system and Hive, run
`hive setup` and restore the config, secrets and image archives. Never
copy a Podman storage tree or volume roots from the old machine. Hive
creates the zones and their named volumes on `hive apply`, with the
owners of the new machine. Restore the `files` data with numeric owners,
mapped again if the UIDs changed. Load each `script` export into its
empty volume with the app's own tools before the app takes traffic. The
[recovery drill](../test/recovery/inputs.md) stages the app idle without
a route for this, and
[Restoring a real app](../test/recovery/README.md#restoring-a-real-app)
lists the steps.

### Keep in mind

- **Views are aliases.** A view under `/var/lib/hive/folders` shows an
  original folder a second time with translated owners. Copy the original
  once and never restore a view.
- **Shared data appears once.** Several mounts can share one `path`.
  `sharedWith` names the other users.
- **Live files can be inconsistent.** A running database's files can copy
  into a broken state. Classify such data as `script` or stop the app
  around the copy.
- **Fail closed.** Stop the backup job when plan, prepare or verify exits
  nonzero, and keep earlier backups. A missing row never justifies
  deleting data.

## Trust and limits

- The config folder is privileged input. Anyone who can edit `backup.sh`
  can run commands as the owner at the next prepare. Grant write access
  only to people you trust to administer the machine.
- An export is as sensitive as the app data. Store it with the same
  protection and keep it away from secrets.
- Scheduling, transfer off the host, encryption and retention belong to
  your backup system.
- Hive does not read app data to plan. It trusts your classification and
  checks only that it matches the declared and live mounts.
