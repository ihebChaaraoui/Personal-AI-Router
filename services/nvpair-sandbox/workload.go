// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

// workload.go announces agent turns to PAIR's Jobs view. Each turn is reported
// with the lifecycle notifications the engine proxy emits — workload:started
// when the turn's sandboxed process starts, then workload:completed or
// workload:errored — in the workloadInfo shape of the nvpair-workload-manager
// spec (§6), plus kind "agent". The broker stamps originatedFrom and routes
// them like a proxy's, so they reach the Jobs view, the scheduler and the
// cluster broadcast without a path of their own.
//
// Neither the prompt nor any output is ever part of the payload: the broker
// stores, broadcasts and persists it.

package main

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log/slog"
	"strings"

	"nvpair-shared/jsonrpc"
)

const (
	workloadStartedMethod   = "workload:started"
	workloadCompletedMethod = "workload:completed"
	workloadErroredMethod   = "workload:errored"
)

// agentRunID is this process's nonce in the workload identity, as the proxy's
// runId is: job ids are unique within one worker process, and the nonce keeps a
// restarted worker's ids apart from records the broker still holds.
var agentRunID = newRunID()

func newRunID() string {
	var b [4]byte
	// crypto/rand.Read never fails as of Go 1.24.
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// pairEngines are the engines a NemoClaw provider can belong to, in the
// engine-manager's spelling that workloads are filed under.
var pairEngines = []string{"ollama", "lmstudio", "llamacpp", "colibri"}

// engineForProvider maps a NemoClaw provider onto the PAIR engine behind it:
// ollama-local is Ollama, lmstudio is LM Studio. A hosted provider runs no PAIR
// engine and maps to "".
func engineForProvider(provider string) string {
	for _, engine := range pairEngines {
		if provider == engine || strings.HasPrefix(provider, engine+"-") {
			return engine
		}
	}
	return ""
}

// agentWorkload is one agent turn as a workloadInfo object. originatedFrom is
// left empty for the broker to stamp, exactly as the proxy leaves it.
type agentWorkload struct {
	ID             string  `json:"id"`
	Kind           string  `json:"kind"`
	Model          string  `json:"model"`
	Engine         string  `json:"engine"`
	RunID          string  `json:"runId"`
	State          string  `json:"state"`
	OriginatedFrom string  `json:"originatedFrom"`
	ScheduledOn    string  `json:"scheduledOn,omitempty"`
	CreatedAt      int64   `json:"createdAt"`
	StartedAt      *int64  `json:"startedAt"`
	CompletedAt    *int64  `json:"completedAt"`
	Error          *string `json:"error"`
	RequesterID    *string `json:"requesterId"`
	Seq            int64   `json:"seq"`
}

// agentAnnouncement carries one turn's workload identity from its start to its
// end. A nil announcement — no PAIR engine or no model behind the inference
// selection, so nothing to file the turn under — announces nothing.
type agentAnnouncement struct {
	codec  *jsonrpc.Codec
	nodeID string
	engine string
	model  string
	start  *Job
}

// newAgentAnnouncement reads the inference selection the turn runs with.
func (s *Server) newAgentAnnouncement(codec *jsonrpc.Codec) *agentAnnouncement {
	if s.Settings == nil {
		return nil
	}
	inference := s.Settings.Get().Inference
	engine := engineForProvider(inference.Provider)
	if engine == "" || inference.Model == "" {
		return nil
	}
	return &agentAnnouncement{codec: codec, nodeID: s.NodeID, engine: engine, model: inference.Model}
}

// started announces the turn once its sandboxed process is about to run.
func (a *agentAnnouncement) started(job *Job) {
	if a == nil {
		return
	}
	a.start = job
	a.emit(workloadStartedMethod, "running", 1, nil, nil)
}

// finished announces the turn's outcome. job is nil when the process could not
// be waited for, and runErr then says why. A turn that never started announces
// nothing: it never appeared as running either.
func (a *agentAnnouncement) finished(job *Job, runErr error) {
	if a == nil || a.start == nil {
		return
	}
	completedAt := a.start.StartedAt.UnixMilli()
	reason := ""
	switch {
	case runErr != nil:
		reason = runErr.Error()
	case job.TimedOut:
		reason = fmt.Sprintf("timed out after %.0f s", float64(job.DurationMs)/1000)
	case job.ExitCode != 0:
		reason = fmt.Sprintf("exited with code %d", job.ExitCode)
	}
	if job != nil {
		completedAt += job.DurationMs
	}
	if reason == "" {
		a.emit(workloadCompletedMethod, "completed", 2, &completedAt, nil)
		return
	}
	a.emit(workloadErroredMethod, "failed", 2, &completedAt, &reason)
}

func (a *agentAnnouncement) emit(method, state string, seq int64, completedAt *int64, reason *string) {
	startedAt := a.start.StartedAt.UnixMilli()
	info := agentWorkload{
		ID:          a.start.ID,
		Kind:        KindAgent,
		Model:       a.model,
		Engine:      a.engine,
		RunID:       agentRunID,
		State:       state,
		ScheduledOn: a.nodeID,
		CreatedAt:   startedAt,
		StartedAt:   &startedAt,
		CompletedAt: completedAt,
		Error:       reason,
		Seq:         seq,
	}
	if err := a.codec.Notify(method, map[string]agentWorkload{"workloadInfo": info}); err != nil {
		slog.Warn("announce agent turn failed", "method", method, "job", a.start.ID, "err", err)
	}
}
