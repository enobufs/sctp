// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"time"
)

// refMSS makes every transport put ~1228-byte IP packets on the wire, so packet
// counts and loss exposure are comparable:
//
//	SCTP (pion main): MTU 1191 + UDP/IP 28        = 1219
//	QUIC:             1200 (minimum) + UDP/IP 28  = 1228
//	TCP:              MSS 1176 + TCP/IP 40 + timestamps 12 = 1228
const (
	refMSS        = 1176
	quicPacketLen = 1200
)

// ccState is one sample of the sender's congestion state. MTU > 0 enables cwnd
// collapse counting (SCTP only: see collapseMTUs).
type ccState struct {
	CWND, RWND, MTU uint32
	SRTTMs          float64
}

// benchConn is one endpoint of a reliable, ordered message transport.
//
// SCTP preserves message boundaries itself. TCP and QUIC carry a byte stream, so
// each message is framed with a 4-byte length prefix (framed below); the receiver
// sees the same messages either way, and message latency includes head-of-line
// blocking in all three.
type benchConn interface {
	WriteMsg(b []byte) error
	ReadMsg(b []byte) (int, error)
	// CC returns the current congestion state; safe to call concurrently.
	CC() ccState
	// Linger: sender, after reading "done", before Close.
	Linger()
	// Drain: receiver, after writing "done": wait until it is delivered.
	Drain(maxWait time.Duration)
	// Finish fills transport-specific and transport-neutral counters.
	Finish(res *Result)
	Close() error
}

// framed adds length-prefixed message framing to a byte stream.
type framed struct {
	rw   io.ReadWriter
	wbuf []byte
	hdr  [4]byte
}

func (f *framed) WriteMsg(b []byte) error {
	// One Write per message (header + payload), like one SCTP user message.
	if cap(f.wbuf) < len(b)+4 {
		f.wbuf = make([]byte, 0, len(b)+4)
	}
	w := f.wbuf[:len(b)+4]
	binary.BigEndian.PutUint32(w, uint32(len(b))) //nolint:gosec
	copy(w[4:], b)
	_, err := f.rw.Write(w)

	return err
}

func (f *framed) ReadMsg(b []byte) (int, error) {
	if _, err := io.ReadFull(f.rw, f.hdr[:]); err != nil {
		return 0, err
	}
	n := int(binary.BigEndian.Uint32(f.hdr[:]))
	if n > len(b) {
		return 0, fmt.Errorf("message of %d bytes exceeds buffer (%d)", n, len(b))
	}
	if _, err := io.ReadFull(f.rw, b[:n]); err != nil {
		return 0, err
	}

	return n, nil
}
