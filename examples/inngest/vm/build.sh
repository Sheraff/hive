#!/bin/bash
# Publish to the test registry inside the guest.
set -euo pipefail
cd /root/example/worker
image=203.0.113.2/automation-worker:main
case "$1" in
    first) podman build -q --label org.opencontainers.image.revision=first -t "$image" . ;;
    broken) printf 'FROM %s\nCMD ["node","-e","process.exit(1)"]\n' "$image" |
        podman build -q --pull=never -t "$image" - ;;
    second) podman build -q --label org.opencontainers.image.revision=second -t "$image" . ;;
    *) exit 2 ;;
esac
podman push -q "$image"
