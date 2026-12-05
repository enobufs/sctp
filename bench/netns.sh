#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
# SPDX-License-Identifier: MIT
#
# Two endpoint namespaces joined through an IP router namespace, impaired with
# tc/netem/tbf on the router's egress ports.
#
#   ns-a (10.99.0.1) veth-a <--> veth-ra [ns-r, ip_forward] veth-rb <--> veth-b (10.99.0.2) ns-b
#
# The data path (a -> b) is shaped on veth-rb's egress, the return path on
# veth-ra's egress. The router must route, not bridge: a packet keeps its sending
# socket across veth, and only IP input (ip_rcv_core) orphans it. Otherwise kernel
# TCP counts packets sitting in the bottleneck queue against TCP Small Queues and
# keeps just ~2 of them there, never filling the queue: zero loss, frozen cwnd.
# /32 routes and static neighbours keep both hosts on 10.99.0.x. Requires root.
#
#   netns.sh up                 create namespaces, veths and routes
#   netns.sh profile <name>     apply a named netem profile to both directions
#   netns.sh show               print qdiscs
#   netns.sh drops              packets dropped on the data path so far
#   netns.sh flushtcp           clear cached TCP metrics in both endpoints
#   netns.sh bottleneck <name>  bottleneck rate of a profile in Mbit/s (0 = none)
#   netns.sh down               delete everything
set -euo pipefail

NS_A=ns-a NS_B=ns-b NS_R=ns-r
IF_A=veth-a IF_B=veth-b
# Router ports: RIF_B faces ns-b (data path egress), RIF_A faces ns-a (return path egress).
RIF_A=veth-ra RIF_B=veth-rb
IP_A=10.99.0.1 IP_B=10.99.0.2

# Profile -> root qdisc spec for each direction: "<data path a->b>|<return path b->a (SACKs/ACKs)>".
# "none" leaves the device with its default qdisc. netem "limit" is raised so the
# netem queue itself never becomes the bottleneck.
qdisc_specs() {
  case "$1" in
    clean)       echo "none|none" ;;
    rtt50)       q="netem delay 25ms limit 100000"; echo "$q|$q" ;;
    rtt50-loss1) q="netem delay 25ms loss random 1% limit 100000"; echo "$q|$q" ;;
    # 2% random loss on the data path only, so losses hit data and not the replies.
    rtt50-loss2d) echo "netem delay 25ms loss random 2% limit 100000|netem delay 25ms limit 100000" ;;
    # Gilbert-Elliott: p=0.6% good->bad, r=30% bad->good, 100% loss in bad.
    # Stationary loss = p/(p+r) ~= 2%, mean burst ~3.3 packets.
    burst2)      q="netem delay 25ms loss gemodel 0.6% 30% 100% 0% limit 100000"; echo "$q|$q" ;;
    # Bottleneck: 10 Mbit/s with a 1-BDP tail-drop FIFO on the data path, and the
    # whole 50 ms RTT on the return path so the delay line never sits in the
    # bottleneck queue. BDP = 10 Mbit/s * 50 ms = 62500 B (~51 packets of 1228 B).
    # tbf drops arriving packets once `limit` bytes are queued (tail drop).
    bw10-q1bdp)  echo "tbf rate 10mbit burst 5000 limit 62500|netem delay 50ms limit 100000" ;;
    # Reordering without loss: +-2 ms uniform jitter on the data path. netem's
    # time-ordered queue releases packets by their jittered send time, so
    # neighbours swap by up to ~4 ms (dozens of packets at ~80 Mbps). A 3-SACK
    # threshold sees that as loss; RACK's reordering window (>= minRTT/4) should not.
    reorder)     echo "netem delay 25ms 2ms limit 100000|netem delay 25ms limit 100000" ;;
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
  for side in "$NS_R $RIF_B $a" "$NS_R $RIF_A $b"; do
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
  ip netns add "$NS_R"
  for side in "$NS_A $IF_A $RIF_A" "$NS_B $IF_B $RIF_B"; do
    read -r ns ifc rif <<<"$side"
    ip link add "$ifc" netns "$ns" type veth peer name "$rif" netns "$NS_R"
    ip -n "$ns" link set "$ifc" mtu 1500 up
    ip -n "$ns" link set lo up
    ip -n "$NS_R" link set "$rif" mtu 1500 up
  done
  mac() { ip -n "$1" -o link show "$2" | sed -E 's/.*link\/ether ([0-9a-f:]+).*/\1/'; }
  # Endpoints: own /32, the peer via the router's port (static neighbour, no ARP).
  for side in "$NS_A $IF_A $IP_A $IP_B $RIF_A" "$NS_B $IF_B $IP_B $IP_A $RIF_B"; do
    read -r ns ifc ip peer rif <<<"$side"
    ip -n "$ns" addr add "$ip/32" dev "$ifc"
    ip -n "$ns" route add "$peer/32" dev "$ifc"
    ip -n "$ns" neigh add "$peer" lladdr "$(mac "$NS_R" "$rif")" dev "$ifc" nud permanent
  done
  # Router: forward between the ports, no redirects, no reverse-path filtering.
  ip netns exec "$NS_R" sysctl -qw net.ipv4.ip_forward=1 net.ipv4.conf.all.rp_filter=0 \
    net.ipv4.conf.default.rp_filter=0 net.ipv4.conf.all.send_redirects=0
  for side in "$RIF_A $IP_A $NS_A $IF_A" "$RIF_B $IP_B $NS_B $IF_B"; do
    read -r rif ip ns ifc <<<"$side"
    ip netns exec "$NS_R" sysctl -qw "net.ipv4.conf.$rif.rp_filter=0"
    ip -n "$NS_R" route add "$ip/32" dev "$rif"
    ip -n "$NS_R" neigh add "$ip" lladdr "$(mac "$ns" "$ifc")" dev "$rif" nud permanent
  done
  # Offloads must be off: with TSO/GSO, kernel TCP and quic-go (UDP GSO) hand the
  # path 64 KB super-packets that netem drops, delays and queues as one unit, so
  # "1% loss" would hit them ~40x less often than per-packet SCTP.
  command -v ethtool >/dev/null || { echo "netns.sh: ethtool is required (offloads must be off)" >&2; exit 1; }
  for side in "$NS_A $IF_A" "$NS_B $IF_B" "$NS_R $RIF_A" "$NS_R $RIF_B"; do
    read -r ns ifc <<<"$side"
    ip netns exec "$ns" ethtool -K "$ifc" gro off gso off tso off tx-udp-segmentation off >/dev/null 2>&1 || true
    if ip netns exec "$ns" ethtool -k "$ifc" | grep -E '^(tcp-segmentation-offload|generic-segmentation-offload|generic-receive-offload|tx-udp-segmentation): on' >&2; then
      echo "netns.sh: could not disable offloads on $ns/$ifc" >&2; exit 1
    fi
  done
  for ns in "$NS_A" "$NS_B"; do
    # TCP reference runs: don't carry cwnd/ssthresh over from one run to the next.
    ip netns exec "$ns" sysctl -qw net.ipv4.tcp_no_metrics_save=1 2>/dev/null || true
  done
  modprobe -q tcp_bbr 2>/dev/null || true
  # Generous socket buffers so the kernel is not the limit: sctpbench asks for 4 MiB.
  # net.core.{r,w}mem_max is global on most kernels (the per-netns write fails
  # silently), and the 212992 default caps the request, so the receiver's UDP socket
  # overflows at tens of Mbit/s. Those drops are counted by sockdrops below.
  sysctl -qw net.core.rmem_max=8388608 net.core.wmem_max=8388608 || true
  for ns in "$NS_A" "$NS_B"; do
    ip netns exec "$ns" sysctl -qw net.core.rmem_max=8388608 net.core.wmem_max=8388608 2>/dev/null || true
  done
  ip netns exec "$NS_A" ping -c1 -W2 "$IP_B" >/dev/null
  echo "netns up: $NS_A($IP_A) <-> $NS_R(router) <-> $NS_B($IP_B)"
}

# Total packets dropped by the qdisc(s) on the data path (router egress towards ns-b).
# Counts netem-injected loss as well as tail drops.
# sockdrops <ns>: UDP datagrams the kernel dropped because the receiving socket's
# buffer was full (Udp RcvbufErrors, per namespace). tc never sees these.
sockdrops() {
  ip netns exec "$1" awk '/^Udp:/ { if (hdr) { for (i = 2; i <= NF; i++) if (name[i] == "RcvbufErrors") print $i } else { hdr = 1; for (i = 2; i <= NF; i++) name[i] = $i } }' /proc/net/snmp
}

drops() {
  tc -s -n "$NS_R" qdisc show dev "$RIF_B" | awk '/dropped/ {gsub(",", ""); for (i = 1; i <= NF; i++) if ($i == "(dropped") s += $(i + 1)} END {print s + 0}'
}

show() {
  for side in "$NS_R $RIF_B" "$NS_R $RIF_A"; do
    read -r ns ifc <<<"$side"
    echo "== $ns/$ifc"; tc -n "$ns" -s qdisc show dev "$ifc"
  done
}

down() {
  ip netns del "$NS_A" 2>/dev/null || true
  ip netns del "$NS_B" 2>/dev/null || true
  ip netns del "$NS_R" 2>/dev/null || true
}

# Forget TCP metrics between runs (belt and braces with tcp_no_metrics_save).
flushtcp() {
  ip -n "$NS_A" tcp_metrics flush all 2>/dev/null || true
  ip -n "$NS_B" tcp_metrics flush all 2>/dev/null || true
}

cmd=${1:-}; shift || true
case "$cmd" in
  up|down|show|drops|flushtcp) "$cmd" ;;
  profile) profile "$1" ;;
  bottleneck) bottleneck_mbps "$1" ;;
  sockdrops) sockdrops "${1:-$NS_B}" ;;
  *) sed -n '2,23p' "$0"; exit 2 ;;
esac
