// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"net"
	"sync"
	"time"

	"github.com/pion/logging"
	"github.com/pion/sctp"
)

const (
	bufHigh  = 1 << 20
	bufLow   = 512 << 10
	streamID = 1
)

// sctpConn is pion/sctp over a connected UDP socket (no DTLS/ICE).
type sctpConn struct {
	udp   *net.UDPConn
	wire  *countingConn
	assoc *sctp.Association
	lowCh chan struct{}

	mu     sync.Mutex
	stream *sctp.Stream // receiver: accepted on first read
}

func newSCTPConn(opt options) (*sctpConn, error) {
	laddr, err := net.ResolveUDPAddr("udp", opt.local)
	if err != nil {
		return nil, err
	}
	raddr, err := net.ResolveUDPAddr("udp", opt.remote)
	if err != nil {
		return nil, err
	}
	// A connected UDP socket on both ends keeps the peers symmetric and
	// avoids needing a packet-conn adapter on the server side.
	udp, err := net.DialUDP("udp", laddr, raddr)
	if err != nil {
		return nil, err
	}
	_ = udp.SetReadBuffer(4 << 20)
	_ = udp.SetWriteBuffer(4 << 20)
	var drop *dropRules
	if opt.role == "send" {
		if drop, err = parseDropRules(opt.drop, opt.seed); err != nil {
			_ = udp.Close()

			return nil, err
		}
	}
	c := &sctpConn{udp: udp, wire: newCountingConn(udp, drop), lowCh: make(chan struct{}, 1)}

	lf := logging.NewDefaultLoggerFactory()
	lf.DefaultLogLevel = logging.LogLevelError
	cfg := sctp.Config{NetConn: c.wire, LoggerFactory: lf, Name: opt.role}
	if opt.role == "send" {
		c.assoc, err = sctp.Client(cfg) //nolint:staticcheck // Config API exists on every revision we compare.
	} else {
		c.assoc, err = sctp.Server(cfg) //nolint:staticcheck
	}
	if err != nil {
		_ = udp.Close()

		return nil, err
	}
	if opt.role == "send" {
		s, err := c.assoc.OpenStream(streamID, sctp.PayloadTypeWebRTCBinary)
		if err != nil {
			_ = c.Close()

			return nil, err
		}
		// DataChannel-style backpressure: keep at most bufHigh bytes queued.
		s.SetBufferedAmountLowThreshold(bufLow)
		s.OnBufferedAmountLow(func() {
			select {
			case c.lowCh <- struct{}{}:
			default:
			}
		})
		c.stream = s
	}

	return c, nil
}

func (c *sctpConn) getStream() (*sctp.Stream, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stream == nil {
		s, err := c.assoc.AcceptStream()
		if err != nil {
			return nil, err
		}
		c.stream = s
	}

	return c.stream, nil
}

func (c *sctpConn) WriteMsg(b []byte) error {
	s, err := c.getStream()
	if err != nil {
		return err
	}
	for s.BufferedAmount() > bufHigh {
		select {
		case <-c.lowCh:
		case <-time.After(time.Second):
		}
	}
	_, err = s.Write(b)

	return err
}

func (c *sctpConn) ReadMsg(b []byte) (int, error) {
	s, err := c.getStream()
	if err != nil {
		return 0, err
	}

	return s.Read(b)
}

func (c *sctpConn) CC() ccState {
	return ccState{CWND: c.assoc.CWND(), RWND: c.assoc.RWND(), MTU: c.assoc.MTU(), SRTTMs: c.assoc.SRTT()}
}

// Linger past the delayed-ack timer (200 ms) so "done" gets SACKed and the
// receiver's drain wait returns promptly.
func (c *sctpConn) Linger() { time.Sleep(300 * time.Millisecond) }

func (c *sctpConn) Drain(maxWait time.Duration) {
	c.mu.Lock()
	s := c.stream
	c.mu.Unlock()
	if s == nil {
		return
	}
	end := time.Now().Add(maxWait)
	for s.BufferedAmount() > 0 && time.Now().Before(end) {
		time.Sleep(5 * time.Millisecond)
	}
}

func (c *sctpConn) Finish(res *Result) {
	res.Wire = c.wire.Stats()
	res.RtxDelayP50Ms, res.RtxDelayP90Ms, res.RtxDelayMaxMs = summarize(res.Wire.RtxDelaysMs)
	res.ReRtxDelayP50Ms, _, res.ReRtxDelayMaxMs = summarize(res.Wire.ReRtxDelaysMs)
	res.PktsOut, res.RetransPkts = res.Wire.PacketsOut, res.Wire.RtxChunksOut
	res.SRTTMs = c.assoc.SRTT()
	res.CWNDEnd = c.assoc.CWND()
	res.RWNDEnd = c.assoc.RWND()
	res.AssocTxB = c.assoc.BytesSent()
	res.AssocRxB = c.assoc.BytesReceived()
}

func (c *sctpConn) Close() error {
	_ = c.assoc.Close()

	return c.udp.Close()
}
