# Cold backup and recovery drill

[inputs.sh](inputs.sh) rehearses [backup and recovery](../../docs/backup.md)
on disposable machines with real third-party images. Machine A captures
two generations under load. Two blank, offline replacements use the
older generation. One loses its import process, the other recovers the
data, starts the apps and takes another backup. Hive copies the stopped
stores itself. The apps need no backup or restore scripts.

```sh
test/recovery/inputs.sh                                  # about 20 minutes
HIVE_RECOVERY_KEEP=/empty/dir test/recovery/inputs.sh    # keep the expectations and SHA256SUMS
```

Scratch files go under `${XDG_CACHE_HOME:-~/.cache}/hive-inputs.*`.
Set `HIVE_RECOVERY_SCRATCH` to move them. A point is several hundred MB.
`inputs.py fixture DIR` writes only the config folder, for checks outside a
guest. Use trusted images only. See the [VM harness](../vm/vm.sh).

## Fixture

| Zone | App | Image | Storage |
| --- | --- | --- | --- |
| `alerts` | `notify` | ntfy 2.38.4, managed tag, manual updates | `notify-data:/data:U`, cold by default |
| `books` | `books-db` | PostgreSQL 17, registry digest pin | `books-data:…:U` cold by default, `books-socket` disposable |
| `books` | `peer` | local build on python:3.13-alpine, managed, with a previous release | `peer-data` cold by default, owner folder `vault` cold (rw), owner folder `media` files (ro) |

The units are hand-written Quadlets with no `[backup]` line for an ordinary
volume. `peer` runs as root in its container, and its volume holds files
of container users 0, 1000, 50000 and 65534, setgid and private folders,
hidden and Unicode names, a symbolic link, a dangling link and a hard link.
The owner's `vault` has the same variety under one owner. ntfy receives
messages and attachments (256 KiB and 4 MiB uploads). PostgreSQL holds
40,000 books with binary covers. The peer syncs a numbered journal to disk.

## Machine A

The drill loads all images and both peer builds. It then installs an
nftables table that blocks outbound connections except DNS to QEMU's
resolver, including after a reboot. The plan must show the six stores
above, with their policies, `media` as the only external input, and stops
of both zones. `prepare`
without `--allow-stop` and `prepare` as root are refused and stop nothing.

During capture, clients publish to ntfy and insert numbered PostgreSQL
rows. A separate transaction stays open and the peer writes its journal.
Each capture restarts every app in new containers. The drill verifies the
reported `manifestSHA256` against `manifest.json`, checks each cold store
was archived once (with `:U` roots owned by 1000 and 999), and checks for
every running image, the peer's previous one and the `media` input.
Between the points ntfy, PostgreSQL, the peer volume, `vault`, `media` and
the config change. The handoff is only the older point, the newer
manifest and config, the external capture (config folder, settings,
`media`) and, separately, the secret.

## Machines B1 and B2

Each starts from the same clean OS with no Hive or Podman state, a
different owner UID (UID 1000 belongs to another user) and no network.
Every transfer is checked against `SHA256SUMS`.

**B1, refusals and an interrupted import.** Before setup, `hive backup
verify` passes the point and refuses a flipped byte, a truncated or
missing archive, an extra file, an edited manifest and the newer manifest.
After `setup --recovery` and the external restore, no app starts.
Hive refuses `recovery release` and `apply`. The dry run rejects six
incorrect receipts. Imports reject missing external data, a populated
vault, damaged copies and the newer config. None creates data in a zone.
The drill then kills a valid import once a zone holds data. Hive refuses
another import, release and apply before and after reboot.

**B2, recovery.** Setup refuses restored settings the owner cannot read
before installing Hive or writing a hold. After correcting the modes,
setup uses the restored settings without any owner or config flags.
The import returns phase `ready` and creates exactly the
zones' volumes, the images including the previous peer build, and the
owner's `vault`. Apps stay held through a reboot.

The first release then fails because the drill holds ntfy's host port. Both
`books` apps run, and status and `recovery release --dry-run` report
`releasing`. Hive still refuses `apply`, `restart`, `release rollback` and
another import. With the port free again, the same command succeeds on the
same volumes, without restarting the `books` apps. The drill then checks the
following results.

- ntfy holds every message acknowledged before the capture began and none
  acknowledged after it ended. Edits from the newer point are absent.
  Every attachment downloads byte for byte.
- PostgreSQL has the point's marker and summary, a gapless row run inside
  the capture window and no uncommitted row.
- Owners, modes, links, hard links and file times match on the peer.
  Its journal is gapless and ends inside the capture window.
- `vault` and `media` match on the host and through the app's views.
  The `media` view is read-only.
- Current and previous image IDs, registry digests, release choices, the
  live plan's stores and stops, and the config digest match the manifest.
  For both local builds the record's digest must match the new store's
  manifest for that exact ID. The dry run of
  `apply` is clean and the machine is still offline.

New writes follow, and the peer rolls back offline to its previous build.
After a reboot all of it holds, and a new `prepare --allow-stop` produces a
generation that verifies with the same stores and config digest. Only then
does the drill allow outbound traffic for the Internet probes in `hive check`.

## Not covered

- **One target.** Restores go to a fresh machine only. Hive refuses a
  selective restore or import over live data.
- **Pin kinds.** Managed registry tags, a digest pin and a managed local
  build are exercised. A 64-character image-ID pin and private registry
  logins are not.
- **External writers.** Nothing writes `vault` or `media` during a capture.
  Hive does not fence the owner's own edits.
- **Host settings and secrets.** Only the owner, config folder and one
  app secret are reapplied. DNS, certificates, routes and firewall rules
  beyond the drill's own are out of scope.
- **Authenticity and scale.** Checksums detect damage only. Real copies
  need authenticated, encrypted storage. This small fixture sets no
  downtime target.
