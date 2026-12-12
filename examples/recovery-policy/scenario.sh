#!/bin/bash
# Called only by test-vm.sh, inside its guest. No real application data.
set -Eeuo pipefail
test -f /run/hive-example-guest
owner() { runuser -u owner -- hive "$@"; }
publish() {
    test "$(registry build notes "$1")" = "$2"
    registry push notes
}
version() {
    local host="$1.home.example.com" answer
    answer=$(ip netns exec tail curl -fsS --max-time 8 --retry 8 --retry-all-errors --retry-delay 1 \
        --resolve "$host:443:100.64.0.2" "https://$host/version")
    echo "Private site $1 serves $answer (expected $2)"
    test "$answer" = "$2"
}
live_id() { in-zone apps podman container inspect --format '{{.Id}}' "$1"; }
tick() { systemctl start hive-update.service; }
# The second build changes state before it fails readiness. Build one
# cannot read the new schema, so going forward is the safe recovery.
publish_reader() {
    local image=203.0.113.2/reader:latest
    podman build -q -t "$image" -f - reader <<EOF
FROM quay.io/prometheus/busybox:latest
RUN mkdir /www && echo $1 >/www/$2
ENV RELEASE=$1
COPY start.sh /start.sh
CMD ["sh", "/start.sh"]
EOF
    podman push -q "$image"
}
trap 'echo "Failed on line $LINENO"; owner status || true; journalctl -u hive-update.service --no-pager -n 10 || true' ERR
case $1 in
before)
    mkdir zones
    bash vm/prepare.sh
    # Podman reads the build context from a directory when using COPY.
    mkdir reader
    cat >reader/start.sh <<'START'
set -eu
case $RELEASE in
1) test ! -f /state/schema || grep -qx v1 /state/schema
   echo v1 > /state/schema ;;
2) echo v2 > /state/schema ;;
3) grep -qx v2 /state/schema ;;
esac
exec httpd -f -p 8080 -h /www
START
    publish good 1
    publish_reader 1 version
    chown -R owner:owner /srv/hive
    /root/hive setup --owner owner --config /srv/hive
    echo 'private = home.example.com' >> /etc/hive/hive.conf
    owner new --app notes --zone apps --image 203.0.113.2/notes:latest --port 8080 \
        --health /version --host notes.home.example.com --private
    owner new --app reader --zone apps --image 203.0.113.2/reader:latest --port 8080 \
        --health /version --host reader.home.example.com --private --volume /state --updates manual
    # Shorten the startup deadline solely for the drill.
    sed -i 's/^TimeoutStartSec=120$/TimeoutStartSec=24/' /srv/hive/zones/apps/{notes/notes,reader/reader}.container
    owner validate
    owner apply --all --dry-run
    owner apply --all
    version notes 1
    version reader 1
    reader=$(live_id reader)

    publish broken 2
    publish_reader 2 missing
    if owner release update --zone apps >/tmp/first 2>&1; then exit 1; fi
    grep -Fx 'RESTORED   apps/notes   Startup failed. Hive restored the verified image.' /tmp/first
    notes=$(live_id notes)
    tick
    test "$notes" = "$(live_id notes)"
    test "$reader" = "$(live_id reader)"
    version notes 1
    version reader 1

    publish good 3
    tick
    version notes 3
    test "$reader" = "$(live_id reader)"
    systemctl stop hive-test-registry.service
    owner release status --app notes --json | sed -n 's/.*"previousDigest": "\([^"]*\)".*/\1/p' >/root/notes-target
    test -s /root/notes-target
    owner release rollback --app notes --release-digest "$(cat /root/notes-target)"
    version notes 1
    systemctl start hive-test-registry.service
    curl -fsS --retry 5 --retry-connrefused https://203.0.113.2/v2/
    if owner release update --app reader >/tmp/manual 2>&1; then exit 1; fi
    grep -F 'Recovery required' /tmp/manual
    owner status --app reader --json | grep -F '"recoveryRequired": true'
    ;;
after)
    # The unrelated app comes back held. Reader has no authority to
    # select the old build or rerun the migration by itself.
    version notes 1
    owner wait --app notes --release-digest "$(cat /root/notes-target)" --timeout 90s
    owner release status --app notes --json | grep -F '"held": true'
    owner status --app reader --json | grep -F '"recoveryRequired": true'
    if in-zone apps systemctl --user is-active --quiet reader.service; then exit 1; fi
    owner release resume --app notes
    tick
    version notes 1
    publish good 4
    publish_reader 3 version
    tick
    version notes 4
    if in-zone apps systemctl --user is-active --quiet reader.service; then exit 1; fi
    owner release replace --app reader
    version reader 3
    test "$(owner shell --app reader -- cat /state/schema </dev/null)" = v2
    owner history --app notes
    owner history --app reader
    owner check
    echo 'PASS: rejected builds, held rollback and manual migration recovery'
    ;;
*) exit 2 ;;
esac
