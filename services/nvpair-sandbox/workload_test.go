// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"nvpair-shared/jsonrpc"
)

// callFrames is call for a method that also notifies: every frame the handler
// wrote, in order, each with its raw bytes beside the decoded object.
func callFrames(t *testing.T, s *Server, method string, params any) ([]map[string]any, []string) {
	t.Helper()
	codec, out := newTestCodec()
	id := json.RawMessage(`1`)
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	s.handle(context.Background(), codec, &jsonrpc.Message{
		JSONRPC: "2.0", ID: &id, Method: method, Params: raw,
	})
	var frames []map[string]any
	var lines []string
	scanner := bufio.NewScanner(bytes.NewReader(out.Bytes()))
	scanner.Buffer(make([]byte, 0, 64*1024), 8<<20)
	for scanner.Scan() {
		line := scanner.Text()
		var frame map[string]any
		if err := json.Unmarshal([]byte(line), &frame); err != nil {
			t.Fatalf("decode frame %q: %v", line, err)
		}
		frames = append(frames, frame)
		lines = append(lines, line)
	}
	return frames, lines
}

func workloadInfoOf(t *testing.T, frame map[string]any) map[string]any {
	t.Helper()
	params, _ := frame["params"].(map[string]any)
	info, _ := params["workloadInfo"].(map[string]any)
	if info == nil {
		t.Fatalf("frame carries no workloadInfo: %v", frame)
	}
	return info
}

func withInference(t *testing.T, s *Server, provider, model string) {
	t.Helper()
	if err := s.Settings.Replace(Settings{
		Enabled:   true,
		Inference: Inference{Provider: provider, Model: model, Sandbox: "nemoclaw"},
	}); err != nil {
		t.Fatal(err)
	}
}

func TestEngineForProvider(t *testing.T) {
	for provider, want := range map[string]string{
		"ollama-local": "ollama",
		"ollama":       "ollama",
		"lmstudio":     "lmstudio",
		"llamacpp":     "llamacpp",
		"colibri":      "colibri",
		"openrouter":   "",
		"nvidia":       "",
		"":             "",
		"ollamax":      "",
	} {
		if got := engineForProvider(provider); got != want {
			t.Errorf("engineForProvider(%q) = %q, want %q", provider, got, want)
		}
	}
}

func TestAgentRunAnnouncesItsTurnAsAWorkload(t *testing.T) {
	unixOnly(t)
	s := newTestServer(t)
	s.Runner.NemoClawCLI = recordingNemoCLI(t, filepath.Join(t.TempDir(), "args.log"))
	withInference(t, s, "ollama-local", "qwen3:4b")
	const prompt = "summarize the openshell docs"

	frames, lines := callFrames(t, s, "sandbox:agent-run", map[string]any{"prompt": prompt, "timeoutSeconds": 15})
	if len(frames) != 3 {
		t.Fatalf("want started, completed and the response, got %d frames: %v", len(frames), lines)
	}
	if frames[0]["method"] != "workload:started" || frames[1]["method"] != "workload:completed" {
		t.Fatalf("lifecycle = %v then %v", frames[0]["method"], frames[1]["method"])
	}
	result, _ := frames[2]["result"].(map[string]any)
	jobID, _ := result["id"].(string)

	started := workloadInfoOf(t, frames[0])
	done := workloadInfoOf(t, frames[1])
	for _, info := range []map[string]any{started, done} {
		if info["id"] != jobID || info["kind"] != KindAgent || info["engine"] != "ollama" ||
			info["model"] != "qwen3:4b" || info["scheduledOn"] != "node-a" || info["originatedFrom"] != "" {
			t.Fatalf("workload identity = %v, want job %s, agent, ollama, qwen3:4b on node-a", info, jobID)
		}
		if runID, _ := info["runId"].(string); runID == "" {
			t.Fatalf("workload must carry the worker's runId: %v", info)
		}
	}
	if started["runId"] != done["runId"] {
		t.Fatalf("one turn must keep one runId: %v vs %v", started["runId"], done["runId"])
	}
	if started["state"] != "running" || started["seq"] != float64(1) || started["startedAt"] == nil || started["completedAt"] != nil {
		t.Fatalf("started = %v", started)
	}
	if done["state"] != "completed" || done["seq"] != float64(2) || done["completedAt"] == nil || done["error"] != nil {
		t.Fatalf("completed = %v", done)
	}
	// The prompt and the answer are message content: neither may ride the
	// lifecycle, which the broker stores, broadcasts and persists.
	for _, line := range lines[:2] {
		if strings.Contains(line, prompt) || strings.Contains(line, "agent answer") {
			t.Fatalf("lifecycle leaked message content: %s", line)
		}
	}
}

func TestAgentRunAnnouncesAFailedTurn(t *testing.T) {
	unixOnly(t)
	s := newTestServer(t)
	s.Runner.NemoClawCLI = fakeCLI(t, "echo 'gateway down' >&2\nexit 3\n")
	withInference(t, s, "lmstudio", "qwen2.5-7b")

	frames, lines := callFrames(t, s, "sandbox:agent-run", map[string]any{"prompt": "hi", "timeoutSeconds": 15})
	if len(frames) != 3 || frames[1]["method"] != "workload:errored" {
		t.Fatalf("want started, errored and the response: %v", lines)
	}
	failed := workloadInfoOf(t, frames[1])
	if failed["state"] != "failed" || failed["engine"] != "lmstudio" || failed["error"] != "exited with code 3" {
		t.Fatalf("errored = %v", failed)
	}
	if strings.Contains(lines[1], "gateway down") {
		t.Fatalf("stderr is job output and must not ride the lifecycle: %s", lines[1])
	}
}

func TestAgentRunWithoutALocalEngineAnnouncesNothing(t *testing.T) {
	unixOnly(t)
	s := newTestServer(t)
	s.Runner.NemoClawCLI = recordingNemoCLI(t, filepath.Join(t.TempDir(), "args.log"))
	// A hosted provider runs no PAIR engine, so there is no engine to file the
	// turn under in the Jobs view.
	withInference(t, s, "openrouter", "some/model")

	frames, lines := callFrames(t, s, "sandbox:agent-run", map[string]any{"prompt": "hi", "timeoutSeconds": 15})
	if len(frames) != 1 || frames[0]["result"] == nil {
		t.Fatalf("want the response alone, got %v", lines)
	}
}

func TestAgentRunRefusedBeforeStartAnnouncesNothing(t *testing.T) {
	s := newTestServer(t)
	s.Runner.NemoClawCLI = filepath.Join(t.TempDir(), "missing-nemoclaw")
	withInference(t, s, "ollama-local", "qwen3:4b")

	frames, lines := callFrames(t, s, "sandbox:agent-run", map[string]any{"prompt": "hi", "timeoutSeconds": 15})
	if len(frames) != 1 || frames[0]["error"] == nil {
		t.Fatalf("a turn that never started must answer with the error alone: %v", lines)
	}
}
