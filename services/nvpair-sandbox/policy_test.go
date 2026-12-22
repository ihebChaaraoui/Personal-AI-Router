// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const validPolicy = `version: 1
filesystem_policy:
  read_only:
    - /usr
    - /lib
  read_write:
    - /tmp
process:
  run_as_user: sandbox
network_policies:
  allow_dns:
    - host: example.com
      port: 443
`

func TestDefaultPolicyIsValid(t *testing.T) {
	if err := ValidatePolicy([]byte(DefaultPolicy)); err != nil {
		t.Fatalf("starter policy rejected: %v", err)
	}
	if PolicySHA([]byte(DefaultPolicy)) == "" {
		t.Fatal("starter policy has no digest")
	}
}

func TestValidatePolicyAcceptsRealDocument(t *testing.T) {
	if err := ValidatePolicy([]byte(validPolicy)); err != nil {
		t.Fatalf("valid policy rejected: %v", err)
	}
}

func TestValidatePolicyRejects(t *testing.T) {
	cases := map[string]string{
		"empty":         "   \n",
		"wrong version": "version: 2\nprocess:\n  run_as_user: x\n",
		"no sections":   "version: 1\n",
		"typo section":  "version: 1\nfilesystem-policy:\n  read_only: [/usr]\n",
		"not yaml":      "version: [1\n",
	}
	for name, doc := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidatePolicy([]byte(doc)); err == nil {
				t.Fatalf("expected rejection for %s", name)
			}
		})
	}
}

func TestSavePolicyIsAtomicAndDigestMatchesBytes(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sandbox", "policy.yaml")

	sum, err := SavePolicy(path, []byte(validPolicy))
	if err != nil {
		t.Fatalf("save: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(raw) != validPolicy {
		t.Fatalf("stored bytes differ from input")
	}
	if sum != PolicySHA(raw) {
		t.Fatalf("digest %s does not match file", sum)
	}
	if info, err := os.Stat(path); err == nil && posixModes && info.Mode().Perm() != 0o600 {
		t.Fatalf("policy mode = %o, want 600", info.Mode().Perm())
	}

	// Replacing must leave no temp files behind and must change the digest.
	next := strings.Replace(validPolicy, "/tmp", "/var/tmp", 1)
	sum2, err := SavePolicy(path, []byte(next))
	if err != nil {
		t.Fatalf("second save: %v", err)
	}
	if sum2 == sum {
		t.Fatalf("digest unchanged after editing the policy")
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestSavePolicyRejectsInvalidWithoutTouchingDisk(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy.yaml")
	if err := os.WriteFile(path, []byte(validPolicy), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := SavePolicy(path, []byte("version: 9\n")); err == nil {
		t.Fatal("expected rejection")
	}
	raw, _ := os.ReadFile(path)
	if string(raw) != validPolicy {
		t.Fatal("invalid save modified the existing policy")
	}
}

func TestResolvePolicyPathPrefersEngineOverride(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "policy.yaml")
	if _, err := SavePolicy(base, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}

	t.Run("no override inherits base", func(t *testing.T) {
		path, err := ResolvePolicyPath(base, "ollama")
		if err != nil {
			t.Fatal(err)
		}
		if path != base {
			t.Fatalf("resolved %q, want base %q", path, base)
		}
	})

	override := EnginePolicyPath(base, "ollama")
	if override != filepath.Join(dir, "policy-ollama.yaml") {
		t.Fatalf("override path derived wrong: %q", override)
	}
	if _, err := SavePolicy(override, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}
	t.Run("override wins once written", func(t *testing.T) {
		path, err := ResolvePolicyPath(base, "ollama")
		if err != nil {
			t.Fatal(err)
		}
		if path != override {
			t.Fatalf("resolved %q, want %q", path, override)
		}
	})
	t.Run("empty engine is base", func(t *testing.T) {
		path, err := ResolvePolicyPath(base, "")
		if err != nil || path != base {
			t.Fatalf("got %q, %v", path, err)
		}
	})
	t.Run("malformed engine is refused", func(t *testing.T) {
		for _, bad := range []string{"../evil", "Ollama", "a b", strings.Repeat("x", 40)} {
			if _, err := ResolvePolicyPath(base, bad); err == nil {
				t.Fatalf("engine %q accepted", bad)
			}
		}
	})
}

func TestLoadPolicyForEngineReportsSource(t *testing.T) {
	dir := t.TempDir()
	base := filepath.Join(dir, "policy.yaml")
	if _, err := SavePolicy(base, []byte(validPolicy)); err != nil {
		t.Fatal(err)
	}

	_, _, path, source, err := LoadPolicyForEngine(base, "llamacpp")
	if err != nil {
		t.Fatal(err)
	}
	if path != base || source != SourceDefault {
		t.Fatalf("inherited engine reported as %s (%s)", source, path)
	}

	override := EnginePolicyPath(base, "ollama")
	next := strings.Replace(validPolicy, "/tmp", "/var/tmp", 1)
	if _, err := SavePolicy(override, []byte(next)); err != nil {
		t.Fatal(err)
	}
	raw, _, path, source, err := LoadPolicyForEngine(base, "ollama")
	if err != nil {
		t.Fatal(err)
	}
	if path != override || source != SourceEngine || string(raw) != next {
		t.Fatalf("override not served: source=%s path=%s", source, path)
	}
}
