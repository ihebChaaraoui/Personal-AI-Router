// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// settings.go owns the node-local sandbox switchboard, persisted as settings.json
// beside the policy so one operator owns policy, env, limits and this:
//
//   - Enabled: whether this node accepts sandbox jobs at all. Disabling it is the
//     operator's off switch; the worker keeps serving reads so the desktop can
//     turn it back on.
//   - Inference: the provider and model NemoClaw's sandbox should use for agent
//     turns — the model the operator chose for that provider. It is applied to
//     NemoClaw when saved and at startup (see nemoclaw.go); the policy, not this
//     file, remains the security boundary.
//   - InternetAccess: whether the NemoClaw sandbox may reach the public internet.
//     On by default so an agent can browse without hand-writing a policy; it is
//     applied as NemoClaw's `personal-open-internet` preset (public ports 80/443,
//     loopback and link-local stay blocked).
//
// A missing file means the defaults: sandbox enabled, internet access on, no
// inference selected.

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
	// defaultNemoclawSandbox is the sandbox name NemoClaw registers on this host.
	defaultNemoclawSandbox = "nemoclaw"
	maxModelNameBytes      = 200
)

// inferenceNamePattern accepts the provider and sandbox names NemoClaw uses
// (e.g. ollama-local, openrouter, nemoclaw): a plain lower-case slug, never
// whitespace or a path separator.
var inferenceNamePattern = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)

// Inference is the provider/model NemoClaw should run agent turns with.
type Inference struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Sandbox  string `json:"sandbox"`
}

// Configured reports whether an inference selection has been made. An empty
// selection is valid: the node keeps whatever NemoClaw is already set to.
func (i Inference) Configured() bool {
	return i.Provider != "" && i.Model != ""
}

func (i Inference) normalized() Inference {
	if i.Sandbox == "" {
		i.Sandbox = defaultNemoclawSandbox
	}
	return i
}

// ValidateInference rejects a selection NemoClaw could not accept, including the
// half-configured case (a provider with no model, or the reverse), which would
// silently leave the sandbox on whatever model it already had.
func ValidateInference(i Inference) error {
	if (i.Provider == "") != (i.Model == "") {
		return errors.New("provider and model must be set together")
	}
	if i.Provider != "" && !inferenceNamePattern.MatchString(i.Provider) {
		return fmt.Errorf("invalid provider name %q", i.Provider)
	}
	if len(i.Model) > maxModelNameBytes {
		return fmt.Errorf("model name exceeds %d bytes", maxModelNameBytes)
	}
	if strings.ContainsAny(i.Model, "\x00\r\n") {
		return errors.New("model name must be a single line")
	}
	if !inferenceNamePattern.MatchString(i.Sandbox) {
		return fmt.Errorf("invalid sandbox name %q", i.Sandbox)
	}
	return nil
}

// Settings is the node-owned sandbox configuration. Engines carries the
// per-provider switches; an engine absent from the map is enabled, so a file
// written before per-engine control keeps every provider running and the map
// only records what the operator explicitly turned off (or back on).
type Settings struct {
	Enabled        bool            `json:"enabled"`
	InternetAccess bool            `json:"internetAccess"`
	Inference      Inference       `json:"inference"`
	Engines        map[string]bool `json:"engines"`
	// InstallApproved is the operator's standing approval to install the
	// sandbox runtime (NemoClaw, OpenShell and, when needed, Node.js, all
	// third-party software fetched from the network). The first install waits
	// for one click; once given, the worker installs and repairs on its own.
	InstallApproved bool `json:"installApproved"`
}

// EngineEnabled reports whether jobs scoped to one engine may run. The global
// switch dominates; an unknown or absent engine key means enabled.
func (s Settings) EngineEnabled(engine string) bool {
	if !s.Enabled {
		return false
	}
	if engine == "" {
		return true
	}
	enabled, set := s.Engines[engine]
	return !set || enabled
}

// ValidateEngines rejects engine keys that nvpair-sandbox would not accept as
// a policy scope, so the settings file and the policy paths speak one slug
// grammar.
func ValidateEngines(engines map[string]bool) error {
	for engine := range engines {
		if err := ValidateEngineName(engine); err != nil {
			return err
		}
	}
	return nil
}

// DefaultSettings keep the sandbox available, let NemoClaw browse the public
// internet, and leave inference to NemoClaw until the operator picks a provider
// and model.
func DefaultSettings() Settings {
	return Settings{
		Enabled:        true,
		InternetAccess: true,
		Inference:      Inference{Sandbox: defaultNemoclawSandbox},
		Engines:        map[string]bool{},
	}
}

// SettingsStore is the persisted sandbox configuration.
type SettingsStore struct {
	path string
	// writeMu serializes Replace end to end, so the file and the in-memory copy
	// always come from the same write; mu only guards cur for readers.
	writeMu sync.Mutex
	mu      sync.RWMutex
	cur     Settings
}

// LoadSettings reads settings.json. A missing file yields the defaults rather
// than an error: the switchboard is configuration, not the security boundary,
// and refusing to start over its absence would break a fresh node.
func LoadSettings(path string) (*SettingsStore, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return &SettingsStore{path: path, cur: DefaultSettings()}, nil
	}
	if err != nil {
		return nil, err
	}
	// Pointers so a file written before a switch existed (or by hand without
	// the field) keeps the historical default instead of silently flipping it.
	var file struct {
		Enabled         *bool           `json:"enabled"`
		InternetAccess  *bool           `json:"internetAccess"`
		Inference       Inference       `json:"inference"`
		Engines         map[string]bool `json:"engines"`
		InstallApproved bool            `json:"installApproved"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		return nil, fmt.Errorf("invalid settings file: %w", err)
	}
	cur := Settings{
		Enabled:         true,
		InternetAccess:  true,
		Inference:       file.Inference.normalized(),
		Engines:         file.Engines,
		InstallApproved: file.InstallApproved,
	}
	if cur.Engines == nil {
		cur.Engines = map[string]bool{}
	}
	if file.Enabled != nil {
		cur.Enabled = *file.Enabled
	}
	if file.InternetAccess != nil {
		cur.InternetAccess = *file.InternetAccess
	}
	if err := ValidateInference(cur.Inference); err != nil {
		return nil, fmt.Errorf("invalid settings file: %w", err)
	}
	if err := ValidateEngines(cur.Engines); err != nil {
		return nil, fmt.Errorf("invalid settings file: %w", err)
	}
	return &SettingsStore{path: path, cur: cur}, nil
}

// Get returns a copy of the current settings; the engine map is a copy too, so
// a caller can never mutate the store's state.
func (s *SettingsStore) Get() Settings {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.cur
	out.Engines = make(map[string]bool, len(s.cur.Engines))
	for k, v := range s.cur.Engines {
		out.Engines[k] = v
	}
	return out
}

// Replace validates, persists atomically, then swaps the in-memory copy.
func (s *SettingsStore) Replace(next Settings) error {
	_, err := s.Swap(next)
	return err
}

// Swap is Replace that also returns the settings it replaced, read under the
// same write lock: two concurrent writes cannot both observe the same previous
// value, and the file and the in-memory copy always come from the same write.
func (s *SettingsStore) Swap(next Settings) (Settings, error) {
	previous, _, err := s.Modify(func(Settings) Settings { return next })
	return previous, err
}

// Modify derives the next settings from the current ones and stores them as
// one step under the write lock, returning both. A field the writer did not
// send (the install approval on a panel write) is carried over this way
// without a read-then-write race.
func (s *SettingsStore) Modify(change func(current Settings) Settings) (previous, next Settings, err error) {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	previous = s.Get()
	next = change(previous)
	next.Inference = next.Inference.normalized()
	if next.Engines == nil {
		next.Engines = map[string]bool{}
	}
	if err := ValidateInference(next.Inference); err != nil {
		return Settings{}, Settings{}, err
	}
	if err := ValidateEngines(next.Engines); err != nil {
		return Settings{}, Settings{}, err
	}
	raw, err := json.MarshalIndent(next, "", "  ")
	if err != nil {
		return Settings{}, Settings{}, err
	}
	if err := writeFileAtomic(s.path, raw); err != nil {
		return Settings{}, Settings{}, err
	}
	s.mu.Lock()
	s.cur = next
	s.mu.Unlock()
	return previous, next, nil
}

// Approve records the operator's approval to install the runtime.
func (s *SettingsStore) Approve() error {
	if s.Get().InstallApproved {
		return nil
	}
	_, _, err := s.Modify(func(current Settings) Settings {
		current.InstallApproved = true
		return current
	})
	return err
}

// writeFileAtomic replaces a file so a reader sees either the previous contents
// or the new ones, never a partial write. The file is operator-only (0600).
func writeFileAtomic(path string, raw []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".write-*.tmp")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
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
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("replace file: %w", err)
	}
	return nil
}
