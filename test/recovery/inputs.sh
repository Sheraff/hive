#!/bin/bash
# Capture two recovery points of a synthetic zone, discard the machine and
# restore the older point on a new one. See inputs.md.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
vm=test/vm/vm.sh
tmp=$(mktemp -d)
export HIVE_VM_NAME="inputs-$$"
keep=${HIVE_RECOVERY_KEEP:-}  # optional empty directory for the store and records
cleanup() {
    "$vm" stop || true
    rm -rf -- "$tmp"
}
trap cleanup EXIT
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$tmp/candidate" .
sha256sum "$tmp/candidate"

start() {
    "$vm" start
    "$vm" ssh 'mkdir /root/drill && touch /run/hive-recovery-guest'
    "$vm" push "$tmp/candidate" /root/drill/candidate
    "$vm" push testdata/vm/Caddyfile /root/drill/Caddyfile
    for f in guest.py postgres.py inputs.py; do
        "$vm" push "test/recovery/$f" "/root/drill/$f"
    done
}
drill() {
    "$vm" ssh "cd /root/drill && python3 -u inputs.py $1"
}

start
"$vm" push test/recovery/serve.py /root/drill/serve.py
drill backup
# The store and the key travel separately, each checked in transit.
files=(store.tar keys.tar)
"$vm" ssh "cd /root/drill && sha256sum ${files[*]}" > "$tmp/SHA256SUMS"
for name in "${files[@]}"; do
    "$vm" ssh "cat /root/drill/$name" > "$tmp/$name"
done
"$vm" stop
(cd "$tmp" && sha256sum -c SHA256SUMS)
if [[ -n $keep ]]; then
    tar -C "$keep" -xf "$tmp/store.tar"
fi

start
for name in "${files[@]}" SHA256SUMS; do
    "$vm" push "$tmp/$name" "/root/drill/$name"
done
"$vm" ssh 'cd /root/drill && sha256sum -c SHA256SUMS'
drill restore
boot=$("$vm" ssh 'cat /proc/sys/kernel/random/boot_id')
"$vm" ssh 'systemctl reboot' || true
for _ in {1..30}; do
    sleep 3
    "$vm" wait 180
    after=$("$vm" ssh 'cat /proc/sys/kernel/random/boot_id') || continue
    if [[ -n "$after" && "$after" != "$boot" ]]; then break; fi
done
[[ -n "$after" && "$after" != "$boot" ]]
drill reboot
