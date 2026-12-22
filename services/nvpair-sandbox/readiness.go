// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// readiness.go tells the broker whether this node's sandbox can take jobs now:
// the switch is on and the last detection found the runtime Ready. The broker
// turns each report into the node's discovery marker
// (noderec.ServiceSandboxReady), which the "prefer nodes with a ready sandbox"
// routing preference reads on every node.
//
// Every runtime detection reports (Detector.OnResult): the one at worker start,
// each panel read, the setup flow's verification, and a slow re-check while the
// sandbox is on, so a runtime that breaks while nobody looks stops being
// advertised. A settings write reports too, since the switch is half the value.

package main

import (
	"log/slog"
	"sync"
	"time"

	"nvpair-shared/jsonrpc"
)

const (
	sandboxReadinessMethod = "sandbox:readiness"
	// readinessRecheckInterval bounds how long a runtime that breaks without a
	// detection noticing (a reboot cleared the gateway address) is still
	// advertised as ready.
	readinessRecheckInterval = 5 * time.Minute
)

// readinessReport is the params of sandbox:readiness.
type readinessReport struct {
	Ready bool `json:"ready"`
}

// readiness holds the runtime verdict and the last value sent. The zero value is
// ready to use: the runtime counts as not Ready until a detection says so, and
// nothing is sent before Serve attaches its codec.
type readiness struct {
	mu      sync.Mutex
	codec   *jsonrpc.Codec
	runtime string
	sent    bool
	last    bool
}

// attachReadiness gives the reports their codec. A detection that finished
// before Serve started is sent now rather than waiting for the next one.
func (s *Server) attachReadiness(codec *jsonrpc.Codec) {
	s.readiness.mu.Lock()
	s.readiness.codec = codec
	s.readiness.mu.Unlock()
	s.reportReadiness()
}

// noteRuntime records a detection's verdict and reports any change.
func (s *Server) noteRuntime(state string) {
	s.readiness.mu.Lock()
	s.readiness.runtime = state
	s.readiness.mu.Unlock()
	s.reportReadiness()
}

// reportReadiness sends sandbox:readiness when the value differs from the last
// one sent, or none was sent yet. The value is computed and sent under one lock,
// so two concurrent reports cannot reach the broker in the wrong order.
func (s *Server) reportReadiness() {
	r := &s.readiness
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.codec == nil || r.runtime == "" && !r.sent {
		return
	}
	ready := s.Settings != nil && s.Settings.Get().Enabled && r.runtime == RuntimeStateReady
	if r.sent && r.last == ready {
		return
	}
	if err := r.codec.Notify(sandboxReadinessMethod, readinessReport{Ready: ready}); err != nil {
		slog.Warn("report sandbox readiness failed", "ready", ready, "err", err)
		return
	}
	r.sent, r.last = true, ready
}
