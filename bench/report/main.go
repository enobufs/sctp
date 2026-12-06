// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// Command report aggregates sctpbench results into a Markdown base-vs-head table,
// or with -ref into a transport comparison (ref.sh output, see ref.go).
//
// Layout expected under -dir:
//
//	<scenario>/<rev>-<i>.send.json
//	<scenario>/<rev>-<i>.recv.json
//
// where rev is "base" or "head". Differences are tested with an exact
// two-sided Mann-Whitney U (rank-sum permutation) test, as benchstat does.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

type wire struct {
	PacketsOut   float64 `json:"packets_out"`
	RtxChunksOut float64 `json:"rtx_chunks_out"`
	SACKsOut     float64 `json:"sacks_out"`
	Injected     float64 `json:"injected_drops"`
}

type result struct {
	OK          bool    `json:"ok"`
	Error       string  `json:"error"`
	Workload    string  `json:"workload"`
	Messages    float64 `json:"messages"`
	Bytes       float64 `json:"bytes"`
	CompletionS float64 `json:"completion_s"`
	GoodputMbps float64 `json:"goodput_mbps"`
	LatP50Ms    float64 `json:"lat_p50_ms"`
	LatP90Ms    float64 `json:"lat_p90_ms"`
	LatP99Ms    float64 `json:"lat_p99_ms"`
	CPUSeconds  float64 `json:"cpu_s"`
	Mallocs     float64 `json:"mallocs"`
	SRTTMeanMs  float64 `json:"srtt_mean_ms"`
	SRTTP95Ms   float64 `json:"srtt_p95_ms"`
	Collapses   float64 `json:"cwnd_collapses"`
	RtxP50Ms    float64 `json:"rtx_delay_p50_ms"`
	RtxP90Ms    float64 `json:"rtx_delay_p90_ms"`
	RtxMaxMs    float64 `json:"rtx_delay_max_ms"`
	ReRtxMaxMs  float64 `json:"rertx_delay_max_ms"`
	BurstP50Ms  float64 `json:"burst_p50_ms"`
	BurstP90Ms  float64 `json:"burst_p90_ms"`
	BurstMaxMs  float64 `json:"burst_max_ms"`
	Wire        wire    `json:"wire"`

	// Transport-neutral fields (reference runs).
	Transport      string   `json:"transport"`
	LatMaxMs       float64  `json:"lat_max_ms"`
	BurstP99Ms     float64  `json:"burst_p99_ms"`
	PktsOut        float64  `json:"pkts_out"`
	RetransPkts    float64  `json:"retrans_pkts"`
	Timeouts       *float64 `json:"timeouts"`
	MaxRSSKB       float64  `json:"max_rss_kb"`
	SysCPUSeconds  *float64 `json:"sys_cpu_s"`
	SysWindowS     float64  `json:"sys_window_s"`
	BinStartUnixMs int64    `json:"bin_start_unix_ms"`
	Bins           []int64  `json:"bins"`
}

type netResult struct {
	DataPathDrops  float64 `json:"data_path_drops"`
	SocketDrops    float64 `json:"socket_drops"`
	BottleneckMbps float64 `json:"bottleneck_mbps"`
}

type run struct {
	send, recv result
	net        netResult
}

type metric struct {
	name         string
	unit         string
	higherBetter bool
	fn           func(r run) float64
	// agg summarizes each side; nil means median. Rare-event counts use mean,
	// because a median hides "3 of 5 runs" vs "0 of 5 runs".
	agg func([]float64) float64
}

func mb(r run) float64 { return r.recv.Bytes / (1 << 20) }

// drops is every data packet lost on the way: qdisc drops, sender-injected drops,
// and datagrams dropped by a full UDP receive buffer at the receiver.
func drops(r run) float64 { return r.net.DataPathDrops + r.send.Wire.Injected + r.net.SocketDrops }

//nolint:gochecknoglobals
var (
	bulkMetrics = []metric{
		{"goodput", "Mbps", true, func(r run) float64 { return r.recv.GoodputMbps }, nil},
		{"completion", "s", false, func(r run) float64 { return r.recv.CompletionS }, nil},
		// T3-rtx timeouts, seen as cwnd collapsing to 1 MTU (sender, polled every 10 ms).
		{"timeouts (mean/run)", "", false, func(r run) float64 { return r.send.Collapses }, mean},
		{"retransmitted chunks", "", false, func(r run) float64 { return r.send.Wire.RtxChunksOut }, nil},
		{"data-path drops", "pkts", false, drops, nil},
		// > 0 means chunks were resent that the network never dropped (or a resend was lost again).
		{"rtx − drops (≈ spurious)", "", false, func(r run) float64 { return r.send.Wire.RtxChunksOut - drops(r) }, nil},
		// Loss-detection delay: original send -> first retransmission of the same TSN.
		{"rtx delay p50", "ms", false, func(r run) float64 { return r.send.RtxP50Ms }, nil},
		{"rtx delay p90", "ms", false, func(r run) float64 { return r.send.RtxP90Ms }, nil},
		// Lost retransmission: previous retransmission -> next one.
		{"lost-rtx delay max", "ms", false, func(r run) float64 { return r.send.ReRtxMaxMs }, nil},
		{"sender pkts/MB", "", false, func(r run) float64 { return r.send.Wire.PacketsOut / mb(r) }, nil},
		{"SACKs/MB", "", false, func(r run) float64 { return r.recv.Wire.SACKsOut / mb(r) }, nil},
		{"CPU (both)", "ms/MB", false, func(r run) float64 { return (r.send.CPUSeconds + r.recv.CPUSeconds) * 1e3 / mb(r) }, nil},
		{"allocs (both)", "/MB", false, func(r run) float64 { return (r.send.Mallocs + r.recv.Mallocs) / mb(r) }, nil},
	}
	// Shown first for scenarios with a rate-limited, tail-drop bottleneck.
	bottleneckMetrics = []metric{
		{"link utilization", "%", true, func(r run) float64 { return r.recv.GoodputMbps / r.net.BottleneckMbps * 100 }, nil},
		{"sender SRTT mean", "ms", false, func(r run) float64 { return r.send.SRTTMeanMs }, nil},
		{"sender SRTT p95", "ms", false, func(r run) float64 { return r.send.SRTTP95Ms }, nil},
	}
	// Request/response bursts with injected tail/head drops (loss recovery).
	burstMetrics = []metric{
		{"burst time p50", "ms", false, func(r run) float64 { return r.send.BurstP50Ms }, nil},
		{"burst time p90", "ms", false, func(r run) float64 { return r.send.BurstP90Ms }, nil},
		{"burst time max", "ms", false, func(r run) float64 { return r.send.BurstMaxMs }, nil},
		{"rtx delay p50", "ms", false, func(r run) float64 { return r.send.RtxP50Ms }, nil},
		{"rtx delay max", "ms", false, func(r run) float64 { return r.send.RtxMaxMs }, nil},
		{"lost-rtx delay max", "ms", false, func(r run) float64 { return r.send.ReRtxMaxMs }, nil},
		{"timeouts (mean/run)", "", false, func(r run) float64 { return r.send.Collapses }, mean},
		{"retransmitted chunks", "", false, func(r run) float64 { return r.send.Wire.RtxChunksOut }, nil},
		{"rtx − drops (≈ spurious)", "", false, func(r run) float64 { return r.send.Wire.RtxChunksOut - drops(r) }, nil},
		{"sender pkts/msg", "", false, func(r run) float64 { return r.send.Wire.PacketsOut / r.recv.Messages }, nil},
		{"CPU (both)", "ms", false, func(r run) float64 { return (r.send.CPUSeconds + r.recv.CPUSeconds) * 1e3 }, nil},
		{"allocs (both)", "/msg", false, func(r run) float64 { return (r.send.Mallocs + r.recv.Mallocs) / r.recv.Messages }, nil},
	}
	smallMetrics = []metric{
		{"latency p50", "ms", false, func(r run) float64 { return r.recv.LatP50Ms }, nil},
		{"latency p90", "ms", false, func(r run) float64 { return r.recv.LatP90Ms }, nil},
		{"latency p99", "ms", false, func(r run) float64 { return r.recv.LatP99Ms }, nil},
		{"sender pkts/msg", "", false, func(r run) float64 { return r.send.Wire.PacketsOut / r.recv.Messages }, nil},
		{"SACKs/msg", "", false, func(r run) float64 { return r.recv.Wire.SACKsOut / r.recv.Messages }, nil},
		{"CPU (both)", "ms", false, func(r run) float64 { return (r.send.CPUSeconds + r.recv.CPUSeconds) * 1e3 }, nil},
		{"allocs (both)", "/msg", false, func(r run) float64 { return (r.send.Mallocs + r.recv.Mallocs) / r.recv.Messages }, nil},
	}
)

const (
	alpha    = 0.05
	minDelta = 1.0 // percent; smaller significant changes are shown as ~
)

func main() {
	dir := flag.String("dir", "results", "results directory")
	title := flag.String("title", "SCTP benchmark: base vs head", "report heading")
	meta := flag.String("meta", "", "extra Markdown line under the heading (refs, N, runtime)")
	jsonOut := flag.String("json", "", "also write per-metric summary JSON here")
	docs := flag.String("docs", "", "URL of bench/README.md; adds per-scenario and metric links")
	ref := flag.Bool("ref", false, "reference report: transports side by side (ref.sh output)")
	flag.Parse()

	if *ref {
		if *title == flag.Lookup("title").DefValue {
			*title = "SCTP reference: pion/sctp vs TCP and QUIC"
		}
		out, err := refReport(*dir, *title, *meta, *docs)
		if err != nil {
			log.Fatal(err)
		}
		fmt.Print(out)

		return
	}

	scenarios, err := os.ReadDir(*dir)
	if err != nil {
		log.Fatal(err)
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "## %s\n\n", *title)
	if *meta != "" {
		fmt.Fprintf(&sb, "%s\n\n", *meta)
	}
	fmt.Fprintf(&sb, "Median of N runs per side. Δ is shown when an exact Mann-Whitney U test gives p < %.2f, "+
		"and |Δ| ≥ %.0f%%, otherwise `~`. 🟢 better, 🔴 worse. CV = coefficient of variation (noise). Report only, not a gate.", alpha, minDelta)
	if *docs != "" {
		fmt.Fprintf(&sb, " [Metric definitions](%s#metrics) · [How to read p and Δ](%s#reading-the-report-statistics)", *docs, *docs)
	}
	sb.WriteString("\n\n")

	var summary []map[string]any
	for _, sc := range scenarios {
		if !sc.IsDir() {
			continue
		}
		rows, s, rerr := scenarioTable(filepath.Join(*dir, sc.Name()), sc.Name(), *docs)
		if rerr != nil {
			fmt.Fprintf(&sb, "### %s\n\n%s⚠️ %v\n\n", sc.Name(), about(filepath.Join(*dir, sc.Name()), sc.Name(), *docs), rerr)

			continue
		}
		sb.WriteString(rows)
		summary = append(summary, s...)
	}
	fmt.Print(sb.String())

	if *jsonOut != "" {
		b, _ := json.MarshalIndent(summary, "", "  ")
		if err = os.WriteFile(*jsonOut, b, 0o600); err != nil {
			log.Fatal(err)
		}
	}
}

func load(path string) (result, error) {
	var r result
	b, err := os.ReadFile(path) //nolint:gosec
	if err != nil {
		return r, err
	}

	return r, json.Unmarshal(b, &r)
}

func loadRuns(dir, rev string) (runs []run, failures []string) {
	sends, _ := filepath.Glob(filepath.Join(dir, rev+"-*.send.json"))
	sort.Strings(sends)
	for _, sp := range sends {
		rp := strings.TrimSuffix(sp, ".send.json") + ".recv.json"
		s, err1 := load(sp)
		r, err2 := load(rp)
		switch {
		case err1 != nil || err2 != nil:
			failures = append(failures, fmt.Sprintf("%s: missing result", filepath.Base(sp)))
		case !s.OK || !r.OK:
			failures = append(failures, fmt.Sprintf("%s: send=%q recv=%q", filepath.Base(rp), s.Error, r.Error))
		default:
			var nr netResult
			if b, rerr := os.ReadFile(strings.TrimSuffix(sp, ".send.json") + ".net.json"); rerr == nil { //nolint:gosec
				_ = json.Unmarshal(b, &nr)
			}
			runs = append(runs, run{send: s, recv: r, net: nr})
		}
	}

	return runs, failures
}

// about returns the scenario's one-line description (written by run.sh) and a
// link to its README section, as a Markdown paragraph, or "" if neither exists.
func about(dir, name, docs string) string {
	b, _ := os.ReadFile(filepath.Join(dir, "about.txt")) //nolint:gosec // results dir is ours
	line := strings.TrimSpace(string(b))
	if docs != "" {
		if line != "" {
			line += " "
		}
		line += fmt.Sprintf("[What does it do? ⓘ](%s#%s)", docs, name)
	}
	if line == "" {
		return ""
	}

	return line + "\n\n"
}

func scenarioTable(dir, name, docs string) (string, []map[string]any, error) { //nolint:cyclop
	base, bf := loadRuns(dir, "base")
	head, hf := loadRuns(dir, "head")
	if len(base) == 0 || len(head) == 0 {
		return "", nil, fmt.Errorf("no successful runs (base %d, head %d); failures: %v", len(base), len(head), append(bf, hf...))
	}
	metrics := bulkMetrics
	switch {
	case base[0].recv.Workload == "small":
		metrics = smallMetrics
	case base[0].recv.Workload == "burst":
		metrics = burstMetrics
	case base[0].net.BottleneckMbps > 0:
		metrics = append(append([]metric{}, bottleneckMetrics...), bulkMetrics...)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "### %s  (N base=%d, head=%d)\n\n", name, len(base), len(head))
	sb.WriteString(about(dir, name, docs))
	sb.WriteString("| metric | base | head | Δ | p | CV base | CV head |\n|---|---:|---:|---:|---:|---:|---:|\n")
	var summary []map[string]any
	var hidden []string
	for _, m := range metrics {
		a, b := values(base, m), values(head, m)
		if allZero(a) && allZero(b) {
			hidden = append(hidden, m.name)

			continue
		}
		agg := m.agg
		if agg == nil {
			agg = median
		}
		ma, mb := agg(a), agg(b)
		p := mannWhitneyP(a, b)
		delta := "~"
		var d float64
		if ma != 0 {
			d = (mb - ma) / math.Abs(ma) * 100
		}
		if p < alpha && math.Abs(d) >= minDelta {
			mark := "🔴"
			if (mb > ma) == m.higherBetter {
				mark = "🟢"
			}
			delta = fmt.Sprintf("%s %+.1f%%", mark, d)
		}
		label := m.name
		if m.unit != "" {
			label += " (" + m.unit + ")"
		}
		fmt.Fprintf(&sb, "| %s | %s | %s | %s | %.3f | %.1f%% | %.1f%% |\n",
			label, fmtNum(ma), fmtNum(mb), delta, p, cv(a)*100, cv(b)*100)
		summary = append(summary, map[string]any{
			"scenario": name, "metric": label, "base_median": ma, "head_median": mb,
			"delta_pct": d, "p": p, "cv_base": cv(a), "cv_head": cv(b), "n_base": len(a), "n_head": len(b),
		})
	}
	if len(hidden) > 0 {
		fmt.Fprintf(&sb, "\nZero in every run (hidden): %s.\n", strings.Join(hidden, ", "))
	}
	if f := append(bf, hf...); len(f) > 0 {
		fmt.Fprintf(&sb, "\n⚠️ %d failed run(s): %s\n", len(f), strings.Join(f, "; "))
	}
	sb.WriteString("\n")

	return sb.String(), summary, nil
}

func values(runs []run, m metric) []float64 {
	v := make([]float64, len(runs))
	for i, r := range runs {
		v[i] = m.fn(r)
	}

	return v
}

func fmtNum(v float64) string {
	switch a := math.Abs(v); {
	case a == 0:
		return "0"
	case a >= 1000:
		return fmt.Sprintf("%.0f", v)
	case a >= 10:
		return fmt.Sprintf("%.1f", v)
	default:
		return fmt.Sprintf("%.3g", v)
	}
}

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}

	return (s[n/2-1] + s[n/2]) / 2
}

func allZero(v []float64) bool {
	for _, x := range v {
		if x != 0 {
			return false
		}
	}

	return true
}

func mean(v []float64) float64 {
	var sum float64
	for _, x := range v {
		sum += x
	}

	return sum / float64(len(v))
}

func cv(v []float64) float64 {
	var mean float64
	for _, x := range v {
		mean += x
	}
	mean /= float64(len(v))
	if mean == 0 || len(v) < 2 {
		return 0
	}
	var ss float64
	for _, x := range v {
		ss += (x - mean) * (x - mean)
	}

	return math.Sqrt(ss/float64(len(v)-1)) / math.Abs(mean)
}

// mannWhitneyP returns the exact two-sided p-value of the rank-sum test
// conditional on the observed ties: the null distribution of group a's rank sum
// over all C(n+m, n) splits of the pooled midranks, counted by dynamic
// programming over doubled (integer) midranks. Works for N=20+ per side.
// For 0/1 data this is Fisher's exact test.
func mannWhitneyP(a, b []float64) float64 {
	n, m := len(a), len(b)
	pooled := make([]float64, 0, n+m)
	pooled = append(pooled, a...)
	pooled = append(pooled, b...)
	ranks := midranks(pooled)
	r2 := make([]int, len(ranks)) // 2*midrank is always an integer
	maxSum := 0
	obs := 0
	for i, r := range ranks {
		r2[i] = int(math.Round(2 * r))
		maxSum += r2[i]
		if i < n {
			obs += r2[i]
		}
	}
	// ways[k][s]: number of k-subsets with doubled rank sum s.
	ways := make([][]float64, n+1)
	for k := range ways {
		ways[k] = make([]float64, maxSum+1)
	}
	ways[0][0] = 1
	for _, r := range r2 {
		for k := n; k >= 1; k-- {
			for s := maxSum; s >= r; s-- {
				ways[k][s] += ways[k-1][s-r]
			}
		}
	}
	expect2 := float64(n * (n + m + 1)) // 2 × expected rank sum
	dev := math.Abs(float64(obs)-expect2) - 1e-9
	var total, extreme float64
	for s, w := range ways[n] {
		total += w
		if math.Abs(float64(s)-expect2) >= dev {
			extreme += w
		}
	}

	return extreme / total
}

func midranks(v []float64) []float64 {
	idx := make([]int, len(v))
	for i := range idx {
		idx[i] = i
	}
	sort.Slice(idx, func(i, j int) bool { return v[idx[i]] < v[idx[j]] })
	r := make([]float64, len(v))
	for i := 0; i < len(idx); {
		j := i
		for j+1 < len(idx) && v[idx[j+1]] == v[idx[i]] {
			j++
		}
		mid := float64(i+j)/2 + 1
		for k := i; k <= j; k++ {
			r[idx[k]] = mid
		}
		i = j + 1
	}

	return r
}
