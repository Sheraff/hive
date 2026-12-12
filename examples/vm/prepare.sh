#!/bin/bash
# Runs only in the throwaway guest created by test-vm.sh.
set -euo pipefail
cd /root/example
test -f /run/hive-example-guest
useradd -u 1000 -m -s /bin/bash owner
registry setup
# A private address on an interface distinct from the visitor's LAN.
cat >/etc/systemd/system/test-tailnet.service <<'UNIT'
[Unit]
Before=caddy.service
[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/bin/bash /root/example/vm/peers.sh
[Install]
WantedBy=multi-user.target
UNIT
systemctl daemon-reload
systemctl enable --now test-tailnet.service
mkdir /srv/hive
cp vm/Caddyfile /srv/hive/
cp -r zones /srv/hive/
mkdir -p /srv/hive/zones/visitor/web
cp vm/web.container /srv/hive/zones/visitor/web/
