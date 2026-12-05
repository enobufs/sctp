#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
# SPDX-License-Identifier: MIT
#
# Run every scenario N times per revision, interleaved base/head/head/base/...
# (ABBA order cancels slow drift on shared runners), inside the netns from
# netns.sh. Must run as root.
#
#   run.sh <base-bin> <head-bin> <out-dir> [N] [scenario-filter-regex]
set -euo pipefail

BASE_BIN=$1 HEAD_BIN=$2 OUT=$3 N=${4:-5} FILTER=${5:-.}
HERE=$(cd "$(dirname "$0")" && pwd)
PORT=5000
PROFILE_RUNS=${PROFILE_RUNS:-1} # write pprof files for the first N runs per side

# name | netem profile | workload flags | one-line description (shown in the report; no '|')
# Lossy bulk is 4MB: pion needs ~20-100s for 20MB at 50ms RTT + 1-2% loss (sctp#218).
# Keep descriptions in sync with the per-scenario sections in README.md.
SCENARIOS=(
  "clean-bulk|clean|-workload bulk -size 20MB|20 MB transfer, no delay or loss. Measures per-byte cost: CPU, allocations, packets."
  "rtt50-bulk|rtt50|-workload bulk -size 20MB|20 MB over a 50 ms RTT, no loss. Window-limited: tests rwnd, cwnd growth and flow control."
  "rtt50-loss1-bulk|rtt50-loss1|-workload bulk -size 4MB|4 MB over a 50 ms RTT with 1% random loss each way. Tests loss recovery. Wall-clock is noisy."
  "burst-bulk|burst2|-workload bulk -size 2MB|2 MB over a 50 ms RTT with bursty (~2%) loss each way. Tests recovery from loss bursts. Very noisy."
  "bw10-q1bdp-bulk|bw10-q1bdp|-workload bulk -size 10MB|10 MB through a 10 Mbit/s bottleneck with a small tail-drop queue, 50 ms RTT. Tests congestion control."
  "rtt50-small|rtt50|-workload small -msgsize 100 -rate 500 -duration 10s|100-byte messages at 500/s for 10 s over a 50 ms RTT. Tests per-message latency and overhead."
  # Loss recovery (RACK/TLP) with deterministic drops injected by the sender (-drop, see wire.go).
  "tail-loss|rtt50|-workload burst -burst 4 -bursts 20 -drop tail:4|Request/response bursts of 4 messages; the last packet of every burst is dropped once. Tests tail loss recovery (TLP)."
  # Every 2nd request only: if every message were retransmitted, Karn's rule would leave SRTT unset
  # and PTO would fall back to 1 s.
  "tail1-loss|rtt50|-workload burst -burst 1 -bursts 20 -drop tail:2|Single-message requests; every second one is dropped once. Tests tail loss recovery with one packet in flight (TLP)."
  "head-loss|rtt50|-workload burst -burst 3 -bursts 20 -drop head:3|Bursts of 3 messages; the first packet of every burst is dropped once, so only 2 packets follow it. Tests RACK."
  "lost-rtx-bulk|rtt50|-workload bulk -size 2MB -drop rand:0.01,rtx:0.3|2 MB at 50 ms RTT; 1% of packets and 30% of their first retransmissions dropped (same packets every run). Tests RACK."
  "reorder-bulk|reorder|-workload bulk -size 1MB|1 MB at 50 ms RTT with +-2 ms jitter that reorders packets, no loss. Tests spurious retransmissions (RACK)."
)

one_run() { # rev bin dir i flags...
  local rev=$1 bin=$2 dir=$3 i=$4; shift 4
  local prof=()
  if (( i <= PROFILE_RUNS )); then
    prof=(-cpuprofile "$dir/$rev-$i.%s.cpu.pprof" -memprofile "$dir/$rev-$i.%s.allocs.pprof")
  fi
  local rp=("${prof[@]/\%s/recv}") sp=("${prof[@]/\%s/send}")
  ip netns exec ns-b "$bin" -role recv -local 10.99.0.2:$PORT -remote 10.99.0.1:$PORT \
    -out "$dir/$rev-$i.recv.json" "${rp[@]}" "$@" 2>>"$dir/$rev-$i.log" &
  local rpid=$! d0
  d0=$("$HERE/netns.sh" drops)
  local sb0 sa0; sb0=$("$HERE/netns.sh" sockdrops ns-b); sa0=$("$HERE/netns.sh" sockdrops ns-a)
  sleep 0.2
  ip netns exec ns-a "$bin" -role send -local 10.99.0.1:$PORT -remote 10.99.0.2:$PORT \
    -out "$dir/$rev-$i.send.json" "${sp[@]}" "$@" 2>>"$dir/$rev-$i.log" || true
  wait "$rpid" || true
  # socket_drops: data-path datagrams lost to a full UDP receive buffer in ns-b;
  # return_socket_drops: the same for SACKs arriving in ns-a.
  printf '{"data_path_drops": %d, "socket_drops": %d, "return_socket_drops": %d, "bottleneck_mbps": %s}\n' \
    $(( $("$HERE/netns.sh" drops) - d0 )) \
    $(( $("$HERE/netns.sh" sockdrops ns-b) - sb0 )) $(( $("$HERE/netns.sh" sockdrops ns-a) - sa0 )) \
    "$BOTTLENECK" > "$dir/$rev-$i.net.json"
  [[ -s "$dir/$rev-$i.log" ]] || rm -f "$dir/$rev-$i.log"
}

for sc in "${SCENARIOS[@]}"; do
  IFS='|' read -r name prof flags desc <<<"$sc"
  [[ "$name" =~ $FILTER ]] || continue
  dir="$OUT/$name"; mkdir -p "$dir"
  echo "$desc" > "$dir/about.txt"
  "$HERE/netns.sh" profile "$prof"
  BOTTLENECK=$("$HERE/netns.sh" bottleneck "$prof")
  start=$(date +%s)
  for ((i = 1; i <= N; i++)); do
    order=(base head); (( i % 2 == 0 )) && order=(head base)
    for rev in "${order[@]}"; do
      bin=$BASE_BIN; [[ $rev == head ]] && bin=$HEAD_BIN
      # shellcheck disable=SC2086
      one_run "$rev" "$bin" "$dir" "$i" $flags
    done
  done
  echo "$name: $((2 * N)) runs in $(( $(date +%s) - start ))s"
  "$HERE/netns.sh" show > "$dir/qdisc.txt"
done
chmod -R a+rX "$OUT"
