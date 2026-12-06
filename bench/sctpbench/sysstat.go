// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"time"
)

// userHZ is the tick rate of /proc/stat (USER_HZ, 100 on every Linux ABI).
const userHZ = 100

// sysSnap is a machine-wide CPU snapshot from /proc/stat.
//
// Busy time is derived from idle time, not read from the user/system/softirq
// fields: on kernels with tick-based CPU accounting (no VIRT_CPU_ACCOUNTING /
// IRQ_TIME_ACCOUNTING) those fields are sampled once per tick, and short
// wake-ups that run between ticks (exactly what a network stack does) are
// undercounted by 2x or more. Idle time under NO_HZ is measured precisely from
// timestamps, and interrupt/softirq work on an idle CPU is not counted as idle.
type sysSnap struct {
	at        time.Time
	idleLike  float64 // idle + iowait + steal, CPU-seconds since boot
	cpus      int
	available bool
}

func readSysSnap() sysSnap {
	f, err := os.Open("/proc/stat")
	if err != nil {
		return sysSnap{}
	}
	defer func() { _ = f.Close() }()
	s := sysSnap{at: time.Now()}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		switch {
		case len(fields) == 0:
		case fields[0] == "cpu" && len(fields) >= 9:
			// user nice system idle iowait irq softirq steal
			for _, i := range []int{4, 5, 8} {
				n, perr := strconv.ParseUint(fields[i], 10, 64)
				if perr != nil {
					return sysSnap{}
				}
				s.idleLike += float64(n) / userHZ
			}
			s.available = true
		case strings.HasPrefix(fields[0], "cpu"):
			s.cpus++
		}
	}

	return s
}

// busySince returns machine-wide busy CPU-seconds between from and s:
// CPUs x wall time, minus idle, iowait and steal.
func (s sysSnap) busySince(from sysSnap) (float64, bool) {
	if !s.available || !from.available || s.cpus != from.cpus {
		return 0, false
	}

	return float64(s.cpus)*s.at.Sub(from.at).Seconds() - (s.idleLike - from.idleLike), true
}
