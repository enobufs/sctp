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
#   netns.sh drops              packets dropped on the data path so far
#   netns.sh bottleneck <name>  bottleneck rate of a profile in Mbit/s (0 = none)
#   netns.sh down               delete everything
set -euo pipefail

NS_A=ns-a NS_B=ns-b
IF_A=veth-a IF_B=veth-b
IP_A=10.99.0.1 IP_B=10.99.0.2

# Profile -> root qdisc spec for each direction: "<ns-a egress (data)>|<ns-b egress (SACKs)>".
# "none" leaves the device with its default qdisc. netem "limit" is raised so the
# netem queue itself never becomes the bottleneck.
qdisc_specs() {
  case "$1" in
    clean)       echo "none|none" ;;
    rtt50)       q="netem delay 25ms limit 100000"; echo "$q|$q" ;;
    rtt50-loss1) q="netem delay 25ms loss random 1% limit 100000"; echo "$q|$q" ;;
    # Gilbert-Elliott: p=0.6% good->bad, r=30% bad->good, 100% loss in bad.
    # Stationary loss = p/(p+r) ~= 2%, mean burst ~3.3 packets.
    burst2)      q="netem delay 25ms loss gemodel 0.6% 30% 100% 0% limit 100000"; echo "$q|$q" ;;
    # Bottleneck: 10 Mbit/s with a 1-BDP tail-drop FIFO on the data path, and the
    # whole 50 ms RTT on the return path so the delay line never sits in the
    # bottleneck queue. BDP = 10 Mbit/s * 50 ms = 62500 B (~42 full packets).
    # tbf drops arriving packets once `limit` bytes are queued (tail drop).
    bw10-q1bdp)  echo "tbf rate 10mbit burst 5000 limit 62500|netem delay 50ms limit 100000" ;;
    *) echo "unknown profile: $1" >&2; return 1 ;;
  esac
}

# Bottleneck rate in Mbit/s for a profile (0 = none); used for utilization.
bottleneck_mbps() {
  case "$1" in
    bw10-*) echo 10 ;;
    *) echo 0 ;;
  esac
}

profile() {
  local specs a b
  specs=$(qdisc_specs "$1")
  a=${specs%%|*} b=${specs#*|}
  for side in "$NS_A $IF_A $a" "$NS_B $IF_B $b"; do
    read -r ns ifc spec <<<"$side"
    tc -n "$ns" qdisc del dev "$ifc" root 2>/dev/null || true
    if [[ "$spec" != none ]]; then
      # shellcheck disable=SC2086
      tc -n "$ns" qdisc add dev "$ifc" root $spec
    fi
  done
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

# Total packets dropped by the qdisc(s) on the data path (ns-a egress).
# Counts netem-injected loss as well as tail drops.
drops() {
  tc -s -n "$NS_A" qdisc show dev "$IF_A" | awk '/dropped/ {gsub(",", ""); for (i = 1; i <= NF; i++) if ($i == "(dropped") s += $(i + 1)} END {print s + 0}'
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
  up|down|show|drops) "$cmd" ;;
  profile) profile "$1" ;;
  bottleneck) bottleneck_mbps "$1" ;;
  *) sed -n '2,16p' "$0"; exit 2 ;;
esac
