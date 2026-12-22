// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testInference = "ollama-local"

func TestBuildInferenceArgsKeepsValuesSeparate(t *testing.T) {
	inf := Inference{Provider: testInference, Model: "qwen3.5:9b", Sandbox: "nemoclaw"}
	args := BuildInferenceArgs(inf)
	want := []string{
		"inference", "set",
		"--model", "qwen3.5:9b",
		"--provider", "ollama-local",
		"--sandbox", "nemoclaw",
	}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv = %v, want %v", args, want)
	}
}

func TestApplyInferenceHandsSelectionToCLI(t *testing.T) {
	unixOnly(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	cli := fakeCLI(t, "printf '%s\\n' \"$@\" > \""+argsLog+"\"\nexit 0\n")

	inf := Inference{Provider: testInference, Model: "qwen3.5:9b", Sandbox: "nemoclaw"}
	if err := ApplyInference(context.Background(), cli, inf); err != nil {
		t.Fatalf("apply: %v", err)
	}
	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("fake CLI recorded no argv: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	want := BuildInferenceArgs(inf)
	if strings.Join(lines, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("CLI argv = %v, want %v", lines, want)
	}
}

func TestApplyInferenceIsNoOpWithoutSelection(t *testing.T) {
	// An empty selection must not touch NemoClaw (the sandbox keeps whichever
	// model it already runs), so even a missing CLI is not an error here.
	if err := ApplyInference(context.Background(), "/nonexistent/nemoclaw", Inference{}); err != nil {
		t.Fatalf("empty selection should be a no-op: %v", err)
	}
}

func TestApplyInferenceReportsMissingCLI(t *testing.T) {
	inf := Inference{Provider: testInference, Model: "qwen3.5:9b", Sandbox: "nemoclaw"}
	err := ApplyInference(context.Background(), filepath.Join(t.TempDir(), "nope"), inf)
	if !errors.Is(err, ErrNemoClawMissing) {
		t.Fatalf("err = %v, want ErrNemoClawMissing", err)
	}
}

func TestApplyInferenceSurfacesCLIFailure(t *testing.T) {
	unixOnly(t)
	cli := fakeCLI(t, "echo 'no such provider' >&2\nexit 2\n")
	inf := Inference{Provider: testInference, Model: "qwen3.5:9b", Sandbox: "nemoclaw"}
	err := ApplyInference(context.Background(), cli, inf)
	if err == nil {
		t.Fatal("expected the CLI failure to be reported")
	}
	if !strings.Contains(err.Error(), "no such provider") {
		t.Fatalf("CLI detail dropped from %q", err.Error())
	}
}

func TestBuildInternetAccessArgsUsesSandboxFirst(t *testing.T) {
	inf := Inference{Provider: testInference, Model: "qwen3.5:9b", Sandbox: "nemoclaw"}
	args := BuildInternetAccessArgs(inf)
	want := []string{"nemoclaw", "policy", "add", internetPreset, "--yes"}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv = %v, want %v", args, want)
	}
}

func TestApplyInternetAccessHandsPresetToCLI(t *testing.T) {
	unixOnly(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	cli := fakeCLI(t, "printf '%s\\n' \"$@\" > \""+argsLog+"\"\nexit 0\n")

	inf := Inference{Sandbox: "nemoclaw"}
	if err := ApplyInternetAccess(context.Background(), cli, inf); err != nil {
		t.Fatalf("apply: %v", err)
	}
	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("fake CLI recorded no argv: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if strings.Join(lines, "\x00") != strings.Join(BuildInternetAccessArgs(inf), "\x00") {
		t.Fatalf("CLI argv = %v", lines)
	}
}

func TestApplyInternetAccessReportsMissingCLI(t *testing.T) {
	err := ApplyInternetAccess(context.Background(), filepath.Join(t.TempDir(), "nope"), Inference{Sandbox: "nemoclaw"})
	if !errors.Is(err, ErrNemoClawMissing) {
		t.Fatalf("err = %v, want ErrNemoClawMissing", err)
	}
}

func TestBuildInternetAccessRemoveArgsUsesSandboxFirst(t *testing.T) {
	args := BuildInternetAccessRemoveArgs(Inference{Sandbox: "nemoclaw"})
	want := []string{"nemoclaw", "policy", "remove", internetPreset, "--yes"}
	if strings.Join(args, "\x00") != strings.Join(want, "\x00") {
		t.Fatalf("argv = %v, want %v", args, want)
	}
}

func TestRemoveInternetAccessHandsRemovalToCLI(t *testing.T) {
	unixOnly(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	cli := fakeCLI(t, "printf '%s\\n' \"$@\" > \""+argsLog+"\"\nexit 0\n")

	inf := Inference{Sandbox: "nemoclaw"}
	if err := RemoveInternetAccess(context.Background(), cli, inf); err != nil {
		t.Fatalf("remove: %v", err)
	}
	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("fake CLI recorded no argv: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if strings.Join(lines, "\x00") != strings.Join(BuildInternetAccessRemoveArgs(inf), "\x00") {
		t.Fatalf("CLI argv = %v", lines)
	}
}

func TestRemoveInternetAccessReportsMissingCLI(t *testing.T) {
	err := RemoveInternetAccess(context.Background(), filepath.Join(t.TempDir(), "nope"), Inference{Sandbox: "nemoclaw"})
	if !errors.Is(err, ErrNemoClawMissing) {
		t.Fatalf("err = %v, want ErrNemoClawMissing", err)
	}
}

func TestNemoClawAvailableResolvesTheConfiguredBinary(t *testing.T) {
	unixOnly(t)
	if NemoClawAvailable(filepath.Join(t.TempDir(), "nope")) {
		t.Fatal("a missing binary must not report available")
	}
	cli := fakeCLI(t, "exit 0\n")
	if !NemoClawAvailable(cli) {
		t.Fatal("an existing binary must report available")
	}
}

// lastValue is the value os/exec uses for key: the last assignment wins.
func lastValue(env []string, key string) (string, bool) {
	value, found := "", false
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == key {
			value, found = v, true
		}
	}
	return value, found
}

func TestChildEnvAppliesTheGatewayDefaults(t *testing.T) {
	t.Setenv("NEMOCLAW_GATEWAY_PORT", "")
	t.Setenv("NEMOCLAW_GATEWAY_RUNTIME", "")
	t.Setenv("NEMOCLAW_PROVIDER", "")
	env := childEnv(nil)
	for key, want := range map[string]string{
		"NEMOCLAW_GATEWAY_PORT":    "17670",
		"NEMOCLAW_GATEWAY_RUNTIME": "podman",
		"NO_COLOR":                 "1",
	} {
		if got, _ := lastValue(env, key); got != want {
			t.Fatalf("%s = %q, want %q", key, got, want)
		}
	}
	if got, _ := lastValue(env, "NEMOCLAW_PROVIDER"); got != "" {
		t.Fatalf("only onboarding sets a provider, got %q", got)
	}
}

func TestChildEnvKeepsTheOperatorsValues(t *testing.T) {
	t.Setenv("NEMOCLAW_GATEWAY_PORT", "8080")
	t.Setenv("NEMOCLAW_PROVIDER", "build")
	if got, _ := lastValue(childEnv(nil), "NEMOCLAW_GATEWAY_PORT"); got != "8080" {
		t.Fatalf("operator port = %q, want 8080", got)
	}
	if extra := onboardEnv(""); len(extra) != 0 {
		t.Fatalf("an exported provider must not be overridden: %v", extra)
	}
	if got, _ := lastValue(childEnv(map[string]string{"NEMOCLAW_GATEWAY_PORT": "9"}), "NEMOCLAW_GATEWAY_PORT"); got != "9" {
		t.Fatalf("an explicit extra wins, got %q", got)
	}
}

func TestApplyInferencePassesTheGatewayEnv(t *testing.T) {
	unixOnly(t)
	t.Setenv("NEMOCLAW_GATEWAY_PORT", "")
	envLog := filepath.Join(t.TempDir(), "env.log")
	cli := fakeCLI(t, "printf '%s\\n' \"$NEMOCLAW_GATEWAY_PORT\" > \""+envLog+"\"\nexit 0\n")
	inf := Inference{Provider: testInference, Model: "qwen3.5:9b", Sandbox: "nemoclaw"}
	if err := ApplyInference(context.Background(), cli, inf); err != nil {
		t.Fatalf("apply: %v", err)
	}
	raw, err := os.ReadFile(envLog)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(raw)); got != "17670" {
		t.Fatalf("inference set ran with port %q, want the onboarding port", got)
	}
}

// NemoClaw fails the second of two overlapping state operations, so the
// worker's own configuration calls must take turns.
func TestNemoClawConfigCallsTakeTurns(t *testing.T) {
	unixOnly(t)
	lock := filepath.Join(t.TempDir(), "lock")
	cli := fakeCLI(t, "mkdir \""+lock+"\" 2>/dev/null || { echo overlapping; exit 9; }\nsleep 0.3\nrmdir \""+lock+"\"\n")
	inf := Inference{Sandbox: "nemoclaw"}
	errs := make(chan error, 3)
	for i := 0; i < 3; i++ {
		go func() { errs <- ApplyInternetAccess(context.Background(), cli, inf) }()
	}
	for i := 0; i < 3; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent configuration call failed: %v", err)
		}
	}
}

func TestScrubSecrets(t *testing.T) {
	test := func(in, want string) {
		t.Helper()
		if got := scrubSecrets(in); got != want {
			t.Fatalf("scrubSecrets(%q) = %q, want %q", in, got, want)
		}
	}
	test("token=abc123 refused", "token=[redacted] refused")
	test("NVIDIA_API_KEY=nvapi-XyZ_1", "NVIDIA_API_KEY=[redacted]")
	test("dashboard http://127.0.0.1:18789/#token=deadbeef", "dashboard http://127.0.0.1:18789/#token=[redacted]")
	test(`password: "hunter2"`, "password: [redacted]")
	test("Authorization: Bearer abc.def", "Authorization: Bearer [redacted]")
	test("key nvapi-abcdef in output", "key [redacted] in output")
	test("Phase: Ready", "Phase: Ready")
	test("the token expired", "the token expired")
}

func TestStripANSI(t *testing.T) {
	in := "\x1b[2mStatus:\x1b[0m \x1b[32mConnected\x1b[39m\x1b]8;;http://x\x07link\x1b]8;;\x07"
	if got := stripANSI(in); got != "Status: Connectedlink" {
		t.Fatalf("stripANSI = %q", got)
	}
}

func TestOnboardEnvCarriesTheChosenModel(t *testing.T) {
	t.Setenv("NEMOCLAW_PROVIDER", "")
	t.Setenv("NEMOCLAW_MODEL", "")
	env := onboardEnv("qwen3.5:9b")
	if env["NEMOCLAW_MODEL"] != "qwen3.5:9b" || env["NEMOCLAW_PROVIDER"] != "ollama" {
		t.Fatalf("onboard env = %v", env)
	}
	t.Setenv("NEMOCLAW_MODEL", "llama3.2:3b")
	if _, set := onboardEnv("qwen3.5:9b")["NEMOCLAW_MODEL"]; set {
		t.Fatal("an operator's exported model wins")
	}
	if _, set := onboardEnv("")["NEMOCLAW_MODEL"]; set {
		t.Fatal("no model chosen means none passed")
	}
}
