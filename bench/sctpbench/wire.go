// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"encoding/binary"
	"net"
	"sync"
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
}

// countingConn wraps a connected UDP socket and parses SCTP common header
// plus chunk headers in both directions.
type countingConn struct {
	net.Conn

	mu      sync.Mutex
	st      WireStats
	sentTSN map[uint32]struct{}
}

func newCountingConn(c net.Conn) *countingConn {
	return &countingConn{Conn: c, sentTSN: make(map[uint32]struct{}, 1<<16)}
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
	c.mu.Lock()
	c.st.PacketsOut++
	c.st.BytesOut += uint64(len(b))
	walkChunks(b, func(typ byte, chunk []byte) {
		switch typ {
		case ctDATA, ctIDATA:
			c.st.DataChunksOut++
			if len(chunk) >= chunkHdrLen+4 {
				tsn := binary.BigEndian.Uint32(chunk[chunkHdrLen:])
				if _, seen := c.sentTSN[tsn]; seen {
					c.st.RtxChunksOut++
				} else {
					c.sentTSN[tsn] = struct{}{}
				}
			}
		case ctSACK:
			c.st.SACKsOut++
		case ctFwdTSN, ctIFwdTSN:
			c.st.FwdTSNOut++
		}
	})
	c.mu.Unlock()

	return c.Conn.Write(b)
}

func (c *countingConn) Stats() WireStats {
	c.mu.Lock()
	defer c.mu.Unlock()

	return c.st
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
