#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
# SPDX-License-Identifier: MIT
#
# Two network namespaces joined by a veth pair, impaired with tc/netem.
#
#   ns-a (10.99.0.1, veth-a) <==== veth, MTU 1500 ====> (10.99.0.2, veth-b) ns-b
#
# netem is applied on each veth's egress, so each direction is shaped
# independently (no ifb needed). Requires root (CAP_NET_ADMIN) on Linux.
#
#   netns.sh up                 create namespaces and veth
#   netns.sh profile <name>     apply a named netem profile to both directions
#   netns.sh show               print qdiscs
#   netns.sh down               delete everything
set -euo pipefail

NS_A=ns-a NS_B=ns-b
IF_A=veth-a IF_B=veth-b
IP_A=10.99.0.1 IP_B=10.99.0.2

# Profile -> netem arguments for each direction. "none" removes netem.
# "limit" is raised so the netem queue itself never becomes the bottleneck.
netem_args() {
  case "$1" in
    clean)       echo "none" ;;
    rtt50)       echo "delay 25ms limit 100000" ;;
    rtt50-loss1) echo "delay 25ms loss random 1% limit 100000" ;;
    # Gilbert-Elliott: p=0.6% good->bad, r=30% bad->good, 100% loss in bad.
    # Stationary loss = p/(p+r) ~= 2%, mean burst ~3.3 packets.
    burst2)      echo "delay 25ms loss gemodel 0.6% 30% 100% 0% limit 100000" ;;
    *) echo "unknown profile: $1" >&2; return 1 ;;
  esac
}

up() {
  down 2>/dev/null || true
  ip netns add "$NS_A"
  ip netns add "$NS_B"
  ip link add "$IF_A" type veth peer name "$IF_B"
  ip link set "$IF_A" netns "$NS_A"
  ip link set "$IF_B" netns "$NS_B"
  for side in "A $NS_A $IF_A $IP_A" "B $NS_B $IF_B $IP_B"; do
    read -r _ ns ifc ip <<<"$side"
    ip -n "$ns" addr add "$ip/24" dev "$ifc"
    ip -n "$ns" link set "$ifc" mtu 1500 up
    ip -n "$ns" link set lo up
    # Offloads would hand the stack >MTU super-packets and skew results.
    if command -v ethtool >/dev/null; then
      ip netns exec "$ns" ethtool -K "$ifc" gro off gso off tso off >/dev/null 2>&1 || true
    fi
    # Generous socket buffers so the kernel is not the limit.
    ip netns exec "$ns" sysctl -qw net.core.rmem_max=8388608 net.core.wmem_max=8388608 2>/dev/null || true
  done
  ip netns exec "$NS_A" ping -c1 -W2 "$IP_B" >/dev/null
  echo "netns up: $NS_A($IP_A) <-> $NS_B($IP_B)"
}

profile() {
  local args
  args=$(netem_args "$1")
  for side in "$NS_A $IF_A" "$NS_B $IF_B"; do
    read -r ns ifc <<<"$side"
    tc -n "$ns" qdisc del dev "$ifc" root 2>/dev/null || true
    if [[ "$args" != none ]]; then
      # shellcheck disable=SC2086
      tc -n "$ns" qdisc add dev "$ifc" root netem $args
    fi
  done
}

show() {
  for side in "$NS_A $IF_A" "$NS_B $IF_B"; do
    read -r ns ifc <<<"$side"
    echo "== $ns/$ifc"; tc -n "$ns" -s qdisc show dev "$ifc"
  done
}

down() {
  ip netns del "$NS_A" 2>/dev/null || true
  ip netns del "$NS_B" 2>/dev/null || true
}

cmd=${1:-}; shift || true
case "$cmd" in
  up|down|show) "$cmd" ;;
  profile) profile "$1" ;;
  *) sed -n '2,16p' "$0"; exit 2 ;;
esac
