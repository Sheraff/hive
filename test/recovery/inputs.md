# Backup and restore drill

[inputs.py](inputs.py) rehearses the v1 backup flow of
[docs/backup.md](../../docs/backup.md) on disposable machines: declare
policies and hooks, `hive backup plan`, `hive backup prepare`,
`hive backup verify`, then rebuild a replacement from one generation's
`manifest.json` and the external copies it names. Hive has no restore
command, so the drill performs the restore steps itself.

```sh
test/recovery/inputs.sh                                  # about 6 minutes
HIVE_RECOVERY_KEEP=/empty/dir test/recovery/inputs.sh    # also keep the store
```

## Fixture

One zone, `books`, with three apps that both view the original folder
`/srv/library`:

| App | Storage | `[backup]` |
| --- | --- | --- |
| `ledger` | SQLite in WAL mode, open in the app | `ledger-db = script`, `folder:library = files` |
| `books-db` | PostgreSQL 17 data, socket volume | `books-data = script`, `books-socket = disposable` |
| `reader` | socket (ro), library | `books-socket = disposable`, `folder:library = files` |

Point **A** uses an app `backup.sh` and `verify.sh` for each data app and
`prepare --all`. Point **B** replaces them with one zone hook and
`prepare --zone books`. Both hooks call the image's own tools through
`hive shell`: SQLite's backup API, and `pg_dump --format=custom`.

While both prepares run, one client commits SQLite rows, another commits
PostgreSQL rows, and a third holds an open PostgreSQL transaction. Each
writer counts up from its last committed row.

## What the drill checks

On the source machine:

- Each plan has no problems. Its image fields equal the manifest's. Each
  app declares a literal `docker.io/library/NAME:TAG@sha256:...` pin and
  runs it as Podman does, `docker.io/library/NAME@sha256:...`. The plan
  records that literal digest as `pinnedDigest` and
  `imageArchiveRequired: false` for all three apps; any other value fails
  the drill. A prepare publishes a generation under the owner's output
  root with the plan's `configSHA256`.
- App and zone hooks at once are a plan problem. `prepare --app` inside a
  zone job and `prepare` as root are refused.
- `verify` of the output root follows `LATEST` to point B.
- The external capture is driven by each manifest: every `files` mount
  path, the config folder and `/etc/hive/hive.conf`, with numeric owners and
  a separate checksum list. Generated views are never under those paths.
  The synthetic app key travels in its own archive.

On the replacement, with owner UID 1001 instead of 1000:

- `hive backup verify` passes both generations before Hive is installed.
  It refuses a flipped byte, an extra file, a manifest checksum edit and a
  file swapped in from the other point.
- Still with no settings, service, state or installed `hive`,
  `hive backup verify --input GENERATION --config DIR --json` matches each
  point's preserved config folder (`configCheck.match`, both digests equal
  to the manifest's `configSHA256`). For point A, point B's config folder
  and A's folder with the `ledger` app's `backup.sh` and `verify.sh` changed
  are each a `mismatch` with exit code 1, naming the folder's own digest; B
  against A's folder is one too. A missing folder is `failed` with no
  digest, and a missing `--input` stays a usage error (exit 2). The changed
  hooks are executable and would touch a probe file: no probe appears, no
  folder changes, and Hive is still not installed afterwards.
- A's config, once extracted in place, matches A before setup, after the
  restore and after the reboot.
- The restore follows point A's manifest. It copies the `files` path and
  the config back, gives each listed secret name the out-of-band value or a
  fresh bootstrap value, stages `ledger` idle without a route, then loads
  `ledger.db` and `books.pgdump` from the manifest's files into empty
  volumes.
- Both databases hold point A's marker and a gapless run of the writers'
  rows inside the window of A's prepare. The uncommitted row is absent.
  The PostgreSQL summary and HTTPS response match A, not B or later writes.
- A new `hive backup plan --all` has the recorded `configSHA256`, image,
  running image, image ID, `pinnedDigest`, `imageArchiveRequired`, zone UID,
  container user, secret names, mounts and job hashes.
  Container IDs are new. Shared views are read-only. The dry run is clean
  and `hive check` passes. All of this holds again after a reboot.

## Not covered

- **Config provenance.** `--config` compares digests of the files Hive
  reads; it does not say which commit a folder came from or that the
  folder is authentic.

- **Images.** Both images are public and declared as
  `docker.io/library/NAME:TAG@sha256:...`. The drill saves no image
  archive: the restored config pulls each image by its recorded digest,
  which Podman runs as `docker.io/library/NAME@sha256:...`. It relies on
  the registry still serving that digest, and checks that the image ID
  matches the manifest. A tagless
  pin, a managed release, a saved archive, a local build and a private
  registry's login are not exercised here.
- **`files` volumes and mixed owners.** Only a shared folder with one owner
  is copied, and its owner is mapped by name. A named volume classed
  `files` lives under the zone's mapped IDs and is not exercised here.
- **Cross-store consistency.** Each export is consistent on its own. The
  drill writes its marker with no marker writer running, but nothing fences
  the stores to one instant.
- **Host settings.** Only `owner` and `config` are reapplied. DNS, memory,
  private suffixes, certificates and firewall rules are out of scope.
- **Authentication.** Checksums detect damage only. Real archives need
  authenticated, encrypted storage, with keys kept apart.
