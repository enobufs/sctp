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

3. How does pion/sctp compare to mature transports (TCP, QUIC) and to libwebrtc's dcsctp?
4. Does loss recovery (RACK, TLP) behave as designed?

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
       ├─ netns.sh up: ns-a ⇄ veth ⇄ ns-b                  (D2)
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
| `sctpbench/wire.go` | `countingConn`: parses SCTP chunks at the `net.Conn` boundary (D5). |
| `netns.sh` | namespaces, veth, qdisc profiles, tc drop counters. |
| `run.sh` | scenario table (name, profile, workload, description), ABBA loop, per-run net JSON. |
| `report/` | aggregates JSON into Markdown and summary JSON. |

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

- **Chosen:** two namespaces joined by a veth pair (MTU 1500, GSO/GRO/TSO off), with qdiscs on each
  veth's egress so each direction is shaped independently. The bottleneck uses `tbf` with an explicit
  tail-drop limit. The whole RTT sits on the return path, so the delay line is never inside the
  bottleneck queue and no qdisc nesting is needed.
- **Why:** it's the kernel's real queueing and timing, standard, and available on GitHub-hosted runners
  with passwordless sudo. Later it can host Chrome or kernel TCP unchanged, which matters for
  reference comparisons.
- **Rejected:** pion/transport `vnet`. It's deterministic but a simulation, and other stacks can't use
  it. It may come back as a fixed-seed backend for deterministic metrics.
- **Known gaps:** the tbf queue is on the sender's own veth. For UDP this behaves like a remote queue,
  but a third "router" namespace would be cleaner. netem loss isn't seeded (see Limitations).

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

## Limitations

- **Unseeded netem loss.** Every run sees a different loss pattern, so lossy wall-clock CV is 14–85%.
  N = 5 can't see moderate effects there. `~` means "not shown", not "no effect".
- **The head is the merge commit** (`refs/pull/N/merge`), not the branch tip. This is what would land,
  and usually what you want.
- **Same-host clock.** One-way latency is exact because both namespaces share a clock. That's an
  advantage, but it also means sender and receiver compete for the same CPUs.
- **Local Docker numbers aren't comparable** to CI. They're fine for development, not for conclusions.

## Roadmap

### Loss-recovery tests: RACK and TLP

pion/sctp has implemented RACK (time-based loss detection) and TLP (tail loss probes) since #390 (v1.9.0).
Neither can be turned off, and neither is directly visible in today's metrics.

**What they solve:**
- **RACK:** a packet is declared lost when a later-sent packet is acknowledged and a reordering window
  has passed. It recovers lost retransmissions without waiting for T3, and losses with fewer than 3 packets
  after them. It also avoids spurious fast retransmits under reordering.
- **TLP:** when the *last* packets of a burst are lost, nothing follows to trigger a SACK. TLP sends
  a probe after PTO ≈ 2·SRTT (+200 ms delayed-ACK allowance with one packet in flight) instead of
  waiting for the RTO, which is at least 1 s. DataChannel traffic is mostly app-limited (messages followed
  by idle time), so tail loss is the common case.

**Primary metric: loss-detection delay per retransmitted TSN.** `countingConn` records the first send time
of each TSN and the delay to its retransmission, in units of SRTT. The histogram separates the
mechanisms: ~1–1.25 RTT is fast retransmit or RACK, ~2 RTT is TLP, ≥ 1 s is T3. The cwnd distribution
is a secondary view: cwnd also moves for congestion-control reasons and barely matters for app-limited
traffic. "Time spent at cwnd ≤ 2 MTU" is worth adding as the cost of timeouts.

**Deterministic loss injection.** netem can't target "the last packet of a burst" or "the
retransmission of TSN x". A `-drop` rule in `countingConn` can, with a fixed seed. It also gives
exact ground truth and near-zero noise, which makes these scenarios suitable for PR CI.

| scenario | traffic | injected loss | expected with RACK/TLP | without |
|---|---|---|---|---|
| tail-loss | bursts of 1–4 messages, then idle, ~200× | last DATA packet of each burst (first transmission only) | ≈ 2·SRTT (+200 ms if one packet in flight) | ≥ 1 s |
| lost-rtx | bulk | ~1% random, plus the first retransmission of 1 in 10 lost TSNs | about 1 extra RTT | T3 every time |
| reorder | bulk | netem reorder/jitter, no loss | rtx − drops ≈ 0 | spurious retransmits, cwnd halved |
| few-behind | bursts of 2–3 packets | first packet of the burst | ~1.25 RTT | T3 |

**A/B comparison:**
- now: a revision comparison with `base=v1.8.41` (pre-RACK) via dispatch. It's confounded by everything
  else that changed since.
- clean ablation: needs an upstream option to disable RACK/TLP, plus exported counters (existing
  `nT3Timeouts`, `nFastRetrans`, and new RACK-detected and TLP-probe counts).

### Time-varying network conditions

Real paths change mid-transfer. Scenarios are defined as phases applied with `tc qdisc change` on a timer,
e.g. `bw-step`: 10 → 2 Mbit/s at 3 s, back to 10 at 8 s. Variants: an RTT step (50 → 200 ms) and a
5 s loss burst.

Metrics:
- **re-convergence time:** receiver throughput in 100 ms bins reaching 90% of the new rate
- **overshoot after a step down:** peak SRTT and drops
- **timeouts during transitions**

### Reference transports: TCP and QUIC

The purpose is a target, not a gate: "what does a mature transport achieve on the same path?"

- `sctpbench -transport tcp`, with per-socket congestion control via `TCP_CONGESTION`:
  - Reno: same algorithm family as SCTP, so it shows the implementation gap
  - CUBIC: the production default
  - BBR: model-based
  - cwnd/SRTT from `TCP_INFO`
- `-transport quic` with quic-go: Go, userspace, over UDP. It's the closest comparison, including CPU
  and allocations.
- Compare utilization, queueing delay, drops, timeouts and recovery times. Don't compare CPU against
  kernel TCP.
- The Mathis bound (MSS/RTT × 1.22/√p, ~2.9 Mbit/s at 50 ms RTT and 1% loss) is a sanity reference for
  Reno-style recovery.
- Runs in a separate `reference.yml`, manual or nightly. These numbers change only with the kernel
  or quic-go, so running them per PR adds time without information.
- The most relevant reference remains dcsctp via Chrome, in the DataChannel tier.

### Report

- Hodges-Lehmann confidence interval next to Δ, e.g. "−20% [−70, +40]".
- One primary metric per scenario for decisions. The rest is information, possibly with Holm correction.
- Show tiny p as `<0.001`.

### Upstream (sctp#520)

- `pull_request` + `workflow_run` comment split (D9).
- Small stats API: export T3, fast-retransmit, RACK and TLP counters.
- Decide with maintainers whether this lives in pion/sctp or in pion/scp.
