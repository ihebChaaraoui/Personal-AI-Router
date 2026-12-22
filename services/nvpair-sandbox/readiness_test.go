// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"testing"
)

// readinessReports decodes every sandbox:readiness frame written so far.
func readinessReports(t *testing.T, out *bytes.Buffer) []bool {
	t.Helper()
	var got []bool
	scanner := bufio.NewScanner(bytes.NewReader(out.Bytes()))
	for scanner.Scan() {
		var frame struct {
			Method string          `json:"method"`
			Params readinessReport `json:"params"`
		}
		if err := json.Unmarshal(scanner.Bytes(), &frame); err != nil {
			t.Fatalf("decode %q: %v", scanner.Text(), err)
		}
		if frame.Method == sandboxReadinessMethod {
			got = append(got, frame.Params.Ready)
		}
	}
	return got
}

func assertReports(t *testing.T, out *bytes.Buffer, want ...bool) {
	t.Helper()
	got := readinessReports(t, out)
	if len(got) != len(want) {
		t.Fatalf("readiness reports = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("readiness reports = %v, want %v", got, want)
		}
	}
}

func TestReadinessFollowsTheSwitchAndTheRuntime(t *testing.T) {
	s := newTestServer(t)
	codec, out := newTestCodec()
	s.attachReadiness(codec)
	// Nothing is known yet, so attaching reports nothing.
	assertReports(t, out)

	s.noteRuntime(RuntimeStateReady)
	assertReports(t, out, true)
	s.noteRuntime(RuntimeStateReady)
	assertReports(t, out, true) // no repeat for an unchanged value

	// Switching the sandbox off over RPC withdraws it at once.
	if resp := call(t, s, "sandbox:settings-set", map[string]any{"enabled": false, "internetAccess": true}); resp["error"] != nil {
		t.Fatalf("settings-set: %v", resp["error"])
	}
	assertReports(t, out, true, false)
	s.noteRuntime(RuntimeStateInstalledBroken)
	assertReports(t, out, true, false) // still off: nothing new

	if resp := call(t, s, "sandbox:settings-set", map[string]any{"enabled": true, "internetAccess": true}); resp["error"] != nil {
		t.Fatalf("settings-set: %v", resp["error"])
	}
	assertReports(t, out, true, false) // on, but the runtime is broken
	s.noteRuntime(RuntimeStateReady)
	assertReports(t, out, true, false, true)
}

// A detection that finishes before Serve has a codec is sent once it attaches.
func TestReadinessKnownBeforeServeIsSentOnAttach(t *testing.T) {
	s := newTestServer(t)
	s.noteRuntime(RuntimeStateReady)
	codec, out := newTestCodec()
	s.attachReadiness(codec)
	assertReports(t, out, true)
}

func TestDetectorReportsEachRun(t *testing.T) {
	host := healthyHost()
	det := host.detector()
	det.GOOS = "windows"
	var states []string
	det.OnResult = func(state string) { states = append(states, state) }
	det.Detect(context.Background())
	if len(states) != 1 || states[0] != RuntimeStateUnsupportedOS {
		t.Fatalf("OnResult saw %v, want one unsupported-os", states)
	}
}
