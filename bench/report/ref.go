// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// Reference report (-ref): pion/sctp next to TCP and QUIC on the same scenarios
// (ref.sh layout: <scenario>/<transport>-<i>.{send,recv,net}.json), plus
// two-flow fairness (<scenario>/<i>.{a,b}.{send,recv}.json, flows.json).

// transportOrder fixes column order; unknown labels sort after these.
var transportOrder = []string{"sctp", "quic", "tcp-reno", "tcp-cubic", "tcp-bbr"} //nolint:gochecknoglobals

// fairWarmupMs skips slow start; fairTailMs skips the end where one flow may stop first.
const (
	fairWarmupMs = 5000
	fairTailMs   = 1000
)

type refMetric struct {
	name, unit   string
	higherBetter bool
	// fn returns NaN when the transport doesn't expose the value.
	fn  func(r run) float64
	agg func([]float64) float64
	// info rows have no better direction (e.g. ACK counts: fewer is cheaper on a
	// clean path but can mean slower loss feedback under loss): no bold, no ratio.
	info bool
}

func refDrops(r run) float64 { return r.net.DataPathDrops + r.net.SocketDrops }

func timeouts(r run) float64 {
	if r.send.Timeouts == nil {
		return math.NaN()
	}

	return *r.send.Timeouts
}

func cpuMs(r run) float64 { return (r.send.CPUSeconds + r.recv.CPUSeconds) * 1e3 }

// idleCPU is the machine's background CPU rate measured by ref.sh before the runs
// (baseline.json), subtracted from each run's system CPU.
type idleCPU struct {
	Busy float64 `json:"idle_busy_cpu_per_s"`
}

var idle idleCPU //nolint:gochecknoglobals // set once by refReport

// maxIdleShare: above this fraction of a run's raw busy time, the subtracted idle
// baseline dominates and the result is background noise. On GitHub runners the
// background varies ~35–110 ms/s between runs, while slow lossy runs do only
// ~10–50 ms/s of transport work (some came out negative).
const maxIdleShare = 2.0 / 3

// sysMs is machine-wide CPU (all processes, kernel and softirq) over the sender's
// run, minus the idle baseline for the same wall time. NaN if not recorded or
// if the baseline is most of the measurement.
func sysMs(r run) float64 {
	if r.send.SysCPUSeconds == nil {
		return math.NaN()
	}
	raw, bg := *r.send.SysCPUSeconds, idle.Busy*r.send.SysWindowS
	if bg > maxIdleShare*raw {
		return math.NaN()
	}

	return (raw - bg) * 1e3
}

// userspaceOnly makes a metric n/a for kernel TCP: its stack's memory is kernel
// memory (skbs, socket buffers), so Go allocations and process RSS measure only
// the harness there, not the transport.
func userspaceOnly(fn func(r run) float64) func(r run) float64 {
	return func(r run) float64 {
		if r.send.Transport == "tcp" {
			return math.NaN()
		}

		return fn(r)
	}
}

func rssMB(r run) float64 { return math.Max(r.send.MaxRSSKB, r.recv.MaxRSSKB) / 1024 }

//nolint:gochecknoglobals
var (
	refBottleneck = []refMetric{
		{"link utilization", "%", true, func(r run) float64 { return r.recv.GoodputMbps / r.net.BottleneckMbps * 100 }, nil, false},
		{"sender SRTT mean", "ms", false, func(r run) float64 { return r.send.SRTTMeanMs }, nil, false},
		{"sender SRTT p95", "ms", false, func(r run) float64 { return r.send.SRTTP95Ms }, nil, false},
	}
	refBulk = []refMetric{
		{"goodput", "Mbps", true, func(r run) float64 { return r.recv.GoodputMbps }, nil, false},
		{"completion", "s", false, func(r run) float64 { return r.recv.CompletionS }, nil, false},
		{"timeouts (mean/run)", "", false, timeouts, mean, false},
		{"retransmitted pkts", "", false, func(r run) float64 { return r.send.RetransPkts }, nil, false},
		{"data-path drops", "pkts", false, refDrops, nil, false},
		{"rtx − drops (≈ spurious)", "", false, func(r run) float64 { return r.send.RetransPkts - refDrops(r) }, nil, false},
		{"sender pkts/MB", "", false, func(r run) float64 { return r.send.PktsOut / mb(r) }, nil, false},
		{"receiver pkts/MB (acks; informational)", "", false, func(r run) float64 { return r.recv.PktsOut / mb(r) }, nil, true},
		{"system CPU", "ms/MB", false, func(r run) float64 { return sysMs(r) / mb(r) }, nil, false},
		{"process CPU (both)", "ms/MB", false, func(r run) float64 { return cpuMs(r) / mb(r) }, nil, false},
		{"allocs (both)", "/MB", false, userspaceOnly(func(r run) float64 { return (r.send.Mallocs + r.recv.Mallocs) / mb(r) }), nil, false},
		{"peak RSS", "MB", false, userspaceOnly(rssMB), nil, false},
	}
	refSmall = []refMetric{
		{"latency p50", "ms", false, func(r run) float64 { return r.recv.LatP50Ms }, nil, false},
		{"latency p99", "ms", false, func(r run) float64 { return r.recv.LatP99Ms }, nil, false},
		{"latency max", "ms", false, func(r run) float64 { return r.recv.LatMaxMs }, nil, false},
		{"sender pkts/msg", "", false, func(r run) float64 { return r.send.PktsOut / r.recv.Messages }, nil, false},
		{"receiver pkts/msg (acks; informational)", "", false, func(r run) float64 { return r.recv.PktsOut / r.recv.Messages }, nil, true},
		{"system CPU", "ms", false, sysMs, nil, false},
		{"process CPU (both)", "ms", false, cpuMs, nil, false},
		{"allocs (both)", "/msg", false, userspaceOnly(func(r run) float64 { return (r.send.Mallocs + r.recv.Mallocs) / r.recv.Messages }), nil, false},
		{"peak RSS", "MB", false, userspaceOnly(rssMB), nil, false},
	}
	refBurst = []refMetric{
		{"burst time p50", "ms", false, func(r run) float64 { return r.send.BurstP50Ms }, nil, false},
		{"burst time p90", "ms", false, func(r run) float64 { return r.send.BurstP90Ms }, nil, false},
		{"burst time p99", "ms", false, func(r run) float64 { return r.send.BurstP99Ms }, nil, false},
		{"burst time max", "ms", false, func(r run) float64 { return r.send.BurstMaxMs }, nil, false},
		{"timeouts (mean/run)", "", false, timeouts, mean, false},
		{"retransmitted pkts", "", false, func(r run) float64 { return r.send.RetransPkts }, nil, false},
		{"data-path drops", "pkts", false, refDrops, nil, false},
		{"sender pkts/msg", "", false, func(r run) float64 { return r.send.PktsOut / r.recv.Messages }, nil, false},
		{"system CPU", "ms", false, sysMs, nil, false},
		{"process CPU (both)", "ms", false, cpuMs, nil, false},
		{"peak RSS", "MB", false, userspaceOnly(rssMB), nil, false},
	}
)

func refReport(dir, title, meta, docs string) (string, error) {
	scenarios, err := os.ReadDir(dir)
	if err != nil {
		return "", err
	}
	idle = idleCPU{}
	if b, rerr := os.ReadFile(filepath.Join(dir, "baseline.json")); rerr == nil { //nolint:gosec
		_ = json.Unmarshal(b, &idle)
	}
	var sb, fair strings.Builder
	fmt.Fprintf(&sb, "## %s\n\n", title)
	if meta != "" {
		fmt.Fprintf(&sb, "%s\n\n", meta)
	}
	sb.WriteString("Median of N runs per transport; **bold** = best in the row; *sctp ÷ best* > 1 means pion/sctp " +
		"needs more (or, for ↑ rows, achieves less) than the best transport. *Informational* rows have no " +
		"best: fewer ACKs cost less on a clean path but can mean slower loss feedback under loss. Packets are ~1228 bytes on the wire " +
		"for every transport. **System CPU** is the whole machine's busy time (CPUs × wall time − idle, from " +
		"/proc/stat) over the sender's run, minus the idle rate measured before the runs " +
		fmt.Sprintf("(%.0f ms/s)", idle.Busy*1e3) + ": it counts kernel TCP's softirq work and the router's " +
		"netem work, so it compares all transports. It is n/a if, in any run, that idle allowance is over " +
		fmt.Sprintf("%.0f%%", maxIdleShare*100) + " of the measurement: in slow, mostly idle runs the " +
		"machine's background load swamps the transport's work. **Process CPU** (getrusage of sender + receiver) misses " +
		"softirq. Allocations and peak RSS are n/a for kernel TCP (its memory is kernel memory; Go counters " +
		"would measure only the harness). quic-go's CPU includes TLS 1.3 encryption.")
	if docs != "" {
		fmt.Fprintf(&sb, " [Reference scenarios](%s#reference-tcp-and-quic)", docs)
	}
	sb.WriteString("\n\n")
	for _, sc := range scenarios {
		if !sc.IsDir() {
			continue
		}
		d := filepath.Join(dir, sc.Name())
		if _, ferr := os.Stat(filepath.Join(d, "flows.json")); ferr == nil {
			row, ferr := fairRow(d, sc.Name())
			if ferr != nil {
				row = fmt.Sprintf("| %s | ⚠️ %v | | | | | |\n", sc.Name(), ferr)
			}
			fair.WriteString(row)

			continue
		}
		sb.WriteString(refTable(d, sc.Name(), docs))
	}
	if fair.Len() > 0 {
		fmt.Fprintf(&sb, "### Fairness: two flows on one bottleneck\n\n"+
			"Both flows start together; throughput is measured from %d s after the start to %d s before the first "+
			"flow ends. Share = flow a's fraction of the total (50%% is fair). Jain's index: 1 = equal, 0.5 = one "+
			"flow takes everything. Median [min–max] of N runs.\n\n", fairWarmupMs/1000, fairTailMs/1000)
		sb.WriteString("| pair (a vs b) | a (Mbps) | b (Mbps) | a's share | Jain | link utilization | timeouts a / b (mean) |\n" +
			"|---|---:|---:|---:|---:|---:|---:|\n")
		sb.WriteString(fair.String())
		sb.WriteString("\n")
	}

	return sb.String(), nil
}

func sortTransports(labels []string) {
	rank := func(s string) int {
		for i, t := range transportOrder {
			if t == s {
				return i
			}
		}

		return len(transportOrder)
	}
	sort.SliceStable(labels, func(i, j int) bool {
		if ri, rj := rank(labels[i]), rank(labels[j]); ri != rj {
			return ri < rj
		}

		return labels[i] < labels[j]
	})
}

func refTable(dir, name, docs string) string { //nolint:cyclop
	sends, _ := filepath.Glob(filepath.Join(dir, "*-*.send.json"))
	seen := map[string]bool{}
	var labels []string
	for _, s := range sends {
		b := strings.TrimSuffix(filepath.Base(s), ".send.json")
		l := b[:strings.LastIndex(b, "-")]
		if !seen[l] {
			seen[l] = true
			labels = append(labels, l)
		}
	}
	sortTransports(labels)
	runs := map[string][]run{}
	var failures []string
	for _, l := range labels {
		r, f := loadRuns(dir, l)
		runs[l], failures = r, append(failures, f...)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "### %s\n\n", name)
	sb.WriteString(about(dir, name, docs))
	var cols []string
	for _, l := range labels {
		if len(runs[l]) > 0 {
			cols = append(cols, l)
		}
	}
	if len(cols) == 0 {
		fmt.Fprintf(&sb, "⚠️ no successful runs; failures: %s\n\n", strings.Join(failures, "; "))

		return sb.String()
	}
	first := runs[cols[0]][0]
	metrics := refBulk
	switch {
	case first.recv.Workload == "small":
		metrics = refSmall
	case first.recv.Workload == "burst":
		metrics = refBurst
	case first.net.BottleneckMbps > 0:
		metrics = append(append([]refMetric{}, refBottleneck...), refBulk...)
	}
	sb.WriteString("| metric |")
	for _, c := range cols {
		fmt.Fprintf(&sb, " %s (N=%d) |", c, len(runs[c]))
	}
	sb.WriteString(" sctp ÷ best |\n|---|")
	sb.WriteString(strings.Repeat("---:|", len(cols)+1) + "\n")
	for _, m := range metrics {
		agg := m.agg
		if agg == nil {
			agg = median
		}
		vals := make([]float64, len(cols))
		for i, c := range cols {
			// One n/a run makes the cell n/a: aggregating only the remaining runs
			// would bias it (e.g. system CPU keeps exactly the noisiest runs).
			v := make([]float64, 0, len(runs[c]))
			for _, r := range runs[c] {
				if x := m.fn(r); !math.IsNaN(x) && !math.IsInf(x, 0) {
					v = append(v, x)
				}
			}
			vals[i] = math.NaN()
			if len(v) == len(runs[c]) {
				vals[i] = agg(v)
			}
		}
		best := -1
		for i, v := range vals {
			if math.IsNaN(v) {
				continue
			}
			if best < 0 || (m.higherBetter && v > vals[best]) || (!m.higherBetter && v < vals[best]) {
				best = i
			}
		}
		arrow := ""
		if m.higherBetter {
			arrow = " ↑"
		}
		label := m.name
		if m.unit != "" {
			label += " (" + m.unit + ")"
		}
		fmt.Fprintf(&sb, "| %s%s |", label, arrow)
		for i, v := range vals {
			switch {
			case math.IsNaN(v):
				sb.WriteString(" n/a |")
			case i == best && countValid(vals) > 1 && !m.info:
				fmt.Fprintf(&sb, " **%s** |", fmtNum(v))
			default:
				fmt.Fprintf(&sb, " %s |", fmtNum(v))
			}
		}
		ratio := ""
		if cols[0] == "sctp" && !m.info && best >= 0 && !math.IsNaN(vals[0]) && vals[best] != 0 {
			r := vals[0] / vals[best]
			if m.higherBetter && vals[0] != 0 {
				r = vals[best] / vals[0]
			}
			ratio = fmt.Sprintf("%.2f", r)
		}
		fmt.Fprintf(&sb, " %s |\n", ratio)
	}
	if len(failures) > 0 {
		fmt.Fprintf(&sb, "\n⚠️ %d failed run(s): %s\n", len(failures), strings.Join(failures, "; "))
	}
	sb.WriteString("\n")

	return sb.String()
}

func countValid(v []float64) int {
	n := 0
	for _, x := range v {
		if !math.IsNaN(x) {
			n++
		}
	}

	return n
}

type fairRun struct {
	a, b, share, jain, util, toA, toB float64
}

// fairShares computes each flow's throughput over the window where both are
// past warm-up and neither has finished.
func fairShares(a, b result, bottleneck float64) (fairRun, error) {
	end := func(r result) int64 { return r.BinStartUnixMs + int64(len(r.Bins))*binMs }
	from := max(a.BinStartUnixMs, b.BinStartUnixMs) + fairWarmupMs
	to := min(end(a), end(b)) - fairTailMs
	if to-from < 5000 {
		return fairRun{}, fmt.Errorf("overlap window only %d ms", to-from)
	}
	rate := func(r result) float64 {
		var bytes int64
		for i, v := range r.Bins {
			if t := r.BinStartUnixMs + int64(i)*binMs; t >= from && t+binMs <= to {
				bytes += v
			}
		}

		return float64(bytes) * 8 / (float64(to-from) / 1e3) / 1e6
	}
	fr := fairRun{a: rate(a), b: rate(b)}
	sum := fr.a + fr.b
	if sum == 0 {
		return fr, fmt.Errorf("no bytes in window")
	}
	fr.share = fr.a / sum
	fr.jain = sum * sum / (2 * (fr.a*fr.a + fr.b*fr.b))
	if bottleneck > 0 {
		fr.util = sum / bottleneck * 100
	}

	return fr, nil
}

const binMs = 100 // must match sctpbench

func fairRow(dir, name string) (string, error) {
	var flows struct{ A, B string }
	if b, err := os.ReadFile(filepath.Join(dir, "flows.json")); err == nil { //nolint:gosec
		_ = json.Unmarshal(b, &flows)
	}
	recvs, _ := filepath.Glob(filepath.Join(dir, "*.a.recv.json"))
	sort.Strings(recvs)
	var rs []fairRun
	var failures []string
	for _, ra := range recvs {
		p := strings.TrimSuffix(ra, ".a.recv.json")
		var loaded [4]result
		var lerr error
		for k, f := range []string{".a.recv.json", ".b.recv.json", ".a.send.json", ".b.send.json"} {
			r, err := load(p + f)
			if err == nil && !r.OK {
				err = fmt.Errorf("%s: %s", filepath.Base(p+f), r.Error)
			}
			if err != nil && lerr == nil {
				lerr = err
			}
			loaded[k] = r
		}
		if lerr != nil {
			failures = append(failures, lerr.Error())

			continue
		}
		var nr netResult
		if b, err := os.ReadFile(p + ".net.json"); err == nil { //nolint:gosec
			_ = json.Unmarshal(b, &nr)
		}
		fr, err := fairShares(loaded[0], loaded[1], nr.BottleneckMbps)
		if err != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", filepath.Base(p), err))

			continue
		}
		if t := loaded[2].Timeouts; t != nil {
			fr.toA = *t
		} else {
			fr.toA = math.NaN()
		}
		if t := loaded[3].Timeouts; t != nil {
			fr.toB = *t
		} else {
			fr.toB = math.NaN()
		}
		rs = append(rs, fr)
	}
	if len(rs) == 0 {
		return "", fmt.Errorf("no successful runs: %s", strings.Join(failures, "; "))
	}
	col := func(f func(fairRun) float64, pct bool) string {
		v := make([]float64, 0, len(rs))
		for _, r := range rs {
			if x := f(r); !math.IsNaN(x) {
				v = append(v, x)
			}
		}
		if len(v) == 0 {
			return "n/a"
		}
		sort.Float64s(v)
		scale := 1.0
		if pct {
			scale = 100
		}

		return fmt.Sprintf("%s [%s–%s]", fmtNum(median(v)*scale), fmtNum(v[0]*scale), fmtNum(v[len(v)-1]*scale))
	}
	meanOrNA := func(f func(fairRun) float64) string {
		v := make([]float64, 0, len(rs))
		for _, r := range rs {
			if x := f(r); !math.IsNaN(x) {
				v = append(v, x)
			}
		}
		if len(v) == 0 {
			return "n/a"
		}

		return fmtNum(mean(v))
	}
	pair := fmt.Sprintf("%s vs %s", flows.A, flows.B)
	row := fmt.Sprintf("| %s (N=%d) | %s | %s | %s%% | %s | %s%% | %s / %s |\n", pair, len(rs),
		col(func(r fairRun) float64 { return r.a }, false), col(func(r fairRun) float64 { return r.b }, false),
		col(func(r fairRun) float64 { return r.share }, true), col(func(r fairRun) float64 { return r.jain }, false),
		col(func(r fairRun) float64 { return r.util / 100 }, true),
		meanOrNA(func(r fairRun) float64 { return r.toA }), meanOrNA(func(r fairRun) float64 { return r.toB }))
	if len(failures) > 0 {
		row += fmt.Sprintf("| ⚠️ %s: %d failed: %s | | | | | | |\n", name, len(failures), strings.Join(failures, "; "))
	}

	return row, nil
}
