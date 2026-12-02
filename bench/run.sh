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

# name | netem profile | workload flags
# Lossy bulk is 4MB: pion needs ~20-100s for 20MB at 50ms RTT + 1-2% loss (sctp#218).
SCENARIOS=(
  "clean-bulk|clean|-workload bulk -size 20MB"
  "rtt50-bulk|rtt50|-workload bulk -size 20MB"
  "rtt50-loss1-bulk|rtt50-loss1|-workload bulk -size 4MB"
  "burst-bulk|burst2|-workload bulk -size 4MB"
  "bw10-q1bdp-bulk|bw10-q1bdp|-workload bulk -size 10MB"
  "rtt50-small|rtt50|-workload small -msgsize 100 -rate 500 -duration 10s"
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
  sleep 0.2
  ip netns exec ns-a "$bin" -role send -local 10.99.0.1:$PORT -remote 10.99.0.2:$PORT \
    -out "$dir/$rev-$i.send.json" "${sp[@]}" "$@" 2>>"$dir/$rev-$i.log" || true
  wait "$rpid" || true
  printf '{"data_path_drops": %d, "bottleneck_mbps": %s}\n' \
    $(( $("$HERE/netns.sh" drops) - d0 )) "$BOTTLENECK" > "$dir/$rev-$i.net.json"
  [[ -s "$dir/$rev-$i.log" ]] || rm -f "$dir/$rev-$i.log"
}

for sc in "${SCENARIOS[@]}"; do
  IFS='|' read -r name prof flags <<<"$sc"
  [[ "$name" =~ $FILTER ]] || continue
  dir="$OUT/$name"; mkdir -p "$dir"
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
