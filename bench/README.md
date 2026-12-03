# bench: pion/sctp under tc/netem

Prototype for [sctp#520](https://github.com/pion/sctp/issues/520). On every PR, `.github/workflows/bench.yml`
builds `sctpbench` from the base and the head revisions and runs both, interleaved, between two
Linux network namespaces joined by a netem-impaired veth pair. It then posts a base-vs-head table.
The job only reports. It never fails on a regression.

- `sctpbench/`: one peer (sender or receiver). pion/sctp runs directly over a connected UDP socket,
  with no DTLS or ICE. It writes JSON with goodput, completion time, latency percentiles, CPU,
  allocations and wire counters. The wire counters come from parsing SCTP at the `net.Conn`
  boundary: packets, retransmitted TSNs, SACKs and FORWARD-TSNs. It can also write pprof profiles.
- `report/`: aggregates the JSON into Markdown. It shows medians, and Δ only when an exact
  Mann-Whitney U test gives p < 0.05. CV shows the noise.
- `netns.sh`: sets up `ns-a ⇄ ns-b` (MTU 1500, offloads off) and applies the named netem profiles.
- `run.sh`: runs the scenarios × N in ABBA order.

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

## Metrics

| metric | from | meaning |
|---|---|---|
| completion (s) | receiver | Time from the sender calling `Write` for message #0 to the receiver's `Read` returning the last message. Both use one host clock (namespaces share it). It includes slow start, loss recovery, stalls and the last one-way delay. It excludes the handshake and shutdown. |
| goodput (Mbps) | receiver | payload bytes × 8 / completion. It's the same measurement as completion, so its p and CV are always identical. |
| link utilization (%) | receiver | goodput / bottleneck rate (bottleneck scenarios only) |
| sender SRTT mean / p95 (ms) | sender | `Association.SRTT()` sampled every 100 ms. The excess over the base RTT is queueing delay. |
| timeouts (mean/run) | sender | T3-rtx timeouts per run. The sender polls `CWND()` every 10 ms and counts each time it enters the 1-MTU range (below 2 MTU). In pion only a T3 timeout sets cwnd that low; initial cwnd and the fast-recovery floor are both about 4 MTU. Back-to-back expiries without recovery count once. The mean, not the median, is shown, so "3 of 5 runs" reads as 0.6. |
| retransmitted chunks | sender wire | DATA/I-DATA chunks sent with a TSN that was already sent |
| data-path drops (pkts) | tc counters | Packets dropped by the qdisc on the data path during the run: netem loss and tail drops |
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
- **`~` means "not shown", not "no effect".** The lossy scenarios can hide large real effects.
  In the no-op PR, burst-bulk medians for identical code were 0.72 vs 2.63 Mbps, and p was correctly ~0.1.
- *Multiple comparisons.* A report has about 35 metric tests. If nothing changed and the metrics were
  independent, about 1.75 would fall below 0.05 by chance. They are correlated, and Δ is also hidden
  when |Δ| < 1%. Treat a single 🔴/🟢 on a secondary metric as a hint, not a verdict.

**Why lossy wall-clock is so noisy.** netem's random loss isn't seeded here, so every run sees a
different loss pattern. With pion's loss recovery, a few runs stall for tens of seconds. Adding runs
helps only slowly. A fixed loss pattern, or counters such as the timeouts row, retransmissions and stall time,
would be better signals.

## CI budget: why N = 5

Measured on ubuntu-latest (2026-12-01): the job takes 6.6–11.7 min at N = 5, including ~50 s for build and setup.
burst-bulk alone takes 147–386 s, which is 40–60% of the time, and gives the weakest signal.

GitHub's limits are not the constraint ([limits](https://docs.github.com/en/actions/reference/limits),
[billing](https://docs.github.com/en/billing/managing-billing-for-your-products/managing-billing-for-github-actions/about-billing-for-github-actions)):

- 6 h max per job, 35 days per workflow run, at most 256 matrix jobs per run
- standard GitHub-hosted runners are free for public repositories
- concurrency is per account plan: 20 jobs on Free, 60 on Team, 500 on Enterprise. Jobs above that queue.

The real constraints are **review latency**: a reviewer should get the table in about 10–15 min. Another is
**runner variance**: clean veth throughput differed up to 2× between jobs (0.85–2.0 Gbps), which is
why base and head must stay in the same job.

**Scaling options**, in order of value per minute:

1. **Per-scenario N.** The quiet scenarios are cheap: clean, rtt50-bulk and small take about 2.5 min at N = 5.
   N = 10 there lowers the p floor from 0.008 to about 0.00001 (2 / C(20,10)). The detectable shift
   shrinks by about √2, which means ~1.4× more sensitive. More importantly, p-values become fine-grained
   enough for a multiple-comparison correction such as Holm.
2. **A matrix with one job per scenario.** Each job still runs base and head interleaved on its own VM,
   so comparisons stay valid. Wall time becomes the slowest scenario instead of the sum. It's free on a
   public repo, but it uses about 5 concurrent jobs per PR.
3. **Targeted re-runs.** When one scenario is borderline, re-run only that scenario with a larger N:
   Actions → Bench → Run workflow, on the PR branch, with `filter` set to e.g. `bw10` and `runs` to `20`.
   That's about 6 min for bw10. Dispatch runs get a 120 min timeout and report to the step summary,
   not the PR comment.
4. **Fix lossy scenarios at the source.** Use seeded netem (iproute2 ≥ 6.x), or a fixed-seed vnet
   scenario, or count-based metrics. Adding runs is the last resort.

Planned report changes: a Hodges-Lehmann confidence interval for the shift next to Δ, so an
inconclusive result reads as "−20% [−70, +40]". Also one primary metric per scenario for decisions,
with the rest shown as information.
