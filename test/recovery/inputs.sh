#!/bin/bash
# Capture two cold points on machine A, discard it, then recover the older
# point on blank, offline machines: B1 refuses bad inputs and stays held
# through an interrupted import and a reboot; B2 imports, reboots held,
# fails one release halfway and retries it, checks the data, rolls back,
# reboots and captures again.
# See inputs.md.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
vm=test/vm/vm.sh
# Scratch on disk, never in a small tmpfs: the point is several hundred MB.
scratch=${HIVE_RECOVERY_SCRATCH:-${XDG_CACHE_HOME:-$HOME/.cache}}
mkdir -p "$scratch"
tmp=$(mktemp -d "$scratch/hive-inputs.XXXXXXXX")
export HIVE_VM_NAME="inputs-$$"
export GOTMPDIR=${GOTMPDIR:-$tmp}
keep=${HIVE_RECOVERY_KEEP:-}  # optional empty directory for the handed-off files
cleanup() {
    "$vm" stop || true
    rm -rf -- "$tmp"
}
trap cleanup EXIT
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$tmp/candidate" .
sha256sum "$tmp/candidate"
files=(point.tar p2-manifest.json external.tar secrets.tar expect.json)

start() {
    "$vm" start
    "$vm" ssh 'mkdir /root/drill && touch /run/hive-recovery-guest /root/drill/disposable'
    "$vm" push "$tmp/candidate" /root/drill/candidate
    "$vm" push test/recovery/inputs.py /root/drill/inputs.py
    "$vm" push testdata/vm/Caddyfile /root/drill/Caddyfile
    "$vm" push test/vm/in-zone /usr/local/bin/in-zone
    "$vm" ssh 'chmod 755 /root/drill/candidate /usr/local/bin/in-zone'
}
drill() {
    if ! "$vm" ssh "cd /root/drill && python3 -u inputs.py $1"; then
        "$vm" ssh 'journalctl -b -u hive.service -n 25 --no-pager' >&2 || true
        return 1
    fi
}
receive() {
    "$vm" ssh 'mkdir /root/drill/in'
    for name in "${files[@]}" SHA256SUMS; do
        "$vm" push "$tmp/$name" "/root/drill/in/$name"
    done
    "$vm" ssh 'cd /root/drill/in && sha256sum --check --strict SHA256SUMS'
}
reboot() {
    local boot after=''
    boot=$("$vm" ssh 'cat /proc/sys/kernel/random/boot_id')
    "$vm" ssh 'systemctl reboot' || true
    for _ in {1..30}; do
        sleep 3
        "$vm" wait 180
        after=$("$vm" ssh 'cat /proc/sys/kernel/random/boot_id') || continue
        if [[ -n "$after" && "$after" != "$boot" ]]; then break; fi
    done
    [[ -n "$after" && "$after" != "$boot" ]]
    echo "rebooted $boot -> $after"
}

start
drill source
"$vm" ssh "cd /root/drill/out && sha256sum ${files[*]}" > "$tmp/SHA256SUMS"
for name in "${files[@]}"; do
    "$vm" ssh "cat /root/drill/out/$name" > "$tmp/$name"
done
"$vm" stop
(cd "$tmp" && sha256sum --check --strict SHA256SUMS)
if [[ -n $keep ]]; then
    cp -- "$tmp/SHA256SUMS" "$tmp/expect.json" "$tmp/p2-manifest.json" "$keep/"
fi

start
receive
drill hold
reboot
drill hold-reboot
"$vm" stop

start
receive
drill restore
reboot
drill held-reboot
reboot
drill final
