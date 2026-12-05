// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/binary"
	"math"
	"net"
	"testing"
	"time"
)

func TestDropRulesTailHead(t *testing.T) {
	r, err := parseDropRules("tail:4,head:3", 1)
	if err != nil {
		t.Fatal(err)
	}
	for off := uint32(0); off < 24; off++ {
		want := off%4 == 3 || off%3 == 0
		if got := r.match(off, 0); got != want {
			t.Errorf("off %d original: got %v want %v", off, got, want)
		}
		if r.match(off, 1) {
			t.Errorf("off %d: retransmission must not match tail/head", off)
		}
	}
}

func TestDropRulesRandDeterministic(t *testing.T) {
	a, _ := parseDropRules("rand:0.05,rtx:0.3", 7)
	b, _ := parseDropRules("rand:0.05,rtx:0.3", 7)
	c, _ := parseDropRules("rand:0.05,rtx:0.3", 8)
	const n = 200000
	var orig, rtx, diff int
	for off := uint32(0); off < n; off++ {
		if a.match(off, 0) != b.match(off, 0) || a.match(off, 1) != b.match(off, 1) {
			t.Fatalf("same seed differs at %d", off)
		}
		if a.match(off, 0) {
			orig++
		}
		if a.match(off, 1) {
			rtx++
		}
		if a.match(off, 0) != c.match(off, 0) {
			diff++
		}
		if a.match(off, 2) {
			t.Fatal("2nd retransmission must never be dropped")
		}
	}
	if f := float64(orig) / n; math.Abs(f-0.05) > 0.003 {
		t.Errorf("rand rate %.4f, want 0.05", f)
	}
	if f := float64(rtx) / n; math.Abs(f-0.3) > 0.005 {
		t.Errorf("rtx rate %.4f, want 0.3", f)
	}
	if diff == 0 {
		t.Error("different seeds gave identical drops")
	}
}

// A run has only a few thousand TSNs: the rate must hold over small offsets too.
func TestDropRulesRandSmallOffsets(t *testing.T) {
	for seed := uint64(1); seed <= 5; seed++ {
		r, _ := parseDropRules("rand:0.01,rtx:0.3", seed)
		var orig, rtx int
		for off := uint32(0); off < 4000; off++ {
			if r.match(off, 0) {
				orig++
			}
			if r.match(off, 1) {
				rtx++
			}
		}
		if orig < 20 || orig > 60 {
			t.Errorf("seed %d: %d/4000 originals dropped, want ~40", seed, orig)
		}
		if rtx < 1080 || rtx > 1320 {
			t.Errorf("seed %d: %d/4000 retransmissions dropped, want ~1200", seed, rtx)
		}
	}
}

func TestDropRulesParseErrors(t *testing.T) {
	for _, s := range []string{"tail", "tail:0", "rand:2", "bogus:1"} {
		if _, err := parseDropRules(s, 1); err == nil {
			t.Errorf("%q: expected error", s)
		}
	}
}

// fakeConn records writes.
type fakeConn struct {
	net.Conn
	writes int
}

func (f *fakeConn) Write(b []byte) (int, error) { f.writes++; return len(b), nil }

func dataPacket(tsn uint32) []byte {
	p := make([]byte, commonHdrLen+16)
	c := p[commonHdrLen:]
	c[0] = ctDATA
	binary.BigEndian.PutUint16(c[2:4], 16)
	binary.BigEndian.PutUint32(c[4:8], tsn)

	return p
}

func TestCountingConnDropAndDelays(t *testing.T) {
	r, _ := parseDropRules("tail:2", 1)
	f := &fakeConn{}
	c := newCountingConn(f, r)
	const tsn0 = 1000
	for i := uint32(0); i < 4; i++ { // offsets 1 and 3 dropped
		_, _ = c.Write(dataPacket(tsn0 + i))
	}
	time.Sleep(20 * time.Millisecond)
	_, _ = c.Write(dataPacket(tsn0 + 1)) // first retransmission of a dropped chunk
	time.Sleep(10 * time.Millisecond)
	_, _ = c.Write(dataPacket(tsn0 + 1)) // second retransmission
	st := c.Stats()
	if st.InjectedDrops != 2 || f.writes != 4 || st.PacketsOut != 4 {
		t.Fatalf("drops=%d writes=%d pktsOut=%d, want 2/4/4", st.InjectedDrops, f.writes, st.PacketsOut)
	}
	if st.RtxChunksOut != 2 || len(st.RtxDelaysMs) != 1 || len(st.ReRtxDelaysMs) != 1 {
		t.Fatalf("rtx=%d delays=%v rertx=%v", st.RtxChunksOut, st.RtxDelaysMs, st.ReRtxDelaysMs)
	}
	if st.RtxDelaysMs[0] < 20 || st.ReRtxDelaysMs[0] < 10 || st.ReRtxDelaysMs[0] > 20 {
		t.Fatalf("delays %v / %v not measured from the previous transmission", st.RtxDelaysMs, st.ReRtxDelaysMs)
	}
}
