// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

// Command sctpbench is one peer of a pion/sctp benchmark run.
//
// Run the receiver and the sender with identical workload flags, normally in
// two network namespaces joined by a netem-impaired veth pair (see ../netns.sh):
//
//	sctpbench -role recv -local 10.99.0.2:5000 -remote 10.99.0.1:5000 -workload bulk -size 20MB -out r.json
//	sctpbench -role send -local 10.99.0.1:5000 -remote 10.99.0.2:5000 -workload bulk -size 20MB -out s.json
//
// SCTP runs directly over a connected UDP socket (no DTLS/ICE). Only long-standing
// public API is used, so the same source builds against old and new pion/sctp revisions.
//
// -transport tcp (Linux kernel TCP, -cc reno|cubic|bbr) and -transport quic (quic-go)
// run the same workloads over a reliable ordered byte stream, as a reference for
// what mature transports achieve on the same path. See transport.go.
package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"runtime"
	"runtime/pprof"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	hdrLen       = 16 // seq(8) + send time unix ns(8)
	doneMarker   = "done"
	ackMarker    = "ack"
	readBufBytes = 1 << 17
	// lastFlag marks the final message of a stream workload (top bit of seq).
	lastFlag = uint64(1) << 63
	// binMs is the receiver's throughput time-series resolution (stream workload).
	binMs = 100
)

type options struct {
	role, local, remote, workload, out string
	size                               int64
	msgSize, rate                      int
	duration, timeout                  time.Duration
	cpuProfile, memProfile             string
	mutexProfile, blockProfile         string
	burst, bursts                      int
	drop                               string
	seed                               uint64
	transport, cc                      string
	mss                                int
}

// Result is what each peer writes to -out.
type Result struct {
	Role      string `json:"role"`
	Workload  string `json:"workload"`
	Transport string `json:"transport"`
	CC        string `json:"cc,omitempty"`
	OK        bool   `json:"ok"`
	Error     string `json:"error,omitempty"`

	// Receiver side.
	Messages    int64   `json:"messages,omitempty"`
	Bytes       int64   `json:"bytes,omitempty"`
	CompletionS float64 `json:"completion_s,omitempty"` // first send -> last receive
	GoodputMbps float64 `json:"goodput_mbps,omitempty"`
	LatP50Ms    float64 `json:"lat_p50_ms,omitempty"`
	LatP90Ms    float64 `json:"lat_p90_ms,omitempty"`
	LatP99Ms    float64 `json:"lat_p99_ms,omitempty"`
	LatMaxMs    float64 `json:"lat_max_ms,omitempty"`

	// Both sides.
	SetupS     float64 `json:"setup_s"`
	CPUSeconds float64 `json:"cpu_s"`
	Mallocs    uint64  `json:"mallocs"`
	AllocBytes uint64  `json:"alloc_bytes"`
	Goroutines int     `json:"goroutines_end"`
	MaxRSSKB   int64   `json:"max_rss_kb"`
	// Sender only: machine-wide busy CPU over the same window as CPUSeconds (all
	// processes and kernel work, incl. softirq; see sysSnap), and that window's
	// wall time, so an idle baseline rate can be subtracted. Linux only.
	SysCPUSeconds *float64  `json:"sys_cpu_s,omitempty"`
	SysWindowS    float64   `json:"sys_window_s,omitempty"`
	Wire          WireStats `json:"wire"` // SCTP only

	// Transport-neutral counters (all transports), filled by benchConn.Finish.
	// PktsOut: packets this endpoint sent (SCTP/QUIC: datagrams; TCP: segments, data
	// segments only on the sender). RetransPkts: SCTP retransmitted DATA chunks,
	// TCP retransmitted segments, QUIC packets declared lost. Timeouts: SCTP T3-rtx
	// (cwnd collapses), TCP RTOs (tcpi_total_rto); nil when the stack doesn't expose it.
	PktsOut     uint64 `json:"pkts_out"`
	RetransPkts uint64 `json:"retrans_pkts"`
	Timeouts    *int   `json:"timeouts,omitempty"`

	// Stream workload (receiver): bytes received per binMs bin, starting at
	// BinStartUnixMs. Used to compute throughput shares of competing flows.
	BinStartUnixMs int64   `json:"bin_start_unix_ms,omitempty"`
	Bins           []int64 `json:"bins,omitempty"`

	// Sender only: SRTT sampled every traceInterval during the transfer.
	// SRTT above the path's base RTT is queueing delay at the bottleneck.
	SRTTMeanMs float64  `json:"srtt_mean_ms,omitempty"`
	SRTTP95Ms  float64  `json:"srtt_p95_ms,omitempty"`
	Trace      []Sample `json:"trace,omitempty"`
	// CwndCollapses counts entries of cwnd into the 1-MTU range. In pion/sctp only
	// a T3-rtx timeout sets cwnd that low (fast recovery floors it at 4 MTU), so this
	// is the number of RTO episodes; back-to-back T3 expiries count once.
	CwndCollapses int `json:"cwnd_collapses"`
	// Loss-detection delay summaries from Wire.RtxDelaysMs / ReRtxDelaysMs (ms).
	RtxDelayP50Ms   float64 `json:"rtx_delay_p50_ms"`
	RtxDelayP90Ms   float64 `json:"rtx_delay_p90_ms"`
	RtxDelayMaxMs   float64 `json:"rtx_delay_max_ms"`
	ReRtxDelayP50Ms float64 `json:"rertx_delay_p50_ms"`
	ReRtxDelayMaxMs float64 `json:"rertx_delay_max_ms"`
	// Burst workload: time from a burst's first Write to the receiver's reply.
	BurstP50Ms float64 `json:"burst_p50_ms,omitempty"`
	BurstP90Ms float64 `json:"burst_p90_ms,omitempty"`
	BurstP99Ms float64 `json:"burst_p99_ms,omitempty"`
	BurstMaxMs float64 `json:"burst_max_ms,omitempty"`

	// End-of-run congestion state (SCTP: exported association getters).
	SRTTMs   float64 `json:"srtt_ms"`
	CWNDEnd  uint32  `json:"cwnd_end"`
	RWNDEnd  uint32  `json:"rwnd_end"`
	AssocTxB uint64  `json:"assoc_bytes_sent"`
	AssocRxB uint64  `json:"assoc_bytes_received"`
}

// Sample is one point of the sender's congestion-control time series.
type Sample struct {
	TMs    int64   `json:"t_ms"`
	CWND   uint32  `json:"cwnd"`
	RWND   uint32  `json:"rwnd"`
	SRTTMs float64 `json:"srtt_ms"`
}

const (
	traceInterval = 100 * time.Millisecond
	// pollInterval is how often cwnd is checked for collapses. After a T3 timeout cwnd
	// stays at 1 MTU for at least one RTT, so 10 ms catches it on every path here.
	pollInterval = 10 * time.Millisecond
	// collapseMTUs: cwnd below this many MTUs means a T3 timeout (initial cwnd and
	// the fast-recovery floor are both >= ~3.7 MTU).
	collapseMTUs = 2
)

type ccTrace struct {
	samples   []Sample
	collapses int
}

// sampleCC records cwnd/rwnd/SRTT every traceInterval and counts cwnd collapses
// until stop is closed.
func sampleCC(c benchConn, stop <-chan struct{}, out chan<- ccTrace) {
	var tr ccTrace
	start := time.Now()
	nextSample := start
	tick := time.NewTicker(pollInterval)
	defer tick.Stop()
	collapsed := false
	for {
		select {
		case <-stop:
			out <- tr

			return
		case now := <-tick.C:
			cc := c.CC()
			cwnd := cc.CWND
			low := cc.MTU > 0 && cwnd > 0 && cwnd < collapseMTUs*cc.MTU
			if low && !collapsed {
				tr.collapses++
			}
			collapsed = low
			if !now.Before(nextSample) {
				nextSample = nextSample.Add(traceInterval)
				tr.samples = append(tr.samples, Sample{
					TMs: now.Sub(start).Milliseconds(), CWND: cwnd, RWND: cc.RWND, SRTTMs: cc.SRTTMs,
				})
			}
		}
	}
}

func main() {
	opt := parseFlags()
	res := Result{Role: opt.role, Workload: opt.workload, Transport: opt.transport, CC: opt.cc}
	err := run(opt, &res)
	if err != nil {
		res.Error = err.Error()
		log.Printf("sctpbench %s: %v", opt.role, err)
	}
	res.OK = err == nil
	if werr := writeJSON(opt.out, &res); werr != nil {
		log.Fatal(werr)
	}
	if err != nil {
		os.Exit(1)
	}
}

func parseFlags() options {
	var opt options
	var size string
	flag.StringVar(&opt.role, "role", "", "send or recv")
	flag.StringVar(&opt.local, "local", "", "local UDP addr")
	flag.StringVar(&opt.remote, "remote", "", "remote UDP addr")
	flag.StringVar(&opt.workload, "workload", "bulk", "bulk | small | burst | stream")
	flag.StringVar(&opt.transport, "transport", "sctp", "sctp | tcp | quic")
	flag.StringVar(&opt.cc, "cc", "", "tcp: congestion control (reno, cubic, bbr); default: system default")
	flag.IntVar(&opt.mss, "mss", refMSS, "tcp: TCP_MAXSEG, so packets match SCTP/QUIC size (0 = kernel default)")
	flag.StringVar(&size, "size", "20MB", "bulk: total bytes (KB/MB suffix ok)")
	flag.IntVar(&opt.msgSize, "msgsize", 0, "message size in bytes (default bulk 16384, small 100, burst 1000)")
	flag.IntVar(&opt.burst, "burst", 4, "burst: messages per burst; the receiver replies after each burst")
	flag.IntVar(&opt.bursts, "bursts", 40, "burst: number of bursts")
	flag.StringVar(&opt.drop, "drop", "", "sender: deterministic drop rules, e.g. tail:4 or rand:0.01,rtx:0.2 (see wire.go)")
	flag.Uint64Var(&opt.seed, "seed", 1, "seed for rand/rtx drop rules")
	flag.IntVar(&opt.rate, "rate", 500, "small: messages per second")
	flag.DurationVar(&opt.duration, "duration", 10*time.Second, "small, stream: send duration")
	flag.DurationVar(&opt.timeout, "timeout", 3*time.Minute, "abort the run after this long")
	flag.StringVar(&opt.out, "out", "", "result JSON path (default stdout)")
	flag.StringVar(&opt.cpuProfile, "cpuprofile", "", "write CPU profile")
	flag.StringVar(&opt.memProfile, "memprofile", "", "write allocs profile")
	flag.StringVar(&opt.mutexProfile, "mutexprofile", "", "write mutex profile")
	flag.StringVar(&opt.blockProfile, "blockprofile", "", "write block profile")
	flag.Parse()

	n, err := parseSize(size)
	if err != nil {
		log.Fatalf("-size: %v", err)
	}
	opt.size = n
	if opt.msgSize == 0 {
		switch opt.workload {
		case "small":
			opt.msgSize = 100
		case "burst":
			// One DATA chunk per packet (MTU ~1200), so TSN offsets map to messages.
			opt.msgSize = 1000
		default:
			opt.msgSize = 16384
		}
	}
	if opt.msgSize < hdrLen {
		log.Fatalf("-msgsize must be >= %d", hdrLen)
	}

	return opt
}

func parseSize(s string) (int64, error) {
	mult := int64(1)
	u := strings.ToUpper(s)
	switch {
	case strings.HasSuffix(u, "MB"):
		mult, u = 1<<20, strings.TrimSuffix(u, "MB")
	case strings.HasSuffix(u, "KB"):
		mult, u = 1<<10, strings.TrimSuffix(u, "KB")
	}
	n, err := strconv.ParseInt(u, 10, 64)

	return n * mult, err
}

// expectedMessages returns how many messages the workload sends (-1: unknown).
func (o options) expectedMessages() int64 {
	switch o.workload {
	case "small":
		return int64(o.duration.Seconds() * float64(o.rate))
	case "burst":
		return int64(o.burst) * int64(o.bursts)
	case "stream":
		return -1 // until the sender's last-flagged message
	}

	return (o.size + int64(o.msgSize) - 1) / int64(o.msgSize)
}

func run(opt options, res *Result) error { //nolint:cyclop
	switch opt.workload {
	case "bulk", "small", "burst", "stream":
	default:
		return fmt.Errorf("unknown workload %q", opt.workload)
	}
	if opt.role != "send" && opt.role != "recv" {
		return fmt.Errorf("unknown role %q", opt.role)
	}
	stopProf, err := startProfiles(opt)
	if err != nil {
		return err
	}
	defer stopProf()

	// A hung peer must not hang CI: write what we know and exit.
	deadline := time.AfterFunc(opt.timeout, func() {
		log.Printf("timeout after %v, aborting", opt.timeout)
		_ = writeJSON(opt.out, &Result{Role: opt.role, Workload: opt.workload, Transport: opt.transport,
			Error: fmt.Sprintf("timeout after %v", opt.timeout)})
		os.Exit(1)
	})
	defer deadline.Stop()

	cpu0 := cpuSeconds()
	sys0 := readSysSnap()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	t0 := time.Now()

	var c benchConn
	switch opt.transport {
	case "sctp":
		c, err = newSCTPConn(opt)
	case "tcp":
		c, err = newTCPConn(opt)
	case "quic":
		c, err = newQUICConn(opt)
	default:
		err = fmt.Errorf("unknown transport %q", opt.transport)
	}
	if err != nil {
		return fmt.Errorf("%s setup: %w", opt.transport, err)
	}
	res.SetupS = time.Since(t0).Seconds()

	if opt.role == "send" {
		stop, trCh := make(chan struct{}), make(chan ccTrace, 1)
		go sampleCC(c, stop, trCh)
		err = runSender(opt, c, res)
		close(stop)
		tr := <-trCh
		res.Trace, res.CwndCollapses = tr.samples, tr.collapses
		res.SRTTMeanMs, res.SRTTP95Ms = srttStats(res.Trace)
	} else {
		err = runReceiver(opt, c, res)
	}

	var ms1 runtime.MemStats
	runtime.ReadMemStats(&ms1)
	res.CPUSeconds = cpuSeconds() - cpu0
	if sys1 := readSysSnap(); opt.role == "send" {
		if busy, ok := sys1.busySince(sys0); ok {
			res.SysCPUSeconds, res.SysWindowS = &busy, sys1.at.Sub(sys0.at).Seconds()
		}
	}
	res.Mallocs = ms1.Mallocs - ms0.Mallocs
	res.AllocBytes = ms1.TotalAlloc - ms0.TotalAlloc
	res.Goroutines = runtime.NumGoroutine()
	res.MaxRSSKB = maxRSSKB()
	c.Finish(res)
	if opt.role == "send" && opt.transport == "sctp" {
		// Only a T3-rtx timeout collapses pion's cwnd (see collapseMTUs).
		n := res.CwndCollapses
		res.Timeouts = &n
	}

	if opt.memProfile != "" {
		if perr := writeProfile("allocs", opt.memProfile); perr != nil && err == nil {
			err = perr
		}
	}
	_ = c.Close()

	return err
}

func runSender(opt options, c benchConn, res *Result) error { //nolint:cyclop,gocognit
	total := opt.expectedMessages()
	msg := make([]byte, opt.msgSize)
	reply := make([]byte, 64)
	var burstMs []float64
	var burstStart time.Time
	var interval time.Duration
	if opt.workload == "small" {
		interval = time.Second / time.Duration(opt.rate)
	}
	start := time.Now()
	for i := int64(0); total < 0 || i < total; i++ {
		if interval > 0 {
			if d := time.Until(start.Add(time.Duration(i) * interval)); d > 0 {
				time.Sleep(d)
			}
		}
		n := len(msg)
		if opt.workload == "bulk" && i == total-1 {
			if rem := opt.size - i*int64(opt.msgSize); rem >= hdrLen {
				n = int(rem)
			}
		}
		if opt.workload == "burst" && i%int64(opt.burst) == 0 {
			burstStart = time.Now()
		}
		seq := uint64(i) //nolint:gosec
		last := opt.workload == "stream" && time.Since(start) >= opt.duration
		if last {
			seq |= lastFlag
		}
		binary.BigEndian.PutUint64(msg[0:8], seq)
		binary.BigEndian.PutUint64(msg[8:16], uint64(time.Now().UnixNano())) //nolint:gosec
		if err := c.WriteMsg(msg[:n]); err != nil {
			return fmt.Errorf("write #%d: %w", i, err)
		}
		if last {
			break
		}
		// Burst: wait for the receiver's reply before the next burst, so the sender
		// is idle after each burst and a lost last chunk is a true tail loss.
		if opt.workload == "burst" && (i+1)%int64(opt.burst) == 0 {
			rn, rerr := c.ReadMsg(reply)
			if rerr != nil {
				return fmt.Errorf("waiting for burst reply: %w", rerr)
			}
			if string(reply[:rn]) != ackMarker {
				return fmt.Errorf("unexpected burst reply %q", reply[:rn])
			}
			burstMs = append(burstMs, float64(time.Since(burstStart).Microseconds())/1e3)
		}
	}
	if len(burstMs) > 0 {
		res.BurstP50Ms, res.BurstP90Ms, res.BurstMaxMs = summarize(burstMs)
		sort.Float64s(burstMs)
		res.BurstP99Ms = pct(burstMs, 99)
	}

	// Wait for the receiver to confirm it got everything, so retransmissions
	// and the sender's CPU for the tail are included.
	buf := make([]byte, 64)
	n, err := c.ReadMsg(buf)
	if err != nil {
		return fmt.Errorf("waiting for done: %w", err)
	}
	if string(buf[:n]) != doneMarker {
		return fmt.Errorf("unexpected reply %q", buf[:n])
	}
	c.Linger()

	return nil
}

func runReceiver(opt options, c benchConn, res *Result) error { //nolint:cyclop
	total := opt.expectedMessages()
	lat := make([]float64, 0, max(total, 1024))
	buf := make([]byte, readBufBytes)
	var firstSend int64
	var bytes int64
	var lastRecv time.Time
	for total < 0 || res.Messages < total {
		n, rerr := c.ReadMsg(buf)
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				rerr = io.ErrUnexpectedEOF
			}

			return fmt.Errorf("read after %d msgs: %w", res.Messages, rerr)
		}
		lastRecv = time.Now()
		if n < hdrLen {
			return fmt.Errorf("short message (%d bytes)", n)
		}
		seq := binary.BigEndian.Uint64(buf[0:8])
		sent := int64(binary.BigEndian.Uint64(buf[8:16])) //nolint:gosec
		if res.Messages == 0 {
			firstSend = sent
		}
		lat = append(lat, float64(lastRecv.UnixNano()-sent)/1e6)
		bytes += int64(n)
		res.Messages++
		if opt.workload == "stream" {
			res.addToBin(lastRecv, n)
			if seq&lastFlag != 0 {
				break
			}
		}
		if opt.workload == "burst" && res.Messages%int64(opt.burst) == 0 {
			if err := c.WriteMsg([]byte(ackMarker)); err != nil {
				return fmt.Errorf("write burst reply: %w", err)
			}
		}
	}
	res.Bytes = bytes
	res.CompletionS = float64(lastRecv.UnixNano()-firstSend) / 1e9
	if res.CompletionS > 0 {
		res.GoodputMbps = float64(bytes) * 8 / res.CompletionS / 1e6
	}
	sort.Float64s(lat)
	res.LatP50Ms, res.LatP90Ms, res.LatP99Ms = pct(lat, 50), pct(lat, 90), pct(lat, 99)
	res.LatMaxMs = lat[len(lat)-1]

	if err := c.WriteMsg([]byte(doneMarker)); err != nil {
		return fmt.Errorf("write done: %w", err)
	}
	// Give the done message time to be acknowledged before closing.
	c.Drain(2 * time.Second)

	return nil
}

// addToBin adds n bytes received at t to the throughput time series.
func (r *Result) addToBin(t time.Time, n int) {
	ms := t.UnixMilli()
	if r.Bins == nil {
		r.BinStartUnixMs = ms / binMs * binMs
	}
	i := int((ms - r.BinStartUnixMs) / binMs)
	for len(r.Bins) <= i {
		r.Bins = append(r.Bins, 0)
	}
	r.Bins[i] += int64(n)
}

func srttStats(tr []Sample) (mean, p95 float64) {
	v := make([]float64, 0, len(tr))
	for _, x := range tr {
		if x.SRTTMs > 0 { // 0 until the first RTT measurement
			v = append(v, x.SRTTMs)
			mean += x.SRTTMs
		}
	}
	if len(v) == 0 {
		return 0, 0
	}
	sort.Float64s(v)

	return mean / float64(len(v)), pct(v, 95)
}

// summarize returns p50, p90 and max of v (zeros if empty).
func summarize(v []float64) (p50, p90, maxV float64) {
	if len(v) == 0 {
		return 0, 0, 0
	}
	s := append([]float64(nil), v...)
	sort.Float64s(s)

	return pct(s, 50), pct(s, 90), s[len(s)-1]
}

func pct(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(p / 100 * float64(len(sorted)-1))

	return sorted[idx]
}

func cpuSeconds() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	tv := func(t syscall.Timeval) float64 { return float64(t.Sec) + float64(t.Usec)/1e6 }

	return tv(ru.Utime) + tv(ru.Stime)
}

// maxRSSKB is the process's peak resident set size in KiB (Linux reports KiB).
func maxRSSKB() int64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}

	return int64(ru.Maxrss) //nolint:unconvert // int32 on some platforms
}

func startProfiles(opt options) (func(), error) {
	var stops []func()
	if opt.cpuProfile != "" {
		f, err := os.Create(opt.cpuProfile)
		if err != nil {
			return nil, err
		}
		if err = pprof.StartCPUProfile(f); err != nil {
			return nil, err
		}
		stops = append(stops, func() { pprof.StopCPUProfile(); _ = f.Close() })
	}
	if opt.mutexProfile != "" {
		runtime.SetMutexProfileFraction(5)
		stops = append(stops, func() { _ = writeProfile("mutex", opt.mutexProfile) })
	}
	if opt.blockProfile != "" {
		runtime.SetBlockProfileRate(int(time.Microsecond))
		stops = append(stops, func() { _ = writeProfile("block", opt.blockProfile) })
	}

	return func() {
		for _, s := range stops {
			s()
		}
	}, nil
}

func writeProfile(name, path string) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	return pprof.Lookup(name).WriteTo(f, 0)
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	if path == "" {
		_, err = os.Stdout.Write(b)

		return err
	}

	return os.WriteFile(path, b, 0o600)
}
