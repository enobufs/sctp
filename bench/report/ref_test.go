// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"math"
	"testing"
)

func flow(startMs int64, seconds int, bytesPerBin int64) result {
	r := result{BinStartUnixMs: startMs, Bins: make([]int64, seconds*1000/binMs)}
	for i := range r.Bins {
		r.Bins[i] = bytesPerBin
	}

	return r
}

func TestFairShares(t *testing.T) {
	// a: 6 Mbit/s = 75000 B per 100 ms bin; b: 2 Mbit/s, starts 1 s later, ends 1 s later.
	a := flow(1_000_000, 30, 75000)
	b := flow(1_001_000, 30, 25000)
	fr, err := fairShares(a, b, 10)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(fr.a-6) > 1e-9 || math.Abs(fr.b-2) > 1e-9 {
		t.Fatalf("rates %v / %v, want 6 / 2", fr.a, fr.b)
	}
	if math.Abs(fr.share-0.75) > 1e-9 || math.Abs(fr.jain-0.8) > 1e-9 || math.Abs(fr.util-80) > 1e-9 {
		t.Fatalf("share %v jain %v util %v, want 0.75 0.8 80", fr.share, fr.jain, fr.util)
	}
	// No usable overlap.
	if _, err := fairShares(flow(0, 8, 1), flow(0, 8, 1), 10); err == nil {
		t.Fatal("expected error for a too-short overlap")
	}
}
