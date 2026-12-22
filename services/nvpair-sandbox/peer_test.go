// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func snapshotServer(t *testing.T, nodeID, policy, forcedDigest string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc(peerPolicyPath, func(w http.ResponseWriter, r *http.Request) {
		digest := forcedDigest
		if digest == "" {
			digest = PolicySHA([]byte(policy))
		}
		json.NewEncoder(w).Encode(PolicySnapshot{NodeID: nodeID, SHA256: digest, Policy: policy})
	})
	return httptest.NewServer(mux)
}

func TestFetchPeerPolicy(t *testing.T) {
	srv := snapshotServer(t, "node-b", validPolicy, "")
	defer srv.Close()

	got := FetchPeerPolicy(t.Context(), srv.Client(), Peer{ID: "node-b", URL: srv.URL})
	if !got.Reachable {
		t.Fatalf("peer reported unreachable: %s", got.Error)
	}
	if got.Policy != validPolicy {
		t.Fatal("policy text changed in transit")
	}
	if got.SHA256 != PolicySHA([]byte(validPolicy)) {
		t.Fatalf("digest = %s", got.SHA256)
	}
}

func TestFetchPeerPolicyRejectsDigestMismatch(t *testing.T) {
	srv := snapshotServer(t, "node-b", validPolicy, "deadbeef")
	defer srv.Close()

	got := FetchPeerPolicy(t.Context(), srv.Client(), Peer{ID: "node-b", URL: srv.URL})
	if got.Reachable {
		t.Fatal("mismatched digest was accepted")
	}
	if got.Error == "" {
		t.Fatal("expected an error explaining the mismatch")
	}
}

func TestFetchPeerPolicyUnreachableIsIsolated(t *testing.T) {
	srv := snapshotServer(t, "node-b", validPolicy, "")
	url := srv.URL
	srv.Close() // peer is gone

	got := FetchPeerPolicy(t.Context(), http.DefaultClient, Peer{ID: "node-b", URL: url})
	if got.Reachable {
		t.Fatal("dead peer reported reachable")
	}
	if got.Error == "" {
		t.Fatal("expected an error")
	}
}

func TestPoliciesFanOutMergesPeers(t *testing.T) {
	srv := snapshotServer(t, "node-b", validPolicy, "")
	defer srv.Close()

	s := newTestServer(t)
	if _, err := SavePolicy(s.PolicyPath, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}
	s.Peers = []Peer{{ID: "node-b", URL: srv.URL}}
	s.ClientFor = func(Peer) (*http.Client, error) { return srv.Client(), nil }

	resp := call(t, s, "sandbox:policies", nil)
	result, _ := resp["result"].(map[string]any)
	peers, _ := result["peers"].([]any)
	if len(peers) != 1 {
		t.Fatalf("expected one peer, got %v", peers)
	}
	peer, _ := peers[0].(map[string]any)
	if peer["reachable"] != true {
		t.Fatalf("peer not reachable: %v", peer)
	}
	local, _ := result["local"].(map[string]any)
	if local["sha256"] != peer["sha256"] {
		t.Fatalf("digests differ for identical policies: %v vs %v", local["sha256"], peer["sha256"])
	}
}
