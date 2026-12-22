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
	"time"
)

// fakeCLI writes a shell script standing in for the openshell binary.
func fakeCLI(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "openshell-fake")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func policyFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "policy.yaml")
	if _, err := SavePolicy(path, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestBuildArgsKeepsCommandAsSingleElement(t *testing.T) {
	args := BuildArgs("/p/policy.yaml", "echo hi; rm -rf /", nil)
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "--policy /p/policy.yaml") {
		t.Fatalf("policy not passed: %v", args)
	}
	if args[len(args)-1] != "echo hi; rm -rf /" {
		t.Fatalf("command was re-split: %q", args[len(args)-1])
	}
	if args[len(args)-3] != "/bin/sh" || args[len(args)-2] != "-c" {
		t.Fatalf("unexpected tail: %v", args)
	}
}

func TestBuildArgsInjectsEnvSorted(t *testing.T) {
	args := BuildArgs("/p/policy.yaml", "env", map[string]string{"B": "2", "A": "1"})
	var flags []string
	for i, arg := range args {
		if arg == "--env" && i+1 < len(args) {
			flags = append(flags, args[i+1])
		}
	}
	if len(flags) != 2 || flags[0] != "A=1" || flags[1] != "B=2" {
		t.Fatalf("env flags not sorted or missing: %v", flags)
	}
	if args[len(args)-4] != "--" {
		t.Fatalf("env flags must precede the command separator: %v", args)
	}
}

func TestRunPassesEnvToCLI(t *testing.T) {
	unixOnly(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	cli := fakeCLI(t, "printf '%s\n' \"$@\" > \""+argsLog+"\"\nexit 0\n")
	r := &Runner{
		OpenShell:  cli,
		PolicyPath: policyFile(t),
		Limits:     DefaultLimits(),
		Env:        func() map[string]string { return map[string]string{"GREETING": "hello"} },
	}

	if _, err := r.Run(context.Background(), "true", 10, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("fake CLI recorded no argv: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	idx := -1
	for i, line := range lines {
		if line == "--env" {
			idx = i
		}
	}
	if idx == -1 || lines[idx+1] != "GREETING=hello" {
		t.Fatalf("env assignment not passed through: %v", lines)
	}
}

func TestRunSuccessCapturesOutputAndSandboxID(t *testing.T) {
	unixOnly(t)
	cli := fakeCLI(t, "echo '{\"id\":\"sbx-42\"}'\nexit 0\n")
	r := &Runner{OpenShell: cli, PolicyPath: policyFile(t), Limits: DefaultLimits()}

	job, err := r.Run(context.Background(), "echo ok", 10, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if job.ExitCode != 0 {
		t.Fatalf("exit = %d", job.ExitCode)
	}
	if job.SandboxID != "sbx-42" {
		t.Fatalf("sandbox id = %q", job.SandboxID)
	}
	if !strings.Contains(job.Stdout, "sbx-42") {
		t.Fatalf("stdout not captured: %q", job.Stdout)
	}
}

func TestRunPropagatesNonZeroExit(t *testing.T) {
	unixOnly(t)
	cli := fakeCLI(t, "echo 'denied' >&2\nexit 7\n")
	r := &Runner{OpenShell: cli, PolicyPath: policyFile(t), Limits: DefaultLimits()}

	job, err := r.Run(context.Background(), "cat /etc/shadow", 10, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if job.ExitCode != 7 {
		t.Fatalf("exit = %d, want 7", job.ExitCode)
	}
	if !strings.Contains(job.Stderr, "denied") {
		t.Fatalf("stderr not captured: %q", job.Stderr)
	}
}

func TestRunUsesEngineOverride(t *testing.T) {
	unixOnly(t)
	dir := t.TempDir()
	base := filepath.Join(dir, "policy.yaml")
	if _, err := SavePolicy(base, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}
	override := EnginePolicyPath(base, "ollama")
	if _, err := SavePolicy(override, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}

	argsLog := filepath.Join(dir, "args.log")
	cli := fakeCLI(t, "printf '%s\\n' \"$@\" > \""+argsLog+"\"\nexit 0\n")
	r := &Runner{
		OpenShell:  cli,
		PolicyPath: base,
		ResolvePolicyPath: func(engine string) (string, error) {
			return ResolvePolicyPath(base, engine)
		},
		Limits: DefaultLimits(),
	}

	if _, err := r.Run(context.Background(), "echo ok", 10, "ollama"); err != nil {
		t.Fatalf("run: %v", err)
	}
	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("fake CLI recorded no argv: %v", err)
	}
	if !strings.Contains(string(raw), override) {
		t.Fatalf("engine job did not use the override path:\n%s", raw)
	}

	if _, err := r.Run(context.Background(), "echo ok", 10, "llamacpp"); err != nil {
		t.Fatalf("run: %v", err)
	}
	raw, _ = os.ReadFile(argsLog)
	if strings.Contains(string(raw), override) {
		t.Fatalf("engine without an override must inherit the base policy:\n%s", raw)
	}
}

func TestRunFailsClosedWithoutPolicy(t *testing.T) {
	cli := fakeCLI(t, "exit 0\n")
	r := &Runner{OpenShell: cli, PolicyPath: filepath.Join(t.TempDir(), "missing.yaml"), Limits: DefaultLimits()}

	if _, err := r.Run(context.Background(), "echo hi", 5, ""); !errors.Is(err, ErrNoPolicy) {
		t.Fatalf("err = %v, want ErrNoPolicy", err)
	}
}

func TestRunFailsClosedWithoutCLI(t *testing.T) {
	r := &Runner{OpenShell: filepath.Join(t.TempDir(), "nope"), PolicyPath: policyFile(t), Limits: DefaultLimits()}
	if _, err := r.Run(context.Background(), "echo hi", 5, ""); !errors.Is(err, ErrOpenShellMissing) {
		t.Fatalf("err = %v, want ErrOpenShellMissing", err)
	}
}

func TestRunTimesOut(t *testing.T) {
	unixOnly(t)
	cli := fakeCLI(t, "sleep 10\n")
	r := &Runner{OpenShell: cli, PolicyPath: policyFile(t), Limits: DefaultLimits()}

	start := time.Now()
	job, err := r.Run(context.Background(), "sleep 10", 1, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !job.TimedOut {
		t.Fatalf("job did not report a timeout")
	}
	if job.ExitCode != -1 {
		t.Fatalf("exit = %d, want -1", job.ExitCode)
	}
	if elapsed := time.Since(start); elapsed > 8*time.Second {
		t.Fatalf("timeout not enforced, took %s", elapsed)
	}
}

func TestRunCapsOutput(t *testing.T) {
	unixOnly(t)
	cli := fakeCLI(t, "i=0; while [ $i -lt 200 ]; do printf '0123456789'; i=$((i+1)); done\nexit 0\n")
	limits := DefaultLimits()
	limits.MaxOutputBytes = 64
	r := &Runner{OpenShell: cli, PolicyPath: policyFile(t), Limits: limits}

	job, err := r.Run(context.Background(), "spam", 10, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if !job.Truncated {
		t.Fatal("expected truncation flag")
	}
	if len(job.Stdout) > limits.MaxOutputBytes {
		t.Fatalf("captured %d bytes, cap was %d", len(job.Stdout), limits.MaxOutputBytes)
	}
}

func TestRunHonoursAllowedCommands(t *testing.T) {
	unixOnly(t)
	cli := fakeCLI(t, "exit 0\n")
	limits := DefaultLimits()
	limits.AllowedCommands = []string{"/usr/bin/echo"}
	r := &Runner{OpenShell: cli, PolicyPath: policyFile(t), Limits: limits}

	if _, err := r.Run(context.Background(), "curl http://x", 5, ""); err == nil {
		t.Fatal("expected allowed_commands to reject curl")
	}
	if _, err := r.Run(context.Background(), "echo hi", 5, ""); err != nil {
		t.Fatalf("echo should be allowed: %v", err)
	}
}

func TestLoadLimitsDefaultsWhenMissing(t *testing.T) {
	got, err := LoadLimits(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("missing limits should default: %v", err)
	}
	if got.MaxTimeoutSeconds <= 0 || got.MaxOutputBytes <= 0 {
		t.Fatalf("defaults not applied: %+v", got)
	}
}

// recordingNemoCLI is a fake nemoclaw binary that dumps its argv to argsLog
// and prints a canned answer, standing in for an agent turn's stdout.
func recordingNemoCLI(t *testing.T, argsLog string) string {
	t.Helper()
	return fakeCLI(t, "printf '%s\\n' \"$@\" > \""+argsLog+"\"\necho 'agent answer'\nexit 0\n")
}

func readArgv(t *testing.T, argsLog string) []string {
	t.Helper()
	raw, err := os.ReadFile(argsLog)
	if err != nil {
		t.Fatalf("fake CLI recorded no argv: %v", err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func assertArgv(t *testing.T, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("argv[%d] = %q, want %q (full: %q)", i, got[i], want[i], got)
		}
	}
}

func TestBuildNemoClawExecArgsKeepsGrammar(t *testing.T) {
	args := BuildNemoClawExecArgs("nemoclaw", 42, "uname -a; echo done")
	want := []string{"nemoclaw", "exec", "--timeout", "42", "--", "/bin/sh", "-c", "uname -a; echo done"}
	assertArgv(t, args, want)
}

func TestBuildNemoClawAgentArgsKeepsPromptWhole(t *testing.T) {
	args := BuildNemoClawAgentArgs("sb", "-rm look at this; it is a prompt")
	want := []string{"sb", "agent", "-m", "-rm look at this; it is a prompt", "--agent", "main"}
	assertArgv(t, args, want)
}

func TestRunNemoClawBackendUsesExecArgv(t *testing.T) {
	unixOnly(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	r := &Runner{
		Backend:     BackendNemoClaw,
		NemoClawCLI: recordingNemoCLI(t, argsLog),
		PolicyPath:  policyFile(t),
		Limits:      DefaultLimits(),
	}

	job, err := r.Run(context.Background(), "uname -a", 5, "ollama")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	assertArgv(t, readArgv(t, argsLog), []string{"nemoclaw", "exec", "--timeout", "5", "--", "/bin/sh", "-c", "uname -a"})
	if job.Kind != KindCommand {
		t.Fatalf("kind = %q, want %q", job.Kind, KindCommand)
	}
	if job.Command != "uname -a" {
		t.Fatalf("command jobs keep their command: %q", job.Command)
	}
	if job.Engine != "ollama" {
		t.Fatalf("engine = %q", job.Engine)
	}
	if !strings.Contains(job.Stdout, "agent answer") {
		t.Fatalf("stdout not captured: %q", job.Stdout)
	}
}

func TestRunNemoClawBackendClampsExecTimeout(t *testing.T) {
	unixOnly(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	limits := DefaultLimits()
	limits.MaxTimeoutSeconds = 30
	r := &Runner{
		Backend:         BackendNemoClaw,
		NemoClawCLI:     recordingNemoCLI(t, argsLog),
		NemoClawSandbox: "custom-sb",
		PolicyPath:      policyFile(t),
		Limits:          limits,
	}

	if _, err := r.Run(context.Background(), "sleep 1", 9999, ""); err != nil {
		t.Fatalf("run: %v", err)
	}
	assertArgv(t, readArgv(t, argsLog), []string{"custom-sb", "exec", "--timeout", "30", "--", "/bin/sh", "-c", "sleep 1"})
}

func TestRunAgentSendsTurnAndKeepsPromptOutOfJob(t *testing.T) {
	unixOnly(t)
	argsLog := filepath.Join(t.TempDir(), "args.log")
	r := &Runner{
		NemoClawCLI: recordingNemoCLI(t, argsLog),
		PolicyPath:  policyFile(t),
		Limits:      DefaultLimits(),
	}

	job, err := r.RunAgent(context.Background(), "search duckduckgo for openshell news", 20, "ollama", nil)
	if err != nil {
		t.Fatalf("agent run: %v", err)
	}
	assertArgv(t, readArgv(t, argsLog), []string{"nemoclaw", "agent", "-m", "search duckduckgo for openshell news", "--agent", "main"})
	if job.Kind != KindAgent {
		t.Fatalf("kind = %q, want %q", job.Kind, KindAgent)
	}
	if job.Command != "" {
		t.Fatalf("the prompt must not be kept on the job: %q", job.Command)
	}
	if job.Engine != "ollama" {
		t.Fatalf("engine = %q", job.Engine)
	}
}

func TestRunAgentFailsClosedWithoutPolicyOrCLI(t *testing.T) {
	r := &Runner{
		NemoClawCLI: fakeCLI(t, "exit 0\n"),
		PolicyPath:  filepath.Join(t.TempDir(), "missing.yaml"),
		Limits:      DefaultLimits(),
	}
	if _, err := r.RunAgent(context.Background(), "hi", 5, "", nil); !errors.Is(err, ErrNoPolicy) {
		t.Fatalf("err = %v, want ErrNoPolicy", err)
	}

	r2 := &Runner{
		NemoClawCLI: filepath.Join(t.TempDir(), "nope"),
		PolicyPath:  policyFile(t),
		Limits:      DefaultLimits(),
	}
	if _, err := r2.RunAgent(context.Background(), "hi", 5, "", nil); !errors.Is(err, ErrNemoClawMissing) {
		t.Fatalf("err = %v, want ErrNemoClawMissing", err)
	}
}

func TestRunRejectsUnknownBackend(t *testing.T) {
	r := &Runner{
		Backend:    "docker",
		OpenShell:  fakeCLI(t, "exit 0\n"),
		PolicyPath: policyFile(t),
		Limits:     DefaultLimits(),
	}
	_, err := r.Run(context.Background(), "echo hi", 5, "")
	if err == nil || !strings.Contains(err.Error(), "unknown sandbox backend") {
		t.Fatalf("err = %v, want unknown backend refusal", err)
	}
}

func TestRunNemoClawBackendPassesTheGatewayEnv(t *testing.T) {
	unixOnly(t)
	t.Setenv("NEMOCLAW_GATEWAY_PORT", "")
	r := &Runner{
		Backend:     BackendNemoClaw,
		NemoClawCLI: fakeCLI(t, "printf '%s\\n' \"$NEMOCLAW_GATEWAY_PORT\"\nexit 0\n"),
		PolicyPath:  policyFile(t),
		Limits:      DefaultLimits(),
	}
	job, err := r.Run(context.Background(), "true", 5, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if got := strings.TrimSpace(job.Stdout); got != "17670" {
		t.Fatalf("exec ran with port %q, want the gateway the setup flow onboarded on", got)
	}
}

// A job whose CLI exits 0 while something it started keeps the output pipe is
// still a successful job, not a runner error.
func TestRunTreatsALingeringDescendantAsTheJobsExit(t *testing.T) {
	unixOnly(t)
	r := &Runner{
		OpenShell:  fakeCLI(t, "sleep 30 &\necho '{\"id\":\"sbx-2\"}'\nexit 0\n"),
		PolicyPath: policyFile(t),
		Limits:     DefaultLimits(),
	}
	job, err := r.Run(context.Background(), "true", 20, "")
	if err != nil {
		t.Fatalf("run: %v", err)
	}
	if job.ExitCode != 0 || job.TimedOut || job.SandboxID != "sbx-2" {
		t.Fatalf("job = %+v, want a clean exit with its sandbox id", job)
	}
}

func TestLimitsNormalizeToTheDefaultsAndTheFrameCap(t *testing.T) {
	got := Limits{MaxOutputBytes: 1}.normalized()
	if got.MaxTimeoutSeconds != DefaultLimits().MaxTimeoutSeconds {
		t.Fatalf("an unset timeout bound must match a missing file: %+v", got)
	}
	if got := (Limits{MaxOutputBytes: 1 << 30}).normalized().MaxOutputBytes; got != maxOutputBytesCap {
		t.Fatalf("max output = %d, want the %d frame cap", got, maxOutputBytesCap)
	}
}
