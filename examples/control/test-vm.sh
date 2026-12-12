#!/bin/bash
# Build the temporary variant in isolation. Nothing is installed on the host.
set -euo pipefail
cd "$(dirname "$0")"
build_example_hive() { bash native/build.sh "$1" "$2"; }
source ../vm/harness.sh
tar -C ../dashboard -cf - zones vm/setup.sh host viewer snapshot.py Containerfile .containerignore |
    "$vm" ssh 'tar -C /root/example -xf -'
tar -C .. -cf - control/{host,vm} | "$vm" ssh 'tar -C /root/example -xf -'
"$vm" ssh 'cd /root/example && bash control/vm/install-host.sh && bash control/vm/prepare.sh &&
    python3 -u control/vm/check.py before'
reboot_guest
"$vm" ssh 'cd /root/example && python3 -u control/vm/check.py after'
