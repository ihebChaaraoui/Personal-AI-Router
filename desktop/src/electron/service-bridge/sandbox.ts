// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type {
    SandboxClusterPolicies,
    SandboxDefaultPolicy,
    SandboxEnvReceipt,
    SandboxEnvSnapshot,
    SandboxInference,
    SandboxJob,
    SandboxPolicy,
    SandboxPolicyReceipt,
    SandboxRemotePolicy,
    SandboxRuntimeComponent,
    SandboxRuntimeState,
    SandboxRuntimeStatus,
    SandboxSettings,
    SandboxSettingsReceipt,
    SandboxSetupReceipt,
    SandboxSetupStatus,
    SandboxSetupStep,
    SandboxSetupStepStatus
} from '@/shared/types/sandbox'
import type { JsonObject, JsonValue } from './json-rpc-subprocess'

function object(value: JsonValue | undefined): JsonObject {
    if (!value || typeof value !== 'object' || Array.isArray(value))
        throw new Error('Invalid sandbox response.')
    return value
}
function text(value: JsonValue | undefined): string {
    return typeof value === 'string' ? value : ''
}
function number(value: JsonValue | undefined): number {
    if (typeof value !== 'number' || !Number.isSafeInteger(value) || value < 0)
        throw new Error('Invalid sandbox response.')
    return value
}

function policyScopeFields(row: JsonObject): Pick<SandboxPolicy, 'engine' | 'source'> {
    const engine = text(row.engine)
    const source = row.source === 'engine' || row.source === 'default' ? row.source : undefined
    return {
        ...(engine ? { engine } : {}),
        ...(source ? { source } : {})
    }
}

function bool(value: JsonValue | undefined): boolean {
    if (typeof value !== 'boolean') throw new Error('Invalid sandbox response.')
    return value
}

function inference(value: JsonValue | undefined): SandboxInference {
    const row = object(value)
    return { provider: text(row.provider), model: text(row.model), sandbox: text(row.sandbox) }
}

function engines(value: JsonValue | undefined): Record<string, boolean> {
    if (value === undefined) return {}
    const row = object(value)
    const out: Record<string, boolean> = {}
    for (const [key, entry] of Object.entries(row)) {
        if (key) out[key] = bool(entry)
    }
    return out
}

function remotePolicy(value: JsonValue | undefined): SandboxRemotePolicy {
    const row = object(value)
    if (typeof row.reachable !== 'boolean') throw new Error('Invalid sandbox response.')
    return {
        nodeId: text(row.nodeId),
        reachable: row.reachable,
        ...(row.url !== undefined ? { url: text(row.url) } : {}),
        ...(row.sha256 !== undefined ? { sha256: text(row.sha256) } : {}),
        ...(row.policy !== undefined ? { policy: text(row.policy) } : {}),
        ...(row.error !== undefined ? { error: text(row.error) } : {})
    }
}

export function parseSandboxPolicy(value: JsonValue | undefined): SandboxPolicy {
    const row = object(value)
    // A saved policy always carries a non-empty document and digest; an empty
    // string here means a malformed response, not "no policy" (that is an
    // error response the caller already distinguishes).
    const policy = text(row.policy)
    const sha256 = text(row.sha256)
    if (!policy || !sha256) throw new Error('Invalid sandbox response.')
    return { nodeId: text(row.nodeId), sha256, policy, ...policyScopeFields(row) }
}

export function parseSandboxPolicyReceipt(value: JsonValue | undefined): SandboxPolicyReceipt {
    const row = object(value)
    const sha256 = text(row.sha256)
    if (!sha256) throw new Error('Invalid sandbox response.')
    return { nodeId: text(row.nodeId), sha256, ...policyScopeFields(row) }
}

export function parseSandboxEnv(value: JsonValue | undefined): SandboxEnvSnapshot {
    const row = object(value)
    const env: Record<string, string> = {}
    if (row.env) for (const [key, entry] of Object.entries(object(row.env))) env[key] = text(entry)
    return { nodeId: text(row.nodeId), env }
}

export function parseSandboxEnvReceipt(value: JsonValue | undefined): SandboxEnvReceipt {
    const row = object(value)
    return { nodeId: text(row.nodeId), count: number(row.count) }
}

export function parseSandboxDefaultPolicy(value: JsonValue | undefined): SandboxDefaultPolicy {
    const row = object(value)
    const policy = text(row.policy)
    const sha256 = text(row.sha256)
    if (!policy || !sha256) throw new Error('Invalid sandbox response.')
    return { nodeId: text(row.nodeId), policy, sha256 }
}
export function parseSandboxSettings(value: JsonValue | undefined): SandboxSettings {
    const row = object(value)
    return {
        nodeId: text(row.nodeId),
        enabled: bool(row.enabled),
        internetAccess: bool(row.internetAccess),
        inference: inference(row.inference),
        engines: engines(row.engines),
        nemoclawAvailable: bool(row.nemoclawAvailable),
        installApproved: bool(row.installApproved)
    }
}

export function parseSandboxSettingsReceipt(value: JsonValue | undefined): SandboxSettingsReceipt {
    const settings = parseSandboxSettings(value)
    const row = object(value)
    return {
        ...settings,
        applied: bool(row.applied),
        internetApplied: bool(row.internetApplied),
        ...(row.applyError !== undefined ? { applyError: text(row.applyError) } : {}),
        ...(row.internetApplyError !== undefined
            ? { internetApplyError: text(row.internetApplyError) }
            : {})
    }
}

export function parseSandboxClusterPolicies(value: JsonValue | undefined): SandboxClusterPolicies {
    const row = object(value)
    const peers: SandboxRemotePolicy[] = []
    if (row.peers) {
        if (!Array.isArray(row.peers)) throw new Error('Invalid sandbox response.')
        for (const peer of row.peers) peers.push(remotePolicy(peer))
    }
    return {
        nodeId: text(row.nodeId),
        local: remotePolicy(row.local),
        peers,
        ...(row.reason !== undefined ? { reason: text(row.reason) } : {})
    }
}

const runtimeStates: SandboxRuntimeState[] = [
    'ready',
    'not-installed',
    'installed-broken',
    'unsupported-os'
]

function runtimeState(value: JsonValue | undefined): SandboxRuntimeState {
    const state = runtimeStates.find(entry => entry === value)
    if (!state) throw new Error('Invalid sandbox response.')
    return state
}

const stepStatuses: SandboxSetupStepStatus[] = [
    'pending',
    'running',
    'succeeded',
    'failed',
    'skipped',
    'needs-user'
]

function stepStatus(value: JsonValue | undefined): SandboxSetupStepStatus {
    const status = stepStatuses.find(entry => entry === value)
    if (!status) throw new Error('Invalid sandbox response.')
    return status
}

function runtimeComponent(value: JsonValue): SandboxRuntimeComponent {
    const row = object(value)
    return {
        name: text(row.name),
        present: bool(row.present),
        healthy: bool(row.healthy),
        installable: bool(row.installable),
        ...(row.reason !== undefined ? { reason: text(row.reason) } : {})
    }
}

export function parseSandboxRuntimeStatus(value: JsonValue | undefined): SandboxRuntimeStatus {
    const row = object(value)
    const components: SandboxRuntimeComponent[] = []
    if (row.components) {
        if (!Array.isArray(row.components)) throw new Error('Invalid sandbox response.')
        for (const component of row.components) components.push(runtimeComponent(component))
    }
    return { nodeId: text(row.nodeId), state: runtimeState(row.state), components }
}

function setupStep(value: JsonValue): SandboxSetupStep {
    const row = object(value)
    return {
        name: text(row.name),
        status: stepStatus(row.status),
        ...(row.detail !== undefined ? { detail: text(row.detail) } : {})
    }
}

export function parseSandboxSetupReceipt(value: JsonValue | undefined): SandboxSetupReceipt {
    const row = object(value)
    return { nodeId: text(row.nodeId), started: bool(row.started) }
}

/** One job record from `sandbox:agent-run`. `id` and `startedAt` are required
 * strings and the bounds are safe integers (exitCode may be the -1 timeout
 * sentinel); anything else is a malformed response, not a partial job. */
export function parseSandboxJob(value: JsonValue | undefined): SandboxJob {
    const row = object(value)
    const id = text(row.id)
    const startedAt = text(row.startedAt)
    if (!id || !startedAt) throw new Error('Invalid sandbox response.')
    const exitCode = signedNumber(row.exitCode)
    const durationMs = number(row.durationMs)
    const kind = text(row.kind)
    const engine = text(row.engine)
    const sandboxId = text(row.sandboxId)
    return {
        id,
        command: text(row.command),
        exitCode,
        stdout: text(row.stdout),
        stderr: text(row.stderr),
        truncated: bool(row.truncated),
        timedOut: bool(row.timedOut),
        durationMs,
        startedAt,
        ...(kind ? { kind } : {}),
        ...(engine ? { engine } : {}),
        ...(sandboxId ? { sandboxId } : {})
    }
}

function signedNumber(value: JsonValue | undefined): number {
    if (typeof value !== 'number' || !Number.isSafeInteger(value))
        throw new Error('Invalid sandbox response.')
    return value
}

export function parseSandboxSetupStatus(value: JsonValue | undefined): SandboxSetupStatus {
    const row = object(value)
    const setup = object(row.setup)
    const steps: SandboxSetupStep[] = []
    if (setup.steps) {
        if (!Array.isArray(setup.steps)) throw new Error('Invalid sandbox response.')
        for (const step of setup.steps) steps.push(setupStep(step))
    }
    const sudoCommands: string[] = []
    if (setup.sudoCommands) {
        if (!Array.isArray(setup.sudoCommands)) throw new Error('Invalid sandbox response.')
        for (const command of setup.sudoCommands) sudoCommands.push(text(command))
    }
    return {
        nodeId: text(row.nodeId),
        running: bool(setup.running),
        finished: bool(setup.finished),
        ...(setup.state !== undefined ? { state: text(setup.state) } : {}),
        ...(setup.error !== undefined ? { error: text(setup.error) } : {}),
        steps,
        sudoCommands,
        // Go omits the flag when false.
        rebootRequired: setup.rebootRequired === undefined ? false : bool(setup.rebootRequired)
    }
}
