# Pass one inventory observation to a separate backup system

For a full backup plan with policies and exports, use
[`hive backup`](../../docs/backup.md). This lower-level example shows how
a separate system can check one volume against the raw storage inventory.

A backup operator can check a policy against the owner’s normal
`hive storage --live --json` output. This example produces a small metadata
record for one explicitly approved local policy. Hive grants no file
access and performs no backup. Size measurements are optional and have
no bearing on backup eligibility.

From the repository root, run the following in Bash with jq. In real use
the four expected values come from the backup operator's own trusted
configuration. Never derive them from inventory rows.

```sh
set -euo pipefail
inventory=$(hive storage --live --json)
jq -se --arg zone alpha --arg name api-data --arg app api --arg target /data \
  -f examples/backup-inventory/select.jq <<<"$inventory"
```

The example requires one complete inventory and one matching, present
named volume. `hive storage --live --zone alpha --json` also works for a
volume of that zone. It refuses an inventory filtered by `--app`, since that
hides other consumers, and an inventory scoped to another zone. A scoped
inventory counts only when it reports `complete: true` itself. It expects
exactly one declared consumer and the same container reference at the
approved read-write mount. It rejects additional consumers and unfamiliar
states. A successful result looks like this.

```json
{
  "schema": 1,
  "observedAt": "2026-01-01T10:00:00Z",
  "zone": "alpha",
  "volume": "api-data",
  "app": "api",
  "target": "/data",
  "state": "running"
}
```

The schema version belongs to this example. The identity within an
operator-selected machine is the pair `zone` and `volume`. A volume can
be recreated under the same name. The observation identifies neither
an immutable generation nor a point-in-time snapshot. The target is a
container path. Never open it as a host path. Send just the small record
to a consumer if needed. Keep the full inventory and service socket with
the owner.

## Responsibilities of the backup system

- Check the Hive and jq exit statuses, reject stale samples and fail closed
  on missing, incomplete, duplicate, retained, ambiguous or changed input.
  Record an alert and keep earlier backups. A missing row cannot authorize
  deletion, skipping future runs or adoption of newly discovered data.
- Recheck the approved identity independently at acquisition time.
  Apply the backup system's own narrowly granted access. The record grants
  no permission to read files, operate on a container or control Hive.
- Choose consistency per application. A running database usually requires
  a database-native export or coordinated snapshot. Even `exited` is just
  an observation. Verify restores, retention and monitoring separately.
- Cover other data explicitly. This example checks only named volumes
  and recognizable declarations. Host directories, shared folders,
  secrets, anonymous volumes, opaque options and other providers need their
  own policies.

Use `bash examples/backup-inventory/test.sh` for offline fixtures. With jq
installed, the guest test verifies a real observation and then refuses a
changed declaration.

```sh
go test -tags vm -count=1 -v -run '^TestVolumeContract$' ./test/vm
```
