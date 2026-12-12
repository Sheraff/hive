#!/bin/bash
# Keep the fixture independent of private registries or production data.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
test/recovery/previous.sh "$tmp"
HIVE_TEST_PREVIOUS="$tmp/previous" go test -tags vm -count=1 -v -timeout 15m -run '^TestGuardedDowngrade$' ./test/vm
