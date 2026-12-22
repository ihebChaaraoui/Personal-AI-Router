// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// policy.go owns the node-local OpenShell policy: validation, atomic save, and
// the sha256 that a peer uses to compare its copy with ours.
//
// One base policy governs every job; an engine may override it with its own
// complete document beside the base (see EnginePolicyPath). Overrides are
// whole policies, never patches.
//
// The policy is deliberately a real OpenShell policy document, not a PAIR
// invention. This service must not reinterpret it: OpenShell enforces it at the
// kernel boundary, and anything PAIR "checks" on top is only a coarse gate.

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

const policyVersion = 1

// DefaultPolicy is the starter document the client offers when this node has no
// policy yet: enough to open an editor with a real, valid shape without deciding
// anything on the operator's behalf. It is never persisted or enforced
// implicitly — a job still refuses to run until the operator saves a policy.
const DefaultPolicy = `version: 1
filesystem_policy:
  read_only:
    - /usr
    - /lib
  read_write:
    - /tmp
network_policies: {}
`

// Policy sources reported alongside a policy read.
const (
	SourceDefault = "default"
	SourceEngine  = "engine"
)

// engineNamePattern accepts the canonical engine names (ollama, lmstudio,
// llamacpp, colibri) and nothing that could escape into a path.
var engineNamePattern = regexp.MustCompile(`^[a-z][a-z0-9]{0,31}$`)

// ValidateEngineName rejects anything that is not a plain lower-case engine
// slug; the slug is embedded into a file name, so this is also path safety.
func ValidateEngineName(engine string) error {
	if !engineNamePattern.MatchString(engine) {
		return fmt.Errorf("invalid engine name %q", engine)
	}
	return nil
}

// EnginePolicyPath derives the override path for one engine beside the base
// policy: sandbox/policy.yaml -> sandbox/policy-ollama.yaml.
func EnginePolicyPath(basePath, engine string) string {
	ext := filepath.Ext(basePath)
	stem := strings.TrimSuffix(basePath, ext)
	return fmt.Sprintf("%s-%s%s", stem, engine, ext)
}

// knownSections is the OpenShell policy vocabulary this service accepts at the
// top level. Nested content is opaque by design: OpenShell owns that schema and
// validates it when the sandbox starts, so we check the envelope (version and
// known section names) and hand the original bytes through unchanged.
var knownSections = map[string]bool{
	"filesystem_policy":   true,
	"landlock":            true,
	"process":             true,
	"network_policies":    true,
	"network_middlewares": true,
}

// ValidatePolicy rejects a document OpenShell would refuse, and catches the
// typo that matters most: a misspelled section name, which would otherwise
// produce a policy that silently permits nothing (or is ignored).
func ValidatePolicy(raw []byte) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("policy is empty")
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return fmt.Errorf("invalid policy: %w", err)
	}

	version, ok := toInt(doc["version"])
	if !ok {
		return errors.New("policy is missing an integer version")
	}
	if version != policyVersion {
		return fmt.Errorf("unsupported policy version %d (want %d)", version, policyVersion)
	}

	sections := 0
	for key := range doc {
		if key == "version" {
			continue
		}
		if !knownSections[key] {
			return fmt.Errorf("unknown policy section %q (known: filesystem_policy, landlock, process, network_policies, network_middlewares)", key)
		}
		sections++
	}
	if sections == 0 {
		return errors.New("policy must define at least one of " +
			"filesystem_policy, landlock, process, network_policies, network_middlewares")
	}
	return nil
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case int:
		return n, true
	case int64:
		return int(n), true
	case uint64:
		return int(n), true
	case float64:
		if n == float64(int(n)) {
			return int(n), true
		}
	}
	return 0, false
}

// PolicySHA returns the hex sha256 of the exact bytes on disk. A peer compares
// this digest before trusting that it holds the same policy we do.
func PolicySHA(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// LoadPolicy reads the policy file and returns its bytes plus digest.
func LoadPolicy(path string) ([]byte, string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, "", err
	}
	return raw, PolicySHA(raw), nil
}

// SavePolicy validates, then replaces the policy atomically: a reader either
// sees the previous policy or the new one, never a partial write.
func SavePolicy(path string, raw []byte) (string, error) {
	if err := ValidatePolicy(raw); err != nil {
		return "", err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create policy dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".policy-*.tmp")
	if err != nil {
		return "", fmt.Errorf("create temp policy: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return "", err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return "", fmt.Errorf("replace policy: %w", err)
	}
	return PolicySHA(raw), nil
}

// ResolvePolicyPath returns the file that governs this engine's jobs: the
// engine override when one exists, else the base policy. The base path is
// returned for an empty engine.
func ResolvePolicyPath(basePath, engine string) (string, error) {
	if engine == "" {
		return basePath, nil
	}
	if err := ValidateEngineName(engine); err != nil {
		return "", err
	}
	path := EnginePolicyPath(basePath, engine)
	if _, err := os.Stat(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return basePath, nil
		}
		return "", fmt.Errorf("stat engine policy: %w", err)
	}
	return path, nil
}

// LoadPolicyForEngine loads the governing policy for one engine and reports
// which file answered: the engine override, or the base when none exists.
func LoadPolicyForEngine(basePath, engine string) (raw []byte, sha, path, source string, err error) {
	path, err = ResolvePolicyPath(basePath, engine)
	if err != nil {
		return nil, "", "", "", err
	}
	source = SourceDefault
	if engine != "" && path != basePath {
		source = SourceEngine
	}
	raw, sha, err = LoadPolicy(path)
	return raw, sha, path, source, err
}
