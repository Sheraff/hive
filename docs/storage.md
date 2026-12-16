# Reviewing storage before a change

Run `hive storage` to see which apps declare data. Filter to one app with
`hive storage --app notes` or to a zone with `hive storage --zone shared`.
Other apps that declare the same or a nested path
still appear next to its mount. A named volume belongs to one zone, so two
zones using the same volume name have separate data.

These are declarations and expected locations. Hive reads config and local
accounts. It does not open the data, inspect a running container or test
permissions. A missing row cannot prove that data is unused. Check older
config, current mounts and backups before removing an app or pruning a zone.
To see what a backup copies and stops, see [Back up and restore app data](backup.md).
Pruning a zone deletes its home, including retained volumes.

## Give a new app persistent data

```sh
hive new --app notes --zone shared --image ghcr.io/team/notes:main \
  --port 3100 --volume /data --dry-run
```

This previews `Volume=notes-data:/data`. The argument is a directory inside
the container. Verify that the app writes there and runs as the generated
numeric user. A generated name already declared by another app in the zone
is refused when Hive can recognize that declaration. Podman reuses any
existing volume by that name, even if a previous app has left the config.
Use `--volume /data --volume-name notes-v2` to choose another name and
repeat the claim check. Verify that there is no retained volume if the app
needs a fresh start. Avoid adding [Podman's U option](https://docs.podman.io/en/v5.4.2/markdown/podman-run.1.html)
as a workaround. It recursively changes ownership of the source.
Omit `--dry-run` to
write the app folder. Review `hive storage --app notes` and `hive apply --app notes --dry-run`
before applying. The new volume needs no backup settings:
`hive backup plan --zone shared` shows it copied while the zone is stopped,
as described in [Back up and restore app data](backup.md#add-an-app-with-a-volume). Test an update
against a backup when the app migrates data. An image rollback leaves data
changes in place.

### Mount several volumes

Give each mount its own `--volume`. With several mounts, put each
`--volume-name` after the path it names and before the next `--volume`.
For one mount, Hive also accepts `--volume-name` before `--volume`.
You can also put a name and path in the same argument.
The following preview uses both forms and lets Hive choose the cache name.

```sh
hive new --app reader --zone shared --image ghcr.io/team/reader:main \
  --port 8080 --health /ready \
  --volume /config --volume-name reader-settings \
  --volume /books --volume-name reader-library \
  --volume reader-search:/index --volume /var/cache \
  --env PORT=8080 --env TZ=Europe/Paris --dry-run
```

Hive proposes `reader-settings:/config`, `reader-library:/books`,
`reader-search:/index` and `reader-cache:/var/cache`. It rejects duplicate
names, overlapping paths and two names for the same mount. For a shared
host directory, use [`hive share`](#share-an-existing-owner-folder).

Hive joins the app name and the last directory in the path with a dash,
even for a single mount. Earlier versions defaulted to `APP-data`.
To keep that name for the reader's `/config`, use
`--volume /config --volume-name reader-data`. Existing files are unchanged.
Names must start with a lowercase letter or digit and contain 1 to 63
lowercase letters, digits, hyphens or underscores. If the generated name
would be invalid, choose one explicitly, as in `--volume reader-cache:/.cache`.

Repeat `--env KEY=VALUE` for ordinary settings only. Values appear in
command history, previews and the generated file. Each key must be unique.
Start it with an ASCII letter or underscore, then use letters, digits or
underscores. Values may contain ASCII letters, digits and `_./,:@+=?&-`.
Use shell quotes for special characters, as in `--env 'QUERY=a=1&b=2'`.
`--env KEY=` sets an empty value. Use `hive help files` for secrets.

### Require an unused name on first deploy

For a fresh volume in an existing zone, run these as the owner after
putting the reviewed config on the target.

```sh
hive storage --app notes --live
hive apply --app notes --require-new-volume notes-data --dry-run
# After reviewing the complete plan
hive apply --app notes --require-new-volume notes-data
hive storage --app notes --live
```

The service checks the selected app's named volume declaration, other
recognizable claims in that zone and Podman's current volume names.
It refuses if the name exists or the zone cannot answer. It checks again
under Hive's change lock before writing. Repeat `--require-new-volume`
for **each** name that must be fresh. For example, include both
`--require-new-volume reader-settings --require-new-volume reader-library`
on preview and apply. A single failure blocks the whole plan before Hive
changes anything. Other volumes may be reused. Hive does not reserve names.
The zone can still create a volume independently.
Use a trusted zone and keep edits and other writers paused during rollout.
The container image can populate a new volume on first use.

After a successful first start, use normal scoped changes. If a rollout
stops partway through and a retry finds the volume, inspect the live
report and confirm the data belongs to this deployment before reusing it.
Never delete a volume to make the check pass.

## Share an existing owner folder

`hive share` defaults to read-only. For a two-way mirror, see
[writable folders](#share-a-writable-folder). Run `hive help folders` for
the source and ownership rules. Review **all** the contents of the
directory and every app in the zone. They share the same trust boundary.

```sh
hive share --app reader /home/ada/Library --at /library --config ./draft --dry-run
hive share --app reader /home/ada/Library --at /library --config ./draft
hive validate --config ./draft
hive storage --app reader --config ./draft
```

The second command writes two ordinary configuration files. It never opens
the proposed source, changes its permissions or mounts anything. Review
both files, including a new `hive.conf` if one was created. With `--json`,
`edits` lists only the additions, with `file`, `section` and `line` fields.
The report names the declared zone and its apps in `zone` and `zoneApps`.
The `access` field is `ro` by default and `rw` with `--writable`.
A preview that finds a read-only input exits 1 with `code: write_blocked`.
It still shows the proposed edits and explains the problem in `inputProblem`.
Resolve it and preview again before writing.

Omit `--config ./draft` to edit the configured checkout.
For example, `hive share --app reader /home/ada/Library --at /library --dry-run`
shows the edits and names the apps declared in the zone. It warns if
existing draft files would block the edit. Staging and directory permissions
are tested only on write. Omit `--dry-run` to write. Neither form opens the
source or mounts anything. The target preview and apply are separate.

Use an owner-edited checkout with no concurrent writers. Files must be
writable, owned by the caller and their primary group, without hard links,
special mode bits or extended access lists. The command stages
both files, then publishes the Quadlet first. An interruption between writes
leaves an undeclared mount that validation refuses. Restore the draft from
Git or complete the matching entry in `[folders]` before proceeding.

The helper handles simple paths below `/home/<owner>`, a top-level
container path such as `/library`, and an explicit numeric user and group.
It refuses recognized source overlaps, conflicting mount targets and
ambiguous layouts such as continued lines, `Secret=` or `PodmanArgs=`.
For a new app, draft the share first and add any secrets at separate
paths before validation. For an existing app with these settings, follow
`hive help folders` to make the edits by hand. Filesystem aliases, image
defaults and undisclosed mounts need manual review. A new
system mount falls outside `--app reader`. For this read-only addition
use the explicit share scope shown below after reviewing both files.

### What changes in the draft

In this example the configured owner owns `/home/ada/Library`. Verify the
folder meets the [shared folder rules](reference.md#shared-folders-a-prototype).
The command adds this line in `zones/media/reader/hive.conf`.

```ini
[folders]
library = /home/ada/Library
```

It adds the assertion and mount to `reader.container`, keeping the app's
existing numeric user and group. The assertion prevents startup when the
shared view is missing.

```ini
[Unit]
AssertPathIsMountPoint=/var/lib/hive/folders/reader/library

[Container]
User=1000:1000
Volume=/var/lib/hive/folders/reader/library:/library:ro
```

```sh
hive storage --app reader
hive validate
hive apply --share reader/library --dry-run
# Only after review
hive apply --share reader/library
```

This scope names the app and the folder key. It allows creating the new
read-only view, the missing parent directories, its consumer unit and
associated reloads. It rejects writable or unused views, replacement of a
mount unit, removals, permission repairs, site edits and other apps.
Keep the checkout fixed through apply. The guard checks planned actions
and the view's read-only policy. It cannot pin a path or the contents of
the source directory. Use a separate full review for removals and repairs.

Review all pending changes. Expect `ro` on both the container mount and
its view. One writable use of that same view makes the view writable, even
if another mount is read-only. An unused folder declaration still creates a
read-only view. Removing the declaration and its matching lines removes
the view on apply and keeps the original directory. For an app that writes,
first test its startup behavior against a copy with realistic database
state. Some programs clean up files they fail to find in their database.

### Share a writable folder

For a mirror in the `media` zone, preview access to an existing owner
directory. The app can change and delete real files there after deployment.
Proceed only if every app in the zone can be trusted with that access.

```sh
hive share --app mirror "/home/ada/Field Notes" --at /vault --writable --dry-run
# After reviewing the edits and the list of apps in the zone
hive share --app mirror "/home/ada/Field Notes" --at /vault --writable
hive validate
hive storage --app mirror
hive apply --zone media --dry-run
```

The helper adds the mount assertion and writes
`Volume=/var/lib/hive/folders/mirror/vault:/vault:rw`. Use the zone target
because `--share` allows only read-only additions. The zone target covers
other changes in `media` too. Review the entire plan and keep the checkout
fixed. If the preview succeeds and every action is intended, run
`hive apply --zone media`.

Check `hive storage --app mirror --live` for the writable view and run
`hive check`. With a disposable file, verify that changes travel both ways
and that the owner can edit files created by the app. A successful mount
alone cannot establish that the mirror is syncing.

### Change the source or revoke access

Before editing, run `hive storage --app reader` and note the source, view and
other declared users. Changing this share leaves their access in place.
Check the full `hive storage` inventory after editing. The filtered report
loses the old path once the declaration changes. Check for aliases and
other users separately.

- **Switch folders.** Edit the path of `library` under `[folders]` in
  `hive.conf`. Keep the same view, startup assertion and `:ro` mounts.
  Expect Hive to stop the app, remount the view and start the app. Check
  that the app can safely reconcile its existing database with the new files.
- **Revoke the share.** Remove `library = …`, every `Volume=` using
  `/var/lib/hive/folders/reader/library` and its `AssertPathIsMountPoint=`
  together. A declaration alone still gives the zone a read-only view.
  Removing the whole zone retains its views until prune. Revoke access
  while the zone is still configured. Pruning deletes the zone's data.

On the target, run `hive validate`. For a changed source, preview with
`hive apply --zone media --dry-run`. Revocation removes a view that no
longer has a declaration and needs a full `hive apply --all --dry-run`.
Set aside unrelated edits. After review, apply with the same target.
Use `hive check` to verify configured views and `hive status --app reader` to check
the app. After revocation, run `hive storage --app reader --live`. In a complete
report, `reader/library` should be gone. A row with `host ro` or `host rw`
and `declared none` means the mount remains. If the app or zone has left
the config, run `hive storage --live` without an app. Other views, aliases,
open files and any copies the app made can still provide access.

### First start with a folder, a fresh volume and a new site

Use two reviewed config revisions in an existing zone. Start with the
container and its folder declaration. Keep the proposed `proxy.caddy` out
of that first revision. Retain the loopback binding and the mount assertion.
Only use this sequence if direct host and zone access before publication
is acceptable and the app can start without its public URL.

```sh
hive validate
hive storage --app reader --live
hive apply --share reader/library --require-new-volume reader-data --dry-run
# After reviewing the source, the read-only view and the full plan
hive apply --share reader/library --require-new-volume reader-data
hive status --app reader
hive storage --app reader --live
```

Verify the app can read its source and write to the new state volume.
If interrupted, preserve the volume and check what started before retrying.
Then add the site file alone. Confirm any private ingress prerequisites.

```sh
hive validate
hive apply --app reader --dry-run
# After reviewing the route and the shared reload
hive apply --app reader
hive diagnose --app reader
```

The share guard still refuses all proxy changes. The second step uses the
existing volume. Test the route from an intended client and check denial
from outside the permitted network for a private site.

## Reading the inventory

`hive storage --app reader --json` returns `source: declared`, a `mounts` array
and caveats in `notes`. The optional `alsoUsedBy` lists other apps as
`zone/app`, comparing expected paths lexically. This includes parent and
child paths, ordinary binds and the sources behind shared views. Hive does
not resolve symbolic links, detect filesystem aliases or track past users.
Access is `ro`, `rw`, `unused` for a declared view without a container mount,
or `unknown` when Hive cannot tell. Read-only access to a socket still
permits communication.

The inventory recognizes plain `Volume=` syntax and simple bind and volume
forms of `Mount=`. Complex lines can appear as unresolved. Raw options are
omitted. A command in `PodmanArgs=`, an image default, an installed-only
app or an external user may introduce other dependencies.

## Check mounted shared views

`hive storage --app reader --live` lists host views by `app/folder`, even after
the declaration is gone. It reports mount flags, not a test of what the
container can read. A source change can leave both flags identical. Use
`hive check` to verify configured sources. For the original paths and other
declared consumers use `hive storage` before editing.

| Observed | Declared | Meaning |
| --- | --- | --- |
| `rw` | `ro` | The view is still mounted writable. |
| `ro` | `none` | The declaration is gone and the view is still mounted. |
| `absent` | `ro` | The declaration remains and its view is missing. |
| `unknown` | `ro` | The service could not verify mounts. |

In JSON, `source: "podman"` identifies the volume observations.
`viewSource: "mountinfo"` identifies the service's host mount table.
`views[]` holds `view`, `access`, `declaredAccess` and optional `unused: true`
when no declared container mount consumes a view. An unused declaration
can still give the zone access. If the config is unreadable, the full
report shows observed mounts with `declaredAccess: "unknown"`.

The service reads at most 4 MiB plus one overflow byte and accepts at most
1,024 canonical view mounts. It returns no host source paths. An unreadable
or oversized table, stacked views or a service without this inventory yields
`viewProblem`, `complete: false` and exit 1. For automation, require a
complete report, `viewSource: "mountinfo"` and a `views` array before
checking for absence. A successful exit alone allows mounted views.

## Compare Podman with the declarations

Run `hive storage --live` as the owner. Add `--json` for the inventory.
Use `hive storage --app notes --live` for named volumes declared by the app or
referenced by the same-named container in its zone. This includes old
mounts still in use during a config change. For custom container names,
use the full report to look for other references. The filtered result
reports completeness for that zone and the view scan.

Use `hive storage --zone shared --live` to include unclaimed volumes in
that zone and mounted views for its declared apps. A view is identified by
app and folder. If an app has been removed, the view alone cannot tell you
the zone. Use `hive storage --live` with no selector to find all such views.
The service checks every installed zone, including accounts left after
removing an app. The CLI filters that inventory for `--app` or `--zone`.
Use plain `hive storage` for binds,
shared sources, expected host paths or a different config.

Each volume is identified by its zone and name. The CLI compares recognized
claims against container destinations and read-only flags from Podman.
A reference from an exited container still matters. Check its state before
interpreting the access flag. A running reference is Podman's description
of the mount, without an independent test of the kernel mount or app access.

| Comparison | Meaning |
| --- | --- |
| `matching` | References match recognized declarations, including access. |
| `different` | References differ in container, destination, number or access. |
| `missing` | A declaration names a volume absent from Podman's list. |
| `unattached` | A declared volume exists without a container reference. |
| `unclaimed` | At least one container references a volume without a recognized declaration. |
| `retained` | No container reference or recognized declaration was found. |
| `unknown` | Comparison unavailable, for example unsupported access options. |

**Never use any of these results as authorization to delete data.** Opaque
declarations, backup needs and other consumers can all be invisible. Anonymous
volumes are excluded. The scan omits options, labels, secrets and host paths.
The inventory never visits a volume's files, tests a write, starts a stopped
zone, prunes data or asks Podman to compute disk usage.

Only root and the owner may ask for the live inventory. The service runs a
fixed metadata query as the zone user. The CLI compares with the local
declarations. The snapshot spans several calls. It rejects a changed list
of container IDs during a scan, but state or declarations can still change
during the comparison.

One scan runs at a time, sequentially, with 5 seconds per zone and a 30-second
total budget for Podman calls. Limits are 128 containers, 1,024 volume and
reference records and 1 MiB of output per zone, with 4 MiB across zones.
An unreadable, stopped or over-budget zone has a `problem` instead of results.
An unreadable config leaves live references visible with unknown comparisons.
Exit 1 and `complete: false` indicate an incomplete scan. A complete inventory
can include discrepancies and exits 0.

### Why there are no sizes

In a disposable guest with Podman 5.4.2, a synthetic 12,345-byte file appeared
in the aggregate volume total from `podman system df --format json`. Neither
`podman volume ls` nor `volume inspect` exposed a size field. Verbose disk
usage rounded the individual size to 12.35 kB, included unrelated command
lines and rejected JSON formatting. Computing it adds a storage-wide scan.
The metadata inventory avoids that cost. The same guest showed zero
`MountCount` on an actively used local volume, so Hive uses container inspection.

Run `go test -tags vm -count=1 -run '^TestLiveStorage$' ./test/vm` to exercise
the comparison, synthetic volumes, caller restrictions and stopped-zone case.
