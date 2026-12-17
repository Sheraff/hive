# Hand a Hive generation to your backup system

This scheduled job lets Hive stop only the zones you approved, then hands
your backup system the generation and the host paths of the same run. Its
jq filters check each step and write the receipt that
[`hive backup restore`](../../docs/backup.md#restore) needs. On unexpected
input they print nothing and exit with a nonzero status.

| File | Input | Prints |
| --- | --- | --- |
| [`plan.jq`](plan.jq) | one `plan --all --json` | the plan's SHA-256, stops and external paths, once all are approved |
| [`handoff.jq`](handoff.jq) | one `prepare --all --json` | its `handoff`: directory, digests and external paths |
| [`receipt.jq`](receipt.jq) | that handoff, kept with the copy | the receipt, once each external path is restored |
| [`select.jq`](select.jq) | one `hive storage --live --json` | one volume observation (below) |

## Run the backup job

Run it as the owner from your scheduler, in Bash with jq. Keep reviewed
copies of `plan.jq`, `handoff.jq` and `receipt.jq` in your backup system's
own configuration, next to two files you write.

| File | Holds | Example |
| --- | --- | --- |
| `stop-zones.json` | the zones this job may stop, `[]` for none | `["media", "notes"]` |
| `external.json` | each external store ID with its original path, `{}` for none | `{"media/shared/library": "/srv/library"}` |

Review `hive backup plan --all` when you write them. The job must never
fill them in from Hive's output. `$base` is a folder you own that only this
job uses.

```sh
set -euo pipefail
umask 077
conf=$HOME/.config/hive-backup
base=$HOME/hive-backups
zones=$(cat "$conf/stop-zones.json")
reviewed=$(cat "$conf/external.json")

# A fresh, private folder for this run. Hive writes the generation to $out.
run=$(mktemp -d "$base/run.XXXXXXXXXX")
out=$run/out

# Check what this run would stop and leave to your backup system.
hive backup plan --all --json > "$run/plan.json"
jq -se --argjson zones "$zones" --argjson reviewed "$reviewed" \
  -f "$conf/plan.jq" "$run/plan.json" > "$run/approved.json"
plan=$(jq -er .planSHA256 "$run/approved.json")
config=$(jq -er .configSHA256 "$run/approved.json")

# Allow the stops of exactly that plan. Hive also reads every archive back.
hive backup prepare --all --allow-stop --expect-plan-sha256 "$plan" \
  --output "$out" --json > "$run/prepare.json"
jq -se --arg root "$out" --argjson reviewed "$reviewed" \
  --arg plan "$plan" --arg config "$config" \
  -f "$conf/handoff.jq" "$run/prepare.json" > "$run/point.json"
dir=$(jq -er .directory "$run/point.json")
gen=$(jq -er .generation "$run/point.json")
sum=$(jq -er .manifestSHA256 "$run/point.json")
(cd "$dir" && sha256sum --check --status - <<< "$sum  manifest.json")

# Copy $dir and each external path, with point.json.
# Then read the copy back from protected storage.
backup-tool copy "$run/point.json"
backup-tool check "$run/point.json"

# Only then remove this run, by name. rmdir stops at anything else.
test "$(cat "$out/LATEST")" = "$gen"
files=$(jq -er '[.result.artifacts[].path]
  | select(all(test("\\Adata/[0-9a-f]{64}[.]tar\\z")))
  | . + ["manifest.json", "manifest.sha256"] | .[]' "$run/prepare.json")
while IFS= read -r f; do rm -- "$dir/$f"; done <<< "$files"
rmdir -- "$dir/data" "$dir"
rm -- "$out/LATEST" "$out/.hive-backup-root" "$out/.lock"
rmdir -- "$out"
rm -- "$run/plan.json" "$run/approved.json" "$run/prepare.json" "$run/point.json"
rmdir -- "$run"
```

Replace `backup-tool` with your backup system. `copy` stores `$dir` and
each `.external[].path` of `point.json` off the host, tagged with
`.generation` and `.manifestSHA256`, and keeps `point.json` with them.
`check` exits 0 only after it read that copy back from protected storage,
independently of this host, and checked it. For example, restore the copy
elsewhere, run `hive backup verify --input COPY --json` there and compare
`.result.manifestSHA256` with `point.json`. Check the external paths too.

`plan.jq` stops the job before any app stops if the plan has a problem, a
stop in another zone, or an external path that was added, removed or moved.
Review the change, update your two files and run again. A new app in an
approved zone needs no edit.

The hash belongs to this one run. It covers the config, stores, stops and
running containers, so even a restart changes it. If something changed
after the check, `prepare` refuses with `code: plan_changed` before it
stops an app or writes to `$out`. Run the whole job again. Never save the
hash for a later run.

`handoff.jq` then accepts only one successful whole-host run of the
approved plan, with a generation directly in `$out` and the same external
paths. `prepare` already verified each archive, so the job only compares the
manifest on disk with the digest Hive reported.

A failure before cleanup leaves the run folder for diagnosis, and a retry
starts a new one. After readback, the job removes only this run's
artifacts, manifests, folder markers, `LATEST` and its own records. An
unexpected file stops the cleanup at `rmdir`. Check what remains before
removing it.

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

`bash examples/backup-inventory/test.sh` runs all four filters on
synthetic input, offline, in a temporary folder. It also runs the job
above against a stand-in `hive` and `backup-tool`. With Go, it first
captures the JSON of the real `plan`, `prepare` and `verify` commands from
the CLI's own test fixtures, and checks the filters and the receipt with it.
With jq installed, a guest test checks `select.jq` against a real
inventory and a changed declaration.

```sh
go test -tags vm -count=1 -v -run '^TestVolumeContract$' ./test/vm
```
