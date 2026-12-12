#!/bin/bash
# Upgrade a synthetic workload, discard the machine, recover on a new one.
set -euo pipefail
umask 077
cd "$(dirname "$0")/../.."
case "${1:-sqlite}" in
    sqlite) script=guest.py; files=(export.tar fixture.key) ;;
    postgres) script=postgres.py; files=(books.dump expected fixture) ;;
    *) echo "usage: $0 [sqlite|postgres]" >&2; exit 2 ;;
esac
if (( $# > 1 )); then echo "usage: $0 [sqlite|postgres]" >&2; exit 2; fi
vm=test/vm/vm.sh
tmp=$(mktemp -d)
export HIVE_VM_NAME="recovery-$$"
trap 'rm -rf -- "$tmp"' EXIT
test/recovery/previous.sh "$tmp"
CGO_ENABLED=0 go build -trimpath -buildvcs=false -o "$tmp/candidate" .
sha256sum "$tmp"/{previous,candidate}
if cmp -s "$tmp/previous" "$tmp/candidate"; then
    echo "Choose a previous binary different from the candidate." >&2
    exit 1
fi

start() {
    "$vm" start
    "$vm" ssh 'mkdir /root/drill && touch /run/hive-recovery-guest'
    "$vm" push "$tmp/candidate" /root/drill/candidate
    "$vm" push test/recovery/guest.py /root/drill/guest.py
    "$vm" push testdata/vm/Caddyfile /root/drill/Caddyfile
    if [[ $script == postgres.py ]]; then
        "$vm" push test/recovery/postgres.py /root/drill/postgres.py
    fi
}

drill() {
    "$vm" ssh "cd /root/drill && python3 -u $script $1"
}

cleanup() {
    "$vm" stop
    rm -rf -- "$tmp"
}
trap cleanup EXIT
start
"$vm" push "$tmp/previous" /root/drill/previous
if [[ $script == guest.py ]]; then
    "$vm" push test/recovery/serve.py /root/drill/serve.py
fi
drill upgrade
"$vm" ssh "cd /root/drill && sha256sum ${files[*]}" > "$tmp/SHA256SUMS"
for name in "${files[@]}"; do
    "$vm" ssh "cat /root/drill/$name" > "$tmp/$name"
done
"$vm" stop
(cd "$tmp" && sha256sum -c SHA256SUMS)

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
if [[ $script == guest.py && ${HIVE_RECOVERY_SCALE:-0} == 1 ]]; then
    drill scale
fi
