#!/bin/bash
# Called in the disposable guest only.
set -euo pipefail
cd /root/example
bash vm/prepare.sh
image=203.0.113.2/dashboard:main
podman build -q -t "$image" .
podman push -q "$image"

app=/srv/hive/zones/monitoring/dashboard
sed -i 's,registry.example.com/,203.0.113.2/,' \
    "$app"/dashboard.container
chown -R owner:owner /srv/hive
/root/hive setup --owner owner --config /srv/hive
echo 'private = home.example.com' >> /etc/hive/hive.conf
install -d -o owner -g owner -m 700 /srv/hive-status
install -d /usr/local/lib/hive-status
install -m 644 snapshot.py host/collect.py /usr/local/lib/hive-status/
install -m 644 host/hive-status.{service,timer} /etc/systemd/system/
systemctl daemon-reload
runuser -u owner -- hive apply --all --dry-run
runuser -u owner -- hive apply --all
