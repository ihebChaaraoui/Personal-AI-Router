// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestLoadSettingsDefaultsToEnabled(t *testing.T) {
	got, err := LoadSettings(filepath.Join(t.TempDir(), "settings.json"))
	if err != nil {
		t.Fatalf("missing settings should default: %v", err)
	}
	cur := got.Get()
	if !cur.Enabled {
		t.Fatal("a fresh node must accept sandbox jobs")
	}
	if !cur.InternetAccess {
		t.Fatal("a fresh node must let NemoClaw browse the internet by default")
	}
	if cur.Inference.Sandbox != defaultNemoclawSandbox || cur.Inference.Configured() {
		t.Fatalf("unexpected default inference: %+v", cur.Inference)
	}
}

func TestLoadSettingsKeepsEnabledWhenFieldIsAbsent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	const raw = `{"inference":{"provider":"ollama-local","model":"qwen3.5:9b"}}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	cur := got.Get()
	if !cur.Enabled {
		t.Fatal("an absent enabled field must not disable the sandbox")
	}
	if !cur.InternetAccess {
		t.Fatal("an absent internetAccess field must not close sandbox egress")
	}
	if cur.Inference.Sandbox != defaultNemoclawSandbox {
		t.Fatalf("sandbox name not defaulted: %+v", cur.Inference)
	}
}

func TestSettingsReplaceRoundTripsAtomically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sandbox", "settings.json")
	store, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	next := Settings{
		Enabled:        false,
		InternetAccess: false,
		Inference:      Inference{Provider: "ollama-local", Model: "qwen3.5:9b"},
		Engines:        map[string]bool{"ollama": false, "lmstudio": true},
	}
	// Replace normalizes the missing sandbox name to NemoClaw's registered one.
	want := Settings{
		Enabled:        false,
		InternetAccess: false,
		Inference:      Inference{Provider: "ollama-local", Model: "qwen3.5:9b", Sandbox: defaultNemoclawSandbox},
		Engines:        map[string]bool{"ollama": false, "lmstudio": true},
	}
	if err := store.Replace(next); err != nil {
		t.Fatalf("replace: %v", err)
	}
	if !reflect.DeepEqual(store.Get(), want) {
		t.Fatalf("in-memory settings = %+v, want %+v", store.Get(), want)
	}

	reloaded, err := LoadSettings(path)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !reflect.DeepEqual(reloaded.Get(), want) {
		t.Fatalf("persisted settings = %+v, want %+v", reloaded.Get(), want)
	}
	if info, err := os.Stat(path); err == nil && posixModes && info.Mode().Perm() != 0o600 {
		t.Fatalf("settings mode = %o, want 600", info.Mode().Perm())
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	for _, entry := range entries {
		if strings.Contains(entry.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", entry.Name())
		}
	}
}

func TestSettingsReplaceRejectsInvalidAndKeepsPrevious(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace(Settings{Enabled: true, Inference: Inference{Provider: "ollama-local"}}); err == nil {
		t.Fatal("provider without a model was accepted")
	}
	if !store.Get().Enabled || store.Get().Inference.Configured() {
		t.Fatalf("invalid write changed settings: %+v", store.Get())
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("invalid write touched the disk")
	}
}

func TestValidateInferenceRejects(t *testing.T) {
	cases := map[string]Inference{
		"model without provider": {Model: "qwen3.5:9b"},
		"bad provider":           {Provider: "Ollama Local", Model: "m"},
		"bad sandbox":            {Provider: "ollama-local", Model: "m", Sandbox: "../evil"},
		"multi-line model":       {Provider: "ollama-local", Model: "m\nx"},
		"huge model":             {Provider: "ollama-local", Model: strings.Repeat("m", maxModelNameBytes+1)},
		"empty sandbox":          {Provider: "ollama-local", Model: "m"},
	}
	for name, inf := range cases {
		t.Run(name, func(t *testing.T) {
			// An empty sandbox is normalized to the default before validation;
			// only an explicitly invalid name survives to be rejected.
			inf := inf.normalized()
			if name == "empty sandbox" {
				inf.Sandbox = ""
			}
			if err := ValidateInference(inf); err == nil {
				t.Fatalf("expected rejection for %s", name)
			}
		})
	}
}

func TestValidateInferenceAcceptsProviderModelPair(t *testing.T) {
	inf := Inference{Provider: "ollama-local", Model: "qwen3.5:9b", Sandbox: "nemoclaw"}.normalized()
	if err := ValidateInference(inf); err != nil {
		t.Fatalf("valid selection rejected: %v", err)
	}
}

func TestEngineEnabledGateSemantics(t *testing.T) {
	cases := []struct {
		name   string
		set    Settings
		engine string
		want   bool
	}{
		{"global off dominates", Settings{Enabled: false, Engines: map[string]bool{"ollama": true}}, "ollama", false},
		{"global off, unscoped", Settings{Enabled: false}, "", false},
		{"absent key is enabled", Settings{Enabled: true}, "ollama", true},
		{"explicit off", Settings{Enabled: true, Engines: map[string]bool{"ollama": false}}, "ollama", false},
		{"explicit on", Settings{Enabled: true, Engines: map[string]bool{"ollama": true}}, "ollama", true},
		{"one engine off, another runs", Settings{Enabled: true, Engines: map[string]bool{"ollama": false}}, "lmstudio", true},
		{"unscoped job ignores engine flags", Settings{Enabled: true, Engines: map[string]bool{"ollama": false}}, "", true},
		{"nil map is all-enabled", Settings{Enabled: true}, "llamacpp", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.set.EngineEnabled(tc.engine); got != tc.want {
				t.Fatalf("EngineEnabled(%q) = %v, want %v", tc.engine, got, tc.want)
			}
		})
	}
}

func TestLoadSettingsEngineFlags(t *testing.T) {
	dir := t.TempDir()

	// A file written before per-engine control must leave every engine enabled.
	old := filepath.Join(dir, "old.json")
	if err := os.WriteFile(old, []byte(`{"enabled":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	store, err := LoadSettings(old)
	if err != nil {
		t.Fatal(err)
	}
	if !store.Get().EngineEnabled("ollama") {
		t.Fatal("an absent engines field must not disable any provider")
	}

	// An explicit flag round-trips through the file.
	if err := store.Replace(Settings{Enabled: true, Engines: map[string]bool{"ollama": false}}); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadSettings(old)
	if err != nil {
		t.Fatalf("reload: %v", err)
	}
	if reloaded.Get().EngineEnabled("ollama") {
		t.Fatal("ollama should stay disabled after reload")
	}
	if !reloaded.Get().EngineEnabled("lmstudio") {
		t.Fatal("lmstudio was never disabled and must stay enabled")
	}

	// An engine key the policy layer would not accept is a corrupt file.
	bad := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(bad, []byte(`{"enabled":true,"engines":{"../evil":true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSettings(bad); err == nil {
		t.Fatal("invalid engine key accepted")
	}
}

func TestSettingsReplaceRejectsInvalidEngineKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace(Settings{Enabled: true, Engines: map[string]bool{"Ollama": false}}); err == nil {
		t.Fatal("uppercase engine key accepted")
	}
	if !store.Get().EngineEnabled("ollama") {
		t.Fatal("rejected write changed the store")
	}
}

func TestSettingsGetCopiesEngineMap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Replace(Settings{Enabled: true, Engines: map[string]bool{"ollama": false}}); err != nil {
		t.Fatal(err)
	}
	returned := store.Get()
	returned.Engines["ollama"] = true
	if store.Get().EngineEnabled("ollama") {
		t.Fatal("caller mutated the store through Get's map")
	}
}

func TestSettingsSwapHandsThePreviousValueToOneWriter(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	off := DefaultSettings()
	off.Enabled = false
	if err := store.Replace(off); err != nil {
		t.Fatal(err)
	}
	on := DefaultSettings()
	results := make(chan bool, 8)
	for i := 0; i < 8; i++ {
		go func() {
			previous, err := store.Swap(on)
			if err != nil {
				t.Error(err)
			}
			results <- !previous.Enabled
		}()
	}
	turnedOn := 0
	for i := 0; i < 8; i++ {
		if <-results {
			turnedOn++
		}
	}
	if turnedOn != 1 {
		t.Fatalf("%d writers saw the switch turn on, want exactly one", turnedOn)
	}
}

func TestSettingsConcurrentReplaceKeepsFileAndMemoryTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	for i := 0; i < 16; i++ {
		go func(i int) {
			defer func() { done <- struct{}{} }()
			next := DefaultSettings()
			next.Inference = Inference{Provider: "ollama-local", Model: fmt.Sprintf("model-%d", i), Sandbox: "nemoclaw"}
			if err := store.Replace(next); err != nil {
				t.Error(err)
			}
		}(i)
	}
	for i := 0; i < 16; i++ {
		<-done
	}
	reloaded, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.Get().Inference.Model != store.Get().Inference.Model {
		t.Fatalf("file holds %q, memory %q", reloaded.Get().Inference.Model, store.Get().Inference.Model)
	}
}

func TestSettingsInstallApprovalPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "settings.json")
	store, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if store.Get().InstallApproved {
		t.Fatal("a fresh node has not approved the install")
	}
	if err := store.Approve(); err != nil {
		t.Fatal(err)
	}
	reloaded, err := LoadSettings(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reloaded.Get().InstallApproved {
		t.Fatal("the approval must survive a restart")
	}
}
