#!/usr/bin/env bash
# SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
# SPDX-License-Identifier: MIT
#
# Reference runs: pion/sctp next to kernel TCP (Reno, CUBIC, BBR) and quic-go on
# the same paths and workloads, plus two-flow fairness on a shared bottleneck.
# Uses the netns from netns.sh. Must run as root.
#
#   ref.sh <sctpbench-bin> <out-dir> [N] [scenario-filter-regex]
#
# Single-flow results: <out>/<scenario>/<transport>-<i>.{send,recv,net}.json
# Fairness results:    <out>/<scenario>/<i>.{a,b}.{send,recv}.json + <i>.net.json
# Idle CPU baseline:   <out>/baseline.json (machine-wide busy CPU-s per s, from /proc/stat)
set -euo pipefail

BIN=$1 OUT=$2 N=${3:-3} FILTER=${4:-.}
HERE=$(cd "$(dirname "$0")" && pwd)
IP_A=10.99.0.1 IP_B=10.99.0.2

# Transport labels: sctp | quic | tcp-<cc>. Order rotates every iteration.
TRANSPORTS=(sctp quic tcp-reno tcp-cubic tcp-bbr)

# name | netem profile | workload flags | one-line description (no '|')
SCENARIOS=(
  "clean-bulk|clean|-workload bulk -size 20MB|20 MB, no delay or loss. Per-byte cost: compare system CPU across all transports."
  "rtt50-bulk|rtt50|-workload bulk -size 20MB|20 MB over a 50 ms RTT, no loss. Window growth and flow-control limits."
  "rtt50-loss1-bulk|rtt50-loss1|-workload bulk -size 4MB|4 MB over a 50 ms RTT with 1% random loss each way. Loss recovery and congestion response."
  "burst-bulk|burst2|-workload bulk -size 2MB|2 MB over a 50 ms RTT with bursty (~2%) loss each way. Recovery from loss bursts."
  "bw10-q1bdp-bulk|bw10-q1bdp|-workload bulk -size 10MB|10 MB through a 10 Mbit/s bottleneck with a 1-BDP tail-drop queue. Link utilization and queueing delay."
  "reorder-bulk|reorder|-workload bulk -size 1MB|1 MB at 50 ms RTT with +-2 ms jitter that reorders packets, no loss. Spurious retransmissions."
  "rtt50-small|rtt50|-workload small -msgsize 100 -rate 500 -duration 10s|100-byte messages at 500/s for 10 s over a 50 ms RTT. Per-message latency and overhead."
  "tail-burst|rtt50-loss2d|-workload burst -burst 4 -bursts 200|200 request/response bursts of 4 messages, 2% random loss on the data path. Tail-loss recovery: compare burst time p99/max."
)

# Two flows started together through one bottleneck for FAIR_SECONDS.
# name | profile | flow a | flow b | description
FAIR_SECONDS=${FAIR_SECONDS:-30}
FAIR=(
  "fair-cubic-cubic|bw10-q1bdp|tcp-cubic|tcp-cubic|Control: two TCP CUBIC flows share a 10 Mbit/s, 1-BDP bottleneck."
  "fair-sctp-sctp|bw10-q1bdp|sctp|sctp|Two pion/sctp flows share a 10 Mbit/s, 1-BDP bottleneck."
  "fair-sctp-reno|bw10-q1bdp|sctp|tcp-reno|pion/sctp vs TCP Reno (same algorithm family) on a 10 Mbit/s, 1-BDP bottleneck."
  "fair-sctp-cubic|bw10-q1bdp|sctp|tcp-cubic|pion/sctp vs TCP CUBIC (Linux default) on a 10 Mbit/s, 1-BDP bottleneck."
  "fair-sctp-quic|bw10-q1bdp|sctp|quic|pion/sctp vs quic-go (NewReno) on a 10 Mbit/s, 1-BDP bottleneck."
)

tflags() { # label -> sctpbench flags
  case "$1" in
    sctp) echo "-transport sctp" ;;
    quic) echo "-transport quic" ;;
    tcp-*) echo "-transport tcp -cc ${1#tcp-}" ;;
  esac
}

net_json() { # out d0 sb0 [prof]
  printf '{"data_path_drops": %d, "socket_drops": %d, "bottleneck_mbps": %s}\n' \
    $(( $("$HERE/netns.sh" drops) - $2 )) $(( $("$HERE/netns.sh" sockdrops ns-b) - $3 )) "$BOTTLENECK" > "$1"
}

one_run() { # label dir i flags...
  local label=$1 dir=$2 i=$3; shift 3
  local p="$dir/$label-$i" tf d0 sb0
  tf=$(tflags "$label")
  "$HERE/netns.sh" flushtcp
  d0=$("$HERE/netns.sh" drops); sb0=$("$HERE/netns.sh" sockdrops ns-b)
  # shellcheck disable=SC2086
  ip netns exec ns-b "$BIN" -role recv $tf -local $IP_B:5000 -remote $IP_A:5000 -out "$p.recv.json" "$@" 2>>"$p.log" &
  local rpid=$!
  sleep 0.2
  # shellcheck disable=SC2086
  ip netns exec ns-a "$BIN" -role send $tf -local $IP_A:5000 -remote $IP_B:5000 -out "$p.send.json" "$@" 2>>"$p.log" || true
  wait "$rpid" || true
  net_json "$p.net.json" "$d0" "$sb0"
  [[ -s "$p.log" ]] || rm -f "$p.log"
}

fair_run() { # dir i label-a label-b
  local dir=$1 i=$2 pids=() d0 sb0 k=0
  "$HERE/netns.sh" flushtcp
  d0=$("$HERE/netns.sh" drops); sb0=$("$HERE/netns.sh" sockdrops ns-b)
  for flow in "a $3 5000" "b $4 5001"; do
    read -r f label port <<<"$flow"
    local p="$dir/$i.$f" tf; tf=$(tflags "$label")
    # shellcheck disable=SC2086
    ip netns exec ns-b "$BIN" -role recv $tf -local $IP_B:$port -remote $IP_A:$port \
      -workload stream -duration "${FAIR_SECONDS}s" -out "$p.recv.json" 2>>"$p.log" &
  done
  sleep 0.3
  for flow in "a $3 5000" "b $4 5001"; do
    read -r f label port <<<"$flow"
    local p="$dir/$i.$f" tf; tf=$(tflags "$label")
    # shellcheck disable=SC2086
    ip netns exec ns-a "$BIN" -role send $tf -local $IP_A:$port -remote $IP_B:$port \
      -workload stream -duration "${FAIR_SECONDS}s" -out "$p.send.json" 2>>"$p.log" &
    pids+=($!)
  done
  wait || true
  net_json "$dir/$i.net.json" "$d0" "$sb0"
  for f in a b; do [[ -s "$dir/$i.$f.log" ]] || rm -f "$dir/$i.$f.log"; done
}

# "<monotonic-ish wall s> <idle+iowait+steal ticks> <ncpu>", as in sctpbench's sysSnap
# (busy = ncpu x wall - idle: tick-sampled user/system fields undercount short wake-ups).
proc_cpu() { echo "$(date +%s.%N) $(awk '/^cpu /{i=$5+$6+$9} /^cpu[0-9]/{n++} END{print i, n}' /proc/stat)"; }

# Idle baseline: the report subtracts rate x window from each run's system CPU,
# so background daemons and idle waits inside the window (e.g. SCTP's linger) don't count.
mkdir -p "$OUT"
c0=$(proc_cpu); sleep "${IDLE_SECONDS:-5}"; c1=$(proc_cpu)
awk -v a="$c0" -v b="$c1" 'BEGIN{split(a, x, " "); split(b, y, " "); t = y[1] - x[1]
  printf "{\"idle_busy_cpu_per_s\": %.4f, \"seconds\": %.2f, \"cpus\": %d}\n", (x[3] * t - (y[2] - x[2]) / 100) / t, t, x[3]}' \
  > "$OUT/baseline.json"
echo "idle baseline: $(cat "$OUT/baseline.json")"

for sc in "${SCENARIOS[@]}"; do
  IFS='|' read -r name prof flags desc <<<"$sc"
  [[ "$name" =~ $FILTER ]] || continue
  dir="$OUT/$name"; mkdir -p "$dir"
  echo "$desc" > "$dir/about.txt"
  "$HERE/netns.sh" profile "$prof"
  BOTTLENECK=$("$HERE/netns.sh" bottleneck "$prof")
  start=$(date +%s)
  for ((i = 1; i <= N; i++)); do
    n=${#TRANSPORTS[@]}
    for ((k = 0; k < n; k++)); do
      label=${TRANSPORTS[$(( (k + i - 1) % n ))]}
      # shellcheck disable=SC2086
      one_run "$label" "$dir" "$i" $flags
    done
  done
  echo "$name: $(( N * ${#TRANSPORTS[@]} )) runs in $(( $(date +%s) - start ))s"
done

for sc in "${FAIR[@]}"; do
  IFS='|' read -r name prof fa fb desc <<<"$sc"
  [[ "$name" =~ $FILTER ]] || continue
  dir="$OUT/$name"; mkdir -p "$dir"
  echo "$desc" > "$dir/about.txt"
  printf '{"a": "%s", "b": "%s", "seconds": %d}\n' "$fa" "$fb" "$FAIR_SECONDS" > "$dir/flows.json"
  "$HERE/netns.sh" profile "$prof"
  BOTTLENECK=$("$HERE/netns.sh" bottleneck "$prof")
  start=$(date +%s)
  for ((i = 1; i <= N; i++)); do
    fair_run "$dir" "$i" "$fa" "$fb"
  done
  echo "$name: $N runs in $(( $(date +%s) - start ))s"
done
chmod -R a+rX "$OUT"
