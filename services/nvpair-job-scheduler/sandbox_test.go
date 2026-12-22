// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"nvpair-shared/noderec"
)

const setPreferSandbox = "scheduler:set-prefer-sandbox"

// sandboxMgr builds a manager over nodes, marks ready as sandbox-ready, and sets
// the prefer-sandbox preference.
func sandboxMgr(rw io.ReadWriter, nodes, ready []string, prefer bool, wls ...workload) *Manager {
	m := mgrWith(rw, nodes, wls...)
	for _, id := range ready {
		m.sandboxReady[id] = true
	}
	m.preferSandbox = prefer
	return m
}

// request feeds one JSON-RPC request through the real dispatch path. An empty
// params string sends the request without params.
func request(m *Manager, id int, method, params string) {
	raw := json.RawMessage(fmt.Sprintf("%d", id))
	msg := &Message{JSONRPC: "2.0", ID: &raw, Method: method}
	if params != "" {
		msg.Params = json.RawMessage(params)
	}
	m.handleMessage(msg)
}

// frames returns every JSON-RPC frame the recorder captured, in write order.
func (r *capRW) frames() []Message {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []Message
	for _, line := range strings.Split(string(r.b), "\n") {
		var msg Message
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &msg) == nil {
			out = append(out, msg)
		}
	}
	return out
}

// responseTo returns the response frame for a request id and its position in
// the write order, or -1 when there is none.
func (r *capRW) responseTo(id string) (Message, int) {
	for i, msg := range r.frames() {
		if msg.IsResponse() && string(*msg.ID) == id {
			return msg, i
		}
	}
	return Message{}, -1
}

func sandboxOf(ranks []NodeRank, id string) bool {
	for _, rank := range ranks {
		if rank.ID == id {
			return rank.SandboxReady
		}
	}
	return false
}

// TestRank_SandboxPreferenceOffKeepsLoadOrder: with the preference off a
// sandbox-ready node gets no discount and no sandboxReady flag, so both the
// order and the emitted ranks are exactly what they were before the setting.
func TestRank_SandboxPreferenceOffKeepsLoadOrder(t *testing.T) {
	rec := &capRW{}
	m := sandboxMgr(rec, []string{"a", "b", "c"}, []string{"b", "c"}, false,
		wl("1", "ollama", "running", "x", "c"),
	)
	order, ranks := m.rank()
	assertStrs(t, order, []string{"a", "b", "c"})
	for _, rank := range ranks {
		if rank.SandboxReady {
			t.Fatalf("preference off must not flag sandbox nodes: %+v", ranks)
		}
	}
	m.recomputeAll(false)
	if strings.Contains(rec.String(), "sandboxReady") {
		t.Fatalf("preference off must keep sandboxReady off the wire: %s", rec.b)
	}
}

// TestRank_SandboxPreferenceIdleSandboxNodesFirst: idle sandbox-ready nodes
// outrank an idle node without one, and keep the id tie-break among themselves.
func TestRank_SandboxPreferenceIdleSandboxNodesFirst(t *testing.T) {
	m := sandboxMgr(nopRW{}, []string{"a", "b", "c"}, []string{"b", "c"}, true)
	order, ranks := m.rank()
	assertStrs(t, order, []string{"b", "c", "a"})
	if !sandboxOf(ranks, "b") || !sandboxOf(ranks, "c") || sandboxOf(ranks, "a") {
		t.Fatalf("sandboxReady flags = %+v, want b and c only", ranks)
	}
}

// TestRank_SandboxPreferenceYieldsPastBonus: a sandbox node carrying more than
// sandboxPreferenceBonus extra load units yields to the less loaded node.
func TestRank_SandboxPreferenceYieldsPastBonus(t *testing.T) {
	m := sandboxMgr(nopRW{}, []string{"a", "b"}, []string{"b"}, true,
		wl("1", "ollama", "running", "x", "b"),
		wl("2", "ollama", "running", "x", "b"),
		wl("3", "lmstudio", "queued", "x", "b"),
		wl("4", "llamacpp", "queued", "x", "b"),
	)
	order, ranks := m.rank()
	assertStrs(t, order, []string{"a", "b"}) // b: 4+1-3 = 2 > a: 0+1
	if pendingOf(ranks, "b") != 4 {
		t.Fatalf("the bonus must not alter reported pending: %+v", ranks)
	}
}

// TestRank_SandboxPreferenceTieGoesToSandbox: a fully loaded sandbox GPU is
// worth exactly the bonus, so it ties an idle other node — and the tie goes to
// the sandbox node ahead of the lower-pressure and id tie-breaks.
func TestRank_SandboxPreferenceTieGoesToSandbox(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := sandboxMgr(nopRW{}, []string{"a", "b"}, []string{"b"}, true)
	for id, utilization := range map[string]uint32{"a": 0, "b": 90} {
		m.applyTelemetryAt(noderec.NodeTelemetry{
			HostUUID:          id,
			GPUUtilizationPct: utilization,
			TelemetryValid:    true,
		}, now)
	}
	order, ranks := m.rankAt(now)
	assertStrs(t, order, []string{"b", "a"}) // b: 0+3-3 = a: 0+0
	if pressureOf(ranks, "b") != 3 {
		t.Fatalf("the bonus must not alter reported pressure: %+v", ranks)
	}
}

// TestApplyNodesChanged_TracksSandboxReadiness: sandboxReady on a discovered
// node (absent = false) is a ranking input, so flipping it alone is a change.
func TestApplyNodesChanged_TracksSandboxReadiness(t *testing.T) {
	m := NewManager(NewCodec(nopRW{}), time.Second)
	m.applyNodesChanged(json.RawMessage(`[{"hostUuid":"a"},{"hostUuid":"b","sandboxReady":true}]`))
	if m.sandboxReady["a"] || !m.sandboxReady["b"] {
		t.Fatalf("sandboxReady = %v, want b only", m.sandboxReady)
	}
	flipped := json.RawMessage(`[{"hostUuid":"a","sandboxReady":true},{"hostUuid":"b","sandboxReady":false}]`)
	if !m.applyNodesChanged(flipped) {
		t.Fatal("a sandbox readiness flip on the same node set should report changed")
	}
	if !m.sandboxReady["a"] || m.sandboxReady["b"] {
		t.Fatalf("sandboxReady = %v, want a only", m.sandboxReady)
	}
	if m.applyNodesChanged(flipped) {
		t.Fatal("an identical snapshot should be a no-op")
	}
}

func TestSetPreferSandbox_RejectsInvalidParams(t *testing.T) {
	for name, params := range map[string]string{
		"missing": "",
		"empty":   `{}`,
		"null":    `{"enabled":null}`,
		"string":  `{"enabled":"true"}`,
		"number":  `{"enabled":1}`,
		"array":   `[true]`,
	} {
		t.Run(name, func(t *testing.T) {
			rec := &capRW{}
			m := mgrWith(rec, nil)
			m.preferSandbox = true
			request(m, 7, setPreferSandbox, params)
			resp, _ := rec.responseTo("7")
			if resp.Error == nil || resp.Error.Code != -32602 ||
				resp.Error.Message != `invalid params: expected {"enabled": <bool>}` {
				t.Fatalf("response = %s, want -32602 invalid params", rec.b)
			}
			if !m.preferSandbox {
				t.Fatal("a rejected request must leave the preference unchanged")
			}
		})
	}
}

func TestSetPreferSandbox_ReturnsEnabled(t *testing.T) {
	rec := &capRW{}
	m := mgrWith(rec, nil)
	if m.preferSandbox {
		t.Fatal("the preference must default to off")
	}
	for i, enabled := range []bool{true, false} {
		id := fmt.Sprintf("%d", i+1)
		request(m, i+1, setPreferSandbox, fmt.Sprintf(`{"enabled":%t}`, enabled))
		resp, _ := rec.responseTo(id)
		var result struct {
			Enabled *bool `json:"enabled"`
		}
		if resp.Error != nil || json.Unmarshal(resp.Result, &result) != nil ||
			result.Enabled == nil || *result.Enabled != enabled {
			t.Fatalf("response %s = %s, want {\"enabled\":%t}", id, rec.b, enabled)
		}
		if m.preferSandbox != enabled {
			t.Fatalf("preferSandbox = %t, want %t", m.preferSandbox, enabled)
		}
	}
}

// TestSetPreferSandbox_ToggleReranksImmediately: a change re-ranks without
// waiting for the timer, and its snapshot is written before the reply; setting
// the current value again is silent.
func TestSetPreferSandbox_ToggleReranksImmediately(t *testing.T) {
	rec := &capRW{}
	m := NewManager(NewCodec(rec), 24*time.Hour)
	m.handleMessage(&Message{
		JSONRPC: "2.0",
		Method:  "discovery:nodes-changed",
		Params:  json.RawMessage(`[{"hostUuid":"a"},{"hostUuid":"b","sandboxReady":true}]`),
	})
	request(m, 1, setPreferSandbox, `{"enabled":true}`)
	request(m, 2, setPreferSandbox, `{"enabled":true}`)
	request(m, 3, setPreferSandbox, `{"enabled":false}`)

	for _, engine := range schedulerEngines {
		got := rec.priorities(t, engine)
		if len(got) != 3 {
			t.Fatalf("%s emissions = %d, want discovery, enable, disable", engine, len(got))
		}
		assertStrs(t, got[0].Nodes, []string{"a", "b"})
		assertStrs(t, got[1].Nodes, []string{"b", "a"})
		assertStrs(t, got[2].Nodes, []string{"a", "b"})
		if !sandboxOf(got[1].Ranks, "b") || sandboxOf(got[2].Ranks, "b") {
			t.Fatalf("%s sandboxReady flags = %+v then %+v, want b set only while enabled",
				engine, got[1].Ranks, got[2].Ranks)
		}
	}
	if !strings.Contains(rec.String(), `"sandboxReady":true`) {
		t.Fatalf("enabled snapshot should carry sandboxReady on the wire: %s", rec.b)
	}

	_, reply := rec.responseTo("1")
	lastEnabledFrame := -1
	for i, msg := range rec.frames() {
		var p schedulePriorityParams
		if msg.Method == "schedule:priority" && json.Unmarshal(msg.Params, &p) == nil && sandboxOf(p.Ranks, "b") {
			lastEnabledFrame = i
		}
	}
	if reply < 0 || lastEnabledFrame < 0 || lastEnabledFrame > reply {
		t.Fatalf("enable reply at frame %d, last enabled snapshot at %d; want snapshots first", reply, lastEnabledFrame)
	}
}
