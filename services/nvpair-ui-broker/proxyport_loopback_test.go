// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net"
	"testing"
)

// A program holding only the loopback address of a port must make the port
// unavailable. On Windows the wildcard bind the facade uses still succeeds in
// that case, and loopback clients would reach the other program instead of the
// facade without anyone being told.
func TestTCPPortAvailableSeesLoopbackOwners(t *testing.T) {
	for _, network := range []struct{ name, addr string }{
		{"IPv4 loopback", "127.0.0.1:0"},
		{"IPv6 loopback", "[::1]:0"},
	} {
		t.Run(network.name, func(t *testing.T) {
			if network.addr == "[::1]:0" && !ipv6LoopbackUsable() {
				t.Skip("this host has no IPv6 loopback")
			}
			ln, err := net.Listen("tcp", network.addr)
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			port := ln.Addr().(*net.TCPAddr).Port
			if tcpPortAvailable(port) {
				t.Fatalf("port %d is held on %s but reported available", port, network.addr)
			}
		})
	}
}

func TestTCPPortAvailableAcceptsAFreePort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()
	if !tcpPortAvailable(port) {
		t.Fatalf("free port %d reported unavailable", port)
	}
}
