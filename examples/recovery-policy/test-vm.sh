#!/bin/bash
# Exercise the release build as shipped, with private HTTPS and a guest-only registry.
set -euo pipefail
cd "$(dirname "$0")"
source ../vm/harness.sh
"$vm" push scenario.sh /root/example/scenario.sh
"$vm" ssh 'cd /root/example && bash scenario.sh before'
reboot_guest
"$vm" ssh 'cd /root/example && touch /run/hive-example-guest && bash scenario.sh after'
