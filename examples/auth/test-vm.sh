#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
source ../vm/harness.sh
tar -cf - zones auth.caddy vm Containerfile server.py |
    "$vm" ssh 'tar -C /root/example -xf -'
"$vm" ssh 'cd /root/example && bash vm/setup.sh && python3 -u vm/check.py before'
reboot_guest
"$vm" ssh 'cd /root/example && python3 -u vm/check.py after'
