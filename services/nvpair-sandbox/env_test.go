// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateEnv(t *testing.T) {
	accept := func(name string, vars map[string]string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if err := ValidateEnv(vars); err != nil {
				t.Fatalf("vars should be valid: %v", err)
			}
		})
	}
	reject := func(name, wantErr string, vars map[string]string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			err := ValidateEnv(vars)
			if err == nil {
				t.Fatalf("vars should be rejected: %v", vars)
			}
			if !strings.Contains(err.Error(), wantErr) {
				t.Fatalf("error %q should mention %q", err, wantErr)
			}
		})
	}

	accept("empty set", map[string]string{})
	accept("ordinary pair", map[string]string{"MODEL_ALIAS": "llama3.1"})
	accept("underscore name", map[string]string{"_PRIVATE": "1"})

	reject("bad name", "invalid env var name", map[string]string{"1BAD": "x"})
	reject("name with dash", "invalid env var name", map[string]string{"NO-PE": "x"})
	reject("newline in value", "single line", map[string]string{"A": "x\ny"})
	reject("nul in value", "single line", map[string]string{"A": "x\x00y"})
	reject("oversized value", "exceeds", map[string]string{"A": strings.Repeat("x", maxEnvValueBytes+1)})

	tooMany := map[string]string{}
	for i := 0; i <= maxEnvVars; i++ {
		tooMany[strings.Repeat("V", 1)+string(rune('A'+i%26))+string(rune('a'+i/26))] = "x"
	}
	reject("too many vars", "too many", tooMany)
}

func TestEnvStoreMissingFileDefaultsEmpty(t *testing.T) {
	store, err := LoadEnvStore(filepath.Join(t.TempDir(), "absent.json"))
	if err != nil {
		t.Fatalf("missing env file should default to empty: %v", err)
	}
	if got := store.All(); len(got) != 0 {
		t.Fatalf("expected empty store, got %v", got)
	}
}

func TestEnvStoreRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "nested", "env.json")
	store, err := LoadEnvStore(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	vars := map[string]string{"MODEL_ALIAS": "llama3.1", "REGION": "eu"}
	if err := store.Replace(vars); err != nil {
		t.Fatalf("replace: %v", err)
	}

	got := store.All()
	if got["MODEL_ALIAS"] != "llama3.1" || got["REGION"] != "eu" {
		t.Fatalf("in-memory env not updated: %v", got)
	}

	reloaded, err := LoadEnvStore(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if got := reloaded.All(); got["MODEL_ALIAS"] != "llama3.1" || got["REGION"] != "eu" {
		t.Fatalf("env not persisted: %v", got)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read persisted env: %v", err)
	}
	var persisted map[string]string
	if err := json.Unmarshal(raw, &persisted); err != nil {
		t.Fatalf("persisted env is not JSON: %v", err)
	}
	if persisted["REGION"] != "eu" {
		t.Fatalf("unexpected persisted content: %v", persisted)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat env file: %v", err)
	}
	if perm := info.Mode().Perm(); posixModes && perm != 0o600 {
		t.Fatalf("env file permissions = %o, want 600", perm)
	}
}

func TestEnvStoreReplaceRejectsInvalidAndKeepsOld(t *testing.T) {
	store, err := LoadEnvStore(filepath.Join(t.TempDir(), "env.json"))
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := store.Replace(map[string]string{"GOOD": "1"}); err != nil {
		t.Fatalf("seed replace: %v", err)
	}
	if err := store.Replace(map[string]string{"BAD NAME": "1"}); err == nil {
		t.Fatal("invalid name accepted")
	}
	if got := store.All(); got["GOOD"] != "1" || len(got) != 1 {
		t.Fatalf("failed replace must not clobber old values: %v", got)
	}
}

func TestIsLoopbackURL(t *testing.T) {
	accept := func(name, raw string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if !isLoopbackURL(raw) {
				t.Fatalf("%s should be loopback", raw)
			}
		})
	}
	reject := func(name, raw string) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			if isLoopbackURL(raw) {
				t.Fatalf("%s must not be treated as loopback", raw)
			}
		})
	}

	accept("ipv4 loopback", "http://127.0.0.1:14324")
	accept("localhost name", "https://localhost:14324")
	accept("ipv6 loopback", "http://[::1]:14324")

	reject("lan address", "https://10.0.0.5:14324")
	reject("public name", "https://node-b.example.com")
	reject("unparseable", "://bad")
}
