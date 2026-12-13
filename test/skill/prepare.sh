#!/bin/bash
# Build the same command line used by Hive, with no machine or daemon.
set -euo pipefail
if [[ $# != 2 || ( $1 != press && $1 != private && $1 != repair && $1 != library && $1 != revoke && $1 != bridge && $1 != reading && $1 != release ) ]]; then
    echo "usage: $0 press|private|repair|library|revoke|bridge|reading|release <guide.md>" >&2
    exit 2
fi
guide=$(realpath "$2")
cd "$(dirname "$0")/../.."
work=$(mktemp -d /tmp/hive-skill.XXXXXXXX)
trap 'rm -rf -- "$work"' EXIT
cp "$guide" "$work/guide.md"
mkdir -p "$work/config/zones"
cp testdata/basic/Caddyfile "$work/config/"
cp -r testdata/basic/zones/shared "$work/config/zones/"
if [[ $1 == repair || $1 == release ]]; then
    clock=$work/config/zones/shared/demo-clock
    sed -i '/^Image=/a HealthCmd=wget -q -O /dev/null http://127.0.0.1:3000/' "$clock/demo-clock.container"
    cat >> "$clock/demo-clock.container" <<'GATE'

[Service]
Restart=on-failure
TimeoutStartSec=120
ExecStartPost=/usr/bin/podman wait --condition=healthy %N
ExecStartPost=/usr/bin/sleep 5
GATE
    printf '[updates]\npolicy = automatic\n' > "$clock/hive.conf"
fi
if [[ $1 == repair ]]; then
    sed -i 's/127.0.0.1:20001:3000/127.0.0.1:20000:3000/' "$clock/demo-clock.container"
fi
if [[ $1 == library || $1 == revoke ]]; then
    mkdir "$work/config/zones/shared/library"
    cat > "$work/config/zones/shared/library/library.container" <<'UNIT'
[Unit]
Description=Build the home library catalog
[Container]
ContainerName=library
Image=registry.example/team/library:main
User=1000:1000
ReadOnly=true
Volume=library-state:/state
HealthCmd=test -s /state/index
[Install]
WantedBy=default.target
UNIT
    echo '# Keep the offline index settings.' > "$work/config/zones/shared/library/hive.conf"
elif [[ $1 == bridge || $1 == reading || $1 == release ]]; then
    printf '[Network]\n' > "$work/config/zones/shared/zone.network"
    sed -i '/^Image=/a Network=zone.network' "$work/config/zones/shared/demo-graph/demo-graph.container"
fi
if [[ $1 == press ]]; then
    sed -i '/^Image=/a Volume=press-jobs:/archive:ro' "$work/config/zones/shared/demo-clock/demo-clock.container"
elif [[ $1 == reading ]]; then
    sed -i '/^Image=/a Volume=shelf-books:/archive:ro' "$work/config/zones/shared/demo-clock/demo-clock.container"
fi
if [[ ${HIVE_EXERCISE_TRACE:-} == 1 ]]; then
    (umask 077; touch "$work/.exercise-commands")
fi
cat > "$work/hive.conf" <<SETTINGS
config = $work/config
owner = ada
dns = 192.0.2.53
memory = 4G
private = home.example.com
SETTINGS
GOPROXY=off go build -buildvcs=false -o "$work/hive" ./test/skill
if [[ $1 == revoke ]]; then
    (
        cd "$work"
        ./hive --offline --config ./config share --app library '/home/ada/Field Notes' --at /books >/dev/null
        other=config/zones/shared/demo-graph
        sed -i '/^\[Unit\]/a AssertPathIsMountPoint=/var/lib/hive/folders/demo-graph/exports' "$other/demo-graph.container"
        sed -i '/^\[Container\]/a User=1000:1000\nVolume=/var/lib/hive/folders/demo-graph/exports:/public:ro' "$other/demo-graph.container"
        printf '[folders]\nexports = /home/ada/Field Notes/Exports\n' >"$other/hive.conf"
        ./hive --offline --config ./config validate >/dev/null
        if [[ -f .exercise-commands ]]; then
            : > .exercise-commands
        fi
    )
elif [[ $1 == release ]]; then
    (
        cd "$work"
        ./hive --offline --config ./config new --app sparrow --zone shared \
            --zone-network --image registry.example/team/sparrow:main \
            --port 8080 --health /ready >&2
        # Reproduce an unenrolled tagged app from the earlier release.
        sed -i '/^Image=/a AutoUpdate=registry' config/zones/shared/sparrow/sparrow.container
        echo '# Retain this comment when adding the update policy' > config/zones/shared/sparrow/hive.conf
        ./hive --offline --config ./config validate >/dev/null
        if [[ -f .exercise-commands ]]; then
            : > .exercise-commands
        fi
    )
fi
trap - EXIT
echo "$work"
