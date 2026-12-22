// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// sandbox.go wires nvpair-sandbox: the broker spawns it like the other
// request/reply workers (settings-shaped), relays every sandbox:* request
// verbatim, and registers its cluster-scoped policy surface (GET /v1/policy,
// pin-gated mTLS) on this node's discovery record so peers can find it.
//
// The worker gets --serve whenever a cluster dir is configured: the policy
// listener binds for the life of the process and follows membership live
// (handshakes fail while unclustered), the same posture as engine-manager's ec
// surface — so no respawn or re-registration is needed on a cluster join/leave.
//
// The worker sends two kinds of notification. Agent turns arrive as the engine
// proxy's workload:* lifecycle events (kind "agent") and are routed exactly like
// a proxy's, so a turn reaches the Jobs view, the scheduler and the cluster
// broadcast as one of this node's workloads. sandbox:readiness says whether the
// sandbox is on with a Ready runtime; the broker advertises that as the sr
// discovery marker, which the routing preference reads on every node.

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"nvpair-shared/noderec"
)

// sandboxPolicyPort is the fixed cluster-scoped policy-surface port, advertised
// on this node's discovery record under noderec.ServiceSandbox.

const sandboxPolicyPort = 14324

func (b *Broker) setSandbox(w *rpcWorker) {
	b.workersMu.Lock()
	b.sandbox = w
	b.workersMu.Unlock()
}

func (b *Broker) getSandbox() *rpcWorker {
	b.workersMu.Lock()
	defer b.workersMu.Unlock()
	return b.sandbox
}

func (b *Broker) spawnSandbox() (supervisedHandle, error) {
	args := append(b.logLevelArgs(), "--node-id", b.nodeID)
	if b.clusterDir != "" {
		args = append(args, b.clusterDirArgs()...)
		args = append(args, "--serve", fmt.Sprintf(":%d", sandboxPolicyPort))
	}
	w, err := startRPCWorker("sandbox", b.sandboxPath, args, b.forwardSandboxNotification)
	if err != nil {
		return nil, err
	}
	b.setSandbox(w)
	if b.clusterDir != "" {
		// Like engine-manager's ec surface: bound for the life of the process and
		// admitted by live membership, so the advertisement is honest in both
		// cluster states and needs no re-registration on a membership change.
		b.registerService(noderec.RegisterParams{Service: noderec.ServiceSandbox, Port: sandboxPolicyPort})
	}
	slog.Info("sandbox started", "path", b.sandboxPath, "pid", w.cmd.Process.Pid)
	return w, nil
}

// forwardSandboxNotification routes the worker's agent-turn lifecycle events as
// this node's workloads and its readiness reports as the sr marker. Anything
// else it writes is internal and dropped.
func (b *Broker) forwardSandboxNotification(method string, params json.RawMessage) {
	switch {
	case method == "sandbox:readiness":
		var p struct {
			Ready bool `json:"ready"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			slog.Warn("bad sandbox:readiness payload", "err", err)
			return
		}
		b.advertiseSandboxReady(p.Ready)
	case proxyWorkloadMethods[method]:
		b.routeProxyWorkload(method, params)
	default:
		slog.Debug("ignoring sandbox notification", "method", method)
	}
}

// advertiseSandboxReady registers the sr marker on the sandbox policy port while
// the node is ready, and withdraws it otherwise. Like sb it needs the cluster
// dir: without one the port is not served, and no peer routes here anyway.
func (b *Broker) advertiseSandboxReady(ready bool) {
	if ready && b.clusterDir != "" {
		b.registerService(noderec.RegisterParams{Service: noderec.ServiceSandboxReady, Port: sandboxPolicyPort})
		return
	}
	b.unregisterService(noderec.ServiceSandboxReady)
}

// sandboxExited is the worker's exit hook: a sandbox that is not running is not
// ready, whatever it last reported. A respawned worker reports again once its
// first detection finishes.
func (b *Broker) sandboxExited() {
	b.setSandbox(nil)
	b.unregisterService(noderec.ServiceSandboxReady)
}

// relayToSandbox forwards a sandbox:<method> request to nvpair-sandbox and
// relays its response straight back. The relay runs async (off the broker's
// read loop) like the engine relay: sandbox:job-run blocks up to
// max_timeout_seconds (120s default) and sandbox:policies dials peers, so a
// synchronous Call would stall every other request — including a fast
// sandbox:env-get queued behind them — past the desktop's 10s callProcess
// timeout ("broker sandbox:env-get timed out"). The codec is safe for
// concurrent use. The method is forwarded verbatim.
func (b *Broker) relayToSandbox(msg *Message) {
	go b.relayToSandboxNow(msg)
}

func (b *Broker) relayToSandboxNow(msg *Message) {
	sw := b.getSandbox()
	if sw == nil {
		if err := b.codec.RespondError(msg.ID, -32000, "sandbox not available"); err != nil {
			slog.Warn("failed to respond", "method", msg.Method, "err", err)
		}
		return
	}
	result, rpcErr, err := sw.CallNoTimeout(context.Background(), msg.Method, msg.Params)
	switch {
	case err != nil:
		if err := b.codec.RespondError(msg.ID, -32000, fmt.Sprintf("sandbox call failed: %v", err)); err != nil {
			slog.Warn("failed to respond", "method", msg.Method, "err", err)
		}
	case rpcErr != nil:
		if err := b.codec.RespondError(msg.ID, rpcErr.Code, rpcErr.Message); err != nil {
			slog.Warn("failed to relay sandbox error", "method", msg.Method, "err", err)
		}
	default:
		if err := b.codec.Respond(msg.ID, result); err != nil {
			slog.Warn("failed to relay sandbox result", "method", msg.Method, "err", err)
		}
	}
}
