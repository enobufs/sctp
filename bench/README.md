# bench: pion/sctp under tc/netem

Prototype for [sctp#520](https://github.com/pion/sctp/issues/520). On every PR, `.github/workflows/bench.yml`
builds `sctpbench` from the base and the head revisions and runs both, interleaved, between two
Linux network namespaces joined through a netem-impaired "router" namespace. It then posts a
base-vs-head table. The job only reports. It never fails on a regression.

A separate manual/weekly workflow, `.github/workflows/reference.yml`, runs pion/sctp next to kernel
TCP and quic-go on the same paths: see [Reference: TCP and QUIC](#reference-tcp-and-quic).

- `sctpbench/`: one peer (sender or receiver). pion/sctp runs directly over a connected UDP socket,
  with no DTLS or ICE (`-transport tcp|quic` runs the same workloads over kernel TCP or quic-go). It writes JSON with goodput, completion time, latency percentiles, CPU,
  allocations and wire counters. The wire counters come from parsing SCTP at the `net.Conn`
  boundary: packets, retransmitted TSNs, SACKs and FORWARD-TSNs. It can also write pprof profiles.
- `report/`: aggregates the JSON into Markdown. It shows medians, and Δ only when an exact
  Mann-Whitney U test gives p < 0.05. CV shows the noise.
- `netns.sh`: sets up `ns-a ⇄ ns-r (router) ⇄ ns-b` (MTU 1500, offloads off) and applies the named
  netem/tbf profiles on the router's ports.
- `run.sh`: runs the scenarios × N in ABBA order.
- `ref.sh`: runs the reference scenarios per transport, and the two-flow fairness pairs.

Why it's built this way, its known limitations and what's planned are in [DESIGN.md](DESIGN.md).

This is a separate Go module (`replace github.com/pion/sctp => ../`), so the root module's lint and
tests ignore it. CI copies the head's `bench/` into the base worktree, so the only difference
between the two binaries is pion/sctp.

## Scenarios

| name | data path (ns-a egress) | return path (ns-b egress) | workload |
|---|---|---|---|
| clean-bulk | none | none | 20 MB |
| rtt50-bulk | netem delay 25ms | netem delay 25ms | 20 MB |
| rtt50-loss1-bulk | netem delay 25ms, 1% random loss | same | 4 MB |
| burst-bulk | netem delay 25ms, Gilbert-Elliott ~2% loss | same | 2 MB |
| bw10-q1bdp-bulk | **tbf 10 Mbit/s, 62.5 KB tail-drop FIFO** (1 BDP) | netem delay 50ms | 10 MB |
| rtt50-small | netem delay 25ms | netem delay 25ms | 100 B at 500 msg/s for 10 s |
| tail-loss | netem delay 25ms + **injected**: last packet of each burst | netem delay 25ms | 20 bursts × 4 × 1000 B, request/response |
| tail1-loss | netem delay 25ms + **injected**: every 2nd request | netem delay 25ms | 20 × 1 × 1000 B, request/response |
| head-loss | netem delay 25ms + **injected**: first packet of each burst | netem delay 25ms | 20 bursts × 3 × 1000 B, request/response |
| lost-rtx-bulk | netem delay 25ms + **injected**: 1% of packets, 30% of their first retransmissions | netem delay 25ms | 2 MB |
| reorder-bulk | netem delay 25ms ± 2ms (reorders, no loss) | netem delay 25ms | 1 MB |

Bulk messages are 16 KiB, reliable and ordered. The sender keeps at most 1 MiB buffered
(DataChannel-style `bufferedAmount` backpressure).

The report links each scenario heading to its section below. The one-line descriptions in the
report come from `run.sh`, so keep the two in sync.

### clean-bulk

20 MB, reliable and ordered, over a veth pair with no delay, loss or rate limit. The link is never the
limit, so throughput depends on how fast pion processes packets.
- **Stresses:** the per-byte cost of the stack: packet marshal/unmarshal, payload queues, SACK processing, locks.
- **Read:** CPU ms/MB, allocs/MB, sender pkts/MB, SACKs/MB. Goodput tracks CPU (~1–2 Gbps).
- **Noise:** low (CV ≤ 4%). Allocations and packet counts are nearly deterministic.

### rtt50-bulk

20 MB with 25 ms delay each way (50 ms RTT) and no loss. Throughput is capped by the window:
min(rwnd, cwnd) / RTT. With pion's 1 MiB receive buffer that's ~80–90 Mbps.
- **Stresses:** receive window and flow control, slow start, cwnd growth, buffer sizes. A smaller buffer
  or a window bug shows up here first. It's the scenario that caught the 128 KB rwnd demo regression (−78%).
- **Read:** goodput / completion.
- **Noise:** low (CV ~2%).

### rtt50-loss1-bulk

4 MB at 50 ms RTT with 1% random loss on each direction, so DATA and SACKs are both lost.
- **Stresses:** loss recovery: fast retransmit, RACK, T3 timeouts, and the cwnd reductions that follow.
  pion is known to be slow here (sctp#218).
- **Read:** timeouts, retransmitted chunks, rtx − drops (spurious retransmissions). Wall-clock for big effects only.
- **Noise:** high (wall-clock CV 14–22%). The loss pattern isn't seeded, so each run loses different packets.

### burst-bulk

2 MB at 50 ms RTT with Gilbert-Elliott loss on each direction. Losses come in bursts (~2% overall),
like Wi-Fi or a congested link, rather than independently.
- **Stresses:** recovering several losses in one window, lost retransmissions, T3 backoff.
- **Read:** timeouts, retransmitted chunks. Treat wall-clock as information only.
- **Noise:** very high (wall-clock CV 65–85%). A few runs stall for seconds, and N=5 can't separate that from a change.

### bw10-q1bdp-bulk

10 MB through a real bottleneck, to test congestion control:
- The data path is rate-limited by `tbf` to 10 Mbit/s. Its FIFO holds 62.5 KB, one bandwidth-delay
  product (BDP), about 42 full packets. Once the FIFO is full, arriving packets are dropped (tail drop).
- The whole 50 ms RTT sits on the return path, so the delay line is never part of the bottleneck queue.
- A good loss-based CC keeps utilization high and causes few drops, with no timeouts. Queueing delay
  shows up as SRTT above 50 ms. The 1-BDP queue can add at most 50 ms.
- **Read:** link utilization, timeouts, data-path drops, SRTT. Utilization is multi-modal: runs with a
  T3 timeout after the slow-start overshoot land at ~81%. Check the timeouts row first when utilization moves.
  Higher SRTT with fewer timeouts is expected: a timeout drains the queue.
- **Noise:** moderate (utilization CV ~3–4%, drops ~1%).
- Caveat: the tbf queue sits on the sender namespace's own veth. For UDP this behaves like a remote
  router queue: there's no TCP Small Queues, and local drops aren't reported to the socket. A third
  "router" namespace would be cleaner.

### rtt50-small

100-byte messages at 500 per second for 10 s, over a 50 ms RTT with no loss, like a chat or game
data channel. The sender never fills the window.
- **Stresses:** per-message latency, delayed ACK, SACK and packet bundling, per-message CPU and allocations.
- **Read:** latency p50/p90/p99 (one-way, sender stamp → receiver `Read`; the baseline is 25 ms),
  sender pkts/msg, SACKs/msg, allocs/msg.
- **Noise:** latency is nearly deterministic at this load. CPU CV is ~3–6%.

### Loss-recovery scenarios (RACK, TLP)

These five scenarios target how fast pion detects and repairs a loss: RACK (time-based loss detection)
and TLP (tail loss probes). Compare across versions, e.g. a release before RACK (`v1.8.41`) against
main, using a [targeted re-run](#re-run-one-scenario-in-ci) with `base` set.

Except reorder-bulk, losses are **injected by the sender** (`-drop`, see `sctpbench/wire.go`), not by
netem. Decisions depend only on the chunk's TSN offset, the transmission number and a seed, so every run
and every revision loses exactly the same chunks. That gives ground truth and near-zero noise.
Burst messages are 1000 B, one DATA chunk per packet, so a TSN offset maps to a message.

The burst workload is request/response. The sender writes K messages, then waits for the receiver's
reply before the next burst. The sender is idle after each burst, so a lost last packet is a true tail
loss: nothing follows it to trigger a SACK. Read **burst time** (first write → reply received; the
baseline is one RTT, ~50 ms) and **rtx delay** (see Metrics).

What the delay should look like:
- SACK-driven recovery (fast retransmit, RACK) takes ~1 RTT plus RACK's reordering window.
- TLP takes ~2·SRTT after the last SACK, +200 ms when one packet is in flight.
- A T3 timeout takes at least 1 s (RTO minimum).

### tail-loss

20 bursts of 4 messages. The last packet of every burst is dropped once.
- **Stresses:** TLP. Without it, every burst waits for T3 (≥ 1 s).
- **Read:** burst time, rtx delay, timeouts.

### tail1-loss

20 single-message requests. Every second one is dropped once. Only every second one, because if every
message were retransmitted, no RTT sample would ever be taken (Karn's rule), and the PTO would fall back to 1 s.
- **Stresses:** TLP with one packet in flight, where the PTO adds a 200 ms worst-case delayed-ACK allowance.
  This is the common DataChannel case: one message, then silence.
- **Read:** burst time p90/max (the dropped half), rtx delay.

### head-loss

20 bursts of 3 messages. The first packet of every burst is dropped once, so only 2 packets follow it.
- **Stresses:** RACK. Two later packets produce fewer than 3 SACK loss indications, so a 3-SACK rule never
  fires and recovery falls to T3. RACK detects the loss once a later packet is acknowledged and the
  reordering window has passed.
- **Read:** rtx delay (~1 RTT with RACK), burst time, timeouts.

### lost-rtx-bulk

2 MB at 50 ms RTT. 1% of packets and 30% of their first retransmissions are dropped, so roughly 20
losses and half a dozen lost retransmissions per run.
- **Stresses:** detecting a lost retransmission. Without that, only T3 recovers it. That's what
  pion/sctp#527 (open at the time of writing) targets.
- **Read:** lost-rtx delay max, timeouts, completion.

### reorder-bulk

1 MB at 50 ms RTT, with ±2 ms uniform jitter on the data path and no loss. netem releases packets by
their jittered time, so neighbours swap by up to ~4 ms.
- **Stresses:** telling reordering from loss. A 3-SACK rule retransmits reordered packets and halves
  cwnd for nothing. RACK's reordering window should absorb it.
- **Read:** rtx − drops (every retransmission here is spurious; drops are 0), goodput.

## Metrics

| metric | from | meaning |
|---|---|---|
| completion (s) | receiver | Time from the sender calling `Write` for message #0 to the receiver's `Read` returning the last message. Both use one host clock (namespaces share it). It includes slow start, loss recovery, stalls and the last one-way delay. It excludes the handshake and shutdown. |
| goodput (Mbps) | receiver | payload bytes × 8 / completion. It's the same measurement as completion, so its p and CV are always identical. |
| link utilization (%) | receiver | goodput / bottleneck rate (bottleneck scenarios only) |
| sender SRTT mean / p95 (ms) | sender | `Association.SRTT()` sampled every 100 ms. The excess over the base RTT is queueing delay. |
| rtx delay p50/p90/max (ms) | sender wire | For each retransmitted TSN: time from its original transmission to its first retransmission, i.e. how long the loss took to detect. ~1 RTT means SACK-driven (fast retransmit, RACK), ~2·SRTT a tail loss probe, ≥ 1 s a T3 timeout. |
| lost-rtx delay max (ms) | sender wire | For TSNs retransmitted more than once: the longest gap between consecutive retransmissions, i.e. how long a lost retransmission took to detect. |
| burst time p50/p90/max (ms) | sender | burst workload: first `Write` of a burst → the receiver's reply received |
| timeouts (mean/run) | sender | T3-rtx timeouts per run. The sender polls `CWND()` every 10 ms and counts each time it enters the 1-MTU range (below 2 MTU). In pion only a T3 timeout sets cwnd that low; initial cwnd and the fast-recovery floor are both about 4 MTU. Back-to-back expiries without recovery count once. The mean, not the median, is shown, so "3 of 5 runs" reads as 0.6. In app-limited traffic (burst workload) cwnd may never regrow above 2 MTU, so repeated timeouts count once; use rtx delay there. |
| retransmitted chunks | sender wire | DATA/I-DATA chunks sent with a TSN that was already sent |
| data-path drops (pkts) | tc counters + sender | Packets lost on the data path during the run: qdisc drops (netem loss, tail drops) plus packets discarded by `-drop` rules |
| rtx − drops (≈ spurious) | both | More retransmissions than drops means chunks were resent that the network never lost. A resend that is lost again also counts, so read it as approximate. |
| sender pkts/MB, SACKs/MB | wire | packets on the wire per MB of payload |
| CPU (ms/MB), allocs (/MB) | both processes | `getrusage` user+sys and `runtime.MemStats.Mallocs`, summed over sender and receiver |
| latency p50/p90/p99 (ms) | receiver | per message: receive time − send stamp (small workload) |

The sender JSON also has a `trace` array of `{t_ms, cwnd, rwnd, srtt_ms}` every 100 ms, which can be
used to plot the cwnd sawtooth. It isn't shown in the table. It's too coarse to count timeouts: at a
50 ms RTT, slow start has often doubled cwnd again before the next sample.

**Timeouts drive the wall-clock metrics in the loss and bottleneck scenarios.** On bw10-q1bdp-bulk,
base pion sometimes overshoots in slow start, loses a retransmission and waits for T3. Runs with a
timeout land at ~81% utilization and runs without at ~87–89%, so utilization is bimodal. When
utilization moves, check the timeouts row first.

## Run locally (Linux, root)

```sh
(cd bench && go build -o /tmp/head ./sctpbench)   # build a base binary the same way from another checkout
sudo bench/netns.sh up
sudo bench/run.sh /tmp/base /tmp/head /tmp/results 5 'bulk'   # last arg filters scenarios by regex
(cd bench && go run ./report -dir /tmp/results)
sudo bench/netns.sh down
```

On macOS, use a privileged Linux container: `docker run --privileged` with `iproute2` installed.
Docker Desktop's kernel has `sch_netem`.

## Reading the report: statistics

**Base vs head** is control vs treatment. *Base* is the PR's target branch, without the change. *Head* is
the PR branch tip, with the change. Each scenario runs N times per side, interleaved ABBA on the
same runner. Only results from the same job are compared.

**Test.** The report uses an exact two-sided Mann-Whitney U (rank-sum) test, which is the same test benchstat uses.
"Exact" means p is computed over all C(10,5) = 252 ways of splitting the 10 results into two groups of 5.
It makes no normality assumption and no large-sample approximation, so p is *valid* even at N = 5.
The assumptions are independent runs under identical conditions, which interleaving approximates.

**What N = 5 can and cannot show.**

- *Implementation.* p is the exact permutation distribution of the rank sum, conditional on ties.
  It is computed by dynamic programming over doubled midranks, so N = 20+ per side is cheap. For 0/1
  data, such as "had a timeout", it equals Fisher's exact test.
- *Few possible p-values.* With 5 vs 5 they are 0.008, 0.016, 0.032, 0.056, … p < 0.05 means at
  most 2 of the 25 base/head pairs are "out of order". p = 0.008 means complete separation: every
  head run was worse (or better) than every base run. It is also the floor and can't go lower.
- *Low power.* As a rough guide, a shift must be about 2–3 standard deviations to be reliably
  detected. Using the CVs measured on a no-op PR (ubuntu-latest, 2026-12-01):

  | scenario | wall-clock CV | smallest change N=5 can reliably see |
  |---|---|---|
  | clean-bulk, rtt50-bulk | 1.5–3.3% | ~5–10% |
  | rtt50-small (latency) | ~0% | very small |
  | rtt50-loss1-bulk | 14–22% | ~50% |
  | burst-bulk | 65–85% | effectively none |

  Allocations and packet counts are close to deterministic (CV < 1%), so even sub-1% changes show up.
- *Hidden rows.* A metric that is zero in every run on both sides (e.g. retransmissions in clean-bulk) is
  left out of the table and listed under it.
- **`~` means "not shown", not "no effect".** The lossy scenarios can hide large real effects.
  In the no-op PR, burst-bulk medians for identical code were 0.72 vs 2.63 Mbps, and p was correctly ~0.1.
- *Multiple comparisons.* A report has about 35 metric tests. If nothing changed and the metrics were
  independent, about 1.75 would fall below 0.05 by chance. They are correlated, and Δ is also hidden
  when |Δ| < 1%. Treat a single 🔴/🟢 on a secondary metric as a hint, not a verdict.

**Why lossy wall-clock is so noisy.** netem's random loss isn't seeded here, so every run sees a
different loss pattern. With pion's loss recovery, a few runs stall for tens of seconds. Adding runs
helps only slowly. A fixed loss pattern, or counters such as the timeouts row, retransmissions and stall time,
would be better signals.

## Reference: TCP and QUIC

Where should pion/sctp aim? `reference.yml` (Actions → Reference → Run workflow; also weekly) runs
the same workloads over the same paths with five transports, each giving reliable, ordered delivery:

| label | stack | congestion control |
|---|---|---|
| `sctp` | pion/sctp (this checkout), one ordered stream | NewReno-style (RFC 9260), RACK/TLP |
| `quic` | quic-go, one bidirectional stream | NewReno with pacing (RFC 9002) |
| `tcp-reno` | Linux kernel TCP | Reno: same family as SCTP, so differences are implementation |
| `tcp-cubic` | Linux kernel TCP | CUBIC: the production default |
| `tcp-bbr` | Linux kernel TCP | BBR: model-based, not loss-based |

TCP and QUIC carry a byte stream, so each message gets a 4-byte length prefix. Message latency
includes head-of-line blocking for every transport. Every transport puts ~1228-byte IP packets on
the wire (SCTP MTU 1191, QUIC 1200-byte datagrams with PMTUD off, TCP MSS 1176), so packet counts
and loss exposure are comparable.

**Single-flow scenarios** (`ref.sh`): the PR-job scenarios that don't need SCTP drop injection, plus
`tail-burst`: 200 request/response bursts of 4 messages with 2% random loss on the data path only.
About 1 in 13 bursts loses a packet, many of them the last one, so burst time p99/max shows tail-loss
recovery for every transport. (The SCTP-only `-drop` rules parse SCTP chunks, so they can't apply to
TCP or encrypted QUIC.)

**Fairness** (`fair-*`): two flows start together through the 10 Mbit/s, 1-BDP bottleneck and run
for 30 s. Throughput is measured from 5 s to 1 s before the first flow ends. `fair-cubic-cubic` is
the control (two identical kernel flows should share ~50/50).

**Reading the table.** Columns are medians; **bold** is the best per row; *sctp ÷ best* > 1 means
pion/sctp needs that factor more (time, packets, CPU) or achieves that factor less (↑ rows).

- **`system CPU` compares all transports; `process CPU` only `sctp` vs `quic`. Allocations and
  peak RSS are n/a for kernel TCP:** its memory is kernel memory (skbs, socket buffers), and the Go
  counters would measure only the harness (~8 allocs/MB). For sctp and quic they are the libraries'
  own: the harness's wire counter allocates nothing per packet.
  System CPU is the whole machine's busy time over the sender's run (CPUs × wall − idle, from
  `/proc/stat`), minus the idle rate `ref.sh` measures before the runs (`baseline.json`). It
  includes kernel TCP's softirq work, which `getrusage` doesn't attribute to the process, and the
  router's netem work. It's n/a for runs where the idle allowance is over 2/3 of the measurement:
  the runner's background varies ~35–110 ms/s between runs, which swamps slow lossy runs (they
  do ~10–50 ms/s of transport work). Rate-limited scenarios carry a fixed per-second cost for every transport
  (harness cwnd sampler, Go runtime timers), so there compare differences rather than ratios.
  quic-go's CPU includes TLS 1.3 encryption, which raw SCTP here doesn't pay (a DataChannel pays it
  in DTLS). See [DESIGN.md](DESIGN.md) D11 for why busy time is derived from idle time.
- `timeouts` is `n/a` for QUIC: quic-go exposes no PTO/persistent-congestion counter. TCP's is
  `tcpi_total_rto` (Linux ≥ 6.7).
- `retransmitted pkts`: SCTP retransmitted DATA chunks, TCP retransmitted segments, QUIC packets
  declared lost.
- `receiver pkts` are acknowledgements (plus the few replies). The row is informational, with no
  best: on a clean path fewer ACKs cost less (quic-go acks ~1 in 20 packets, TCP 1 in 5–7, pion
  ~1 in 4.5), but under loss or reordering TCP sends a duplicate ACK per out-of-order segment, so a
  low count there can mean slower loss feedback rather than efficiency.
- `peak RSS` is the larger of the two processes' maximum resident set size.

Run it locally:

```sh
(cd bench && go build -o /tmp/sctpbench ./sctpbench)
sudo bench/netns.sh up
sudo FAIR_SECONDS=30 bench/ref.sh /tmp/sctpbench /tmp/ref 3     # optional 4th arg: scenario regex
(cd bench && go run ./report -ref -dir /tmp/ref)
```

Docker Desktop's kernel has no `tcp_bbr` and can't raise `rmem_max`, so locally the `tcp-bbr` runs fail
and SCTP/QUIC see receive-buffer drops. Use CI numbers for conclusions.

## Re-run one scenario in CI

When one scenario is borderline, re-run only that scenario with a larger N: Actions → Bench →
Run workflow, on the PR branch, with `filter` set to a scenario regex (e.g. `bw10`) and `runs` to `20`.
That takes about 7 min for bw10. Dispatch runs get a 120 min timeout and report to the step summary, not the
PR comment. Set `base` to compare against another ref, e.g. an older release tag.

Why N = 5 by default, what GitHub's limits are, and how to scale: see
[DESIGN.md, D8](DESIGN.md#d8-ci-budget-why-n--5).
