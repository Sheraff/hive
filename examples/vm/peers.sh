#!/bin/bash
# These network namespaces model ingress addresses. No connection to a
# real tailnet, router, DNS provider or ACME service is involved.
set -euo pipefail
peer() {
    local ns=$1 dev=$2 subnet=$3
    ip netns add "$ns"
    ip link add "$dev" type veth peer name eth0 netns "$ns"
    ip addr add "$subnet.2/24" dev "$dev"
    ip link set "$dev" up
    ip -n "$ns" addr add "$subnet.3/24" dev eth0
    ip -n "$ns" link set eth0 up
    ip -n "$ns" link set lo up
    ip -n "$ns" route add default via "$subnet.2"
}
nft -f /root/example/vm/incoming.nft
peer tail tailscale0 100.64.0
peer lan lan-test 192.168.77
peer outside wan-test 198.51.100
