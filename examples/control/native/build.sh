#!/bin/bash
# VM experiment only. Build from the caller's current Hive sources, including
# uncommitted changes, without editing that checkout or installing the result.
set -euo pipefail
here=$(realpath "$(dirname "$0")")
src=$(realpath "${1:?Hive source directory required}")
out=$(realpath -m "${2:?Output binary required}")
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
cd "$src"
cp -R go.mod go.sum main.go internal testdata "$tmp/"
cd "$tmp"
patch --batch --forward --fuzz=0 -p1 < "$here/restart.patch"
if [[ ${CHECK_NATIVE:-0} == 1 ]]; then
    cp "$here/restart_test.go.in" internal/service/scoped_restart_test.go
    go test -buildvcs=false -count=1 ./internal/{config,rights,service}
fi
# The copied sources have no repository. Do not inherit VCS metadata from a parent of the temporary directory.
go build -buildvcs=false -o "$out" .
