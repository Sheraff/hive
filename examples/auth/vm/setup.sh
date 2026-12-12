#!/bin/bash
# Called only by test-vm.sh, inside the disposable guest.
set -euo pipefail
cd /root/example
bash vm/prepare.sh
image=203.0.113.2/auth:demo
podman build -q -t "$image" .
podman push -q "$image"
cd /srv/hive
sed '/^import sites/e cat /root/example/auth.caddy' Caddyfile > Caddyfile.new
mv Caddyfile.new Caddyfile
for app in gate atlas notes; do
    if [[ $app = gate ]]; then
        zone=identity
        network=none
    else
        zone=apps
        network=zone.network
    fi
    dir=zones/$zone/$app
    # The setgid directory gives new sockets the Caddy group. A zone only
    # gets its own directory through Hive's ID-mapped shared folder.
    install -d -o owner -g caddy -m 2710 "/srv/auth/$app"
    printf '[folders]\nhttp = /srv/auth/%s\n' "$app" >"$dir/hive.conf"
    sed "s/@app@/$app/g; s/@network@/$network/g" /root/example/vm/service.container >"$dir/$app.container"
done
chown -R owner:owner /srv/hive
/root/hive setup --owner owner --config /srv/hive
echo 'private = home.example.com' >> /etc/hive/hive.conf
runuser -u owner -- hive apply --all --dry-run
runuser -u owner -- hive apply --all
