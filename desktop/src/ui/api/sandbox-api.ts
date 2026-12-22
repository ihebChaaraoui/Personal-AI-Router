// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Sandbox API — this node's OpenShell agent-job policy and job env vars, plus
 * a read-only fan-out of cluster peers' policies. All calls relay through the
 * broker to the local nvpair-sandbox worker; peer reads are pin-gated mTLS.
 */
import type { PreloadServiceTransport as ServiceTransport } from '@/shared/types/service-bridge'
import type {
    SandboxClusterPolicies,
    SandboxDefaultPolicy,
    SandboxEnvReceipt,
    SandboxEnvSnapshot,
    SandboxInference,
    SandboxJob,
    SandboxPeerTarget,
    SandboxPolicy,
    SandboxPolicyEngine,
    SandboxPolicyReceipt,
    SandboxRuntimeStatus,
    SandboxSettings,
    SandboxSettingsReceipt,
    SandboxSetupReceipt,
    SandboxSetupStatus
} from '@/shared/types/sandbox'

export interface ISandboxApi {
    /** Read the policy governing one scope: `engine` selects that provider's
     * override (or the inherited base); omitted reads the base policy. */
    getPolicy(engine?: SandboxPolicyEngine | ''): Promise<SandboxPolicy>
    /** Replace a policy (validated + atomic on the service side). With an
     * `engine` this writes that engine's override, never the base policy. */
    setPolicy(policy: string, engine?: SandboxPolicyEngine | ''): Promise<SandboxPolicyReceipt>
    /** Read this node's job env vars (non-secret; injected as `--env` flags). */
    getEnv(): Promise<SandboxEnvSnapshot>
    /** Replace this node's job env vars (validated + atomic). */
    setEnv(env: Record<string, string>): Promise<SandboxEnvReceipt>
    /** Read this node's policy plus every given cluster peer's, best-effort. */
    getClusterPolicies(peers: SandboxPeerTarget[]): Promise<SandboxClusterPolicies>
    /** The starter policy offered when this node has no policy configured. */
    getDefaultPolicy(): Promise<SandboxDefaultPolicy>
    /** This node's sandbox switches (global + per-engine) and NemoClaw inference
     * selection. An engine absent from `engines` is enabled. */
    getSettings(): Promise<SandboxSettings>
    /** Replace the switches and selection; both are handed to NemoClaw. */
    setSettings(
        enabled: boolean,
        internetAccess: boolean,
        inference: SandboxInference,
        engines: Record<string, boolean>
    ): Promise<SandboxSettingsReceipt>
    /** Probe this node's sandbox runtime (Podman/OpenShell/NemoClaw). */
    getRuntime(): Promise<SandboxRuntimeStatus>
    /** Start the user-level install of a missing runtime; root steps are
     * reported back through the setup status instead of being run silently. */
    setupRuntime(): Promise<SandboxSetupReceipt>
    /** Authorize the flow's pending root steps through the desktop's
     * administrator prompt and resume the setup. Rejects when nothing is
     * pending or the authorization is dismissed. */
    elevateRuntime(): Promise<SandboxSetupReceipt>
    /** Progress of the running (or last) setup flow. */
    getSetupStatus(): Promise<SandboxSetupStatus>
    /** Run one NemoClaw agent turn inside the registered sandbox. Same
     * enable gates as command jobs; the prompt is never stored on the job. */
    runAgent(
        prompt: string,
        opts?: { timeoutSeconds?: number; engine?: SandboxPolicyEngine | '' }
    ): Promise<SandboxJob>
}

export function createSandboxApi(transport: ServiceTransport): ISandboxApi {
    return {
        getPolicy: engine => transport.invoke('sandbox:get-policy', { engine }),
        setPolicy: (policy, engine) => transport.invoke('sandbox:set-policy', { policy, engine }),
        getEnv: () => transport.invoke('sandbox:get-env'),
        setEnv: env => transport.invoke('sandbox:set-env', { env }),
        getClusterPolicies: peers => transport.invoke('sandbox:get-cluster-policies', { peers }),
        getDefaultPolicy: () => transport.invoke('sandbox:get-default-policy'),
        getSettings: () => transport.invoke('sandbox:get-settings'),
        setSettings: (enabled, internetAccess, inference, engines) =>
            transport.invoke('sandbox:set-settings', {
                enabled,
                internetAccess,
                inference,
                engines
            }),
        getRuntime: () => transport.invoke('sandbox:get-runtime'),
        setupRuntime: () => transport.invoke('sandbox:setup-runtime'),
        elevateRuntime: () => transport.invoke('sandbox:elevate-runtime'),
        getSetupStatus: () => transport.invoke('sandbox:get-setup-status'),
        runAgent: (prompt, opts) =>
            transport.invoke('sandbox:run-agent', {
                prompt,
                ...(opts?.timeoutSeconds !== undefined
                    ? { timeoutSeconds: opts.timeoutSeconds }
                    : {}),
                ...(opts?.engine ? { engine: opts.engine } : {})
            })
    }
}
