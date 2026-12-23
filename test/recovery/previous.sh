#!/bin/bash
# Called from the repository root with a private temporary directory.
set -euo pipefail
tmp=$1
: "${HIVE_TEST_PREVIOUS:?Set HIVE_TEST_PREVIOUS to the Hive binary to test against.}"
if [[ ! -f $HIVE_TEST_PREVIOUS || ! -r $HIVE_TEST_PREVIOUS || ! -s $HIVE_TEST_PREVIOUS ]]; then
    echo "HIVE_TEST_PREVIOUS must name a readable, nonempty Hive binary." >&2
    exit 1
fi
install -m 700 -- "$HIVE_TEST_PREVIOUS" "$tmp/previous"
# Inspect the supplied executable without running it on the host.
if ! go version -m "$tmp/previous" | awk '
    $1 == "path" && $2 == "github.com/Sheraff/hive" { hive = 1 }
    $2 == "GOOS=linux" { linuxOS = 1 }
    $2 == "GOARCH=amd64" { amd64 = 1 }
    END { exit !(hive && linuxOS && amd64) }'; then
    echo "HIVE_TEST_PREVIOUS must be a Linux x86-64 Hive build." >&2
    exit 1
fi
