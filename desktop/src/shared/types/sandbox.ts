// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Wire shapes for the nvpair-sandbox JSON-RPC surface (broker-relayed
 * `sandbox:*` methods). Mirrors services/nvpair-sandbox/server.go and peer.go.
 */

/** Canonical engine slugs an agent job can be scoped to (nvpair-sandbox
 * validates `^[a-z][a-z0-9]{0,31}$`; these are the engines PAIR knows). */
export const SandboxPolicyEngines = ['ollama', 'lmstudio', 'llamacpp', 'colibri'] as const
export type SandboxPolicyEngine = (typeof SandboxPolicyEngines)[number]

/** Request scope for policy reads/writes: an omitted engine is the base policy. */
export interface SandboxPolicyScope {
    engine?: SandboxPolicyEngine | ''
}

/**
 * The provider and model NemoClaw's sandbox should use for agent turns — the
 * sandbox counterpart of the provider chosen for the AI route. `sandbox` names
 * the NemoClaw sandbox the selection is applied to (`nemoclaw` by default).
 */
export interface SandboxInference {
    provider: string
    model: string
    sandbox: string
}

/**
 * This node's sandbox switchboard: whether it accepts sandbox jobs, whether the
 * NemoClaw sandbox may browse the public internet, the inference selection, and
 * the per-provider switches. An engine absent from `engines` is enabled; the
 * global `enabled` dominates every engine flag. `nemoclawAvailable` is false
 * when the CLI is not installed on the node, so a saved selection cannot be
 * applied. `installApproved` records that the operator started the runtime
 * install once (`sandbox:setup-run` / `setup-elevate`); until then the worker
 * never starts the install on its own.
 */
export interface SandboxSettings {
    nodeId: string
    enabled: boolean
    internetAccess: boolean
    inference: SandboxInference
    engines: Record<string, boolean>
    nemoclawAvailable: boolean
    installApproved: boolean
}

/**
 * Acknowledgement of a settings write. `applied` says the inference selection
 * reached NemoClaw and `internetApplied` says the internet switch did (preset
 * merged when on, removed when off); each error explains a failure without
 * losing the write.
 */
export interface SandboxSettingsReceipt extends SandboxSettings {
    applied: boolean
    applyError?: string
    internetApplied: boolean
    internetApplyError?: string
}

/** The starter policy offered when this node has no policy yet. */
export interface SandboxDefaultPolicy {
    nodeId: string
    policy: string
    sha256: string
}

/** This node's sandbox policy document and its digest. `engine` echoes the
 * requested scope; `source` says whether the engine's own override answered
 * or the base policy was inherited. */
export interface SandboxPolicy {
    nodeId: string
    sha256: string
    /** The OpenShell policy YAML, verbatim. */
    policy: string
    engine?: string
    source?: 'engine' | 'default'
}

/** Acknowledgement of a policy replace: the digest of what was persisted. */
export interface SandboxPolicyReceipt {
    nodeId: string
    sha256: string
    engine?: string
    source?: 'engine' | 'default'
}

/** This node's job env vars (non-secret; injected as `openshell --env` flags). */
export interface SandboxEnvSnapshot {
    nodeId: string
    env: Record<string, string>
}

/** Acknowledgement of an env replace. */
export interface SandboxEnvReceipt {
    nodeId: string
    count: number
}

/** One cluster peer to read a policy from, as advertised by discovery. */
export interface SandboxPeerTarget {
    nodeId: string
    url: string
}

/**
 * One node's policy as seen over the peer fan-out. The digest-mismatch and
 * transport failures surface as `reachable: false` + `error`, never as a
 * failed call. Optional fields mirror Go's omitempty.
 */
export interface SandboxRemotePolicy {
    nodeId: string
    url?: string
    sha256?: string
    policy?: string
    reachable: boolean
    error?: string
}

/** Overall health of the host's agent sandbox runtime (Podman + OpenShell +
 * NemoClaw). `not-installed` offers the app's install flow, `installed-broken`
 * names what to repair, `unsupported-os` means neither applies. */
export type SandboxRuntimeState = 'ready' | 'not-installed' | 'installed-broken' | 'unsupported-os'

/** One probed component of the runtime. `installable` is false when the gap
 * needs root (the panel then hands the operator the command instead). */
export interface SandboxRuntimeComponent {
    name: string
    present: boolean
    healthy: boolean
    installable: boolean
    reason?: string
}

/** Answer of `sandbox:runtime-get`: the aggregate state plus each component. */
export interface SandboxRuntimeStatus {
    nodeId: string
    state: SandboxRuntimeState
    components: SandboxRuntimeComponent[]
}

export type SandboxSetupStepStatus =
    | 'pending'
    | 'running'
    | 'succeeded'
    | 'failed'
    | 'skipped'
    | 'needs-user'

/** One step of the auto-install flow, in run order: `system-packages`,
 * `podman-socket`, `gateway-address`, `snap-openshell`, `node`, `nemoclaw`,
 * `onboard`, `verify`. */
export interface SandboxSetupStep {
    name: string
    status: SandboxSetupStepStatus
    detail?: string
}

/** Progress of the setup flow. `state` is what verification detected at the
 * end and `error` explains every stop, a failed step included. `sudoCommands`
 * is the operator's copy block when the flow stopped on a root step; finish
 * them and start the setup again to resume. `rebootRequired` means an
 * image-based package install landed and the host must reboot before the flow
 * can continue; the worker resumes it at its next start. */
export interface SandboxSetupStatus {
    nodeId: string
    running: boolean
    finished: boolean
    state?: string
    error?: string
    steps: SandboxSetupStep[]
    sudoCommands: string[]
    rebootRequired: boolean
}

/** Acknowledgement of `sandbox:setup-run`. */
export interface SandboxSetupReceipt {
    nodeId: string
    started: boolean
}

/**
 * One sandboxed execution as reported by `sandbox:agent-run` (and the job
 * list). Mirrors the Go Job: `kind` is "command" or "agent"; an agent job
 * never carries its prompt, so `command` stays empty there. Times are RFC3339
 * as emitted by encoding/json.
 */
export interface SandboxJob {
    id: string
    kind?: string
    command: string
    engine?: string
    exitCode: number
    stdout: string
    stderr: string
    truncated: boolean
    timedOut: boolean
    durationMs: number
    sandboxId?: string
    startedAt: string
}

/** Result of `sandbox:policies`: this node plus every requested peer. */
export interface SandboxClusterPolicies {
    nodeId: string
    local: SandboxRemotePolicy
    peers: SandboxRemotePolicy[]
    /** Present when the peer list was empty — explains the empty fan-out. */
    reason?: string
}
