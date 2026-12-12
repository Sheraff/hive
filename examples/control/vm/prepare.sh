#!/bin/bash
# Add test callers to the dashboard fixture before its first Hive apply.
set -euo pipefail
cd /root/example
test -f /run/hive-example-guest
base=zones/monitoring/dashboard/dashboard.container
for pair in monitoring/peer visitor/outsider; do
    mkdir -p "zones/$pair"
    sed -e '/^AssertPathIsMountPoint=/d; /^Volume=/d; /^PublishPort=/d' \
        -e "s/^ContainerName=dashboard/ContainerName=${pair#*\/}/" \
        -e 's,registry.example.com/,203.0.113.2/,' \
        "$base" >"zones/$pair/${pair#*/}.container"
done
# Deliberately show even the other zone the test broker socket. A visible
# socket alone must not grant control. Use the same image and container UID.
for file in zones/*/*/*.container; do
    sed -i '/^\[Container\]/a Volume=/srv/demo-control:/control:ro' "$file"
done
bash vm/setup.sh
