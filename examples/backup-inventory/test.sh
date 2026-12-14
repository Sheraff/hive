#!/bin/bash
# Offline fixture. No Hive installation, socket or files of a volume.
set -euo pipefail
cd "$(dirname "$0")"
manifest() {
  jq -se --arg zone alpha --arg name api-data --arg app api --arg target /data -f select.jq
}
input='{"source":"podman","time":"2026-01-01T10:00:00Z","complete":true,
"zones":[{"zone":"alpha","volumes":[{"name":"api-data","present":true,
"comparison":"matching","claims":[{"container":"api","target":"/data","access":"rw"}],
"references":[{"container":"api","target":"/data","access":"rw","state":"running"}]}]},
{"zone":"beta","volumes":[]}]}'
manifest <<<"$input" | jq -e '(.schema == 1) and (.zone == "alpha") and (.volume == "api-data")' >/dev/null
# hive storage --live --zone alpha --json keeps only that zone.
jq '.zone="alpha" | .zones=[.zones[0]]' <<<"$input" | manifest >/dev/null
for change in \
  '.complete=false' '.app="api"' '.zone="beta"' \
  '.zone="alpha" | .complete=false' \
  '.zone="alpha" | .zones[0].problem="unknown"' \
  '.zone="alpha" | .problem="gap"' '.source="declared"' \
  '.zones[0].problem="unknown"' '.zones=[]' '.zones += [.zones[0]]' \
  '.zones[0].volumes += .zones[0].volumes' \
  '.zones[0].volumes[0].comparison="retained"' \
  '.zones[0].volumes[0].present=false' '.zones[0].volumes[0].claims=[]' \
  '.zones[0].volumes[0].references[0].target="/elsewhere"' \
  '.zones[0].volumes[0].references[0].access="ro"' \
  '.zones[0].volumes[0].references += [{}]' \
  '.zones[0].volumes[0].references[0].state="unknown"' '.,.'; do
  changed=$(jq "$change" <<<"$input")
  if result=$(manifest <<<"$changed") || [[ -n $result ]]; then
    echo "Expected no manifest for $change" >&2
    exit 1
  fi
done
