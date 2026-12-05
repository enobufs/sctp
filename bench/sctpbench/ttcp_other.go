// SPDX-FileCopyrightText: 2026 The Pion community <https://pion.ly>
// SPDX-License-Identifier: MIT

//go:build !linux

package main

import "errors"

func newTCPConn(options) (benchConn, error) {
	return nil, errors.New("-transport tcp needs Linux (TCP_INFO, TCP_CONGESTION)")
}
