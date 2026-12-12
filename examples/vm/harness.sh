# Sourced by each example from its directory with set -euo pipefail.
hive=$(realpath "${HIVE_SRC:-../..}")
vm=$hive/test/vm/vm.sh
tmp=$(mktemp -d)
export HIVE_VM_NAME="$(basename "$PWD")-$$"
cleanup() {
    "$vm" stop
    rm -f "$tmp/hive"
    rmdir "$tmp"
}
trap cleanup EXIT
if declare -F build_example_hive >/dev/null; then
    build_example_hive "$hive" "$tmp/hive"
else
    (cd "$hive" && go build -o "$tmp/hive" .)
fi
"$vm" start
"$vm" push "$tmp/hive" /root/hive
"$vm" push "$("$vm" registry)" /usr/local/bin/distribution-registry
for file in registry probe in-zone; do
    "$vm" push "$hive/test/vm/$file" "/usr/local/bin/$file"
done
"$vm" ssh 'mkdir /root/example && touch /run/hive-example-guest'
tar -C .. -cf - vm/{Caddyfile,incoming.nft,peers.sh,prepare.sh} | "$vm" ssh 'tar -C /root/example -xf -'
"$vm" push "$hive/testdata/vm/zones/alpha/web/web.container" /root/example/vm/web.container

reboot_guest() {
    local before after i
    before=$("$vm" ssh 'cat /proc/sys/kernel/random/boot_id')
    "$vm" ssh 'systemctl reboot' || true
    # Wait for the next boot. Root may be able to reconnect briefly during shutdown.
    for i in {1..30}; do
        sleep 3
        "$vm" wait 240
        after=$("$vm" ssh 'cat /proc/sys/kernel/random/boot_id') || continue
        if [[ -n $after && $after != "$before" ]]; then break; fi
    done
    [[ -n $after && $after != "$before" ]]
}
