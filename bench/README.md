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
