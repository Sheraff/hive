#!/bin/bash
set -euo pipefail
bash vm/prepare.sh
cd /srv/hive/zones/automation
sed -i 's,registry.example.com/,203.0.113.2/,' automation-worker/automation-worker.container
chown -R owner:owner /srv/hive
/root/hive setup --owner owner --config /srv/hive
echo 'private = home.example.com' >> /etc/hive/hive.conf
# Test keys exist only on the guest. Keep one event key for the queue test.
umask 077
openssl rand -hex 32 > /root/event-key
openssl rand -hex 32 > /root/signing-key
for app in automation-worker automation-inngest; do
    install -d -m 700 "/etc/hive/secrets/$app"
    install -m 600 /root/{event-key,signing-key} "/etc/hive/secrets/$app/"
done
