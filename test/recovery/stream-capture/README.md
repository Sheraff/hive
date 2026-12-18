# Rehearse a streamed capture and offline restore

Run this opt-in drill from the Hive repository with the
[VM prerequisites](../README.md#rehearse-on-disposable-machines) and
a Restic executable that runs on a Debian 13 guest.

```sh
HIVE_VM_STREAM_RESTIC=/usr/bin/restic \
  go test -tags vm -timeout 60m -count=1 -v -run '^TestBackupStream$' ./test/vm
```

The guest fills a 1 MiB buffer with a synthetic volume. A frozen receiver
and a receiver taking 1 MiB/s must each exhaust the five seconds of total
waiting for space. Other receivers pause and resume, disconnect or
refuse a checkpoint. The drill also kills the guest's Hive service while
a volume is being copied, then stalls the receiver while Hive's owner
copies a shared folder. After each fault it checks which apps actually
restarted.

The successful run uses a 4 MiB buffer for a larger archive. The test
checks the receiver's digests against the CLI result, then restores the
reconstructed generation on a fresh guest with a different owner UID.
With `HIVE_VM_MEMORY_MB=4096`, the test also shrinks the temporary
filesystem for image saves to force a disk retry inside the live stream.
The registry stays unreachable through release. See
[the VM test](../../vm/backup_stream_test.go) for the complete sequence.

## What we tested

On 2026-12-17, Restic 0.18.0 and 0.20.0 both passed the round trip in
disposable Debian guests with synthetic data and a local repository.
Each run sent six archives through two snapshots. The receiver verified
the readback both as a stream and as a folder. The replacement guest
restored the folder offline, released the apps and passed the reboot
checks.

The 0.18.0 drill measured these waits with a 1 MiB buffer. Every affected
zone came back healthy. A failed copy prevented any later stop.

| Receiver behaviour | Time waiting for buffer space | Result |
| --- | ---: | --- |
| Stopped reading a named volume | 5.000 s | Copy aborted |
| Took 1 MiB/s from the same volume | 5.000 s | Copy aborted after the receiver read over 5 MiB |
| Resumed after a 1.5 s pause | 1.499 s | Entire volume received, next stop refused at the checkpoint |
| Disconnected after a 1.5 s pause | 1.498 s | Copy aborted, restart confirmed |
| Paused for seven seconds with a 793,600-byte zone | 0 s | Zone restarted, next stop refused at the checkpoint |
| Stopped reading a shared folder copied by the owner | 5.005 s | Copy aborted |

These are waits inside the copy. Shutdown, reading, startup and health
checks add their own time. When the service died, the CLI reported
`connection_lost` with `zones: null`. The replacement service recovered
the stopped apps from the journal. The drill does not measure NAS
throughput or SSD wear.

## Receiver

`receiver.py` plays the backup program at the other end of
`hive backup prepare --stream-fd`. It is a test harness for synthetic data.
It stores the archives in a throwaway local Restic repository, reads them
back and rebuilds an ordinary generation folder. Never give it real data or
use it as a backup client.

```sh
python3 -I receiver.py --fd N --restic /abs/restic --hive /abs/hive \
  --output /abs/new-folder [--config /abs/config]
```

The test creates a Unix stream socket pair and passes one end as descriptor
`N`, 3 or higher. Run it as an ordinary user on Linux, with Python 3.9 or
later. `--output` must not exist yet, and its parent must.

## Result

On success it exits with 0, prints one JSON line and leaves exactly
`OUTPUT/GENERATION`. The line has the manifest and plan digests and, for each
group, its full snapshot ID and archive IDs in stored order. The repository
those IDs refer to is gone by then.

Any failure exits with 1, prints the reason on standard error only and
removes `OUTPUT`. Invalid arguments exit with 2. `SIGKILL` can leave `OUTPUT`
behind, with its work in `.receiver`.

**The confirmation of `K` comes before the readback.** The test requires
both programs to succeed.

- Hive's own JSON result and exit status report success.
- The receiver exits with 0 and names the same generation, plan and manifest.

## Protocol

A frame is one ASCII byte for its kind, a 4-byte unsigned big-endian
payload length and the payload. The owner writes one archive at a time.
H, B, E, L, Z and C contain UTF-8 JSON. D, M and K carry raw bytes.
An archive is a B, one or more Ds and one E.

The order is H, live archives, L, cold archives with a Z between
successive zones, C, M and K. The live group includes each distinct
current or rollback image and all named `files` volumes. In the cold
group, every zone begins only after the receiver agrees to take it.
Store IDs follow the approved plan. Image IDs have the form
`image/<64 lowercase hex digits>`.

| Frame | Payload |
| --- | --- |
| `H` | `{version:1, generation, planSHA256, bufferBytes, nonce}` |
| `B` | `{id, group, kind, zone}` where group is `live` or `cold`, kind is `image`, `volume` or `shared`. Images omit `zone`. |
| `D` | 1 byte to 128 KiB of the open archive |
| `E` | `{id, size, sha256}` of that archive |
| `L` | End of the live group, always sent. `nextZone` names the first cold zone, if any |
| `Z` | Between cold zones, `zone` is done and `nextZone` awaits permission. `archives` covers `zone` only |
| `C` | End of the cold group, always sent. `archives` covers all cold zones |
| `M` | The exact `manifest.json`, at most 32 MiB |
| `K` | The exact `manifest.sha256` |
| `X` | Empty refusal from the receiver. Either end can also close the socket to abort. |

`L`, `Z` and `C` also hold `generation`, `planSHA256`, a fresh `nonce`, `seq` (1 for
`L`, then one more each time) and `archives`, the `{id, size, sha256}` of each
archive in the order sent. An empty group has `[]`. Unknown, missing or
repeated keys are refused.

The receiver answers `H`, `L`, `Z`, `C` and `K` with a frame `A`. Its
payload is exactly the 64 ASCII bytes of
`sha256(kind_byte + raw_payload).hexdigest()`. Exclude the length.
Store only the D payloads for a group, concatenated in order.

- For `H`, the repository is ready.
- For `L`, the live snapshot is complete and the cold upload, if any, is open.
- For `Z`, the reply means **local acceptance only**. All bytes of the zone went into the open
  upload and Restic is still running. They may not be stored yet.
- For `C`, the cold snapshot is complete.
- For `K`, the manifest has exactly the archives received, in the planned groups.

On failure the receiver closes the socket. Closing the channel before
the reply to `K`, or sending anything after `K`, is a failure. A known
failure blocks the next checkpoint. If a disconnect races a stop already
authorized, the zone can briefly stop and Hive still attempts its restart.

The owner allows four minutes for a checkpoint, including the preceding
drain and any snapshot finalisation. This also applies to the final C
after all apps have recovered. The service allows five minutes for each
pre-stop checkpoint. A blocked live write or a full buffer with no
stopped apps has a 90-second stall timeout. These limits are separate
from the five-second cumulative allowance while apps are stopped.

The receiver socket carries no heartbeat. Hive may send nothing during
a slow stop or restart. The test receiver's five-minute frame timeout
and 30-minute overall timeout suit this small fixture. A production
receiver should account for those gaps and the full upload time.

## Storage and checks

Each nonempty group becomes one snapshot of one flat file, `hive.live` or
`hive.cold`. The cold upload stays open across zones. Restic runs a fixed
relay in this script with `--stdin-from-command`. The relay reads
length-prefixed chunks from an inherited pipe and fails unless it gets an
explicit good end, so a cut upload makes no snapshot.

After `K`, the receiver reads the groups back twice by full snapshot ID. It
first pipes a tar, with the manifest first, to `hive backup verify --input -`.
It then writes the generation folder and has Hive verify that too. Both
results must agree. Archive bytes reach the disk only in Restic's repository
and in that final folder, so allow space for both. File names derive from
hashes of the IDs, never from a path the sender gave.

Every wait has a deadline, set at the top of the script.

## Limits

- It does not recompute `planSHA256`. It only checks that every control frame
  repeats the one in `H`. The test must compare it with the approved plan.
- `bufferBytes` must be positive and is otherwise unused.
- It notices that Restic died at the next write or control frame, not while it
  waits for the sender.
- The receiver alone covers no remote repository, retention, publication
  or external inputs. The VM test handles the external inputs and offline
  restore separately.
