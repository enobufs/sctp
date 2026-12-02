// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// Command report aggregates sctpbench results into a Markdown base-vs-head table.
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
	Wire        wire    `json:"wire"`
}

type netResult struct {
	DataPathDrops  float64 `json:"data_path_drops"`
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
}

func mb(r run) float64 { return r.recv.Bytes / (1 << 20) }

//nolint:gochecknoglobals
var (
	bulkMetrics = []metric{
		{"goodput", "Mbps", true, func(r run) float64 { return r.recv.GoodputMbps }},
		{"completion", "s", false, func(r run) float64 { return r.recv.CompletionS }},
		{"retransmitted chunks", "", false, func(r run) float64 { return r.send.Wire.RtxChunksOut }},
		{"data-path drops", "pkts", false, func(r run) float64 { return r.net.DataPathDrops }},
		// > 0 means chunks were resent that the network never dropped (or a resend was lost again).
		{"rtx − drops (≈ spurious)", "", false, func(r run) float64 { return r.send.Wire.RtxChunksOut - r.net.DataPathDrops }},
		{"sender pkts/MB", "", false, func(r run) float64 { return r.send.Wire.PacketsOut / mb(r) }},
		{"SACKs/MB", "", false, func(r run) float64 { return r.recv.Wire.SACKsOut / mb(r) }},
		{"CPU (both)", "ms/MB", false, func(r run) float64 { return (r.send.CPUSeconds + r.recv.CPUSeconds) * 1e3 / mb(r) }},
		{"allocs (both)", "/MB", false, func(r run) float64 { return (r.send.Mallocs + r.recv.Mallocs) / mb(r) }},
	}
	// Shown first for scenarios with a rate-limited, tail-drop bottleneck.
	bottleneckMetrics = []metric{
		{"link utilization", "%", true, func(r run) float64 { return r.recv.GoodputMbps / r.net.BottleneckMbps * 100 }},
		{"sender SRTT mean", "ms", false, func(r run) float64 { return r.send.SRTTMeanMs }},
		{"sender SRTT p95", "ms", false, func(r run) float64 { return r.send.SRTTP95Ms }},
	}
	smallMetrics = []metric{
		{"latency p50", "ms", false, func(r run) float64 { return r.recv.LatP50Ms }},
		{"latency p90", "ms", false, func(r run) float64 { return r.recv.LatP90Ms }},
		{"latency p99", "ms", false, func(r run) float64 { return r.recv.LatP99Ms }},
		{"sender pkts/msg", "", false, func(r run) float64 { return r.send.Wire.PacketsOut / r.recv.Messages }},
		{"SACKs/msg", "", false, func(r run) float64 { return r.recv.Wire.SACKsOut / r.recv.Messages }},
		{"CPU (both)", "ms", false, func(r run) float64 { return (r.send.CPUSeconds + r.recv.CPUSeconds) * 1e3 }},
		{"allocs (both)", "/msg", false, func(r run) float64 { return (r.send.Mallocs + r.recv.Mallocs) / r.recv.Messages }},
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
	flag.Parse()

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
		"and |Δ| ≥ %.0f%%, otherwise `~`. 🟢 better, 🔴 worse. CV = coefficient of variation (noise). Report only, not a gate.\n\n", alpha, minDelta)

	var summary []map[string]any
	for _, sc := range scenarios {
		if !sc.IsDir() {
			continue
		}
		rows, s, rerr := scenarioTable(filepath.Join(*dir, sc.Name()), sc.Name())
		if rerr != nil {
			fmt.Fprintf(&sb, "### %s\n\n⚠️ %v\n\n", sc.Name(), rerr)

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

func scenarioTable(dir, name string) (string, []map[string]any, error) { //nolint:cyclop
	base, bf := loadRuns(dir, "base")
	head, hf := loadRuns(dir, "head")
	if len(base) == 0 || len(head) == 0 {
		return "", nil, fmt.Errorf("no successful runs (base %d, head %d); failures: %v", len(base), len(head), append(bf, hf...))
	}
	metrics := bulkMetrics
	switch {
	case base[0].recv.Workload == "small":
		metrics = smallMetrics
	case base[0].net.BottleneckMbps > 0:
		metrics = append(append([]metric{}, bottleneckMetrics...), bulkMetrics...)
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "### %s  (N base=%d, head=%d)\n\n", name, len(base), len(head))
	sb.WriteString("| metric | base | head | Δ | p | CV base | CV head |\n|---|---:|---:|---:|---:|---:|---:|\n")
	var summary []map[string]any
	for _, m := range metrics {
		a, b := values(base, m), values(head, m)
		ma, mb := median(a), median(b)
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

// mannWhitneyP returns the exact two-sided p-value of the rank-sum test by
// enumerating every assignment of the pooled midranks to group a. Ties are
// handled exactly. Fine for n+m <= ~24.
func mannWhitneyP(a, b []float64) float64 {
	n, m := len(a), len(b)
	pooled := make([]float64, 0, n+m)
	pooled = append(pooled, a...)
	pooled = append(pooled, b...)
	ranks := midranks(pooled)
	var obs float64
	for i := 0; i < n; i++ {
		obs += ranks[i]
	}
	expect := float64(n) * float64(n+m+1) / 2
	dev := math.Abs(obs-expect) - 1e-9

	var total, extreme float64
	var rec func(start, picked int, sum float64)
	rec = func(start, picked int, sum float64) {
		if picked == n {
			total++
			if math.Abs(sum-expect) >= dev {
				extreme++
			}

			return
		}
		for i := start; i <= len(ranks)-(n-picked); i++ {
			rec(i+1, picked+1, sum+ranks[i])
		}
	}
	rec(0, 0, 0)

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
