# Upgrading Hive and recovering an app

An upgrade replaces Hive itself. Recovering an app also needs its image,
configuration, data and secrets. Keep those two operations separate. For
data, use [`hive backup` and `hive backup restore`](../../docs/backup.md).
The drills below rehearse a full data restore, upgrades and manual
recovery of one app.

## Rehearse on disposable machines

From the repository root, with Go, a full Git clone and the
[VM harness](../vm/vm.sh) prerequisites (Linux x86-64, KVM, QEMU, SSH and
internet access for image pulls), choose a drill and run it as a regular user.

```sh
test/recovery/inputs.sh                  # full backup, held restore and release
test/recovery/run.sh                     # SQLite and HTTPS
test/recovery/run.sh postgres            # PostgreSQL over a shared socket
HIVE_RECOVERY_SCALE=1 test/recovery/run.sh  # also measure 6 and 24 apps
```

The [backup and restore drill](inputs.md) captures two generations on
one guest. It interrupts an import on a fresh machine, then restores the
older generation offline on another fresh machine. It uses the working
tree throughout. The final guest also retries a partial release after
one app could not bind its port.

The [streamed capture drill](stream-capture/README.md) freezes and
throttles a receiver during a cold copy, checks that the apps come back,
then sends a generation through Restic and restores it on a fresh guest.

[Stream verification](stream-verify/README.md) checks one generation from
a tar pipe. Its optional test uses the real Hive CLI and a private local
Restic repository. The ordinary suite checks a small synthetic
[schema 2 example](../../internal/backup/testdata/schema2) in the format
of a previous release using text files only.

The upgrade drills compare the first public Hive commit with the working tree,
including local edits. They strip debug symbols from the baseline so setup
replaces the executable even when both builds use the same source. Such a
run tests replacement and recovery. To check a specific upgrade or use a
shallow clone, set `HIVE_TEST_PREVIOUS` to the absolute path of a trusted,
distinct Linux x86-64 Hive binary that supports the current CLI and release
format. Check the SHA-256 digests printed by the drill.

`run.sh` uses two fresh Debian 13 disks in succession and discards the temporary
files and guests on exit. The reusable VM base and harness key stay in the
cache. Use trusted code and images. QEMU's gateway can reach the developer
machine's loopback. Never supply production archives or credentials to this
fixture. Its test keys, files and records are generated in the first guest.

### SQLite and HTTPS

1. The first guest hosts a small HTTPS app behind Caddy. Its response depends
   on a SQLite row in a named volume, a file in a read-only shared folder and
   an app secret. A conflicting setup must fail before changing Hive.
2. Install the candidate, then the previous version, then the candidate again.
   Check the installed file and running service against the supplied binary.
   Require unchanged settings, app systemd invocation, container ID and image
   ID, a healthy app, a clean dry run and passing `hive check`. A separate
   client repeatedly checks the HTTPS response during all three transitions.
   Sampling can miss short interruptions.
3. Back up the open WAL database with SQLite's backup API. Send the snapshot,
   config and original shared folder to the host in a checksummed archive.
   Transfer the synthetic key separately. Change the source row **after** the
   snapshot, verify that change over HTTPS, then discard the source machine.
4. Restore to a new machine with a different owner UID. Start only an idle
   container with the original volume, UID and share, `Network=none`, no
   published port and no proxy route. Stream the database through
   `hive shell`, require an unused filename, verify its digest and
   `PRAGMA integrity_check`, then rename it into place. Check ownership and
   the read-only mount. Install the key and restore the app and route.
   Require the earlier response both now and after a confirmed reboot.

The fixture uses one pinned public Python image, a local certificate authority,
a tiny database and no concurrent writers during the snapshot. Its app code
travels in the share for convenience. It exercises neither a private registry
nor external DNS, real certificates, tailnet routing or production credentials.
A checksum detects corruption. For real recovery, authenticate the backup
before extracting it and keep the decryption key separately.

### PostgreSQL over a shared socket

Run `test/recovery/run.sh postgres` to test a two-container workload with
a separate database volume, a shared socket volume and a read-only folder.
Both containers have `Network=none`. The client uses PostgreSQL's Unix
socket. Only the server sees the database directory. Each machine gets a
different, randomly generated bootstrap password. The test relies on local
socket access inside this synthetic zone.

The first guest populates two tables with 100 authors and 80,000 books,
including Unicode titles and binary covers. It upgrades Hive, rolls back
the binary and upgrades again while checking the same container IDs and
service invocations. It streams a custom-format `pg_dump` through
`hive shell`, then changes the source data. The harness verifies the files
in transit and discards the original machine.

The replacement starts with empty volumes and a different owner UID. A
truncated archive must fail during `pg_restore --single-transaction` and
leave neither table behind. The same database then receives the complete
archive. The test compares ordered row hashes, the foreign key, sequence
position and read-only view. After reboot, it waits for both pinned image
digests and checks the next insert receives ID 80,001.

The drill uses a single PostgreSQL 17 image and a quiet database. A real
restore also needs a plan for roles, grants, extensions, app compatibility,
external files and writes during the recovery window. Never feed an
untrusted database archive to this fixture.

### Measuring the CLI

Each sample starts the CLI as the owner inside the guest, after SSH and
`runuser`. Times include process startup and service calls. The script prints
three samples and their median per command. Service memory is systemd's
`MemoryCurrent`. Container memory is the sum of available `hive status`
samples. Neither figure measures the entire host. Scaling adds idle workers
across three zones to the recovered app, so the numbers describe management
overhead under light load. Registry and DNS latency can affect `hive check`.

An earlier integrated run on 2 vCPUs and 2 GiB produced the following
medians in milliseconds and single memory samples in MiB. Other disposable
guests ran at the same time. This is a feasibility check, not a latency
guarantee. The dry run includes native preflight on the configured folder.

| Apps / zones | list | status --json | apply --dry-run | check | Hive service | Containers |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 / 1 | 65 | 552 | 221 | 1244 | 10.4 | 10.9 |
| 6 / 3 | 70 | 672 | 399 | 1700 | 14.7 | 11.2 |
| 24 / 3 | 64 | 699 | 389 | 1749 | 17.4 | 12.0 |

On that run, all 83 HTTPS samples matched across the three binary changes.
Restoration inside the second guest took 26.9 seconds, excluding VM creation,
archive transfer and reboot. The recovered app served the expected snapshot
after reboot. All 62 checks held after adding the last synthetic workers.

## Upgrade and rollback checklist

- Keep the exact working binary, config revision, machine settings and app
  image digests. Record `hive status --json`, `hive apply --all --dry-run` and
  `hive check`. Check the app through its normal client route as well.
  Resolve unexpected drift before making another change.
- Coordinate builds and deploy signals. Let ongoing updates finish. Account
  for the half-hourly update timer that setup enables. Keep image versions
  fixed throughout the rehearsal and avoid mixing an upgrade with app changes.
  Plan [enrollment](../../docs/recovery.md#enable-it) before replacing a
  Hive version that ran Podman auto-update. Legacy `AutoUpdate=registry`
  apps stop receiving Hive checks until enrolled.
- As root, run `./candidate setup` with no new settings. Recheck the
  baseline. With a matching recent client and service, check
  `hive version --service --json` as owner and compare both hashes to
  `sha256sum ./candidate`. A Hive service restart is expected. Stop if the dry run proposes
  unexplained changes, especially a restart of a whole zone.
- For a binary-only rollback with compatible files, run `./previous setup`
  as root and repeat the checks. If newer features such as `zone.network`
  were applied, plan and test the reverse config change with the newer
  version first. Downgrading Hive cannot undo image or schema migrations.
  Keep a separate application rollback plan and a verified recovery point.

### Managed apps and older Hive versions

The ordinary rollback drill above keeps a compatible app configuration
throughout. Managed apps have a second dependency. Their installed units
invoke the Hive executable at every start. Reverting the program can leave a
healthy app unable to restart, even on hold and with its verified image
still available locally.

1. With the compatible service still installed, review `hive list --json`
   for each `autoUpdate` equal to `automatic` or `manual`. Review the complete
   `hive apply --all --dry-run` and resolve any interrupted changes or unexplained
   drift. Check removed apps and leftover zones as well.
2. Keep the compatible binary offline, verify application backups, pause
   publishers and hold each automatic app. While the current version works,
   [pin each verified digest and retire its policy](../../docs/recovery.md#leave-release-management).
   For each pin, run `hive wait --app APP --digest "$expected"`, check
   the data through the normal client and verify a clean plan. An ID in the local store alone
   cannot guarantee an exact repository digest reference is available.
   If a missing pin cannot be fetched, keep the compatible version and
   restore registry access before retrying.
3. Before replacing Hive, use the previous binary to parse the complete
   deployed config as the owner. For versions with offline support run
   `./previous list --offline --config "$config"`. Keep the matching client
   and service together. Stop on any parse error. A successful parse alone
   cannot verify installed units or runtime compatibility. Keep all other
   features compatible and rehearse a restart on a disposable machine.
4. Only then follow the binary rollback checklist. Preserve the pins while
   on the older service. Avoid zone pruning or account reuse with an older
   version unaware of the recovery records.

If an incompatible binary is already installed, preserve the current files,
data and image store. Restore the known compatible program with
`sudo ./compatible setup` before restarting any working app. Verify
`./compatible version --service`. If an app failed to start, check
`hive release status --app notes` and `hive apply --app notes --dry-run`. Resolve any [interrupted deployment](../../docs/recovery.md#if-a-promotion-is-interrupted) first. If only its
start is missing and the correct unit is installed, use `hive restart --app notes`
and `hive wait --app notes --digest "$expected"`. Check the hold, data and client
route. Keep it held until the publisher and data are safe. Missing release
records or image layers require their matching backups.

Run `test/recovery/guarded.sh` separately with two compatible builds. The
disposable guest checks that the client detects a different service build,
then verifies a held rollback across offline reboots. It must refuse a
missing digest while the registry is unreachable, keep serving the data,
and install the exact pin once the registry returns. After retirement, it
checks the pinned image and named-volume data on another offline reboot.

## What to keep off the machine

| Item | Recovery requirement |
| --- | --- |
| Host and configuration | Version the complete config folder including Quadlets and Caddy files. Preserve `/etc/hive/hive.conf` separately. Record the owner, config path, DNS, memory and optional private suffix, zone identities, ports, service versions and dependencies. |
| Images and access | A generation holds every running image and each previous image of a release record. Keep the corresponding source revisions. Keep or reissue the root-only `/etc/hive/registry/<zone>.json` credentials for later updates. |
| Keys and secrets | Keep `/etc/hive/secrets/<app>/<file>` in an encrypted backup or secret manager, outside Git and logs. Preserve original data-encryption keys. A fresh login cannot decrypt old data. |
| App state | `hive backup prepare --all --allow-stop` copies named volumes and cold shared folders into a generation. Copy that generation off the host. Never copy Podman's storage tree between machines. |
| Shared folders | Your backup system captures each `files` folder or bind mount at the original path that the generation's handoff names. Hive recreates the translated views under `/var/lib/hive/folders`: never back them up. |
| Routing and host services | Preserve DNS records, Caddy build and plugins, certificate issuance and renewal access, tailnet policy, firewall rules and non-Hive service dependencies. Keep a way to administer the replacement before changing routes. |

Record the generation, its manifest SHA-256 and the last successful
restore test with each backup. Use encrypted off-host storage, retention appropriate for the
data and a separate way to recover the backup credentials.

## Restoring a real app

To rebuild a whole host from a generation, follow
[Restore](../../docs/backup.md#restore). If you need a single app and
have a separate export in its native format, the upgrade drills illustrate
how to load it by hand.

1. **Coordinate writes.** Pause workers and external writers where needed.
   For SQLite use an online backup or a verified, checkpointed offline snapshot.
   A live copy of the main file can omit committed WAL transactions. For
   other engines use their supported consistent export or physical backup
   process, including required roles, extensions and logs. Coordinate the
   database with uploads, queues and shared libraries at one recovery point.
2. **Build an isolated replacement.** Leave the source and backups intact.
   Recreate the host prerequisites and owner. Install the matching Hive
   version and settings, reviewing host-specific DNS and private suffix.
   Restore the original shared folders and registry access. Keep automatic
   image changes, outgoing jobs, webhooks and client traffic off the
   replacement until verification. Use test hostnames and isolated routing.
3. **Restore before starting the workload.** Review the whole machine's dry
   run. Use a staged config on the replacement only. Adapt the idle unit in
   [guest.py](guest.py) to the image's entrypoint and storage layout.
   Preserve volume names and the app user. Check the destination is empty
   and use the database's restore tools. The fixture buffers its small
   database in memory and assumes one owner throughout its share. For large
   or mixed-owner data use streaming tools and preserve individual ownership.
4. **Verify before switching traffic.** Check data integrity, record counts,
   permissions and representative reads. Keep media read-only while checking
   database references. Restore secrets and the reviewed config. Check the
   plan before applying, check private and public routes from relevant clients,
   test reboot and confirm the right images, mounts and app health. Keep a
   rollback window. Fence the old writers before enabling new ones. Once the
   replacement accepts writes, reconcile them before any switch back.

Do not rehearse by overwriting a live volume, mounting a live library writable
in a test app or running `hive prune`. During a full restore rehearsal,
check representative data from the actual backup, such as a saved
bookmark and its media file. A health check alone cannot show whether
they came back together.
