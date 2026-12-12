#!/bin/bash
# Exercise the reference zone with Hive's disposable Debian VM harness.
set -euo pipefail
cd "$(dirname "$0")"
source ../vm/harness.sh
tar -cf - zones vm worker/{Containerfile,.containerignore,package*.json,*.mjs,index.html} |
    "$vm" ssh 'tar -C /root/example -xf -'
"$vm" ssh 'cd /root/example && bash vm/setup.sh && bash vm/build.sh first &&
    runuser -u owner -- hive apply --all --dry-run && runuser -u owner -- hive apply --all &&
    python3 -u vm/check.py before'
reboot_guest
"$vm" ssh 'cd /root/example && python3 -u vm/check.py after'
