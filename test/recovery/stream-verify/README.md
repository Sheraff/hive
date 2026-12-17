# Verify a generation from a stream

`hive backup verify --input -` checks one backup generation from a plain
tar on standard input. It reads the stream once and saves nothing. This
page has the commands we tested with Restic 0.20.0, a recipe that repeats
the main cases on synthetic data, and the limits.

`SUM` below is the `handoff.manifestSHA256` that `hive backup prepare`
printed. Keep it apart from the copy. Anyone who can change the copy can
also write a matching manifest.

## Commands

With tar, send the manifest first.

```bash
set -euo pipefail
tar -C GENERATION -cf - manifest.json manifest.sha256 data |
  hive backup verify --input - --expect-manifest-sha256 "$SUM"
```

`restic dump` sorts names, so it sends `data` before `manifest.json`. Hive
needs the manifest to check an image, so fetch it first. `SNAPSHOT` is the
full snapshot ID and `DIR` the generation's absolute path in it, as
`restic ls` shows it.

```bash
set -euo pipefail
manifest=$(mktemp)
trap 'rm -f -- "$manifest"' EXIT
restic dump "$SNAPSHOT:$DIR" manifest.json > "$manifest"
restic dump --archive tar "$SNAPSHOT:$DIR" / |
  hive backup verify --input - --expect-manifest-sha256 "$SUM" \
    --manifest "$manifest"
```

- Write `SNAPSHOT:DIR` and `/`. `restic dump SNAPSHOT DIR` puts the whole
  path in each name, which Hive refuses.
- Add `--config CONFIG` to compare a config folder too, and `--json` for
  one JSON document. Hive exits with 0 if the generation is verified, 1 if
  it is not and 2 for invalid arguments.
- Check the status of both programs, as `pipefail` does. After an early
  refusal, Restic can report a broken pipe (status 141). Read Hive's message
  first, unless Restic printed an error of its own.
- An interrupted dump can leave a stale read lock. Inspect the locks
  before retrying an exclusive operation. Keep locking enabled on a
  shared repository.

## Reproduce

From the repository root, run the Go tests and then the optional
[Restic integration test](../../../internal/backup/restic_test.go).

```bash
go test ./internal/backup ./internal/cli -run 'VerifyStream|BackupStream'
go test -tags restic -count=1 -v -run '^TestVerifyStreamReadsResticDump$' ./internal/backup
```

The second command needs `restic` on PATH, or an absolute path in
`HIVE_TEST_RESTIC`. It builds the CLI and makes a small synthetic
generation and a private local repository. It compares folder and stream
results, including the config check. It tries both ways to name a folder in
a dump, then checks that a missing manifest, a cut stream and a wrong
digest fail. A normal test run needs neither Restic nor repository access.

## What we tested

On 2026-12-17 we ran this command, built from the working tree, with
Restic 0.20.0 on Linux x86-64. The repository was local, with no network.
Each of the two synthetic generations had one Docker archive of 5.6 kB and
one 3 MB volume archive.

| Input | Result |
| --- | --- |
| One of two generations in a snapshot, with `--manifest` | verified |
| Plain tar with the manifest first, no `--manifest` | verified |
| Folder and stream, with and without a matching `--config` | same result, except for `input` and `directory` |
| Changed or absent config folder | refused. A changed one gives `mismatch`, as for a folder |
| Restic dump without `--manifest` | refused |
| Wrong digest, or the other generation's manifest | refused |
| Missing or upper-case digest | exit 2 |
| `--manifest` is absent, a symbolic link or a pipe | refused |
| One byte changed in the volume or image archive before `restic backup` | refused |
| Missing, extra or symbolically linked archive | refused |
| Both generations in one dump, or two dumps in a row | refused |
| Whole output root, or whole paths in the names | refused |
| Cut in an archive, cut before the end of the tar, or empty input | refused |
| `--archive zip`, or a tar compressed with gzip | refused |
| Wrong Restic password | both programs fail |
| One byte changed in a repository pack | both fail for the generation that uses it |
| SIGINT, SIGTERM or SIGHUP on blocked input, at the start or mid-archive | exit 1 within 10 ms and `interrupted` with `--json` |

Hive has no time limit of its own for a silent sender. Use `timeout` if
you need one. A timeout gives exit status 124.

The optional Go test passed with both Restic 0.18.0 and 0.20.0. In a
separate size test, the generation contained 45,320,012,800 bytes of
archives, mostly zeros from a sparse synthetic file. The CLI returned
the same generation and artifact details for the folder, a Restic 0.20.0
dump and a tar with the manifest first. Hive used about 20 MiB of peak
resident memory during the Restic dump, excluding Restic itself. This
exercise checks large file sizes and memory use. Transfer speeds depend
on the actual data and repository.

## Limits

- A pass covers this generation in this snapshot, as read this time. In
  our test, a damaged pack that this generation did not use went unnoticed.
  It does not replace `restic check --read-data` or a restore, and does not
  cover the external inputs left to the backup system.
- The tar must hold exactly the generation's files, as plain files and
  folders, at its top or in one folder named after the generation.
  Hive refuses links, sparse entries, repeated extended headers,
  nonempty directory records and global headers. Only
  zeros, at most 1 MiB, may follow its end. Decompress a compressed stream
  in the pipe.
- Without the generation's folder in the names, as with `SNAPSHOT:DIR`, a
  renamed generation is not noticed.
- A tar does not show that a file had a hard link outside the generation,
  which the folder check refuses. After restoring to disk, run
  `hive backup verify --input DIR` on the files that landed there.
- These tests used local synthetic snapshots. They did not cover remote
  repositories, production data or an interrupted `restic backup`.
