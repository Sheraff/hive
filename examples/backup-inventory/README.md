# Hand a Hive generation to your backup system

[`hive backup prepare`](../../docs/backup.md#prepare) prints, in JSON, the
generation your backup system must copy and the host paths it must
capture in the same run. These jq filters check that handoff against the
list you reviewed, and write the receipt that
[`hive backup restore`](../../docs/backup.md#restore) needs. Both exit
with a nonzero status and print no result on an unexpected input.

| File | Input | Prints |
| --- | --- | --- |
| [`handoff.jq`](handoff.jq) | one `prepare --all --json` | its `handoff`: directory, digests and external paths |
| [`receipt.jq`](receipt.jq) | that handoff, kept with the copy | the receipt, once each external path is restored |
| [`select.jq`](select.jq) | one `hive storage --live --json` | one volume observation (below) |

## Run the backup job

Run it as the owner from your scheduler, in Bash with jq. Keep a
reviewed copy of the two filters in your backup system's own
configuration, with `external.json`, the list you reviewed. It maps each
external store ID to its original path, and is `{}` when there are none.
Never derive it from Hive's output. `$base` is a folder you own that only
this job uses.

```sh
set -euo pipefail
umask 077
conf=$HOME/.config/hive-backup
base=$HOME/hive-backups
reviewed=$(cat "$conf/external.json")

# A fresh, private folder for this run. Hive writes the generation to $out.
run=$(mktemp -d "$base/run.XXXXXXXXXX")
out=$run/out
hive backup prepare --all --allow-stop --output "$out" --json > "$run/prepare.json"
jq -se --arg root "$out" --argjson reviewed "$reviewed" \
  -f "$conf/handoff.jq" "$run/prepare.json" > "$run/point.json"
dir=$(jq -er .directory "$run/point.json")
gen=$(jq -er .generation "$run/point.json")
hive backup verify --input "$dir" --json > "$run/verify.json"
jq -se --slurpfile p "$run/point.json" 'length == 1 and (.[0] | .ok == true
  and .outcome == "verified" and .input == $p[0].directory and .viaLatest == false
  and (.result | {directory, generation, manifestSHA256, configSHA256})
    == ($p[0] | {directory, generation, manifestSHA256, configSHA256}))' \
  "$run/verify.json" > /dev/null

# Copy $dir and each external path, with point.json.
# Then read the copy back from protected storage.
backup-tool copy "$run/point.json"
backup-tool check "$run/point.json"

# Only then remove this run, by name. rmdir stops at anything else.
test "$(cat "$out/LATEST")" = "$gen"
files=$(jq -er '[.result.artifacts[].path]
  | select(all(test("\\Adata/[0-9a-f]{64}[.]tar\\z")))
  | . + ["manifest.json", "manifest.sha256"] | .[]' "$run/verify.json")
while IFS= read -r f; do rm -- "$dir/$f"; done <<< "$files"
rmdir -- "$dir/data" "$dir"
rm -- "$out/LATEST" "$out/.hive-backup-root" "$out/.lock"
rmdir -- "$out"
rm -- "$run/prepare.json" "$run/point.json" "$run/verify.json"
rmdir -- "$run"
```

Replace `backup-tool` with your backup system. `copy` stores `$dir` and
each `.external[].path` of `point.json` off the host, tagged with
`.generation` and `.manifestSHA256`, and keeps `point.json` with them.
`check` exits 0 only after it read that copy back from protected storage,
independently of this host, and checked it, for example with
`hive backup verify` on a restored copy elsewhere.

`handoff.jq` stops the job on more or fewer than one document, a refused
run, another scope, a generation that is not a plain name in `$out`,
digests that disagree, or an external path that was added, removed or
moved. Review the change, update `external.json`, and run again. The
next step accepts only a verification of that exact directory.

A failure before cleanup leaves the run folder for diagnosis or a retry.
After readback, the job removes only this run's artifacts, manifests,
folder markers, `LATEST` and its own records. An unexpected file stops
the cleanup at `rmdir`. Check what remains before removing it.

## Write the receipt

After authenticating the copy and restoring every external path, list
the store IDs you restored. Use the `point.json` kept with that copy.

```sh
jq -se --argjson restored '["media/shared/library"]' \
  -f "$conf/receipt.jq" point.json > receipt.json
```

The filter refuses anything but one handoff, and a list that misses,
repeats or adds an ID. Hive checks the receipt again against the
generation.

## Observe one volume

`select.jq` is a lower-level check on the live storage inventory: it
prints one small record for one approved named volume. It grants no file
access and copies nothing. Its `schema: 1` is the version of this record,
not of a generation.

```sh
set -euo pipefail
inventory=$(hive storage --live --json)
jq -se --arg zone alpha --arg name api-data --arg app api --arg target /data \
  -f examples/backup-inventory/select.jq <<<"$inventory"
```

It requires one complete inventory, of the whole host or from
`--zone alpha`, and one present, matching volume with exactly one declared
consumer at the approved read-write mount. It refuses an `--app`
inventory, which hides other consumers, and any other state.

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

The record names no generation and no point in time. A missing row never
authorizes deleting data or skipping a run.

## Test

`bash examples/backup-inventory/test.sh` runs all three filters on
synthetic input, offline, in a temporary folder. It also runs the job
above against a stand-in `hive` and `backup-tool`. With Go, it first
captures the JSON of the real `prepare` and `verify` commands from the
CLI's own test fixtures, and checks the filters and the receipt with it.
With jq installed, a guest test checks `select.jq` against a real
inventory and a changed declaration.

```sh
go test -tags vm -count=1 -v -run '^TestVolumeContract$' ./test/vm
```
