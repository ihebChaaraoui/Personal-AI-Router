// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// runner.go executes one job inside an OpenShell sandbox.
//
// Security posture: this file never runs the command on the host. With the
// default openshell backend the command is only ever handed to
// `openshell sandbox create ... -- /bin/sh -c <command>`, so containment is
// OpenShell's kernel-enforced policy. The nemoclaw backend instead runs the
// command inside NemoClaw's already-registered sandbox via
// `nemoclaw <name> exec ... -- /bin/sh -c <command>`, so containment is the
// policy NemoClaw merged into that live sandbox. The checks here are coarse
// admission gates, not the boundary:
//   - no policy file        -> refuse (fail closed)
//   - CLI for the backend missing -> refuse (never fall back to a host shell)
//   - timeout / output caps -> bound the cost of one job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrNoPolicy is returned when the node has no policy to enforce. A sandbox
	// with no policy would silently fall back to OpenShell's default policy, which
	// is not what the operator configured, so we refuse instead.
	ErrNoPolicy = errors.New("no sandbox policy configured on this node")

	// ErrOpenShellMissing means the CLI is absent. There is deliberately no
	// fallback runner: an unconfined fallback would look successful while
	// enforcing nothing.
	ErrOpenShellMissing = errors.New("openshell CLI not found")
)

const (
	defaultTimeoutSeconds = 60
	maxJobsKept           = 50
	// maxOutputBytesCap bounds max_output_bytes per stream. A job's stdout and
	// stderr travel back in one JSON-RPC frame through the broker, whose worker
	// link drops any frame over 8 MiB; two capped streams plus JSON escaping must
	// stay well under that.
	maxOutputBytesCap = 1 << 20
)

// Job containment backends. openshell creates an ephemeral sandbox under the
// node's policy file; nemoclaw runs inside the operator's registered NemoClaw
// sandbox, which NemoClaw itself configured and policy-manages.
const (
	BackendOpenShell = "openshell"
	BackendNemoClaw  = "nemoclaw"
)

// Job kinds reported through job-list: a shell command or one agent turn.
const (
	KindCommand = "command"
	KindAgent   = "agent"
)

// Limits are the node-owned bounds applied to every job. They live next to the
// policy so one operator owns both the security boundary and the cost bound.
type Limits struct {
	MaxTimeoutSeconds int      `json:"max_timeout_seconds"`
	MaxOutputBytes    int      `json:"max_output_bytes"`
	AllowedCommands   []string `json:"allowed_commands,omitempty"`
}

// DefaultLimits keeps a runaway job from holding a sandbox forever.
func DefaultLimits() Limits {
	return Limits{MaxTimeoutSeconds: 120, MaxOutputBytes: 256 * 1024}
}

// normalized fills unset bounds with DefaultLimits, so a limits.json that sets
// only one field keeps the same defaults as a missing file, and caps the output
// bound at what one reply frame can carry.
func (l Limits) normalized() Limits {
	defaults := DefaultLimits()
	if l.MaxTimeoutSeconds <= 0 {
		l.MaxTimeoutSeconds = defaults.MaxTimeoutSeconds
	}
	if l.MaxOutputBytes <= 0 {
		l.MaxOutputBytes = defaults.MaxOutputBytes
	}
	if l.MaxOutputBytes > maxOutputBytesCap {
		l.MaxOutputBytes = maxOutputBytesCap
	}
	return l
}

// LoadLimits reads limits.json. A missing file yields defaults rather than an
// error: limits are a cost bound, not the security boundary, and refusing to run
// because a tuning file is absent would make the common case unusable.
func LoadLimits(path string) (Limits, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return DefaultLimits(), nil
	}
	if err != nil {
		return Limits{}, err
	}
	var l Limits
	if err := json.Unmarshal(raw, &l); err != nil {
		return Limits{}, fmt.Errorf("invalid limits: %w", err)
	}
	return l.normalized(), nil
}

// Job is the result of one sandboxed execution.
type Job struct {
	ID         string    `json:"id"`
	Kind       string    `json:"kind,omitempty"`
	Command    string    `json:"command"`
	Engine     string    `json:"engine,omitempty"`
	ExitCode   int       `json:"exitCode"`
	Stdout     string    `json:"stdout"`
	Stderr     string    `json:"stderr"`
	Truncated  bool      `json:"truncated"`
	TimedOut   bool      `json:"timedOut"`
	DurationMs int64     `json:"durationMs"`
	SandboxID  string    `json:"sandboxId,omitempty"`
	StartedAt  time.Time `json:"startedAt"`
}

// Runner executes jobs through the OpenShell or NemoClaw CLI.
type Runner struct {
	OpenShell  string
	PolicyPath string
	// Backend selects the containment path: "" or "openshell" creates an
	// ephemeral OpenShell sandbox under the node's policy; "nemoclaw" runs
	// inside the registered NemoClaw sandbox, which NemoClaw policy-manages.
	Backend string
	// NemoClawCLI and NemoClawSandbox name the CLI binary and the registered
	// sandbox used by the nemoclaw backend. Empty falls back to the defaults.
	NemoClawCLI     string
	NemoClawSandbox string
	// ResolvePolicyPath maps a job's engine to the policy file that governs
	// it (per-engine override or base). When nil, every job uses PolicyPath.
	ResolvePolicyPath func(engine string) (string, error)
	Limits            Limits
	// Env supplies the node-owned variables injected as --env flags. Values are
	// passed to OpenShell verbatim and are never logged.
	Env func() map[string]string
	Now func() time.Time
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// BuildArgs is exported for tests: the exact argv handed to openshell. The
// command is a distinct argv element, never concatenated into a PAIR shell
// string, so nothing here can be re-parsed as options. Env assignments are
// sorted by name so the argv is deterministic.
func BuildArgs(policyPath, command string, env map[string]string) []string {
	args := []string{
		"sandbox", "create",
		"--no-keep",
		"--output", "json",
		"--policy", policyPath,
	}
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		args = append(args, "--env", key+"="+env[key])
	}
	return append(args, "--", "/bin/sh", "-c", command)
}

// BuildNemoClawExecArgs is the exported argv for one command job under the
// nemoclaw backend: NemoClaw's non-interactive exec into the registered
// sandbox, with the shell body kept as a single element.
func BuildNemoClawExecArgs(sandbox string, timeoutSeconds int, command string) []string {
	return []string{
		sandbox, "exec",
		"--timeout", strconv.Itoa(timeoutSeconds),
		"--", "/bin/sh", "-c", command,
	}
}

// BuildNemoClawAgentArgs is the exported argv for one agent turn. The prompt
// is a distinct element, so it can never be re-parsed as CLI options.
func BuildNemoClawAgentArgs(sandbox, prompt string) []string {
	return []string{sandbox, "agent", "-m", prompt, "--agent", "main"}
}

// Run executes command in a sandbox. engine selects whose policy governs the
// job: an engine override when one exists, else the base policy. An empty
// engine always means the base policy. The openshell backend creates a fresh
// ephemeral sandbox; the nemoclaw backend reuses the registered one.
func (r *Runner) Run(ctx context.Context, command string, timeoutSeconds int, engine string) (*Job, error) {
	command = strings.TrimSpace(command)
	if command == "" {
		return nil, errors.New("command is empty")
	}
	backend, err := r.backend()
	if err != nil {
		return nil, err
	}
	policyPath, err := r.policyPathFor(engine)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(policyPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoPolicy
		}
		return nil, fmt.Errorf("read policy: %w", err)
	}
	if err := r.checkAllowed(command); err != nil {
		return nil, err
	}

	if backend == BackendNemoClaw {
		bin, err := r.resolveNemoClawCLI()
		if err != nil {
			return nil, err
		}
		timeout := r.clampTimeout(timeoutSeconds)
		args := BuildNemoClawExecArgs(r.nemoClawSandbox(), timeout, command)
		return r.execInSandbox(ctx, bin, args, timeout, engine, KindCommand, command, nil)
	}

	bin, err := r.resolveCLI()
	if err != nil {
		return nil, err
	}
	timeout := r.clampTimeout(timeoutSeconds)
	return r.execInSandbox(ctx, bin, BuildArgs(policyPath, command, r.jobEnv()), timeout, engine, KindCommand, command, nil)
}

// RunAgent executes one NemoClaw agent turn: `nemoclaw <sandbox> agent
// -m <prompt> --agent main`. The prompt is passed as a distinct argv element
// and is never stored on the job or logged; the returned job carries the
// agent's answer in Stdout like any other job output.
//
// onStart, when set, is called with the job right before its sandboxed process
// starts; a turn refused before that never calls it.
func (r *Runner) RunAgent(ctx context.Context, prompt string, timeoutSeconds int, engine string, onStart func(*Job)) (*Job, error) {
	prompt = strings.TrimSpace(prompt)
	if prompt == "" {
		return nil, errors.New("prompt is empty")
	}
	// The same fail-closed admission as command jobs: a node without a policy
	// does not run anything sandboxed, agent turns included.
	policyPath, err := r.policyPathFor(engine)
	if err != nil {
		return nil, err
	}
	if _, err := os.Stat(policyPath); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrNoPolicy
		}
		return nil, fmt.Errorf("read policy: %w", err)
	}
	bin, err := r.resolveNemoClawCLI()
	if err != nil {
		return nil, err
	}
	timeout := r.clampTimeout(timeoutSeconds)
	args := BuildNemoClawAgentArgs(r.nemoClawSandbox(), prompt)
	// The command field stays empty: an agent prompt is message content, and
	// job records are kept and listed without storing it.
	return r.execInSandbox(ctx, bin, args, timeout, engine, KindAgent, "", onStart)
}

// execInSandbox runs one prepared argv under the job's deadline and output
// caps. It is the single place where a sandboxed child is started, so no call
// site can bypass the bounds.
func (r *Runner) execInSandbox(ctx context.Context, bin string, args []string, timeoutSeconds int, engine, kind, command string, onStart func(*Job)) (*Job, error) {
	limits := r.Limits.normalized()

	out := &cappedBuffer{max: limits.MaxOutputBytes}
	errOut := &cappedBuffer{max: limits.MaxOutputBytes}

	cctx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSeconds)*time.Second)
	defer cancel()

	job := &Job{
		ID:        fmt.Sprintf("job-%d", time.Now().UnixNano()),
		Kind:      kind,
		Command:   command,
		Engine:    engine,
		StartedAt: r.now(),
	}

	cmd := exec.CommandContext(cctx, bin, args...)
	cmd.Stdout = out
	cmd.Stderr = errOut
	// The same child environment as detection: an npm-installed nemoclaw shim
	// needs the Node detection found, and NemoClaw must open the registry of
	// the gateway the setup flow onboarded on.
	cmd.Env = childEnv(nil)
	configureProcessGroup(cmd)

	if onStart != nil {
		onStart(job)
	}
	start := time.Now()
	// A clean exit whose descendant kept the pipe past WaitDelay is still the
	// job's own exit 0.
	runErr := ignoreWaitDelay(cmd.Run())
	job.DurationMs = time.Since(start).Milliseconds()
	job.Stdout = out.String()
	job.Stderr = errOut.String()
	job.Truncated = out.truncated || errOut.truncated
	job.SandboxID = sandboxIDFrom(out.Bytes())

	// Treat a deadline as timed-out even when the context's Err() is not yet
	// observable (or is wrapped) at the moment cmd.Run returns: exec.CommandContext
	// surfaces context.DeadlineExceeded as runErr, and relying on cctx.Err() alone
	// lets a late/expired deadline escape as a "context deadline exceeded" error
	// instead of a timed-out job.
	timedOut := errors.Is(runErr, context.DeadlineExceeded) || errors.Is(cctx.Err(), context.DeadlineExceeded)
	switch {
	case runErr == nil:
		job.ExitCode = 0
	case timedOut:
		job.TimedOut = true
		job.ExitCode = -1
	default:
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			job.ExitCode = exitErr.ExitCode()
		} else {
			return nil, runErr
		}
	}
	if timedOut {
		job.TimedOut = true
	}
	return job, nil
}

// clampTimeout applies the node bounds shared by every job kind.
func (r *Runner) clampTimeout(timeoutSeconds int) int {
	limits := r.Limits.normalized()
	if timeoutSeconds <= 0 {
		timeoutSeconds = defaultTimeoutSeconds
	}
	if timeoutSeconds > limits.MaxTimeoutSeconds {
		timeoutSeconds = limits.MaxTimeoutSeconds
	}
	return timeoutSeconds
}

// backend resolves the configured containment path.
func (r *Runner) backend() (string, error) {
	switch r.Backend {
	case "", BackendOpenShell:
		return BackendOpenShell, nil
	case BackendNemoClaw:
		return BackendNemoClaw, nil
	default:
		return "", fmt.Errorf("unknown sandbox backend %q", r.Backend)
	}
}

// nemoClawSandbox is the registered sandbox the nemoclaw backend targets.
func (r *Runner) nemoClawSandbox() string {
	if r.NemoClawSandbox != "" {
		return r.NemoClawSandbox
	}
	return defaultNemoclawSandbox
}

// policyPathFor resolves the policy file governing this job. Without a
// resolver every engine runs under the node's base policy.
func (r *Runner) policyPathFor(engine string) (string, error) {
	if r.ResolvePolicyPath == nil {
		return r.PolicyPath, nil
	}
	return r.ResolvePolicyPath(engine)
}

// checkAllowed is a deliberately coarse gate over the command's first token. It
// exists so an operator can pin a node to one binary; it is NOT the security
// boundary (a `sh -c` body can still do anything the policy permits).
func (r *Runner) checkAllowed(command string) error {
	if len(r.Limits.AllowedCommands) == 0 {
		return nil
	}
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return errors.New("command is empty")
	}
	first := filepath.Base(fields[0])
	for _, allowed := range r.Limits.AllowedCommands {
		if first == filepath.Base(allowed) {
			return nil
		}
	}
	return fmt.Errorf("command %q is not in the node's allowed_commands", first)
}

// jobEnv returns the env var set for this run, or nil when none is configured.
func (r *Runner) jobEnv() map[string]string {
	if r.Env == nil {
		return nil
	}
	return r.Env()
}

func (r *Runner) resolveCLI() (string, error) {
	name := cliOrDefault(r.OpenShell, "openshell")
	path, err := resolveExecutable(name)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrOpenShellMissing, name)
	}
	return path, nil
}

// resolveNemoClawCLI locates the NemoClaw CLI. Like the OpenShell one, a
// missing binary is a refusal, never a fallback.
func (r *Runner) resolveNemoClawCLI() (string, error) {
	name := cliOrDefault(r.NemoClawCLI, "nemoclaw")
	path, err := resolveExecutable(name)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrNemoClawMissing, name)
	}
	return path, nil
}

// sandboxIDFrom best-effort extracts an identifier from `--output json`.
func sandboxIDFrom(raw []byte) string {
	var doc map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(raw), &doc); err != nil {
		return ""
	}
	for _, key := range []string{"id", "sandbox_id", "sandboxId", "name"} {
		if v, ok := doc[key].(string); ok && v != "" {
			return v
		}
	}
	if sb, ok := doc["sandbox"].(map[string]any); ok {
		for _, key := range []string{"id", "name"} {
			if v, ok := sb[key].(string); ok && v != "" {
				return v
			}
		}
	}
	return ""
}

// cappedBuffer keeps at most max bytes while always reporting a full write, so
// the child is never killed by a short write on a chatty stream.
type cappedBuffer struct {
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if b.max <= 0 {
		return len(p), nil
	}
	remaining := b.max - b.buf.Len()
	if remaining <= 0 {
		b.truncated = true
		return len(p), nil
	}
	if len(p) > remaining {
		b.buf.Write(p[:remaining])
		b.truncated = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *cappedBuffer) Bytes() []byte { return b.buf.Bytes() }
func (b *cappedBuffer) String() string {
	return b.buf.String()
}
