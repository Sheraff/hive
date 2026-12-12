#!/bin/bash
# Local substitute for the builds, update, rollback and resume. No GitHub account.
set -euo pipefail
cd "$(dirname "$0")"
source ../vm/harness.sh
tar -cf - Containerfile server.py | "$vm" ssh 'tar -C /root/example -xf -'
"$vm" ssh 'cd /root/example && bash -seu' <<'GUEST'
test -f /run/hive-example-guest
mkdir zones
bash vm/prepare.sh
repo=203.0.113.2/demo
image=$repo:main
first=$(printf 'a%.0s' {1..40})
second=$(printf 'b%.0s' {1..40})
third=$(printf 'c%.0s' {1..40})
fourth=$(printf 'd%.0s' {1..40})
publish() {
    podman build -q --no-cache --label "org.opencontainers.image.revision=$1" --build-arg REVISION="$1" -t "$image" .
    if [[ $1 == "$second" ]]; then
        # A registry index can wrap just one platform. Its digest differs
        # from the child manifest's, even on this single-architecture host.
        podman manifest create localhost/demo-index
        podman manifest add localhost/demo-index "containers-storage:$image"
        podman manifest push -q --all --format oci localhost/demo-index "docker://$repo:$1"
        podman manifest push -q --all --format oci --digestfile "/tmp/$1.digest" localhost/demo-index "docker://$image"
    else
        podman push -q "$image" "$repo:$1"
        podman push -q --digestfile "/tmp/$1.digest" "$image"
    fi
}
owner() { runuser -u owner -- hive "$@"; }
verify() {
    owner wait --app demo --revision "$1" --digest "$(cat "/tmp/$1.digest")" --timeout 15s
    owner diagnose --app demo --path /
    answer=$(ip netns exec tail curl -fsS --max-time 8 \
        --resolve demo.home.example.com:443:100.64.0.2 https://demo.home.example.com/)
    echo "$answer"
    test "$answer" = "Running $1"
}
publish "$first"
chown -R owner:owner /srv/hive
/root/hive setup --owner owner --config /srv/hive
echo 'private = home.example.com' >> /etc/hive/hive.conf
owner new --app demo --zone apps --image "$image" --port 8080 --host demo.home.example.com --private
owner validate
owner apply --all --dry-run
owner apply --all
verify "$first"
digest=$(cat "/tmp/$first.digest")
[[ $digest =~ ^sha256:[0-9a-f]{64}$ ]]
owner wait --app demo --digest "$digest" --timeout 10s --json | grep -F '"matched": true'
publish "$second"
owner release update --zone apps --json
verify "$second"
owner history --app demo --json | grep -F "$second"

# A functional regression can pass startup. Restore the first build
# without the registry and keep that same rollback target on a lost reply.
systemctl stop hive-test-registry.service
owner release rollback --app demo --release-digest "$digest"
owner release rollback --app demo --release-digest "$digest"
owner wait --app demo --release-digest "$digest" --timeout 15s
verify "$first"
owner release status --app demo --json | grep -F '"held": true'
systemctl start hive-test-registry.service
owner release resume --app demo
owner release update --zone apps --json | grep -F '"outcome": "rejected"'
verify "$first"

# A different publication can now deploy. A failed trial would be
# restored automatically only on a signal or automatic sweep.
publish "$third"
systemctl start hive-update.service
verify "$third"
owner release update --app demo --dry-run --json | grep -F '"only": true'
publish "$fourth"
owner release update --app demo
verify "$fourth"
owner check
GUEST
