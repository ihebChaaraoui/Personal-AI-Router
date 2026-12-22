// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// routing.go carries this node's "prefer nodes with a ready sandbox" setting
// from nvpair-node-settings, which stores it, to nvpair-job-scheduler, which
// ranks with it. The broker keeps the last value so a respawned scheduler gets
// it back, and reads it once whenever the settings worker starts.

import (
	"context"
	"encoding/json"
	"log/slog"
)

const (
	methodGetPreferSandboxNodes  = "settings/get-prefer-sandbox-nodes"
	notifyPreferSandboxNodes     = "routing/prefer-sandbox-nodes"
	methodSchedulerPreferSandbox = "scheduler:set-prefer-sandbox"
)

func (b *Broker) preferSandboxNodes() bool {
	b.preferSandboxMu.Lock()
	defer b.preferSandboxMu.Unlock()
	return b.preferSandbox
}

// setPreferSandboxNodes records the setting and hands it to the scheduler off
// the caller's goroutine (the callers are worker reader loops).
func (b *Broker) setPreferSandboxNodes(enabled bool) {
	b.preferSandboxMu.Lock()
	b.preferSandbox = enabled
	b.preferSandboxMu.Unlock()
	go b.pushPreferSandboxToScheduler()
}

// pushPreferSandboxToScheduler sends the current value. It reads the value and
// calls under the same lock, so overlapping pushes cannot leave the scheduler
// on an older value than the broker holds.
func (b *Broker) pushPreferSandboxToScheduler() {
	b.preferSandboxMu.Lock()
	defer b.preferSandboxMu.Unlock()
	sc := b.getScheduler()
	if sc == nil {
		return
	}
	params, _ := json.Marshal(map[string]bool{"enabled": b.preferSandbox})
	if _, rpcErr, err := sc.Call(context.Background(), methodSchedulerPreferSandbox, params); err != nil || rpcErr != nil {
		slog.Warn("routing preference not handed to the scheduler", "enabled", b.preferSandbox, "err", err, "rpcErr", rpcErr)
	}
}

// loadPreferSandboxNodes reads the stored setting from a freshly started
// settings worker. A worker that predates the setting answers an error, which
// leaves the preference off.
func (b *Broker) loadPreferSandboxNodes(settings *rpcWorker) {
	result, rpcErr, err := settings.Call(context.Background(), methodGetPreferSandboxNodes, nil)
	if err != nil || rpcErr != nil {
		slog.Warn("routing preference not read", "err", err, "rpcErr", rpcErr)
		return
	}
	var r struct {
		Value bool `json:"value"`
	}
	if err := json.Unmarshal(result, &r); err != nil {
		slog.Warn("bad routing preference", "err", err)
		return
	}
	b.setPreferSandboxNodes(r.Value)
}

// applyPreferSandboxNotification handles node-settings' change notification.
func (b *Broker) applyPreferSandboxNotification(params json.RawMessage) {
	var p struct {
		Value bool `json:"value"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		slog.Warn("bad routing/prefer-sandbox-nodes payload", "err", err)
		return
	}
	b.setPreferSandboxNodes(p.Value)
}
