// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/binary"
	"fmt"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SCTP chunk types we count on the wire (RFC 9260, RFC 8260, RFC 3758).
const (
	ctDATA       = 0
	ctSACK       = 3
	ctIDATA      = 64
	ctFwdTSN     = 192
	ctIFwdTSN    = 194
	commonHdrLen = 12
	chunkHdrLen  = 4
	// maxDelaySamples caps the raw retransmission delays kept per run.
	maxDelaySamples = 5000
)

// WireStats counts what one endpoint puts on and takes off the wire.
// It is computed by parsing SCTP packets at the net.Conn boundary, so it
// works against any pion/sctp revision without needing exported counters.
type WireStats struct {
	PacketsOut    uint64 `json:"packets_out"`
	PacketsIn     uint64 `json:"packets_in"`
	BytesOut      uint64 `json:"bytes_out"`
	BytesIn       uint64 `json:"bytes_in"`
	DataChunksOut uint64 `json:"data_chunks_out"`
	// RtxChunksOut counts DATA/I-DATA chunks whose TSN was already sent once.
	RtxChunksOut uint64 `json:"rtx_chunks_out"`
	SACKsOut     uint64 `json:"sacks_out"`
	SACKsIn      uint64 `json:"sacks_in"`
	FwdTSNOut    uint64 `json:"fwd_tsn_out"`
	// InjectedDrops counts packets discarded by -drop rules (never sent).
	InjectedDrops uint64 `json:"injected_drops"`

	// RtxDelaysMs: for each first retransmission of a TSN, the time since its
	// original transmission. This is the loss-detection delay: ~1 RTT for
	// SACK-driven recovery (fast retransmit, RACK), ~2 SRTT for a tail loss probe,
	// >= RTO (1 s minimum) for a T3 timeout.
	RtxDelaysMs []float64 `json:"rtx_delays_ms,omitempty"`
	// ReRtxDelaysMs: for each 2nd+ retransmission of a TSN, the time since its
	// previous retransmission, i.e. how long a lost retransmission took to detect.
	ReRtxDelaysMs []float64 `json:"rertx_delays_ms,omitempty"`
}

type tsnState struct {
	last  time.Time // last time this TSN went on the wire (including dropped sends)
	sends int
}

// countingConn wraps a connected UDP socket and parses SCTP common header
// plus chunk headers in both directions. Optionally it drops outgoing
// packets according to deterministic rules (see dropRules).
type countingConn struct {
	net.Conn

	mu      sync.Mutex
	st      WireStats
	sent    map[uint32]tsnState // values, not pointers: no allocation per chunk
	tsn0    uint32
	haveTSN bool
	drop    *dropRules
}

func newCountingConn(c net.Conn, drop *dropRules) *countingConn {
	return &countingConn{Conn: c, sent: make(map[uint32]tsnState, 1<<16), drop: drop}
}

func (c *countingConn) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b)
	if n > 0 {
		c.mu.Lock()
		c.st.PacketsIn++
		c.st.BytesIn += uint64(n)
		walkChunks(b[:n], func(typ byte, _ []byte) {
			if typ == ctSACK {
				c.st.SACKsIn++
			}
		})
		c.mu.Unlock()
	}

	return n, err
}

func (c *countingConn) Write(b []byte) (int, error) {
	now := time.Now()
	c.mu.Lock()
	dropIt := false
	walkChunks(b, func(typ byte, chunk []byte) {
		switch typ {
		case ctDATA, ctIDATA:
			c.st.DataChunksOut++
			if len(chunk) < chunkHdrLen+4 {
				return
			}
			tsn := binary.BigEndian.Uint32(chunk[chunkHdrLen:])
			if !c.haveTSN {
				c.tsn0, c.haveTSN = tsn, true
			}
			s, seen := c.sent[tsn]
			if seen {
				c.st.RtxChunksOut++
				d := float64(now.Sub(s.last).Microseconds()) / 1e3
				if s.sends == 1 {
					c.st.RtxDelaysMs = appendCapped(c.st.RtxDelaysMs, d)
				} else {
					c.st.ReRtxDelaysMs = appendCapped(c.st.ReRtxDelaysMs, d)
				}
			}
			// sends counts transmissions before this one: 0 = original, 1 = first rtx.
			if c.drop != nil && c.drop.match(tsn-c.tsn0, s.sends) {
				dropIt = true
			}
			s.sends++
			s.last = now
			c.sent[tsn] = s
		case ctSACK:
			c.st.SACKsOut++
		case ctFwdTSN, ctIFwdTSN:
			c.st.FwdTSNOut++
		}
	})
	if dropIt {
		c.st.InjectedDrops++
		c.mu.Unlock()

		return len(b), nil
	}
	c.st.PacketsOut++
	c.st.BytesOut += uint64(len(b))
	c.mu.Unlock()

	return c.Conn.Write(b)
}

func appendCapped(v []float64, d float64) []float64 {
	if len(v) >= maxDelaySamples {
		return v
	}

	return append(v, d)
}

func (c *countingConn) Stats() WireStats {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.st
	st.RtxDelaysMs = append([]float64(nil), c.st.RtxDelaysMs...)
	st.ReRtxDelaysMs = append([]float64(nil), c.st.ReRtxDelaysMs...)

	return st
}

// walkChunks calls fn for each chunk in an SCTP packet. Malformed tails are ignored.
func walkChunks(pkt []byte, fn func(typ byte, chunk []byte)) {
	if len(pkt) < commonHdrLen {
		return
	}
	rest := pkt[commonHdrLen:]
	for len(rest) >= chunkHdrLen {
		l := int(binary.BigEndian.Uint16(rest[2:4]))
		if l < chunkHdrLen || l > len(rest) {
			return
		}
		fn(rest[0], rest[:l])
		padded := (l + 3) &^ 3
		if padded >= len(rest) {
			return
		}
		rest = rest[padded:]
	}
}

// dropRules decides which outgoing DATA transmissions to discard. Decisions
// depend only on the TSN's offset from the first DATA TSN, the transmission
// number and the seed, never on timing, so every run and every revision loses
// exactly the same chunks. A packet is dropped if any DATA chunk in it matches.
//
// Syntax: comma-separated rules.
//
//	tail:K  drop the original transmission of TSN offsets K-1, 2K-1, ... (the last
//	        chunk of each K-message burst, when each message is one chunk)
//	head:K  drop the original transmission of TSN offsets 0, K, 2K, ...
//	rand:P  drop the original transmission with probability P
//	rtx:P   drop the first retransmission with probability P
type dropRules struct {
	tail, head  uint32
	randP, rtxP float64
	seed        uint64
	raw         string
}

func parseDropRules(s string, seed uint64) (*dropRules, error) {
	if s == "" {
		return nil, nil //nolint:nilnil // no rules means no dropping
	}
	r := &dropRules{seed: seed, raw: s}
	for _, part := range strings.Split(s, ",") {
		name, val, ok := strings.Cut(strings.TrimSpace(part), ":")
		if !ok {
			return nil, fmt.Errorf("drop rule %q: want name:value", part)
		}
		switch name {
		case "tail", "head":
			k, err := strconv.ParseUint(val, 10, 32)
			if err != nil || k == 0 {
				return nil, fmt.Errorf("drop rule %q: want a positive integer", part)
			}
			if name == "tail" {
				r.tail = uint32(k)
			} else {
				r.head = uint32(k)
			}
		case "rand", "rtx":
			p, err := strconv.ParseFloat(val, 64)
			if err != nil || p < 0 || p > 1 {
				return nil, fmt.Errorf("drop rule %q: want a probability in [0,1]", part)
			}
			if name == "rand" {
				r.randP = p
			} else {
				r.rtxP = p
			}
		default:
			return nil, fmt.Errorf("unknown drop rule %q", name)
		}
	}

	return r, nil
}

// match reports whether transmission number prev (0 = original) of the chunk at
// TSN offset off should be dropped.
func (r *dropRules) match(off uint32, prev int) bool {
	switch prev {
	case 0:
		return (r.tail > 0 && off%r.tail == r.tail-1) ||
			(r.head > 0 && off%r.head == 0) ||
			(r.randP > 0 && r.coin(off, 0) < r.randP)
	case 1:
		return r.rtxP > 0 && r.coin(off, 1) < r.rtxP
	default:
		return false
	}
}

// coin returns a deterministic pseudo-random number in [0,1) for (seed, off, kind),
// using the splitmix64 finalizer so consecutive offsets are independent.
func (r *dropRules) coin(off uint32, kind byte) float64 {
	x := r.seed ^ (uint64(off)<<8 | uint64(kind))
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	x ^= x >> 31

	return float64(x>>11) / (1 << 53)
}
