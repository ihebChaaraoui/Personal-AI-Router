// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// env.go owns the node-local environment variables injected into every sandbox
// job. They are non-secret configuration handed to OpenShell as `--env`
// assignments; secrets belong to OpenShell providers and must never be stored
// here. Values are never logged.

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

const (
	maxEnvVars       = 64
	maxEnvValueBytes = 4096
)

var envKeyPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// EnvStore is the node-owned set of job environment variables, persisted as a
// JSON object beside the policy so one operator owns both.
type EnvStore struct {
	path string
	// writeMu serializes Replace end to end; mu only guards vars for readers.
	writeMu sync.Mutex
	mu      sync.RWMutex
	vars    map[string]string
}

// LoadEnvStore reads env.json. A missing file yields an empty store rather than
// an error: env vars are optional configuration, not the security boundary.
func LoadEnvStore(path string) (*EnvStore, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &EnvStore{path: path, vars: map[string]string{}}, nil
	}
	if err != nil {
		return nil, err
	}
	vars := map[string]string{}
	if err := json.Unmarshal(raw, &vars); err != nil {
		return nil, fmt.Errorf("invalid env file: %w", err)
	}
	if err := ValidateEnv(vars); err != nil {
		return nil, err
	}
	return &EnvStore{path: path, vars: vars}, nil
}

// ValidateEnv enforces the contract of a non-secret, single-line env var: a
// POSIX name, a bounded count, and a bounded one-line value.
func ValidateEnv(vars map[string]string) error {
	if len(vars) > maxEnvVars {
		return fmt.Errorf("too many env vars (max %d)", maxEnvVars)
	}
	for key, value := range vars {
		if !envKeyPattern.MatchString(key) {
			return fmt.Errorf("invalid env var name %q", key)
		}
		if len(value) > maxEnvValueBytes {
			return fmt.Errorf("env var %s: value exceeds %d bytes", key, maxEnvValueBytes)
		}
		if strings.ContainsAny(value, "\x00\r\n") {
			return fmt.Errorf("env var %s: value must be a single line", key)
		}
	}
	return nil
}

// All returns a copy of the current variables.
func (e *EnvStore) All() map[string]string {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make(map[string]string, len(e.vars))
	for k, v := range e.vars {
		out[k] = v
	}
	return out
}

// Replace validates, persists atomically (a reader sees the old set or the new
// one, never a partial write), then swaps the in-memory copy.
func (e *EnvStore) Replace(vars map[string]string) error {
	if vars == nil {
		vars = map[string]string{}
	}
	if err := ValidateEnv(vars); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(vars, "", "  ")
	if err != nil {
		return err
	}
	// Held from the file write to the in-memory swap, so concurrent writes
	// cannot leave the file holding one set and memory the other.
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	dir := filepath.Dir(e.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create env dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".env-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp env: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, e.path); err != nil {
		return fmt.Errorf("replace env: %w", err)
	}

	e.mu.Lock()
	e.vars = vars
	e.mu.Unlock()
	return nil
}
