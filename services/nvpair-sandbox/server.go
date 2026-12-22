// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// server.go is the surface PAIR relays:
//   sandbox:policy-get   - this node's policy + digest; optional engine scopes
//     the read to that engine's governing policy (override or inherited base)
//   sandbox:policy-set   - replace a policy (validated, atomic); optional
//     engine writes that engine's override instead of the base policy
//   sandbox:policy-default - the starter policy offered when no policy exists
//   sandbox:env-get      - this node's job env vars (non-secret)
//   sandbox:env-set      - replace this node's job env vars (validated, atomic)
//   sandbox:settings-get - the sandbox on/off switch (global and per-engine),
//     internet access, and NemoClaw inference
//   sandbox:settings-set - replace that configuration; the inference selection
//     and internet access are handed to NemoClaw (best-effort, reported back)
//   sandbox:job-run      - run one job inside a sandbox under the governing
//     policy for its optional engine; refused while the sandbox is disabled
//     globally or for that engine
//   sandbox:agent-run    - run one NemoClaw agent turn in the registered
//     sandbox; same enable gates as job-run, and the prompt is never stored
//     on the job record
//   sandbox:job-list     - recent jobs, newest last
//   sandbox:runtime-get  - probe this node's sandbox runtime (Podman,
//     OpenShell, NemoClaw): overall state plus per-component health
//   sandbox:setup-run    - start the user-level install of a missing runtime;
//     root steps are handed to the operator as a copy-ready list, never run
//     silently
//   sandbox:setup-elevate - run that pending root list through pkexec's
//     graphical authorization prompt, then resume the setup
//   sandbox:setup-status - progress of the running (or last) setup flow
//   sandbox:policies     - this node plus every reachable peer's policy; an
//     optional peers[] param overrides the static --peer fan-out
//
// Unknown methods are refused with -32601. There is no generic "run anything"
// escape hatch beyond the explicit job-run.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"

	"nvpair-shared/applog"
	"nvpair-shared/jsonrpc"
)

// Server holds node state and the peer fan-out configuration.
type Server struct {
	NodeID     string
	PolicyPath string
	Limits     Limits
	Runner     *Runner
	Env        *EnvStore
	Settings   *SettingsStore
	Peers      []Peer

	// ApplyInference hands a provider/model selection to NemoClaw. Injected so
	// tests can observe it and main.go can own the CLI path.
	ApplyInference func(context.Context, Inference) error
	// ApplyInternetAccess merges NemoClaw's public-egress preset into the
	// sandbox. Injected for the same reason as ApplyInference.
	ApplyInternetAccess func(context.Context, Inference) error
	// RemoveInternetAccess revokes that preset when the switch is turned off.
	RemoveInternetAccess func(context.Context, Inference) error
	// NemoClawAvailable reports whether NemoClaw resolves, for the settings read.
	NemoClawAvailable func() bool
	// DetectRuntime probes the node's sandbox runtime for the panel. Injected
	// for the same reason as the apply hooks: tests stub the whole probe.
	DetectRuntime func(context.Context) RuntimeStatus
	// SetupRun starts the runtime install flow; SetupStatus reads its progress.
	SetupRun    func(context.Context) error
	SetupStatus func() SetupStatus
	// SetupElevate authorizes the flow's pending root commands and resumes it.
	SetupElevate func(context.Context) error
	// OnEnabled runs after a settings write turns the sandbox on, so the host
	// can install a missing runtime without waiting for the next service start.
	// It runs off the request path; the write is already answered.
	OnEnabled func()

	// ClientFor resolves the transport for a peer. It returns an error when the
	// peer is not a trusted cluster member, so an unpaired node is never dialed.
	ClientFor func(Peer) (*http.Client, error)
	// RequireTLSPeers refuses peer URLs that are not https. Set whenever the
	// transport is the pinned cluster pool: an http:// URL would otherwise be
	// dialed in plaintext with the pinned client and reported as that member's
	// policy.
	RequireTLSPeers bool
	// PeerTimeout bounds each peer read.
	PeerTimeout time.Duration

	mu   sync.Mutex
	jobs []*Job
	// inflight counts the requests being handled, so shutdown can let them
	// settle (and their children be reaped) before the worker exits.
	inflight sync.WaitGroup
	// readiness is what this node last reported as sandbox:readiness.
	readiness readiness
}

// Serve reads requests until the transport closes.
func (s *Server) Serve(ctx context.Context, codec *jsonrpc.Codec) error {
	s.attachReadiness(codec)
	for {
		msg, err := codec.Read()
		if err != nil {
			var decodeErr *jsonrpc.DecodeError
			if errors.As(err, &decodeErr) {
				continue
			}
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}
		if msg.Method == applog.SetLevelMethod && msg.IsNotification() {
			// The broker fans log/set-level out as a notification: no id, no
			// reply, but the level still applies.
			if _, err := applog.HandleSetLevelParams(msg.Params); err != nil {
				slog.Warn("log/set-level rejected", "err", err)
			}
			continue
		}
		if !msg.IsRequest() {
			continue
		}
		s.inflight.Add(1)
		go func() {
			defer s.inflight.Done()
			s.handle(ctx, codec, msg)
		}()
	}
}

// Drain waits up to timeout for the requests being handled to finish and
// reports whether they all did. Shutdown cancels their context first, so a
// running job's process group is killed and its handler returns promptly.
func (s *Server) Drain(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (s *Server) handle(ctx context.Context, codec *jsonrpc.Codec, msg *jsonrpc.Message) {
	switch msg.Method {
	case "sandbox:policy-get":
		var p EngineParam
		if bad := optionalEngine(msg, &p); bad != "" {
			codec.RespondError(msg.ID, -32602, bad)
			return
		}
		raw, sum, _, source, err := LoadPolicyForEngine(s.PolicyPath, p.Engine)
		if err != nil {
			codec.RespondError(msg.ID, -32000, "no policy configured: "+err.Error())
			return
		}
		codec.Respond(msg.ID, map[string]any{
			"nodeId": s.NodeID,
			"sha256": sum,
			"policy": string(raw),
			"engine": p.Engine,
			"source": source,
		})

	case "sandbox:policy-set":
		var p struct {
			Policy string `json:"policy"`
			Engine string `json:"engine,omitempty"`
		}
		if err := unmarshalParams(msg, &p); err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		if bad := checkEngine(p.Engine); bad != "" {
			codec.RespondError(msg.ID, -32602, bad)
			return
		}
		// A write names the file it owns: an engine scope always targets that
		// engine's override (created on first write), never the base policy.
		// ResolvePolicyPath is the read-side question "which file governs",
		// which for a not-yet-written override is the base — wrong here.
		path := s.PolicyPath
		if p.Engine != "" {
			path = EnginePolicyPath(s.PolicyPath, p.Engine)
		}
		sum, err := SavePolicy(path, []byte(p.Policy))
		if err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		source := SourceDefault
		if p.Engine != "" {
			source = SourceEngine
		}
		codec.Respond(msg.ID, map[string]any{"nodeId": s.NodeID, "sha256": sum, "engine": p.Engine, "source": source})

	case "sandbox:policy-default":
		codec.Respond(msg.ID, map[string]any{
			"nodeId": s.NodeID,
			"policy": DefaultPolicy,
			"sha256": PolicySHA([]byte(DefaultPolicy)),
		})

	case "sandbox:settings-get":
		if s.Settings == nil {
			codec.RespondError(msg.ID, -32603, "settings store not configured")
			return
		}
		cur := s.Settings.Get()
		codec.Respond(msg.ID, map[string]any{
			"nodeId":            s.NodeID,
			"enabled":           cur.Enabled,
			"internetAccess":    cur.InternetAccess,
			"inference":         cur.Inference,
			"engines":           cur.Engines,
			"installApproved":   cur.InstallApproved,
			"nemoclawAvailable": s.nemoClawAvailable(),
		})

	case "sandbox:settings-set":
		if s.Settings == nil {
			codec.RespondError(msg.ID, -32603, "settings store not configured")
			return
		}
		var p struct {
			Enabled        bool            `json:"enabled"`
			InternetAccess bool            `json:"internetAccess"`
			Inference      Inference       `json:"inference"`
			Engines        map[string]bool `json:"engines"`
			// InstallApproved is optional: absent keeps the stored approval,
			// so a panel write that predates it never withdraws one.
			InstallApproved *bool `json:"installApproved"`
		}
		if err := unmarshalParams(msg, &p); err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		// One step, so two concurrent writes that both turn the switch on do
		// not both see it off and start the install twice.
		previous, next, err := s.Settings.Modify(func(current Settings) Settings {
			approved := current.InstallApproved
			if p.InstallApproved != nil {
				approved = *p.InstallApproved
			}
			return Settings{
				Enabled:         p.Enabled,
				InternetAccess:  p.InternetAccess,
				Inference:       p.Inference,
				Engines:         p.Engines,
				InstallApproved: approved,
			}
		})
		if err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		// Configuration is persisted first, then handed to NemoClaw. A missing
		// or failing CLI is reported in the receipt instead of rejecting the
		// write: the operator's choice is not lost, and the panel can say why it
		// has not taken effect yet.
		applied, applyErr := false, ""
		if next.Enabled && next.Inference.Configured() && s.ApplyInference != nil {
			actx, cancel := context.WithTimeout(ctx, nemoclawApplyTimeout)
			err := s.ApplyInference(actx, next.Inference)
			cancel()
			if err != nil {
				applyErr = err.Error()
			} else {
				applied = true
			}
		}
		// The switch is authoritative in both directions: on merges the preset,
		// off removes it so an already-browsing sandbox actually goes offline.
		internetApplied, internetErr := false, ""
		var internetFn func(context.Context, Inference) error
		switch {
		case next.Enabled && next.InternetAccess:
			internetFn = s.ApplyInternetAccess
		case next.Enabled:
			internetFn = s.RemoveInternetAccess
		}
		if internetFn != nil {
			actx, cancel := context.WithTimeout(ctx, nemoclawApplyTimeout)
			err := internetFn(actx, next.Inference)
			cancel()
			if err != nil {
				internetErr = err.Error()
			} else {
				internetApplied = true
			}
		}
		result := map[string]any{
			"nodeId":            s.NodeID,
			"enabled":           next.Enabled,
			"internetAccess":    next.InternetAccess,
			"inference":         next.Inference,
			"engines":           next.Engines,
			"installApproved":   next.InstallApproved,
			"nemoclawAvailable": s.nemoClawAvailable(),
			"applied":           applied,
			"internetApplied":   internetApplied,
		}
		if applyErr != "" {
			result["applyError"] = applyErr
		}
		if internetErr != "" {
			result["internetApplyError"] = internetErr
		}
		codec.Respond(msg.ID, result)
		// Detection and installation take longer than a settings write should;
		// the answer is already sent, so the operator's turn-on keeps installing
		// in the background (and still stops for root-only steps).
		if next.Enabled && (!previous.Enabled || (next.InstallApproved && !previous.InstallApproved)) && s.OnEnabled != nil {
			go s.OnEnabled()
		}
		// The switch is half of readiness: turning it off withdraws the node at
		// once, turning it on counts once a detection finds the runtime Ready.
		s.reportReadiness()

	case "sandbox:runtime-get":
		if s.DetectRuntime == nil {
			codec.RespondError(msg.ID, -32603, "runtime detector not configured")
			return
		}
		rt := s.DetectRuntime(ctx)
		// The contract is a list: a refusal that probed nothing is [], not null.
		components := rt.Components
		if components == nil {
			components = []RuntimeComponent{}
		}
		codec.Respond(msg.ID, map[string]any{
			"nodeId":     s.NodeID,
			"state":      rt.State,
			"components": components,
		})

	case "sandbox:setup-run":
		if s.SetupRun == nil {
			codec.RespondError(msg.ID, -32603, "setup flow not configured")
			return
		}
		// The click is the operator's approval: from now on the worker installs
		// and repairs the runtime on its own.
		s.approveInstall()
		if err := s.SetupRun(ctx); err != nil {
			codec.RespondError(msg.ID, -32000, err.Error())
			return
		}
		codec.Respond(msg.ID, map[string]any{"nodeId": s.NodeID, "started": true})

	case "sandbox:setup-elevate":
		if s.SetupElevate == nil {
			codec.RespondError(msg.ID, -32603, "setup flow not configured")
			return
		}
		s.approveInstall()
		if err := s.SetupElevate(ctx); err != nil {
			codec.RespondError(msg.ID, -32000, err.Error())
			return
		}
		codec.Respond(msg.ID, map[string]any{"nodeId": s.NodeID, "started": true})

	case "sandbox:setup-status":
		if s.SetupStatus == nil {
			codec.RespondError(msg.ID, -32603, "setup flow not configured")
			return
		}
		codec.Respond(msg.ID, map[string]any{
			"nodeId": s.NodeID,
			"setup":  s.SetupStatus(),
		})

	case "sandbox:env-get":
		if s.Env == nil {
			codec.Respond(msg.ID, map[string]any{"nodeId": s.NodeID, "env": map[string]string{}})
			return
		}
		codec.Respond(msg.ID, map[string]any{"nodeId": s.NodeID, "env": s.Env.All()})

	case "sandbox:env-set":
		if s.Env == nil {
			codec.RespondError(msg.ID, -32603, "env store not configured")
			return
		}
		var p struct {
			Env map[string]string `json:"env"`
		}
		if err := unmarshalParams(msg, &p); err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		if err := s.Env.Replace(p.Env); err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		codec.Respond(msg.ID, map[string]any{"nodeId": s.NodeID, "count": len(p.Env)})

	case "sandbox:job-run":
		if s.Settings != nil && !s.Settings.Get().Enabled {
			codec.RespondError(msg.ID, -32000, "sandbox is disabled on this node")
			return
		}
		var p struct {
			Command        string `json:"command"`
			TimeoutSeconds int    `json:"timeoutSeconds"`
			Engine         string `json:"engine,omitempty"`
		}
		if err := unmarshalParams(msg, &p); err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		if bad := checkEngine(p.Engine); bad != "" {
			codec.RespondError(msg.ID, -32602, bad)
			return
		}
		// Per-engine gate: the operator's provider switch is checked once the
		// scope is known to be a valid engine name, so a typo still fails with
		// the validation message rather than a misleading "disabled".
		if s.Settings != nil && !s.Settings.Get().EngineEnabled(p.Engine) {
			codec.RespondError(msg.ID, -32000, fmt.Sprintf("sandbox is disabled for engine %q on this node", p.Engine))
			return
		}
		if s.Runner == nil {
			codec.RespondError(msg.ID, -32603, "runner not configured")
			return
		}
		job, err := s.Runner.Run(ctx, p.Command, p.TimeoutSeconds, p.Engine)
		if err != nil {
			codec.RespondError(msg.ID, -32000, err.Error())
			return
		}
		s.recordJob(job)
		codec.Respond(msg.ID, job)

	case "sandbox:agent-run":
		// Same hard gates as job-run, in the same order: a disabled node or a
		// disabled engine refuses agent turns too.
		if s.Settings != nil && !s.Settings.Get().Enabled {
			codec.RespondError(msg.ID, -32000, "sandbox is disabled on this node")
			return
		}
		var p struct {
			Prompt         string `json:"prompt"`
			TimeoutSeconds int    `json:"timeoutSeconds"`
			Engine         string `json:"engine,omitempty"`
		}
		if err := unmarshalParams(msg, &p); err != nil {
			codec.RespondError(msg.ID, -32602, err.Error())
			return
		}
		if bad := checkEngine(p.Engine); bad != "" {
			codec.RespondError(msg.ID, -32602, bad)
			return
		}
		if s.Settings != nil && !s.Settings.Get().EngineEnabled(p.Engine) {
			codec.RespondError(msg.ID, -32000, fmt.Sprintf("sandbox is disabled for engine %q on this node", p.Engine))
			return
		}
		if s.Runner == nil {
			codec.RespondError(msg.ID, -32603, "runner not configured")
			return
		}
		// The turn is announced to the Jobs view from the moment its process
		// starts; a turn refused before that never appears there.
		announce := s.newAgentAnnouncement(codec)
		job, err := s.Runner.RunAgent(ctx, p.Prompt, p.TimeoutSeconds, p.Engine, announce.started)
		announce.finished(job, err)
		if err != nil {
			// RunAgent errors are operational (missing CLI, no policy) and never
			// echo the prompt, so they can be surfaced verbatim.
			codec.RespondError(msg.ID, -32000, err.Error())
			return
		}
		s.recordJob(job)
		codec.Respond(msg.ID, job)

	case "sandbox:job-list":
		s.mu.Lock()
		out := make([]*Job, len(s.jobs))
		copy(out, s.jobs)
		s.mu.Unlock()
		codec.Respond(msg.ID, map[string]any{"jobs": out})

	case "sandbox:policies":
		var p struct {
			Peers []struct {
				NodeID string `json:"nodeId"`
				URL    string `json:"url"`
			} `json:"peers"`
		}
		if len(msg.Params) != 0 {
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				codec.RespondError(msg.ID, -32602, "invalid params: "+err.Error())
				return
			}
		}
		peers := make([]Peer, 0, len(p.Peers))
		for _, rp := range p.Peers {
			if rp.NodeID == "" || rp.URL == "" {
				codec.RespondError(msg.ID, -32602, "each peer needs nodeId and url")
				return
			}
			if _, err := url.Parse(rp.URL); err != nil {
				codec.RespondError(msg.ID, -32602, fmt.Sprintf("peer %q: %v", rp.NodeID, err))
				return
			}
			peers = append(peers, Peer{ID: rp.NodeID, URL: rp.URL})
		}
		codec.Respond(msg.ID, s.policies(ctx, peers))

	default:
		if msg.Method == applog.SetLevelMethod {
			// Broker-wide log-level fan-out. Notifications get no response;
			// an id-bearing request is answered with the resolved level.
			resolved, err := applog.HandleSetLevelParams(msg.Params)
			if msg.ID == nil {
				return
			}
			if err != nil {
				codec.RespondError(msg.ID, -32602, err.Error())
				return
			}
			codec.Respond(msg.ID, map[string]any{"level": resolved})
			return
		}
		codec.RespondError(msg.ID, -32601, "method not found: "+msg.Method)
	}
}

// policies returns this node's policy plus a best-effort read of each peer. A
// request-supplied peer list overrides the static --peer configuration (used by
// the desktop, which learns cluster members itself). A dead or unpinned peer
// appears as reachable:false; it never fails the call.
func (s *Server) policies(ctx context.Context, override []Peer) map[string]any {
	peers := s.Peers
	if len(override) > 0 {
		peers = override
	}
	out := map[string]any{"nodeId": s.NodeID}
	if raw, sum, err := LoadPolicy(s.PolicyPath); err == nil {
		out["local"] = map[string]any{
			"nodeId": s.NodeID, "sha256": sum, "policy": string(raw), "reachable": true,
		}
	} else {
		out["local"] = map[string]any{
			"nodeId": s.NodeID, "reachable": false, "error": err.Error(),
		}
	}

	results := make([]RemotePolicy, len(peers))
	var wg sync.WaitGroup
	for i, peer := range peers {
		wg.Add(1)
		go func(i int, peer Peer) {
			defer wg.Done()
			var client *http.Client
			var clientErr error
			if s.ClientFor != nil {
				client, clientErr = s.ClientFor(peer)
			} else {
				clientErr = errors.New("no peer transport configured")
			}
			if clientErr != nil {
				results[i] = RemotePolicy{
					NodeID: peer.ID, URL: peer.URL, Reachable: false, Error: clientErr.Error(),
				}
				return
			}
			if s.RequireTLSPeers && !isHTTPSURL(peer.URL) {
				results[i] = RemotePolicy{
					NodeID: peer.ID, URL: peer.URL, Reachable: false,
					Error: "peer URL must use https: cluster peers are read over pinned mutual TLS",
				}
				return
			}
			pctx, cancel := context.WithTimeout(ctx, s.peerTimeout())
			defer cancel()
			results[i] = FetchPeerPolicy(pctx, client, peer)
		}(i, peer)
	}
	wg.Wait()
	out["peers"] = results
	if len(peers) == 0 {
		out["reason"] = "no cluster peers configured"
	}
	return out
}

// approveInstall records the operator's install approval. A failed write does
// not stop the flow the operator just asked for; it only means the next worker
// start waits for another click.
func (s *Server) approveInstall() {
	if s.Settings == nil {
		return
	}
	if err := s.Settings.Approve(); err != nil {
		slog.Warn("sandbox install approval not saved", "err", err)
	}
}

func isHTTPSURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https"
}

func (s *Server) nemoClawAvailable() bool {
	if s.NemoClawAvailable == nil {
		return false
	}
	return s.NemoClawAvailable()
}

func (s *Server) peerTimeout() time.Duration {
	if s.PeerTimeout > 0 {
		return s.PeerTimeout
	}
	return 5 * time.Second
}

func (s *Server) recordJob(job *Job) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.jobs = append(s.jobs, job)
	if len(s.jobs) > maxJobsKept {
		s.jobs = s.jobs[len(s.jobs)-maxJobsKept:]
	}
}

// PolicyHandler serves GET /v1/policy for peers. The caller wraps it with the
// pin check, so this function only has to render current state.
func (s *Server) PolicyHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != peerPolicyPath {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		raw, sum, err := LoadPolicy(s.PolicyPath)
		if err != nil {
			http.Error(w, "no policy configured", http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(PolicySnapshot{
			NodeID: s.NodeID,
			SHA256: sum,
			Policy: string(raw),
		})
	})
}

func unmarshalParams(msg *jsonrpc.Message, dst any) error {
	if len(msg.Params) == 0 {
		return fmt.Errorf("missing params")
	}
	if err := json.Unmarshal(msg.Params, dst); err != nil {
		return fmt.Errorf("invalid params: %w", err)
	}
	return nil
}

// EngineParam is the optional engine scope shared by the policy and job-run
// requests. An empty engine means the node's base policy.
type EngineParam struct {
	Engine string `json:"engine,omitempty"`
}

// checkEngine returns a client error message for a malformed engine scope,
// or "" when the scope is absent or valid.
func checkEngine(engine string) string {
	if engine == "" {
		return ""
	}
	if err := ValidateEngineName(engine); err != nil {
		return err.Error()
	}
	return ""
}

// optionalEngine decodes an engine-only params object; absent or empty params
// mean the base scope. It returns a client error message, or "" when fine.
func optionalEngine(msg *jsonrpc.Message, dst *EngineParam) string {
	if len(msg.Params) == 0 {
		return ""
	}
	if err := json.Unmarshal(msg.Params, dst); err != nil {
		return "invalid params: " + err.Error()
	}
	return checkEngine(dst.Engine)
}
