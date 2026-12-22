// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// peer.go is the read side of policy visibility: one node asks another for its
// policy. The transport is the caller's choice (pinned cluster mTLS in
// production, loopback HTTP only for a local test), but the trust decision lives
// at the call site in main.go — an unpinned peer never gets a client at all.
//
// The response digest is checked against the bytes we received. A peer that
// serves a policy which does not hash to the digest it advertised is reported as
// unreachable-with-error rather than silently trusted.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// peerPolicyPath is the peer-surface route that returns one node's policy.
const peerPolicyPath = "/v1/policy"

// Peer is a configured cluster peer: its node UUID (the pin key) and base URL.
type Peer struct {
	ID  string
	URL string
}

// RemotePolicy is one node's policy as the sender sees it.
type RemotePolicy struct {
	NodeID    string `json:"nodeId"`
	URL       string `json:"url,omitempty"`
	SHA256    string `json:"sha256,omitempty"`
	Policy    string `json:"policy,omitempty"`
	Reachable bool   `json:"reachable"`
	Error     string `json:"error,omitempty"`
}

// PolicySnapshot is what the serving side returns.
type PolicySnapshot struct {
	NodeID string `json:"nodeId"`
	SHA256 string `json:"sha256"`
	Policy string `json:"policy"`
}

// FetchPeerPolicy asks one peer for its policy. A failure is returned inside the
// result, not as an error, so one dead peer cannot fail the whole fan-out.
func FetchPeerPolicy(ctx context.Context, client *http.Client, p Peer) RemotePolicy {
	res := RemotePolicy{NodeID: p.ID, URL: p.URL, Reachable: false}
	if client == nil {
		res.Error = "no transport for peer (unclustered node, or plaintext not allowed)"
		return res
	}
	url := strings.TrimRight(p.URL, "/") + peerPolicyPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	resp, err := client.Do(req)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		res.Error = err.Error()
		return res
	}
	if resp.StatusCode != http.StatusOK {
		res.Error = fmt.Sprintf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		return res
	}

	var snap PolicySnapshot
	if err := json.Unmarshal(body, &snap); err != nil {
		res.Error = fmt.Sprintf("decode policy: %v", err)
		return res
	}
	if snap.SHA256 != "" && PolicySHA([]byte(snap.Policy)) != snap.SHA256 {
		res.Error = "policy digest does not match the advertised sha256"
		return res
	}
	res.NodeID = firstNonEmpty(snap.NodeID, p.ID)
	res.SHA256 = firstNonEmpty(snap.SHA256, PolicySHA([]byte(snap.Policy)))
	res.Policy = snap.Policy
	res.Reachable = true
	return res
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
