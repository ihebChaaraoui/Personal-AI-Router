// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"nvpair-shared/noderec"
	"nvpair-ui-broker/relay"
	"nvpair-ui-broker/workloadstore"
)

func registeredPort(b *Broker, svc noderec.ServiceKey) (int, bool) {
	for _, p := range b.regCache.Snapshot() {
		if p.Service == svc {
			return p.Port, true
		}
	}
	return 0, false
}

// The worker's readiness report becomes the node's sr discovery marker, on the
// sandbox policy port, and only while the node has a cluster dir to serve it.
func TestSandboxReadinessAdvertisesTheReadyMarker(t *testing.T) {
	b := &Broker{regCache: relay.NewRegistrationCache(), clusterDir: "cluster"}

	b.forwardSandboxNotification("sandbox:readiness", json.RawMessage(`{"ready":true}`))
	if port, ok := registeredPort(b, noderec.ServiceSandboxReady); !ok || port != sandboxPolicyPort {
		t.Fatalf("sr = %d (registered %v), want %d", port, ok, sandboxPolicyPort)
	}
	b.forwardSandboxNotification("sandbox:readiness", json.RawMessage(`{"ready":false}`))
	if _, ok := registeredPort(b, noderec.ServiceSandboxReady); ok {
		t.Fatal("a node that stopped being ready must withdraw sr")
	}

	b.forwardSandboxNotification("sandbox:readiness", json.RawMessage(`{"ready":true}`))
	b.sandboxExited()
	if _, ok := registeredPort(b, noderec.ServiceSandboxReady); ok {
		t.Fatal("a worker that exited must not leave sr behind")
	}

	unclustered := &Broker{regCache: relay.NewRegistrationCache()}
	unclustered.forwardSandboxNotification("sandbox:readiness", json.RawMessage(`{"ready":true}`))
	if _, ok := registeredPort(unclustered, noderec.ServiceSandboxReady); ok {
		t.Fatal("without a cluster dir the policy port is not served, so sr is not advertised")
	}
}

func TestDiscoveryCarriesSandboxReadyToConsumers(t *testing.T) {
	ready := noderec.DirectoryNode{HostUUID: "h", Name: "ubuntu", Services: map[noderec.ServiceKey]noderec.ServiceStatus{
		noderec.ServiceNodeInfo:     {Port: 14318},
		noderec.ServiceSandboxReady: {Port: sandboxPolicyPort},
	}}
	en := directoryToEnriched(ready)
	available := storedNode{scanner: &en}.toAvailable()
	if !available.SandboxReady {
		t.Fatalf("a node advertising sr must reach consumers as sandboxReady: %+v", available)
	}
	raw, _ := json.Marshal(available)
	if !strings.Contains(string(raw), `"sandboxReady":true`) {
		t.Fatalf("wire node = %s", raw)
	}

	plain := directoryToEnriched(noderec.DirectoryNode{HostUUID: "w", Name: "windows"})
	raw, _ = json.Marshal(storedNode{scanner: &plain}.toAvailable())
	if strings.Contains(string(raw), "sandboxReady") {
		t.Fatalf("a node without sr must not carry the field: %s", raw)
	}
}

// node-settings announces the routing preference; the broker hands it to the
// scheduler, which owns the ranking.
func TestRoutingPreferenceReachesTheScheduler(t *testing.T) {
	worker, far := newTestRPCWorkerPipe(t)
	b := &Broker{}
	b.setScheduler(worker)

	b.forwardSettingsNotification("routing/prefer-sandbox-nodes", json.RawMessage(`{"value":true}`))
	request := make(chan string, 1)
	go func() {
		msg, err := far.Read()
		if err != nil {
			return
		}
		request <- msg.Method + " " + string(msg.Params)
		_ = far.Respond(msg.ID, map[string]bool{"enabled": true})
	}()
	select {
	case got := <-request:
		if got != `scheduler:set-prefer-sandbox {"enabled":true}` {
			t.Fatalf("scheduler got %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the preference never reached the scheduler")
	}
	if !b.preferSandboxNodes() {
		t.Fatal("the broker must remember the preference for the next scheduler spawn")
	}
}

func agentTurnFrame(state string, seq int, completedAt string) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(`{"workloadInfo":{"id":"job-1","kind":"agent","model":"qwen3:4b",`+
		`"engine":"ollama","runId":"a1b2c3d4","state":%q,"originatedFrom":"","scheduledOn":"self",`+
		`"createdAt":10,"startedAt":10,"completedAt":%s,"error":null,"requesterId":null,"seq":%d}}`,
		state, completedAt, seq))
}

// The sandbox worker announces agent turns with the proxy's lifecycle events;
// the broker files them as this node's workloads, keeping kind for the Jobs view.
func TestSandboxAgentTurnIsRoutedLikeAProxyWorkload(t *testing.T) {
	b := &Broker{workloads: workloadstore.New(), nodeID: "self"}

	b.forwardSandboxNotification("workload:started", agentTurnFrame("running", 1, "null"))
	r, ok := b.workloads.Get("self", "job-1")
	if !ok || r.State != "running" {
		t.Fatalf("started turn = %+v (found %v), want a running local workload", r, ok)
	}
	var info map[string]any
	if err := json.Unmarshal(r.Info, &info); err != nil {
		t.Fatal(err)
	}
	if info["kind"] != "agent" || info["originatedFrom"] != "self" {
		t.Fatalf("stored info = %v, want kind agent stamped with this node", info)
	}

	b.forwardSandboxNotification("workload:completed", agentTurnFrame("completed", 2, "20"))
	if r, _ := b.workloads.Get("self", "job-1"); r.State != "completed" {
		t.Fatalf("completed turn state = %q", r.State)
	}

	// Anything else the worker writes is internal and never becomes a workload.
	b.forwardSandboxNotification("ready", json.RawMessage(`{}`))
	if n := b.workloads.Len(); n != 1 {
		t.Fatalf("store holds %d workloads, want the one agent turn", n)
	}
}
