#!/bin/bash
# Keep the fixture independent of private registries or production data.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
mkdir "$tmp/old"
git archive d22c70d -- go.mod go.sum main.go internal | tar -C "$tmp/old" -xf -
(cd "$tmp/old" && CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$tmp/previous" .)
HIVE_TEST_PREVIOUS="$tmp/previous" go test -tags vm -count=1 -v -timeout 15m -run '^TestGuardedDowngrade$' ./test/vm
