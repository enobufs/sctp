// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"
)

const quicALPN = "sctpbench"

// quicConn is one bidirectional quic-go stream (NewReno with pacing, TLS 1.3).
// Its CPU cost includes AEAD encryption, which raw SCTP here does not pay; a
// WebRTC DataChannel would pay it in DTLS.
type quicConn struct {
	framed
	udp  *net.UDPConn
	tr   *quic.Transport
	conn *quic.Conn

	mu     sync.Mutex
	stream *quic.Stream // receiver: accepted on first read
}

func newQUICConn(opt options) (benchConn, error) {
	laddr, err := net.ResolveUDPAddr("udp", opt.local)
	if err != nil {
		return nil, err
	}
	raddr, err := net.ResolveUDPAddr("udp", opt.remote)
	if err != nil {
		return nil, err
	}
	udp, err := net.ListenUDP("udp", laddr)
	if err != nil {
		return nil, err
	}
	c := &quicConn{udp: udp, tr: &quic.Transport{Conn: udp}}
	conf := &quic.Config{
		InitialPacketSize:       quicPacketLen,
		DisablePathMTUDiscovery: true, // fixed packet size, like SCTP and TCP here
		MaxIdleTimeout:          30 * time.Second,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if opt.role == "send" {
		tlsConf := &tls.Config{InsecureSkipVerify: true, NextProtos: []string{quicALPN}} //nolint:gosec // benchmark only
		// The receiver may not be listening yet.
		for range 50 {
			if c.conn, err = c.tr.Dial(ctx, raddr, tlsConf, conf); err == nil {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if err == nil {
			c.stream, err = c.conn.OpenStreamSync(ctx)
		}
	} else {
		var tlsConf *tls.Config
		if tlsConf, err = selfSignedTLS(); err == nil {
			var ln *quic.Listener
			if ln, err = c.tr.Listen(tlsConf, conf); err == nil {
				c.conn, err = ln.Accept(context.Background())
			}
		}
	}
	if err != nil {
		_ = c.Close()

		return nil, err
	}
	if c.stream != nil {
		c.rw = c.stream
	}

	return c, nil
}

func (c *quicConn) getStream() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stream == nil {
		s, err := c.conn.AcceptStream(context.Background())
		if err != nil {
			return err
		}
		c.stream, c.rw = s, s
	}

	return nil
}

func (c *quicConn) WriteMsg(b []byte) error {
	if err := c.getStream(); err != nil {
		return err
	}

	return c.framed.WriteMsg(b)
}

func (c *quicConn) ReadMsg(b []byte) (int, error) {
	if err := c.getStream(); err != nil {
		return 0, err
	}

	return c.framed.ReadMsg(b)
}

func (c *quicConn) CC() ccState {
	st := c.conn.ConnectionStats()

	return ccState{CWND: uint32(st.CongestionWindow), SRTTMs: float64(st.SmoothedRTT.Microseconds()) / 1e3} //nolint:gosec
}

func (c *quicConn) Linger() {}

// Drain waits for the sender to close the connection after it read "done".
func (c *quicConn) Drain(maxWait time.Duration) {
	select {
	case <-c.conn.Context().Done():
	case <-time.After(maxWait):
	}
}

func (c *quicConn) Finish(res *Result) {
	st := c.conn.ConnectionStats()
	res.PktsOut, res.RetransPkts = st.PacketsSent, st.PacketsLost
	res.SRTTMs = float64(st.SmoothedRTT.Microseconds()) / 1e3
	res.CWNDEnd = uint32(st.CongestionWindow) //nolint:gosec
	res.AssocTxB, res.AssocRxB = st.BytesSent, st.BytesReceived
}

func (c *quicConn) Close() error {
	if c.conn != nil {
		_ = c.conn.CloseWithError(0, "")
	}
	_ = c.tr.Close()

	return c.udp.Close()
}

func selfSignedTLS() (*tls.Config, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "sctpbench"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, err
	}

	return &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		NextProtos:   []string{quicALPN},
	}, nil
}
