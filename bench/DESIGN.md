# bench: design

This document explains why the benchmark is built the way it is, what it deliberately does not do,
and what is planned. For usage, scenarios, metrics and how to read the report, see
[README.md](README.md).

Status: prototype for [sctp#520](https://github.com/pion/sctp/issues/520), running in a fork.

## Goals

Answer, on every PR, with numbers a reviewer can trust:

1. **Did this change make pion/sctp worse (or better)?** Compare base vs head under the same network
   conditions.
2. **Where did it change?** Look past throughput to CPU, allocations, packets, retransmissions and
   timeouts.

Later goals (see [Roadmap](#roadmap)):

3. How does pion/sctp compare to mature transports (TCP, QUIC) and to libwebrtc's dcsctp? (D11)
4. Does loss recovery (RACK, TLP) behave as designed, and how does it change between versions? (D10)

## Non-goals (for now)

- **Gating merges.** The job reports and never fails on a regression. Wall-clock results on shared
  runners are too noisy to block a PR automatically. See [Statistics](#d7-statistics).
- **DTLS, ICE, pion/webrtc and browsers.** This is "Tier A": raw SCTP only. A full DataChannel tier
  with Chrome is planned separately.
- **Absolute performance numbers.** Results are only comparable within one job. Runners differ by
  up to 2× between VMs.

## Architecture

```
PR opened/updated
  └─ .github/workflows/bench.yml (ubuntu-latest, sudo)
       ├─ checkout head (merge commit) + git worktree for base
       ├─ copy head's bench/ into the base worktree         (D3)
       ├─ build sctpbench-base, sctpbench-head, report
       ├─ netns.sh up: ns-a ⇄ ns-r (router) ⇄ ns-b         (D2)
       ├─ run.sh: for each scenario
       │    netns.sh profile <p>  (tc qdiscs per direction)
       │    N × ABBA:  receiver in ns-b, sender in ns-a      (D4)
       │      → <scenario>/<rev>-<i>.{send,recv,net}.json
       ├─ report: medians, exact Mann-Whitney, Δ, CV       (D7)
       └─ step summary + sticky PR comment + artifact       (D9)
```

Components:

| path | role |
|---|---|
| `sctpbench/` | one peer (`-role send|recv`). pion/sctp over a connected UDP socket. Writes one JSON per run. |
| `sctpbench/transport.go` | `benchConn`: the workloads run over this; `tsctp.go`, `ttcp_linux.go`, `tquic.go` implement it (D11). |
| `sctpbench/wire.go` | `countingConn`: parses SCTP chunks at the `net.Conn` boundary (D5). |
| `netns.sh` | namespaces, routing, qdisc profiles, tc drop counters. |
| `run.sh` | scenario table (name, profile, workload, description), ABBA loop, per-run net JSON. |
| `ref.sh` | reference scenarios per transport and fairness pairs (D11); run by `reference.yml`. |
| `report/` | aggregates JSON into Markdown and summary JSON; `-ref` for the transport comparison. |

## Decisions

Each decision lists what was chosen, why, and what was rejected.

### D1. Raw SCTP over UDP, built from the oldest stable API

- **Chosen:** pion/sctp directly over `net.DialUDP` on both ends, with no DTLS. The program uses the
  deprecated `sctp.Client/Server(Config)` and only long-standing getters (`CWND`, `RWND`, `SRTT`,
  `MTU`, `BytesSent/Received`).
- **Why:** isolates SCTP from DTLS crypto and ICE noise. Using an old API means the same source builds
  against any base revision, including tags from before the options API (e.g. v1.8.x before RACK).
- **Rejected:** going through pion/webrtc. That's useful as a later tier, but not as a regression signal for sctp.

### D2. tc/netem in Linux network namespaces

- **Chosen:** two endpoint namespaces joined through a third namespace that IP-routes between them (veth
  MTU 1500; GSO/GRO/TSO and UDP segmentation off, and `netns.sh up` fails if they can't be turned off).
  The qdiscs sit on the router's two ports, so each direction is shaped independently and no queue
  is on an endpoint. The bottleneck uses `tbf` with an explicit tail-drop limit. The whole RTT sits
  on the return path, so the delay line is never inside the bottleneck queue and no qdisc nesting is
  needed.
- **Why:** it's the kernel's real queueing and timing, standard, and available on GitHub-hosted runners
  with passwordless sudo. It hosts kernel TCP and quic-go unchanged (D11), and later Chrome.
- **Why a routing namespace:** a packet keeps a reference to its sending socket across veth, and
  TCP Small Queues (TSQ) limits how many of a socket's packets may sit in queues on the same host
  (about 1 ms of data, at least 2 packets). The first version put the qdiscs on the sender's own veth;
  a second version bridged them in a middle namespace. Both let TSQ see the bottleneck queue, so
  kernel TCP kept ~2 packets in it. On the CI kernel that gave zero loss and a frozen cwnd through
  the 1-BDP bottleneck, identical results for Reno, CUBIC and BBR, an exact 50/50 split between two
  CUBIC flows, and TCP held to ~2 Mbit/s against SCTP. No real bottleneck behaves like that. IP input
  (`ip_rcv_core`) orphans the packet, so a routing hop makes the queue look remote, as it is in a real
  network. (Docker Desktop's kernel didn't show the effect with the bridge, which is why it was first
  caught in CI.) Routes are /32 with static neighbours, so both hosts keep their 10.99.0.x addresses.
- **Why offloads must be off:** with TSO/GSO, kernel TCP and quic-go (UDP GSO) send 64 KB
  super-packets that netem drops, delays and queues as one unit. A local run without `ethtool`
  showed QUIC with 1 drop in ~3600 packets at "1% loss" and TCP at 29 Gbit/s.
- **Rejected:** pion/transport `vnet`. It's deterministic but a simulation, and other stacks can't use
  it. It may come back as a fixed-seed backend for deterministic metrics.
- **Known gaps:** netem loss isn't seeded (see Limitations).

### D3. Head's harness in both builds; separate Go module

- **Chosen:** `bench/` is its own module (`replace github.com/pion/sctp => ../`). CI copies the head's
  `bench/` into the base worktree before building.
- **Why:** the only difference between the two binaries is pion/sctp. Harness changes in a PR don't
  skew the comparison, and base revisions that predate `bench/` still build. The root module's lint,
  tests and dependencies are unaffected.

### D4. Base and head in the same job, interleaved ABBA

- **Chosen:** each scenario runs N times per side on one runner, in the order base, head, head, base, …
- **Why:** clean-veth throughput varied 0.85–2.0 Gbps between runner VMs, more than most
  regressions. Comparing across jobs, or against stored history, would mostly measure the VM.
  ABBA cancels slow drift within the job (thermal, noisy neighbours).
- **Consequence:** results are never compared across jobs, and there's no history dashboard yet.

### D5. Measure at the `net.Conn` boundary, not through exported counters

- **Chosen:** `countingConn` wraps the UDP socket and parses the SCTP common header and chunk
  headers: packets, bytes, DATA/I-DATA, retransmitted TSNs (a TSN seen before), SACKs, FORWARD-TSN.
  Network drops come from tc qdisc counters per run.
- **Why:** pion/sctp's internal `associationStats` (T3 timeouts, fast retransmits) isn't exported, and
  old revisions have nothing to export. Wire parsing works on every revision and can't be wrong
  about what actually went on the wire.
- **Derived:** `rtx − drops` estimates spurious retransmissions.

### D6. Timeouts from cwnd polling

- **Chosen:** the sender polls `CWND()` every 10 ms and counts each entry below 2 MTU as one T3
  timeout episode.
- **Why:** in pion only T3 sets cwnd to 1 MTU. The initial cwnd and the fast-recovery floor are both
  about 4 MTU, so the signal is unambiguous. The 100 ms trace was too coarse: slow start often
  doubles cwnd before the next sample.
- **Limit:** back-to-back expiries without recovery count once. An exported T3 counter would be exact.

### D7. Statistics

- **Medians** per side, robust to the occasional stalled run. Rare-event counts (timeouts) use the
  **mean**, so "3 of 5 runs" isn't rounded to 0 or 1.
- **Exact two-sided Mann-Whitney U**, the same test benchstat uses. It makes no normality
  assumption and is valid at N = 5. It's computed by dynamic programming over doubled midranks:
  exact with ties, cheap at N = 20+. For 0/1 data it equals Fisher's exact test.
- **Δ shown only if p < 0.05 and |Δ| ≥ 1%.** CV is always shown, so a reader sees how noisy a
  metric is.
- **Known weaknesses:** at 5 vs 5 the smallest p is 0.008 and the steps are coarse. About 35 tests per
  report mean an occasional false 🔴/🟢 on a secondary metric. Some metrics are mixtures; for example,
  bw10 utilization is multi-modal and driven by timeouts. Planned fixes are in the Roadmap.

### D8. CI budget: why N = 5

Measured on ubuntu-latest (2026-12-01): the job takes 6.6–11.7 min at N = 5, including ~50 s for build and setup.
burst-bulk at 20 MB took 147–386 s, which was 40–60% of the time, and gave the weakest signal. It is now 2 MB.

GitHub's limits are not the constraint ([limits](https://docs.github.com/en/actions/reference/limits),
[billing](https://docs.github.com/en/billing/managing-billing-for-your-products/managing-billing-for-github-actions/about-billing-for-github-actions)):

- 6 h max per job, 35 days per workflow run, at most 256 matrix jobs per run
- standard GitHub-hosted runners are free for public repositories
- concurrency is per account plan: 20 jobs on Free, 60 on Team, 500 on Enterprise. Jobs above that queue.

The real constraints are **review latency** (a reviewer should get the table in about 10–15 min) and
**runner variance** (D4).

**Scaling options**, in order of value per minute:

1. **Per-scenario N.** The quiet scenarios are cheap: clean, rtt50-bulk and small take about 2.5 min at N = 5.
   N = 10 there lowers the p floor from 0.008 to about 0.00001 (2 / C(20,10)). The detectable shift
   shrinks by about √2, which means ~1.4× more sensitive. More importantly, p-values become fine-grained
   enough for a multiple-comparison correction such as Holm.
2. **A matrix with one job per scenario.** Each job still runs base and head interleaved on its own VM,
   so comparisons stay valid. Wall time becomes the slowest scenario instead of the sum. It's free on a
   public repo, but it uses about 5 concurrent jobs per PR.
3. **Targeted re-runs** of one borderline scenario with a larger N via `workflow_dispatch`
   (see README). For example, #527 on bw10 went from p = 0.056 at N = 5 to p ≤ 0.001 at N = 20, in ~7 min.
4. **Fix lossy scenarios at the source.** Use deterministic loss injection or seeded netem, and
   count-based metrics. Adding runs is the last resort.

### D9. Reporting

- **Sticky PR comment:** found by a `<!-- sctp-bench -->` marker and edited in place, so each push
  replaces the previous table. The step summary and an artifact (JSON, pprof, qdisc state, receiver
  logs) are always written.
- **Cancelled runs** (superseded by a newer push) don't report or comment, so a partial table never
  overwrites a complete one.
- **Scenario descriptions** live next to each scenario in `run.sh` and travel with the results
  (`about.txt`). The report links each heading to its README section at the head commit.
- **Fork PRs (upstream):** a `pull_request` run from a fork gets a read-only token and can't comment.
  The upstream version needs a split: the bench run uploads the report, and a separate `workflow_run`
  job posts it. `pull_request_target` would run untrusted code with a write token, so it's rejected.

### D10. Loss-recovery tests: deterministic injection, per-TSN delays

pion/sctp has implemented RACK (time-based loss detection) and TLP (tail loss probes) since #390 (v1.9.0).
Neither can be turned off, and that's fine: the question is how loss recovery changes **between
versions** (e.g. `v1.8.41` → main, or base → a PR), not on vs off.

- **What they solve:**
  - RACK declares a packet lost once a later-sent packet is acknowledged and a reordering window has
    passed. It recovers lost retransmissions without T3, and losses with fewer than 3 packets after them.
    It should also avoid spurious retransmits under reordering.
  - TLP probes after PTO ≈ 2·SRTT (+200 ms with one packet in flight) when the *last* packets of a
    burst are lost and nothing follows to trigger a SACK. Without it, recovery waits for the RTO,
    at least 1 s. DataChannel traffic is mostly app-limited, so tail loss is the common case.
- **Chosen metric: loss-detection delay per retransmitted TSN.** `countingConn` records each TSN's last
  transmission time. At the first retransmission it logs the delay since the original
  (`rtx delay`); at later ones, the delay since the previous retransmission (`lost-rtx delay`). The value
  identifies the mechanism: ~1 RTT is SACK-driven, ~2·SRTT a probe, ≥ 1 s T3. The cwnd distribution was
  rejected as the primary signal: cwnd also moves for congestion-control reasons, barely matters for
  app-limited traffic, and a TLP recovery looks like a fast retransmit in cwnd.
- **Chosen loss source: deterministic injection in the harness** (`-drop`). netem can't target "the last
  packet of a burst" or "the retransmission of TSN x". Rules match on the TSN offset from the first DATA
  chunk, the transmission number and a seed (splitmix64), never on timing, so every run and every
  revision loses the same chunks. That gives exact ground truth and near-zero noise, so it's suitable
  for PR CI.
- **Burst workload** (request/response): the sender writes K messages and waits for the receiver's reply.
  The sender is idle after each burst, so a lost last packet is a true tail loss. 1000 B messages keep one
  DATA chunk per packet, so TSN offsets map to messages.
- **Scenario pitfall:** dropping *every* message means no RTT sample is ever taken (Karn's rule), and
  pion's PTO falls back to 1 s. tail1-loss drops every second request.
- **Drop accounting:** "drops" = qdisc drops + injected drops + UDP receive-buffer overflows
  (`RcvbufErrors` in the receiver namespace). The last one was found the hard way: with the default
  `rmem_max` (212992) the bench's 4 MiB socket buffer request is silently capped, and the receiver drops
  datagrams at tens of Mbit/s. That was the cause of Docker's low rtt50-bulk throughput. `netns.sh up`
  raises `rmem_max` where the kernel allows it (CI VMs, not Docker).

### D11. Reference transports: kernel TCP and quic-go

The purpose is a target, not a gate: what does a mature transport achieve on the same path, for
reliable ordered delivery? Congestion control, loss and tail-loss recovery, fairness, and CPU/memory.

- **Chosen:** the same binary and workloads with `-transport sctp|tcp|quic`, behind one interface
  (`benchConn`: write/read a message, sample cwnd/SRTT, final counters). SCTP code paths are
  unchanged, so the PR job's numbers keep their meaning.
  - **TCP:** Linux kernel, `-cc reno|cubic|bbr` via `TCP_CONGESTION`; cwnd, SRTT, retransmissions and
    RTOs from `TCP_INFO`. Socket buffers are left to autotuning (setting `SO_RCVBUF` disables it).
    `tcp_no_metrics_save` plus a metrics flush before every run, so one run's ssthresh can't leak
    into the next. Reno is in the same family as SCTP's algorithm, so a gap there is implementation, not algorithm.
  - **QUIC:** quic-go, one bidirectional stream. It's userspace Go over UDP like pion, so CPU and allocations
    are comparable. Its congestion control is NewReno with pacing. Stats come from
    `Conn.ConnectionStats()`: no timeout counter, so that row is `n/a`.
  - **Equal packet size:** ~1228-byte IP packets for all three (SCTP MTU 1191, QUIC 1200 with PMTUD
    off, TCP MSS 1176). Otherwise TCP's 1448-byte segments would need fewer packets and see less loss
    per byte.
  - **Framing:** TCP and QUIC get a 4-byte length prefix per message; latency is measured the same
    way for all (sender timestamp in the message, read on the same host clock).
- **Scenarios:** the PR scenarios that don't depend on SCTP-specific drop injection, plus `tail-burst`
  (random loss on the data path with the request/response workload: tail-loss recovery for every
  transport). SCTP's `-drop` rules parse SCTP chunks; TCP is in the kernel and QUIC is encrypted.
- **Fairness:** `-workload stream` sends for a fixed time; the receiver bins bytes per 100 ms on the
  shared clock. Two flows start together; the report computes each flow's throughput over the
  overlap window (from 5 s to 1 s before the first flow ends), the share and Jain's index.
  `fair-cubic-cubic` is the control.
- **CPU, two views:** process CPU (`getrusage`, sender + receiver) misses softirq work the kernel
  charges to whoever is running, which is most of kernel TCP's cost, so it compares only sctp and
  quic. System CPU covers all transports: the sender reads `/proc/stat` before and after its run and
  takes busy = CPUs × wall time − (idle + iowait + steal); `ref.sh` measures the idle rate first and
  the report subtracts it. Busy is derived from idle because the user/system/softirq fields are
  tick-sampled on kernels without `VIRT_CPU_ACCOUNTING`/`IRQ_TIME_ACCOUNTING`: on Docker Desktop's
  kernel they read half of `getrusage` for the bench's short wake-ups. NO_HZ idle time is measured
  from timestamps, and interrupt work on an idle CPU isn't counted as idle. System CPU also counts
  the router's netem work and the harness's fixed overhead (10 ms cwnd sampler, Go runtime), the same
  for every transport. quic-go's CPU includes TLS 1.3; raw SCTP pays no crypto here.
- **Not per PR:** `reference.yml` runs on demand and weekly. These numbers move only with the kernel,
  quic-go or pion/sctp.
- **Next:** dcsctp (via Chrome) in the DataChannel tier; time-varying conditions (Roadmap), where
  reaction speed matters most; a staggered-start fairness variant (convergence time).

## Limitations

- **Unseeded netem loss.** Every run sees a different loss pattern, so lossy wall-clock CV is 14–85%.
  N = 5 can't see moderate effects there. `~` means "not shown", not "no effect".
- **The head is the merge commit** (`refs/pull/N/merge`), not the branch tip. This is what would land,
  and usually what you want.
- **Same-host clock.** One-way latency is exact because both namespaces share a clock. That's an
  advantage, but it also means sender and receiver compete for the same CPUs.
- **Local Docker numbers aren't comparable** to CI. They're fine for development, not for conclusions.

## Roadmap

### Time-varying network conditions

Real paths change mid-transfer. Scenarios are defined as phases applied with `tc qdisc change` on a timer,
e.g. `bw-step`: 10 → 2 Mbit/s at 3 s, back to 10 at 8 s. Variants: an RTT step (50 → 200 ms) and a
5 s loss burst.

Metrics:
- **re-convergence time:** receiver throughput in 100 ms bins reaching 90% of the new rate
- **overshoot after a step down:** peak SRTT and drops
- **timeouts during transitions**

### Report

- Hodges-Lehmann confidence interval next to Δ, e.g. "−20% [−70, +40]".
- One primary metric per scenario for decisions. The rest is information, possibly with Holm correction.
- Show tiny p as `<0.001`.

### Upstream (sctp#520)

- `pull_request` + `workflow_run` comment split (D9).
- Small stats API: export T3, fast-retransmit, RACK and TLP counters (exact instead of inferred).
- Decide with maintainers whether this lives in pion/sctp or in pion/scp.
