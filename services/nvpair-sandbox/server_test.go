// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nvpair-shared/applog"
	"nvpair-shared/jsonrpc"
)

type testRW struct {
	r io.Reader
	w io.Writer
}

func (rw testRW) Read(p []byte) (int, error)  { return rw.r.Read(p) }
func (rw testRW) Write(p []byte) (int, error) { return rw.w.Write(p) }

func newTestCodec() (*jsonrpc.Codec, *bytes.Buffer) {
	buf := &bytes.Buffer{}
	return jsonrpc.NewCodec(testRW{r: bytes.NewReader(nil), w: buf}), buf
}

func call(t *testing.T, s *Server, method string, params any) map[string]any {
	t.Helper()
	codec, out := newTestCodec()
	id := json.RawMessage(`1`)
	var raw json.RawMessage
	if params != nil {
		b, err := json.Marshal(params)
		if err != nil {
			t.Fatal(err)
		}
		raw = b
	}
	s.handle(context.Background(), codec, &jsonrpc.Message{
		JSONRPC: "2.0", ID: &id, Method: method, Params: raw,
	})
	var resp map[string]any
	if err := json.Unmarshal(out.Bytes(), &resp); err != nil {
		t.Fatalf("decode response %q: %v", out.String(), err)
	}
	return resp
}

func newTestServer(t *testing.T) *Server {
	t.Helper()
	policy := policyFile(t)
	cli := fakeCLI(t, "echo '{\"id\":\"sbx-1\"}'\nexit 0\n")
	limits := DefaultLimits()
	env, err := LoadEnvStore(filepath.Join(t.TempDir(), "env.json"))
	if err != nil {
		t.Fatalf("env store: %v", err)
	}
	settings, err := LoadSettings(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatalf("settings store: %v", err)
	}
	return &Server{
		NodeID:     "node-a",
		PolicyPath: policy,
		Limits:     limits,
		Settings:   settings,
		Runner: &Runner{
			OpenShell:  cli,
			PolicyPath: policy,
			ResolvePolicyPath: func(engine string) (string, error) {
				return ResolvePolicyPath(policy, engine)
			},
			Limits: limits,
			Env:    env.All,
		},
		Env: env,
	}
}

func TestPolicyRoundTripOverRPC(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:policy-set", map[string]any{"policy": validPolicy})
	if resp["error"] != nil {
		t.Fatalf("set failed: %v", resp["error"])
	}
	sum, _ := resp["result"].(map[string]any)["sha256"].(string)
	if sum == "" {
		t.Fatalf("no digest returned: %v", resp)
	}

	get := call(t, s, "sandbox:policy-get", nil)
	result, _ := get["result"].(map[string]any)
	if result["policy"] != validPolicy {
		t.Fatalf("policy came back changed")
	}
	if result["sha256"] != sum {
		t.Fatalf("digest mismatch: %v vs %v", result["sha256"], sum)
	}
}

func TestPolicySetRejectsInvalid(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:policy-set", map[string]any{"policy": "version: 2\n"})
	if resp["error"] == nil {
		t.Fatal("invalid policy accepted")
	}
}

func TestEnginePolicyScopeOverRPC(t *testing.T) {
	s := newTestServer(t)
	const engineDoc = `version: 1
process:
  run_as_user: ollama
`

	t.Run("get without engine is base", func(t *testing.T) {
		result, _ := call(t, s, "sandbox:policy-get", nil)["result"].(map[string]any)
		if result["source"] != SourceDefault || result["engine"] != "" {
			t.Fatalf("expected base scope, got %v", result)
		}
	})

	t.Run("engine without override inherits base", func(t *testing.T) {
		result, _ := call(t, s, "sandbox:policy-get", map[string]any{"engine": "ollama"})["result"].(map[string]any)
		if result["source"] != SourceDefault {
			t.Fatalf("source = %v, want %s", result["source"], SourceDefault)
		}
	})

	set := call(t, s, "sandbox:policy-set", map[string]any{"engine": "ollama", "policy": engineDoc})
	if set["error"] != nil {
		t.Fatalf("engine set failed: %v", set["error"])
	}

	get := call(t, s, "sandbox:policy-get", map[string]any{"engine": "ollama"})
	result, _ := get["result"].(map[string]any)
	if result["policy"] != engineDoc || result["source"] != SourceEngine {
		t.Fatalf("override not served back: %v", result)
	}

	t.Run("base stays untouched", func(t *testing.T) {
		base, _ := call(t, s, "sandbox:policy-get", nil)["result"].(map[string]any)
		if base["policy"] != validPolicy {
			t.Fatal("engine override changed the base policy")
		}
	})

	t.Run("other engines still inherit", func(t *testing.T) {
		other, _ := call(t, s, "sandbox:policy-get", map[string]any{"engine": "llamacpp"})["result"].(map[string]any)
		if other["source"] != SourceDefault || other["policy"] != validPolicy {
			t.Fatalf("llamacpp lost inheritance: %v", other)
		}
	})

	t.Run("malformed engine is a param error", func(t *testing.T) {
		resp := call(t, s, "sandbox:policy-get", map[string]any{"engine": "Bad Name"})
		errObj, _ := resp["error"].(map[string]any)
		if errObj == nil || errObj["code"] != float64(-32602) {
			t.Fatalf("expected -32602, got %v", resp)
		}
	})
}

func TestJobRunReturnsResult(t *testing.T) {
	unixOnly(t)
	s := newTestServer(t)
	resp := call(t, s, "sandbox:job-run", map[string]any{"command": "echo ok"})
	if resp["error"] != nil {
		t.Fatalf("job failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["sandboxId"] != "sbx-1" {
		t.Fatalf("sandbox id missing: %v", result)
	}
	list := call(t, s, "sandbox:job-list", nil)
	jobs, _ := list["result"].(map[string]any)["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("job not recorded: %v", jobs)
	}
}

func TestJobRunFailsClosedWithoutPolicy(t *testing.T) {
	s := newTestServer(t)
	missing := t.TempDir() + "/missing.yaml"
	s.PolicyPath = missing
	s.Runner.PolicyPath = missing
	s.Runner.ResolvePolicyPath = func(string) (string, error) { return missing, nil }
	resp := call(t, s, "sandbox:job-run", map[string]any{"command": "echo ok"})
	if resp["error"] == nil {
		t.Fatal("job ran without a policy")
	}
}

func TestJobRunHonoursEnginePolicy(t *testing.T) {
	unixOnly(t)
	s := newTestServer(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	s.Runner.OpenShell = fakeCLI(t, "printf '%s\\n' \"$@\" > \""+argsLog+"\"\nexit 0\n")

	const engineDoc = `version: 1
process:
  run_as_user: ollama
`
	if _, err := SavePolicy(EnginePolicyPath(s.PolicyPath, "ollama"), []byte(engineDoc)); err != nil {
		t.Fatal(err)
	}

	resp := call(t, s, "sandbox:job-run", map[string]any{"command": "echo ok", "engine": "ollama"})
	if resp["error"] != nil {
		t.Fatalf("engine job failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["engine"] != "ollama" {
		t.Fatalf("job did not record its engine: %v", result)
	}

	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("fake CLI recorded no argv: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	idx := -1
	for i, line := range lines {
		if line == "--policy" {
			idx = i
		}
	}
	if idx == -1 || lines[idx+1] != EnginePolicyPath(s.PolicyPath, "ollama") {
		t.Fatalf("job must run under the engine override, argv was %v", lines)
	}
}

func TestJobRunRejectsMalformedEngine(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:job-run", map[string]any{"command": "echo ok", "engine": "../evil"})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32602) {
		t.Fatalf("expected -32602, got %v", resp)
	}
}

func TestJobRunRefusedWhenSandboxDisabled(t *testing.T) {
	s := newTestServer(t)
	if err := s.Settings.Replace(Settings{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	resp := call(t, s, "sandbox:job-run", map[string]any{"command": "echo ok"})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil {
		t.Fatal("a disabled sandbox must refuse jobs")
	}
	if !strings.Contains(errObj["message"].(string), "disabled") {
		t.Fatalf("refusal should say why: %v", errObj)
	}
}

func TestJobRunRefusedWhenEngineDisabled(t *testing.T) {
	unixOnly(t)
	s := newTestServer(t)
	if err := s.Settings.Replace(Settings{
		Enabled: true,
		Engines: map[string]bool{"ollama": false},
	}); err != nil {
		t.Fatal(err)
	}
	resp := call(t, s, "sandbox:job-run", map[string]any{"command": "echo ok", "engine": "ollama"})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil {
		t.Fatal("an engine switched off must refuse its jobs")
	}
	msg, _ := errObj["message"].(string)
	if !strings.Contains(msg, "disabled") || !strings.Contains(msg, "ollama") {
		t.Fatalf("refusal should name the engine: %v", errObj)
	}

	// The switch is scoped: unscoped and other-engine jobs still run.
	for _, engine := range []string{"", "lmstudio"} {
		params := map[string]any{"command": "echo ok"}
		if engine != "" {
			params["engine"] = engine
		}
		other := call(t, s, "sandbox:job-run", params)
		if other["error"] != nil {
			t.Fatalf("engine %q should be unaffected: %v", engine, other["error"])
		}
	}
}

func TestJobRunGlobalDisableRefusesEvenEnabledEngine(t *testing.T) {
	s := newTestServer(t)
	if err := s.Settings.Replace(Settings{
		Enabled: false,
		Engines: map[string]bool{"ollama": true},
	}); err != nil {
		t.Fatal(err)
	}
	resp := call(t, s, "sandbox:job-run", map[string]any{"command": "echo ok", "engine": "ollama"})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil {
		t.Fatal("the global switch must dominate an explicit engine enable")
	}
	if !strings.Contains(errObj["message"].(string), "this node") {
		t.Fatalf("expected the global refusal, got %v", errObj)
	}
}

func TestSettingsRoundTripOverRPC(t *testing.T) {
	s := newTestServer(t)
	s.NemoClawAvailable = func() bool { return true }

	initial, _ := call(t, s, "sandbox:settings-get", nil)["result"].(map[string]any)
	if initial["enabled"] != true || initial["nemoclawAvailable"] != true || initial["internetAccess"] != true {
		t.Fatalf("unexpected defaults: %v", initial)
	}
	if engines, ok := initial["engines"].(map[string]any); !ok || len(engines) != 0 {
		t.Fatalf("fresh node should expose an empty engine map: %v", initial["engines"])
	}

	resp := call(t, s, "sandbox:settings-set", map[string]any{
		"enabled":        false,
		"internetAccess": false,
		"inference": map[string]string{
			"provider": testInference, "model": "qwen3.5:9b", "sandbox": "nemoclaw",
		},
		"engines": map[string]bool{"ollama": false},
	})
	if resp["error"] != nil {
		t.Fatalf("settings-set failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["enabled"] != false {
		t.Fatalf("enabled = %v, want false", result["enabled"])
	}
	if result["internetAccess"] != false {
		t.Fatalf("internetAccess = %v, want false", result["internetAccess"])
	}
	inference, _ := result["inference"].(map[string]any)
	if inference["model"] != "qwen3.5:9b" {
		t.Fatalf("inference not echoed: %v", inference)
	}
	if engines, _ := result["engines"].(map[string]any); engines["ollama"] != false {
		t.Fatalf("engines not echoed: %v", result["engines"])
	}
	// Disabled means no inference is pushed to NemoClaw.
	if result["applied"] != false {
		t.Fatalf("applied = %v, want false", result["applied"])
	}
	if result["internetApplied"] != false {
		t.Fatalf("internetApplied = %v, want false", result["internetApplied"])
	}

	after, _ := call(t, s, "sandbox:settings-get", nil)["result"].(map[string]any)
	if after["enabled"] != false {
		t.Fatalf("settings did not persist: %v", after)
	}
	if after["internetAccess"] != false {
		t.Fatalf("internet access did not persist: %v", after)
	}
	afterEngines, _ := after["engines"].(map[string]any)
	if afterEngines["ollama"] != false {
		t.Fatalf("engine flags did not persist: %v", after["engines"])
	}
}

func TestSettingsSetAppliesInternetAccessByDefault(t *testing.T) {
	s := newTestServer(t)
	var applied []Inference
	s.ApplyInternetAccess = func(_ context.Context, inf Inference) error {
		applied = append(applied, inf)
		return nil
	}

	// No inference selection: the internet preset must still be applied, because
	// browsing does not depend on the provider/model choice.
	resp := call(t, s, "sandbox:settings-set", map[string]any{
		"enabled":        true,
		"internetAccess": true,
		"inference":      map[string]string{"sandbox": "nemoclaw"},
	})
	if resp["error"] != nil {
		t.Fatalf("settings-set failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["internetApplied"] != true || result["internetApplyError"] != nil {
		t.Fatalf("internet access not applied: %v", result)
	}
	if len(applied) != 1 || applied[0].Sandbox != defaultNemoclawSandbox {
		t.Fatalf("nemoclaw not called with the sandbox: %v", applied)
	}
}

func TestSettingsSetRemovesInternetAccessWhenTurnedOff(t *testing.T) {
	s := newTestServer(t)
	removed := 0
	s.RemoveInternetAccess = func(_ context.Context, inf Inference) error {
		removed++
		if inf.Sandbox != defaultNemoclawSandbox {
			t.Fatalf("removal targeted sandbox %q", inf.Sandbox)
		}
		return nil
	}

	resp := call(t, s, "sandbox:settings-set", map[string]any{
		"enabled":        true,
		"internetAccess": false,
		"inference":      map[string]string{"sandbox": "nemoclaw"},
	})
	if resp["error"] != nil {
		t.Fatalf("settings-set failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["internetApplied"] != true || result["internetApplyError"] != nil {
		t.Fatalf("the removal must be reported as applied: %v", result)
	}
	if removed != 1 {
		t.Fatalf("RemoveInternetAccess calls = %d, want 1", removed)
	}
	if s.Settings.Get().InternetAccess {
		t.Fatal("the off choice must stay saved")
	}
}

func TestSettingsSetKeepsInternetChoiceWhenNemoClawFails(t *testing.T) {
	s := newTestServer(t)
	s.ApplyInternetAccess = func(context.Context, Inference) error {
		return errors.New("unknown preset personal-open-internet")
	}

	resp := call(t, s, "sandbox:settings-set", map[string]any{
		"enabled":        true,
		"internetAccess": true,
		"inference":      map[string]string{"sandbox": "nemoclaw"},
	})
	if resp["error"] != nil {
		t.Fatalf("a failing preset must not reject the write: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["internetApplied"] != false || result["internetApplyError"] == nil {
		t.Fatalf("failure should be reported: %v", result)
	}
	if !s.Settings.Get().InternetAccess {
		t.Fatal("the choice must stay saved")
	}
}

func TestSettingsSetAppliesInferenceToNemoClaw(t *testing.T) {
	s := newTestServer(t)
	var applied []Inference
	s.ApplyInference = func(_ context.Context, inf Inference) error {
		applied = append(applied, inf)
		return nil
	}

	resp := call(t, s, "sandbox:settings-set", map[string]any{
		"enabled": true,
		"inference": map[string]string{
			"provider": testInference, "model": "qwen3.5:9b",
		},
	})
	if resp["error"] != nil {
		t.Fatalf("settings-set failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["applied"] != true || result["applyError"] != nil {
		t.Fatalf("selection not applied: %v", result)
	}
	if len(applied) != 1 {
		t.Fatalf("nemoclaw not called: %v", applied)
	}
	if applied[0].Provider != testInference || applied[0].Model != "qwen3.5:9b" || applied[0].Sandbox != defaultNemoclawSandbox {
		t.Fatalf("wrong selection handed over: %+v", applied[0])
	}
}

func TestSettingsSetKeepsSelectionWhenNemoClawFails(t *testing.T) {
	s := newTestServer(t)
	s.ApplyInference = func(context.Context, Inference) error {
		return errors.New("nemoclaw CLI not found: nemoclaw")
	}

	resp := call(t, s, "sandbox:settings-set", map[string]any{
		"enabled": true,
		"inference": map[string]string{
			"provider": testInference, "model": "qwen3.5:9b",
		},
	})
	if resp["error"] != nil {
		t.Fatalf("a missing CLI must not reject the write: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["applied"] != false {
		t.Fatalf("applied = %v, want false", result["applied"])
	}
	if result["applyError"] == nil {
		t.Fatalf("failure should be reported: %v", result)
	}
	stored := s.Settings.Get()
	if stored.Inference.Model != "qwen3.5:9b" {
		t.Fatalf("selection lost: %+v", stored)
	}
}

func TestSettingsSetRejectsHalfConfiguredInference(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:settings-set", map[string]any{
		"enabled":   true,
		"inference": map[string]string{"provider": testInference},
	})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32602) {
		t.Fatalf("expected -32602, got %v", resp)
	}
}

func TestRuntimeGetReturnsDetectorResult(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:runtime-get", nil)
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32603) {
		t.Fatalf("unconfigured detector must answer -32603: %v", resp)
	}

	s.DetectRuntime = func(context.Context) RuntimeStatus {
		return RuntimeStatus{
			State: RuntimeStateNotInstalled,
			Components: []RuntimeComponent{
				{Name: compPodman, Installable: false, Reason: "not installed"},
			},
		}
	}
	result, _ := call(t, s, "sandbox:runtime-get", nil)["result"].(map[string]any)
	if result["nodeId"] != "node-a" || result["state"] != RuntimeStateNotInstalled {
		t.Fatalf("unexpected runtime read: %v", result)
	}
	components, _ := result["components"].([]any)
	if len(components) != 1 {
		t.Fatalf("components not relayed: %v", result["components"])
	}
	first, _ := components[0].(map[string]any)
	if first["name"] != compPodman || first["installable"] != false {
		t.Fatalf("component shape lost in translation: %v", first)
	}

	// A plain refusal (any non-Linux host) probes nothing; the wire still
	// carries an empty list, never null.
	s.DetectRuntime = func(context.Context) RuntimeStatus {
		return RuntimeStatus{State: RuntimeStateUnsupportedOS}
	}
	result, _ = call(t, s, "sandbox:runtime-get", nil)["result"].(map[string]any)
	if list, ok := result["components"].([]any); !ok || len(list) != 0 {
		t.Fatalf("components = %#v, want an empty list", result["components"])
	}
}

func TestSetupRunAndStatusOverRPC(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:setup-run", nil)
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32603) {
		t.Fatalf("unconfigured setup must answer -32603: %v", resp)
	}

	started := 0
	s.SetupRun = func(context.Context) error {
		started++
		if started > 1 {
			return errors.New("a sandbox setup is already running")
		}
		return nil
	}
	s.SetupStatus = func() SetupStatus {
		return SetupStatus{
			Running:      true,
			Steps:        []SetupStep{{Name: stepNemoClaw, Status: StepRunning}},
			SudoCommands: []string{"sudo ip address replace 169.254.2.2/32 dev lo"},
		}
	}
	run := call(t, s, "sandbox:setup-run", nil)
	if run["error"] != nil || started != 1 {
		t.Fatalf("first start failed: %v", run)
	}
	second := call(t, s, "sandbox:setup-run", nil)
	errObj, _ = second["error"].(map[string]any)
	if errObj == nil {
		t.Fatal("a concurrent start must be refused")
	}

	result, _ := call(t, s, "sandbox:setup-status", nil)["result"].(map[string]any)
	setup, _ := result["setup"].(map[string]any)
	if setup["running"] != true {
		t.Fatalf("status not relayed: %v", result)
	}
	steps, _ := setup["steps"].([]any)
	step0, _ := steps[0].(map[string]any)
	if step0["name"] != stepNemoClaw || step0["status"] != StepRunning {
		t.Fatalf("steps lost in translation: %v", step0)
	}
	sudo, _ := setup["sudoCommands"].([]any)
	if len(sudo) != 1 {
		t.Fatalf("sudo block not relayed: %v", setup["sudoCommands"])
	}
}

func TestSetupElevateRelaysToTheFlow(t *testing.T) {
	s := newTestServer(t)
	called := 0
	s.SetupElevate = func(context.Context) error {
		called++
		return nil
	}
	resp := call(t, s, "sandbox:setup-elevate", nil)
	if resp["error"] != nil {
		t.Fatalf("elevate failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["nodeId"] != "node-a" || result["started"] != true {
		t.Fatalf("unexpected receipt: %v", result)
	}
	if called != 1 {
		t.Fatalf("setup elevation calls = %d, want 1", called)
	}
}

func TestSetupElevateReportsARejectedAuthorization(t *testing.T) {
	s := newTestServer(t)
	s.SetupElevate = func(context.Context) error {
		return errors.New("administrator authorization was dismissed")
	}
	resp := call(t, s, "sandbox:setup-elevate", nil)
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32000) {
		t.Fatalf("expected -32000, got %v", resp)
	}
	if msg, _ := errObj["message"].(string); !strings.Contains(msg, "authorization") {
		t.Fatalf("error message lost the reason: %v", errObj)
	}
}

func TestSettingsSetStartsRuntimeSetupWhenEnabled(t *testing.T) {
	s := newTestServer(t)
	started := make(chan struct{}, 1)
	s.OnEnabled = func() { started <- struct{}{} }

	if resp := call(t, s, "sandbox:settings-set", map[string]any{"enabled": false}); resp["error"] != nil {
		t.Fatalf("disable failed: %v", resp["error"])
	}
	if resp := call(t, s, "sandbox:settings-set", map[string]any{"enabled": true}); resp["error"] != nil {
		t.Fatalf("enable failed: %v", resp["error"])
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("turning the sandbox on did not start the runtime check")
	}

	// A write that leaves the switch on must not start another flow.
	if resp := call(t, s, "sandbox:settings-set", map[string]any{"enabled": true}); resp["error"] != nil {
		t.Fatalf("second enable failed: %v", resp["error"])
	}
	select {
	case <-started:
		t.Fatal("an already-enabled write started a second runtime check")
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPolicyDefaultServesStarterDocument(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:policy-default", nil)
	if resp["error"] != nil {
		t.Fatalf("policy-default failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	policy, _ := result["policy"].(string)
	if err := ValidatePolicy([]byte(policy)); err != nil {
		t.Fatalf("starter policy is not a valid policy: %v", err)
	}
	if result["sha256"] != PolicySHA([]byte(policy)) {
		t.Fatalf("digest does not match the served document")
	}
}

func TestUnknownMethodIsRefused(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:exec-anything", nil)
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32601) {
		t.Fatalf("expected -32601, got %v", resp)
	}
}

func TestPoliciesWithoutPeersExplainsItself(t *testing.T) {
	s := newTestServer(t)
	if _, err := SavePolicy(s.PolicyPath, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}
	resp := call(t, s, "sandbox:policies", nil)
	result, _ := resp["result"].(map[string]any)
	if result["reason"] == nil {
		t.Fatalf("expected an explicit reason, got %v", result)
	}
	local, _ := result["local"].(map[string]any)
	if local["reachable"] != true {
		t.Fatalf("local policy not reported: %v", local)
	}
}

func TestEnvRoundTripOverRPC(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:env-set", map[string]any{"env": map[string]string{"MODEL_ALIAS": "llama3.1"}})
	if resp["error"] != nil {
		t.Fatalf("env-set failed: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["count"] != float64(1) {
		t.Fatalf("count = %v, want 1", result["count"])
	}

	get := call(t, s, "sandbox:env-get", nil)
	env, _ := get["result"].(map[string]any)["env"].(map[string]any)
	if env["MODEL_ALIAS"] != "llama3.1" {
		t.Fatalf("env did not round-trip: %v", env)
	}
}

func TestEnvSetRejectsInvalid(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:env-set", map[string]any{"env": map[string]string{"BAD NAME": "x"}})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32602) {
		t.Fatalf("expected -32602, got %v", resp)
	}
}

func TestPoliciesRequestPeersOverrideStatic(t *testing.T) {
	s := newTestServer(t)
	if _, err := SavePolicy(s.PolicyPath, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}

	var dialed []string
	s.Peers = []Peer{{ID: "static-peer", URL: "http://127.0.0.1:1"}}
	s.ClientFor = func(p Peer) (*http.Client, error) {
		dialed = append(dialed, p.ID)
		return http.DefaultClient, nil
	}

	resp := call(t, s, "sandbox:policies", map[string]any{
		"peers": []map[string]string{{"nodeId": "request-peer", "url": "http://127.0.0.1:1"}},
	})
	if resp["error"] != nil {
		t.Fatalf("policies failed: %v", resp["error"])
	}
	if len(dialed) != 1 || dialed[0] != "request-peer" {
		t.Fatalf("request peers must replace the static set, dialed %v", dialed)
	}
	result, _ := resp["result"].(map[string]any)
	peers, _ := result["peers"].([]any)
	peer, _ := peers[0].(map[string]any)
	if peer["nodeId"] != "request-peer" {
		t.Fatalf("unexpected peer result: %v", peer)
	}
	if peer["reachable"] != false {
		t.Fatalf("dead peer should be unreachable, not fail the call: %v", peer)
	}
}

func TestPoliciesRejectsMalformedPeerParams(t *testing.T) {
	s := newTestServer(t)
	resp := call(t, s, "sandbox:policies", map[string]any{
		"peers": []map[string]string{{"nodeId": "node-b"}},
	})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || errObj["code"] != float64(-32602) {
		t.Fatalf("expected -32602, got %v", resp)
	}
}

func TestAgentRunOverRPC(t *testing.T) {
	unixOnly(t)
	s := newTestServer(t)
	s.Runner.NemoClawCLI = recordingNemoCLI(t, filepath.Join(t.TempDir(), "args.log"))

	resp := call(t, s, "sandbox:agent-run", map[string]any{
		"prompt": "summarize the openshell docs", "timeoutSeconds": 15,
	})
	if resp["error"] != nil {
		t.Fatalf("agent run: %v", resp["error"])
	}
	result, _ := resp["result"].(map[string]any)
	if result["kind"] != KindAgent {
		t.Fatalf("kind = %v, want %q", result["kind"], KindAgent)
	}
	if result["command"] != "" {
		t.Fatalf("the RPC response must not echo the prompt: %v", result["command"])
	}
	stdout, _ := result["stdout"].(string)
	if !strings.Contains(stdout, "agent answer") {
		t.Fatalf("answer missing: %q", stdout)
	}

	list := call(t, s, "sandbox:job-list", nil)
	jobs, _ := list["result"].(map[string]any)["jobs"].([]any)
	if len(jobs) != 1 {
		t.Fatalf("job-list should hold the agent turn: %v", list["jobs"])
	}
	record, _ := jobs[0].(map[string]any)
	if record["kind"] != KindAgent || record["command"] != "" {
		t.Fatalf("listed job must keep the prompt out: %v", record)
	}
}

func TestAgentRunSharesJobRunGates(t *testing.T) {
	s := newTestServer(t)
	s.Runner.NemoClawCLI = recordingNemoCLI(t, filepath.Join(t.TempDir(), "args.log"))

	if err := s.Settings.Replace(Settings{Enabled: false}); err != nil {
		t.Fatal(err)
	}
	resp := call(t, s, "sandbox:agent-run", map[string]any{"prompt": "hello"})
	errObj, _ := resp["error"].(map[string]any)
	if errObj == nil || !strings.Contains(errObj["message"].(string), "sandbox is disabled on this node") {
		t.Fatalf("global switch must gate agents too: %v", resp["error"])
	}

	if err := s.Settings.Replace(Settings{Enabled: true, Engines: map[string]bool{"ollama": false}}); err != nil {
		t.Fatal(err)
	}
	resp = call(t, s, "sandbox:agent-run", map[string]any{"prompt": "hello", "engine": "ollama"})
	errObj, _ = resp["error"].(map[string]any)
	if errObj == nil || !strings.Contains(errObj["message"].(string), "disabled for engine") {
		t.Fatalf("engine switch must gate agents too: %v", resp["error"])
	}

	resp = call(t, s, "sandbox:agent-run", map[string]any{"prompt": "hello", "engine": "BAD-ENGINE"})
	errObj, _ = resp["error"].(map[string]any)
	if errObj == nil || !strings.Contains(errObj["message"].(string), "invalid engine") {
		t.Fatalf("a malformed scope must fail validation, not the gate: %v", resp["error"])
	}

	resp = call(t, s, "sandbox:agent-run", map[string]any{"prompt": "   "})
	errObj, _ = resp["error"].(map[string]any)
	if errObj == nil {
		t.Fatal("an empty prompt must be refused")
	}
	if !strings.Contains(errObj["message"].(string), "prompt is empty") {
		t.Fatalf("refusal should be about the prompt: %v", errObj["message"])
	}
}

func TestServeAppliesALogLevelNotification(t *testing.T) {
	saved := applog.Level()
	t.Cleanup(func() { applog.SetLevel(saved) })
	applog.SetLevel(slog.LevelInfo)

	s := newTestServer(t)
	in := strings.NewReader(`{"jsonrpc":"2.0","method":"log/set-level","params":{"level":"debug"}}` + "\n")
	out := &bytes.Buffer{}
	if err := s.Serve(context.Background(), jsonrpc.NewCodec(testRW{r: in, w: out})); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	if applog.Level() != slog.LevelDebug {
		t.Fatalf("level = %v, want debug from the broker's notification", applog.Level())
	}
	if out.Len() != 0 {
		t.Fatalf("a notification gets no reply: %q", out.String())
	}
}

func TestPoliciesRefusesPlaintextPeersUnderTheClusterTransport(t *testing.T) {
	var hits atomic.Int32
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"nodeId":"node-b","sha256":"","policy":"version: 1"}`))
	}))
	defer peer.Close()

	s := newTestServer(t)
	s.RequireTLSPeers = true
	s.ClientFor = func(Peer) (*http.Client, error) { return peer.Client(), nil }
	resp := call(t, s, "sandbox:policies", map[string]any{
		"peers": []map[string]string{{"nodeId": "node-b", "url": peer.URL}},
	})
	result, _ := resp["result"].(map[string]any)
	peers, _ := result["peers"].([]any)
	got, _ := peers[0].(map[string]any)
	if got["reachable"] != false || !strings.Contains(fmt.Sprint(got["error"]), "https") {
		t.Fatalf("a plaintext peer URL must be refused: %v", got)
	}
	if hits.Load() != 0 {
		t.Fatal("the plaintext peer was dialed")
	}
}

// Shutdown cancels the requests being served; a running job's process group is
// killed and its handler settles inside the drain bound.
func TestServeDrainsARunningJobAtShutdown(t *testing.T) {
	s := newTestServer(t)
	s.Runner.OpenShell = fakeCLI(t, "sleep 30 &\nsleep 30\n")
	ctx, cancel := context.WithCancel(context.Background())
	in := strings.NewReader(`{"jsonrpc":"2.0","id":7,"method":"sandbox:job-run","params":{"command":"true","timeoutSeconds":60}}` + "\n")
	var mu sync.Mutex
	out := &bytes.Buffer{}
	codec := jsonrpc.NewCodec(testRW{r: in, w: lockedWriter{mu: &mu, w: out}})
	if err := s.Serve(ctx, codec); err != nil && err != io.EOF {
		t.Fatal(err)
	}
	time.Sleep(200 * time.Millisecond) // the job is running
	cancel()
	start := time.Now()
	if !s.Drain(10 * time.Second) {
		t.Fatal("the cancelled job did not settle")
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("drain took %s", elapsed)
	}
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(out.String(), `"id":7`) {
		t.Fatalf("the cancelled job was not answered: %q", out.String())
	}
}

type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

func TestSetupRunRecordsTheInstallApproval(t *testing.T) {
	s := newTestServer(t)
	s.SetupRun = func(context.Context) error { return nil }
	if got := call(t, s, "sandbox:settings-get", nil)["result"].(map[string]any)["installApproved"]; got != false {
		t.Fatalf("installApproved = %v on a fresh node, want false", got)
	}
	if resp := call(t, s, "sandbox:setup-run", nil); resp["error"] != nil {
		t.Fatalf("setup-run: %v", resp["error"])
	}
	if !s.Settings.Get().InstallApproved {
		t.Fatal("starting the install is the approval")
	}
}

func TestSettingsSetKeepsTheApprovalUnlessSent(t *testing.T) {
	s := newTestServer(t)
	if err := s.Settings.Approve(); err != nil {
		t.Fatal(err)
	}
	base := map[string]any{
		"enabled": true, "internetAccess": true,
		"inference": map[string]string{"provider": "", "model": "", "sandbox": "nemoclaw"},
	}
	resp := call(t, s, "sandbox:settings-set", base)
	if resp["result"].(map[string]any)["installApproved"] != true || !s.Settings.Get().InstallApproved {
		t.Fatalf("a write without the field must keep the approval: %v", resp)
	}
	base["installApproved"] = false
	call(t, s, "sandbox:settings-set", base)
	if s.Settings.Get().InstallApproved {
		t.Fatal("an explicit false withdraws the approval")
	}
}
