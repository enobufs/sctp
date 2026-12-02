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
helps only slowly. A fixed loss pattern, or counters such as T3 timeouts, retransmissions and stall time,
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
3. **Fix lossy scenarios at the source.** Use seeded netem (iproute2 ≥ 6.x), or a fixed-seed vnet
   scenario, or count-based metrics. Adding runs is the last resort.

Planned report changes: a Hodges-Lehmann confidence interval for the shift next to Δ, so an
inconclusive result reads as "−20% [−70, +40]". Also one primary metric per scenario for decisions,
with the rest shown as information.
