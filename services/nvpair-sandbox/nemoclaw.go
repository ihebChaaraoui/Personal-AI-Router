// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// nemoclaw.go hands the operator's provider/model choice to NemoClaw, which owns
// the agent sandbox and its inference wiring:
//
//	nemoclaw inference set --model <model> --provider <provider> --sandbox <name>
//
// PAIR does not proxy the model here; it only tells the sandbox which provider
// and model to use, so the choice made for the AI route is the choice the agent
// runs with. A missing CLI is reported, never replaced by a fallback: without
// NemoClaw the selection cannot be applied, and pretending otherwise would let
// the sandbox keep a stale model.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	// ErrNemoClawMissing means the CLI is absent, so a selection cannot be applied.
	ErrNemoClawMissing = errors.New("nemoclaw CLI not found")
)

const (
	// nemoclawApplyTimeout bounds one NemoClaw configuration call.
	nemoclawApplyTimeout = 30 * time.Second
	// maxApplyOutputBytes caps CLI output echoed into an error message.
	maxApplyOutputBytes = 512
)

// internetPreset is NemoClaw's broad public-egress preset: any host on ports 80
// and 443, with loopback, link-local and unspecified ranges still blocked. It is
// the same preset the Personal policy tier makes mandatory, applied to one
// running sandbox instead of a whole tier.
const internetPreset = "personal-open-internet"

// BuildInferenceArgs is the exact argv handed to nemoclaw. Each value is a
// separate argv element, so a model or provider name can never be re-parsed as
// an option.
func BuildInferenceArgs(inf Inference) []string {
	return []string{
		"inference", "set",
		"--model", inf.Model,
		"--provider", inf.Provider,
		"--sandbox", inf.Sandbox,
	}
}

// ApplyInference points NemoClaw's sandbox at the selected provider and model.
// An empty selection is a no-op: the operator has not chosen one, so NemoClaw
// keeps its current configuration.
func ApplyInference(ctx context.Context, cli string, inf Inference) error {
	inf = inf.normalized()
	if !inf.Configured() {
		return nil
	}
	if err := ValidateInference(inf); err != nil {
		return err
	}
	return runNemoClaw(ctx, cli, BuildInferenceArgs(inf), "nemoclaw inference set")
}

// BuildInternetAccessArgs is the exact argv that merges NemoClaw's public
// internet preset into one sandbox's live policy. The sandbox name comes first,
// matching NemoClaw's `nemoclaw <name> policy add <preset>` grammar.
func BuildInternetAccessArgs(inf Inference) []string {
	return []string{inf.normalized().Sandbox, "policy", "add", internetPreset, "--yes"}
}

// ApplyInternetAccess allows the NemoClaw sandbox to browse the public internet.
// Reapplying is idempotent: NemoClaw compares the preset with the live policy
// and writes nothing when it already matches.
func ApplyInternetAccess(ctx context.Context, cli string, inf Inference) error {
	inf = inf.normalized()
	if err := ValidateInference(inf); err != nil {
		return err
	}
	return runNemoClaw(ctx, cli, BuildInternetAccessArgs(inf), "nemoclaw policy add "+internetPreset)
}

// BuildInternetAccessRemoveArgs is the exact argv that removes NemoClaw's
// public internet preset from one sandbox's live policy. Without this the off
// switch would only stop re-applying the preset, leaving a sandbox that already
// had it able to browse.
func BuildInternetAccessRemoveArgs(inf Inference) []string {
	return []string{inf.normalized().Sandbox, "policy", "remove", internetPreset, "--yes"}
}

// RemoveInternetAccess revokes the public-egress preset from the sandbox. It is
// idempotent: NemoClaw verifies that no other operator-owned rule changed, and a
// preset that is not applied is not an error.
func RemoveInternetAccess(ctx context.Context, cli string, inf Inference) error {
	inf = inf.normalized()
	if err := ValidateInference(inf); err != nil {
		return err
	}
	return runNemoClaw(ctx, cli, BuildInternetAccessRemoveArgs(inf), "nemoclaw policy remove "+internetPreset)
}

// nemoclawConfigSlot serializes this worker's NemoClaw configuration calls.
// NemoClaw guards its state behind one lock and fails the second of two
// overlapping operations, and a settings write, the enable hook and the setup
// flow's finish can each apply the saved choices at the same moment.
var nemoclawConfigSlot = make(chan struct{}, 1)

// runNemoClaw executes one NemoClaw configuration command and folds its output
// into a bounded error. Every call is a distinct argv element, so a model or
// provider name can never be re-parsed as an option.
func runNemoClaw(ctx context.Context, cli string, args []string, label string) error {
	name := cliOrDefault(cli, "nemoclaw")
	bin, err := resolveExecutable(name)
	if err != nil {
		return fmt.Errorf("%w: %s", ErrNemoClawMissing, name)
	}
	select {
	case nemoclawConfigSlot <- struct{}{}:
	case <-ctx.Done():
		return fmt.Errorf("%s: waiting for another NemoClaw configuration call: %w", label, ctx.Err())
	}
	defer func() { <-nemoclawConfigSlot }()

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = childEnv(nil)
	configureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	if err = ignoreWaitDelay(err); err == nil {
		return nil
	}
	if detail := boundedTail(out); detail != "" {
		return fmt.Errorf("%s: %w: %s", label, err, detail)
	}
	return fmt.Errorf("%s: %w", label, err)
}

// nemoclawGatewayEnv is NemoClaw's rootless-Podman gateway wiring, applied to
// every child this worker starts. NemoClaw reads NEMOCLAW_GATEWAY_PORT once at
// CLI start and keys its state root (~/.nemoclaw/gateways/<port>), its sandbox
// registry and its OpenShell gateway name (nemoclaw-<port>) on it, so a probe,
// job or configuration call without the port opens an empty registry even
// though the setup flow onboarded on it. The port is fixed so the desktop and
// the node agree on where the gateway lives. A non-empty value already in the
// worker's environment wins: an operator who exported their own keeps it.
var nemoclawGatewayEnv = map[string]string{
	"NEMOCLAW_GATEWAY_PORT":    "17670",
	"NEMOCLAW_GATEWAY_RUNTIME": "podman",
}

// nemoclawDefaultGatewayPort is NemoClaw's own default gateway port, used when
// nothing sets NEMOCLAW_GATEWAY_PORT (an operator's own `nemoclaw onboard`).
const nemoclawDefaultGatewayPort = "8080"

// nemoclawGatewayPort is the port every NemoClaw child of this worker uses: the
// operator's export when there is one, else PAIR's.
func nemoclawGatewayPort() string {
	if port := os.Getenv("NEMOCLAW_GATEWAY_PORT"); port != "" {
		return port
	}
	return nemoclawGatewayEnv["NEMOCLAW_GATEWAY_PORT"]
}

// nemoclawGatewayName is the OpenShell gateway NemoClaw registers for a port:
// plain "nemoclaw" on its default port, "nemoclaw-<port>" on any other.
func nemoclawGatewayName(port string) string {
	if port == nemoclawDefaultGatewayPort {
		return "nemoclaw"
	}
	return "nemoclaw-" + port
}

// nemoclawOnboardEnv is what onboarding adds: the inference provider a new
// sandbox starts with. Later selections go through `nemoclaw inference set`,
// so no other call needs it. An operator's own export wins here too.
var nemoclawOnboardEnv = map[string]string{
	"NEMOCLAW_PROVIDER": "ollama",
}

// onboardEnv returns the onboarding variables the worker's environment does not
// already set: the starting provider, and the Ollama model the operator chose
// so NemoClaw does not pick (and pull) one of its own.
func onboardEnv(model string) map[string]string {
	defaults := map[string]string{}
	for key, value := range nemoclawOnboardEnv {
		defaults[key] = value
	}
	if model != "" {
		defaults["NEMOCLAW_MODEL"] = model
	}
	return unsetDefaults(defaults)
}

// unsetDefaults keeps the defaults whose key is empty or absent in the worker's
// own environment.
func unsetDefaults(defaults map[string]string) map[string]string {
	out := make(map[string]string, len(defaults))
	for key, value := range defaults {
		if os.Getenv(key) == "" {
			out[key] = value
		}
	}
	return out
}

// childEnv is the environment of every child the worker starts: its own, PATH
// with the user-local bin dirs first and the sbin dirs last (an npm shim's
// `#!/usr/bin/env node` must find the Node detection found, and NemoClaw calls
// `ip`), NO_COLOR so probe text is plain, NemoClaw's gateway defaults where the
// operator set nothing, then extra, which wins. os/exec keeps the last value of
// a duplicated key.
func childEnv(extra map[string]string) []string {
	home, _ := os.UserHomeDir()
	env := append(os.Environ(), "PATH="+userLocalPath(home), "NO_COLOR=1")
	env = appendSorted(env, unsetDefaults(nemoclawGatewayEnv))
	return appendSorted(env, extra)
}

func appendSorted(env []string, vars map[string]string) []string {
	keys := make([]string, 0, len(vars))
	for key := range vars {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		env = append(env, key+"="+vars[key])
	}
	return env
}

// ignoreWaitDelay drops exec.ErrWaitDelay: the child itself exited cleanly and
// only a descendant (a daemon NemoClaw or Podman left running) kept the output
// pipe open past WaitDelay. Reporting that as a failure would fail a probe or an
// install that succeeded.
func ignoreWaitDelay(err error) error {
	if errors.Is(err, exec.ErrWaitDelay) {
		return nil
	}
	return err
}

// ansiEscape matches the terminal colour and cursor sequences some CLIs print
// even into a pipe (OpenShell does), which would otherwise split a phrase such
// as "Phase: Ready" that a probe looks for.
var ansiEscape = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

func stripANSI(s string) string {
	if !strings.Contains(s, "\x1b") {
		return s
	}
	return ansiEscape.ReplaceAllString(s, "")
}

// secretValue matches credential-shaped values a CLI may echo: a key=value or
// key: value whose key names a token, secret, password or API key (which also
// covers a dashboard URL's #token=...), a bearer header, and NVIDIA API keys.
var secretValue = regexp.MustCompile(`(?i)([a-z0-9_.-]*(?:token|secret|passw(?:or)?d|api[_-]?key|credential)[a-z0-9_.-]*\s*[=:]\s*)("[^"]*"|'[^']*'|[^\s&#"']+)|(bearer\s+)[^\s"']+|nvapi-[A-Za-z0-9_-]+`)

// scrubSecrets replaces credential-shaped values with a marker. Command output
// can reach the panel, the worker log and the desktop's debug export; none of
// them may carry key material.
func scrubSecrets(s string) string {
	return secretValue.ReplaceAllStringFunc(s, func(match string) string {
		groups := secretValue.FindStringSubmatch(match)
		switch {
		case groups[1] != "":
			return groups[1] + "[redacted]"
		case groups[3] != "":
			return groups[3] + "[redacted]"
		default:
			return "[redacted]"
		}
	})
}

// boundedTail is the last maxApplyOutputBytes of a failed command's output,
// plain text, valid UTF-8 and scrubbed of credential-shaped values: the end of
// an installer's output is where it says why it stopped.
func boundedTail(out []byte) string {
	detail := strings.TrimSpace(stripANSI(string(out)))
	if len(detail) > maxApplyOutputBytes {
		detail = detail[len(detail)-maxApplyOutputBytes:]
	}
	return scrubSecrets(strings.ToValidUTF8(detail, ""))
}

// NemoClawAvailable reports whether the configured NemoClaw binary resolves.
func NemoClawAvailable(cli string) bool {
	_, err := resolveExecutable(cliOrDefault(cli, "nemoclaw"))
	return err == nil
}

func cliOrDefault(cli, fallback string) string {
	if cli == "" {
		return fallback
	}
	return cli
}

// resolveExecutable is the worker's single binary lookup: user-local bin dirs
// first, then PATH (see detect.go for why the order matters). Shared with the
// runner so both binaries resolve the same way.
func resolveExecutable(name string) (string, error) {
	return resolveRuntimeExecutable(name)
}
