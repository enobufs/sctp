// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build linux

package main

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// tcpConn is Linux kernel TCP with a selectable congestion control.
// Socket buffers are left to kernel autotuning (setting SO_RCVBUF disables it).
type tcpConn struct {
	framed
	conn *net.TCPConn
	raw  syscall.RawConn
	info atomic.Pointer[unix.TCPInfo] // last TCP_INFO, refreshed by CC()
}

func tcpControl(cc string, mss int) func(_, _ string, rc syscall.RawConn) error {
	return func(_, _ string, rc syscall.RawConn) error {
		var serr error
		err := rc.Control(func(fd uintptr) {
			if mss > 0 {
				serr = unix.SetsockoptInt(int(fd), unix.IPPROTO_TCP, unix.TCP_MAXSEG, mss)
			}
			if serr == nil && cc != "" {
				// Per-socket congestion control (needs the module loaded; root may use any).
				serr = unix.SetsockoptString(int(fd), unix.IPPROTO_TCP, unix.TCP_CONGESTION, cc)
			}
		})

		return errors.Join(err, serr)
	}
}

func newTCPConn(opt options) (benchConn, error) {
	laddr, err := net.ResolveTCPAddr("tcp", opt.local)
	if err != nil {
		return nil, err
	}
	ctl := tcpControl(opt.cc, opt.mss)
	var nc net.Conn
	if opt.role == "send" {
		// Ephemeral source port: the sender closes first, so its 4-tuple sits in
		// TIME_WAIT and a fixed port would fail on the next run.
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: laddr.IP}, Control: ctl, Timeout: 10 * time.Second}
		for range 50 { // the receiver may not be listening yet
			if nc, err = d.Dial("tcp", opt.remote); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
	} else {
		lc := net.ListenConfig{Control: ctl} // accepted sockets inherit MSS and CC
		var ln net.Listener
		if ln, err = lc.Listen(context.Background(), "tcp", opt.local); err != nil {
			return nil, err
		}
		nc, err = ln.Accept()
		_ = ln.Close()
	}
	if err != nil {
		return nil, err
	}
	tc, _ := nc.(*net.TCPConn)
	_ = tc.SetNoDelay(true) // Go's default; explicit because small messages depend on it
	raw, err := tc.SyscallConn()
	if err != nil {
		_ = tc.Close()

		return nil, err
	}
	c := &tcpConn{framed: framed{rw: tc}, conn: tc, raw: raw}
	c.refresh()

	return c, nil
}

func (c *tcpConn) refresh() *unix.TCPInfo {
	var info *unix.TCPInfo
	_ = c.raw.Control(func(fd uintptr) {
		info, _ = unix.GetsockoptTCPInfo(int(fd), unix.IPPROTO_TCP, unix.TCP_INFO)
	})
	if info != nil {
		c.info.Store(info)
	}

	return c.info.Load()
}

func (c *tcpConn) CC() ccState {
	i := c.refresh()
	if i == nil {
		return ccState{}
	}

	return ccState{CWND: i.Snd_cwnd * i.Snd_mss, RWND: i.Snd_wnd, SRTTMs: float64(i.Rtt) / 1e3}
}

func (c *tcpConn) Linger() {}

// Drain waits for the sender to close (EOF), which happens after it read "done".
func (c *tcpConn) Drain(maxWait time.Duration) {
	_ = c.conn.SetReadDeadline(time.Now().Add(maxWait))
	_, _ = io.Copy(io.Discard, c.conn)
}

func (c *tcpConn) Finish(res *Result) {
	i := c.refresh()
	if i == nil {
		return
	}
	res.PktsOut = uint64(i.Segs_out)
	if res.Role == "send" {
		res.PktsOut = uint64(i.Data_segs_out)
	}
	res.RetransPkts = uint64(i.Total_retrans)
	if res.Role == "send" {
		n := int(i.Total_rto) // Linux >= 6.7
		res.Timeouts = &n
	}
	res.SRTTMs = float64(i.Rtt) / 1e3
	res.CWNDEnd = i.Snd_cwnd * i.Snd_mss
	res.RWNDEnd = i.Snd_wnd
	res.AssocTxB = i.Bytes_acked
	res.AssocRxB = i.Bytes_received
}

func (c *tcpConn) Close() error { return c.conn.Close() }
