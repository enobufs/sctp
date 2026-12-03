// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"math"
	"math/rand"
	"testing"
)

// bruteP enumerates every split, as the original implementation did.
func bruteP(a, b []float64) float64 {
	n := len(a)
	pooled := append(append([]float64{}, a...), b...)
	ranks := midranks(pooled)
	var obs float64
	for i := range n {
		obs += ranks[i]
	}
	expect := float64(n) * float64(len(pooled)+1) / 2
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

func TestMannWhitneyKnown(t *testing.T) {
	cases := []struct {
		name string
		a, b []float64
		want float64
	}{
		{"5v5 separated", []float64{1, 2, 3, 4, 5}, []float64{6, 7, 8, 9, 10}, 2.0 / 252},
		{"5v5 identical", []float64{1, 1, 1, 1, 1}, []float64{1, 1, 1, 1, 1}, 1},
		// U=3 without ties -> 0.056, the step after 0.032.
		{"5v5 U=3", []float64{1, 2, 3, 4, 8}, []float64{5, 6, 7, 9, 10}, 14.0 / 252},
		// 0/1 data equals Fisher's exact test: 3/5 vs 0/5 -> 1/6.
		{"fisher 3/5 vs 0/5", []float64{1, 1, 1, 0, 0}, []float64{0, 0, 0, 0, 0}, 1.0 / 6},
	}
	for _, c := range cases {
		got := mannWhitneyP(c.a, c.b)
		if math.Abs(got-c.want) > 5e-4 {
			t.Errorf("%s: p=%.4f, want %.4f", c.name, got, c.want)
		}
	}
}

func TestMannWhitneyMatchesBruteForce(t *testing.T) {
	rng := rand.New(rand.NewSource(1)) //nolint:gosec
	for range 200 {
		n, m := 2+rng.Intn(6), 2+rng.Intn(6)
		gen := func(k int) []float64 {
			v := make([]float64, k)
			for i := range v {
				v[i] = float64(rng.Intn(8)) // small range forces ties
			}

			return v
		}
		a, b := gen(n), gen(m)
		if got, want := mannWhitneyP(a, b), bruteP(a, b); math.Abs(got-want) > 1e-12 {
			t.Fatalf("a=%v b=%v: dp=%v brute=%v", a, b, got, want)
		}
	}
}

func TestMannWhitneyN20(t *testing.T) {
	a, b := make([]float64, 20), make([]float64, 20)
	for i := range a {
		a[i], b[i] = float64(i), float64(i+20)
	}
	// Complete separation: 2 / C(40,20).
	if got, want := mannWhitneyP(a, b), 2/137846528820.0; math.Abs(got-want)/want > 1e-9 {
		t.Fatalf("p=%g, want %g", got, want)
	}
}
