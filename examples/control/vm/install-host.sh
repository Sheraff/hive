#!/bin/bash
# Runs inside the throwaway guest only.
set -euo pipefail
cd /root/example
test -f /run/hive-example-guest
useradd --system --no-create-home --shell /usr/sbin/nologin demo-broker
install -d -m 755 /srv/demo-control
install -m 644 control/host/demo-control.{service,socket} /etc/systemd/system/
install -m 644 control/host/broker.py /usr/local/lib/demo-control.py
install -m 644 control/host/49-demo-control.rules /etc/polkit-1/rules.d/
for name in demo-target demo-neighbor; do
    cat >"/etc/systemd/system/$name.service" <<'UNIT'
[Unit]
Description=Harmless host test service
[Service]
ExecStart=/usr/bin/sleep infinity
DynamicUser=yes
[Install]
WantedBy=multi-user.target
UNIT
done
systemctl daemon-reload
systemctl enable --now demo-target demo-neighbor demo-control.socket
