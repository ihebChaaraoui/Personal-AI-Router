// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from 'vitest'

const mocks = vi.hoisted(() => ({
    state: {
        getSelfId: vi.fn(() => 'local-node')
    },
    supervisor: {
        callProcess: vi.fn()
    }
}))

vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => mocks.supervisor
}))
vi.mock('@/electron/service-bridge/modular-state', () => ({
    getModularBridgeState: () => mocks.state,
    isUpstreamUnreachableError: () => false,
    parseServiceErrors: () => []
}))
vi.mock('@/electron/service-bridge/model-catalog', () => ({ getEngineHubModels: vi.fn() }))

import { handleServiceBridgeInvoke } from '@/electron/service-bridge/empty-handlers'

const policyDoc = 'version: 1\nfilesystem_policy:\n  read_only: [/usr]\n'
const policyDigest = '295a2ce70addbf9f31fa1d4ed83da189'

/** The broker relays `sandbox:*` to the local worker; assert one relay call. */
function expectRelay(method: string, ...params: unknown[]): void {
    expect(mocks.supervisor.callProcess).toHaveBeenCalledTimes(1)
    expect(mocks.supervisor.callProcess).toHaveBeenCalledWith('broker', method, ...params)
}

describe('sandbox bridge', () => {
    beforeEach(() => {
        vi.clearAllMocks()
    })

    it('reads this node policy through the relay', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            sha256: policyDigest,
            policy: policyDoc
        })

        const snapshot = await handleServiceBridgeInvoke('sandbox:get-policy', undefined)

        expect(snapshot).toEqual({
            nodeId: 'local-node',
            sha256: policyDigest,
            policy: policyDoc
        })
        expectRelay('sandbox:policy-get', undefined)
    })

    it('reads an engine scope and reports where it came from', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            sha256: policyDigest,
            policy: policyDoc,
            engine: 'ollama',
            source: 'default'
        })

        const snapshot = await handleServiceBridgeInvoke('sandbox:get-policy', { engine: 'ollama' })

        expect(snapshot).toEqual({
            nodeId: 'local-node',
            sha256: policyDigest,
            policy: policyDoc,
            engine: 'ollama',
            source: 'default'
        })
        expectRelay('sandbox:policy-get', { engine: 'ollama' })
    })

    it('writes a policy verbatim and keeps the returned digest', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            sha256: policyDigest
        })

        const receipt = await handleServiceBridgeInvoke('sandbox:set-policy', {
            policy: policyDoc
        })

        expect(receipt).toEqual({ nodeId: 'local-node', sha256: policyDigest })
        expectRelay('sandbox:policy-set', { policy: policyDoc })
    })

    it('writes an engine override without touching the base scope', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            sha256: policyDigest,
            engine: 'lmstudio',
            source: 'engine'
        })

        const receipt = await handleServiceBridgeInvoke('sandbox:set-policy', {
            policy: policyDoc,
            engine: 'lmstudio'
        })

        expect(receipt).toEqual({
            nodeId: 'local-node',
            sha256: policyDigest,
            engine: 'lmstudio',
            source: 'engine'
        })
        expectRelay('sandbox:policy-set', { policy: policyDoc, engine: 'lmstudio' })
    })

    it('round-trips job environment variables', async () => {
        mocks.supervisor.callProcess.mockResolvedValueOnce({
            nodeId: 'local-node',
            env: { GREETING: 'hello', MODEL_HOME: '/models' }
        })
        const snapshot = await handleServiceBridgeInvoke('sandbox:get-env', undefined)
        expect(snapshot).toEqual({
            nodeId: 'local-node',
            env: { GREETING: 'hello', MODEL_HOME: '/models' }
        })

        mocks.supervisor.callProcess.mockResolvedValueOnce({ nodeId: 'local-node', count: 2 })
        const receipt = await handleServiceBridgeInvoke('sandbox:set-env', {
            env: { GREETING: 'hello', MODEL_HOME: '/models' }
        })
        expect(receipt).toEqual({ nodeId: 'local-node', count: 2 })
        expect(mocks.supervisor.callProcess).toHaveBeenLastCalledWith('broker', 'sandbox:env-set', {
            env: { GREETING: 'hello', MODEL_HOME: '/models' }
        })
    })

    it('fans policy reads out to the requested cluster peers', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            local: {
                nodeId: 'local-node',
                sha256: policyDigest,
                policy: policyDoc,
                reachable: true
            },
            peers: [
                {
                    nodeId: 'peer-1',
                    url: 'https://10.0.0.2:14324',
                    sha256: policyDigest,
                    policy: policyDoc,
                    reachable: true
                }
            ]
        })

        const result = await handleServiceBridgeInvoke('sandbox:get-cluster-policies', {
            peers: [{ nodeId: 'peer-1', url: 'https://10.0.0.2:14324' }]
        })

        expect(result.local).toEqual({
            nodeId: 'local-node',
            sha256: policyDigest,
            policy: policyDoc,
            reachable: true
        })
        expect(result.peers).toHaveLength(1)
        expect(result.peers[0].reachable).toBe(true)
        expect(result.reason).toBeUndefined()
        expectRelay('sandbox:policies', {
            peers: [{ nodeId: 'peer-1', url: 'https://10.0.0.2:14324' }]
        })
    })

    it('keeps an unreachable peer as data instead of failing the call', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            local: {
                nodeId: 'local-node',
                sha256: policyDigest,
                policy: policyDoc,
                reachable: true
            },
            peers: [
                {
                    nodeId: 'peer-9',
                    url: 'https://10.0.0.9:14324',
                    reachable: false,
                    error: 'no such host'
                }
            ],
            reason: ''
        })

        const result = await handleServiceBridgeInvoke('sandbox:get-cluster-policies', {
            peers: [{ nodeId: 'peer-9', url: 'https://10.0.0.9:14324' }]
        })

        expect(result.peers).toEqual([
            {
                nodeId: 'peer-9',
                url: 'https://10.0.0.9:14324',
                reachable: false,
                error: 'no such host'
            }
        ])
    })

    it('reports why an empty fan-out returned no peers', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            local: { nodeId: 'local-node', reachable: false, error: 'no policy configured' },
            peers: [],
            reason: 'no cluster peers configured'
        })

        const result = await handleServiceBridgeInvoke('sandbox:get-cluster-policies', {
            peers: []
        })

        expect(result.reason).toBe('no cluster peers configured')
        expect(result.local.reachable).toBe(false)
        expect(result.local.error).toBe('no policy configured')
    })

    it('rejects a policy response without a document or digest', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node' })
        await expect(handleServiceBridgeInvoke('sandbox:get-policy', undefined)).rejects.toThrow(
            'Invalid sandbox response.'
        )
    })

    it('rejects a policy write receipt without a digest', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node' })
        await expect(
            handleServiceBridgeInvoke('sandbox:set-policy', { policy: policyDoc })
        ).rejects.toThrow('Invalid sandbox response.')
    })

    it('rejects fan-out results whose peer list is not a list', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            local: { nodeId: 'local-node', reachable: true },
            peers: 'peer-1'
        })
        await expect(
            handleServiceBridgeInvoke('sandbox:get-cluster-policies', { peers: [] })
        ).rejects.toThrow('Invalid sandbox response.')
    })

    it('rejects an env snapshot whose map is not an object', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node', env: 5 })
        await expect(handleServiceBridgeInvoke('sandbox:get-env', undefined)).rejects.toThrow(
            'Invalid sandbox response.'
        )
    })

    it('reads the starter policy offered when none is configured', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            policy: policyDoc,
            sha256: policyDigest
        })

        const starter = await handleServiceBridgeInvoke('sandbox:get-default-policy', undefined)

        expect(starter).toEqual({ nodeId: 'local-node', policy: policyDoc, sha256: policyDigest })
        expectRelay('sandbox:policy-default')
    })

    it('reads the sandbox switches and inference selection', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            enabled: false,
            internetAccess: true,
            inference: { provider: 'ollama-local', model: 'qwen3.5:9b', sandbox: 'nemoclaw' },
            engines: { ollama: false },
            nemoclawAvailable: true,
            installApproved: true
        })

        const settings = await handleServiceBridgeInvoke('sandbox:get-settings', undefined)

        expect(settings).toEqual({
            nodeId: 'local-node',
            enabled: false,
            internetAccess: true,
            inference: { provider: 'ollama-local', model: 'qwen3.5:9b', sandbox: 'nemoclaw' },
            engines: { ollama: false },
            nemoclawAvailable: true,
            installApproved: true
        })
        expectRelay('sandbox:settings-get')
    })

    it('reads an older settings response without engine flags as all-enabled', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            enabled: true,
            internetAccess: true,
            inference: { provider: '', model: '', sandbox: 'nemoclaw' },
            nemoclawAvailable: false,
            installApproved: false
        })

        const settings = await handleServiceBridgeInvoke('sandbox:get-settings', undefined)

        expect(settings.engines).toEqual({})
        expect(settings.installApproved).toBe(false)
    })

    it('rejects a settings response without the install approval', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            enabled: true,
            internetAccess: true,
            inference: { provider: '', model: '', sandbox: 'nemoclaw' },
            nemoclawAvailable: false
        })
        await expect(handleServiceBridgeInvoke('sandbox:get-settings', undefined)).rejects.toThrow(
            'Invalid sandbox response.'
        )
    })

    it('writes the switches plus selection and keeps the apply receipts', async () => {
        const inference = { provider: 'ollama-local', model: 'qwen3.5:9b', sandbox: 'nemoclaw' }
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            enabled: true,
            internetAccess: true,
            inference,
            engines: { ollama: false },
            nemoclawAvailable: false,
            installApproved: true,
            applied: false,
            applyError: 'nemoclaw CLI not found: nemoclaw',
            internetApplied: false,
            internetApplyError: 'nemoclaw CLI not found: nemoclaw'
        })

        const receipt = await handleServiceBridgeInvoke('sandbox:set-settings', {
            enabled: true,
            internetAccess: true,
            inference,
            engines: { ollama: false }
        })

        expect(receipt.applied).toBe(false)
        expect(receipt.applyError).toBe('nemoclaw CLI not found: nemoclaw')
        expect(receipt.internetApplied).toBe(false)
        expect(receipt.internetApplyError).toBe('nemoclaw CLI not found: nemoclaw')
        expect(receipt.nemoclawAvailable).toBe(false)
        expect(receipt.installApproved).toBe(true)
        expect(receipt.engines).toEqual({ ollama: false })
        expectRelay(
            'sandbox:settings-set',
            {
                enabled: true,
                internetAccess: true,
                inference,
                engines: { ollama: false }
            },
            90_000
        )
    })

    it('rejects a settings response without the enable flag', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            inference: { provider: '', model: '', sandbox: 'nemoclaw' },
            nemoclawAvailable: false
        })
        await expect(handleServiceBridgeInvoke('sandbox:get-settings', undefined)).rejects.toThrow(
            'Invalid sandbox response.'
        )
    })

    it('rejects a starter policy without a digest', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node', policy: policyDoc })
        await expect(
            handleServiceBridgeInvoke('sandbox:get-default-policy', undefined)
        ).rejects.toThrow('Invalid sandbox response.')
    })

    it('reads the sandbox runtime status with its component probes', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            state: 'installed-broken',
            components: [
                { name: 'podman', present: true, healthy: true, installable: false },
                {
                    name: 'openshell',
                    present: true,
                    healthy: false,
                    installable: true,
                    reason: 'snap build shadows the user install'
                }
            ]
        })

        const status = await handleServiceBridgeInvoke('sandbox:get-runtime', undefined)

        expect(status).toEqual({
            nodeId: 'local-node',
            state: 'installed-broken',
            components: [
                { name: 'podman', present: true, healthy: true, installable: false },
                {
                    name: 'openshell',
                    present: true,
                    healthy: false,
                    installable: true,
                    reason: 'snap build shadows the user install'
                }
            ]
        })
        expectRelay('sandbox:runtime-get', undefined, 60_000)
    })

    it('rejects a runtime response with an unknown state', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            state: 'exploded',
            components: []
        })
        await expect(handleServiceBridgeInvoke('sandbox:get-runtime', undefined)).rejects.toThrow(
            'Invalid sandbox response.'
        )
    })

    it('starts the setup flow through the relay', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node', started: true })

        const receipt = await handleServiceBridgeInvoke('sandbox:setup-runtime', undefined)

        expect(receipt).toEqual({ nodeId: 'local-node', started: true })
        expectRelay('sandbox:setup-run')
    })

    it('rejects a setup receipt without the started flag', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node' })
        await expect(handleServiceBridgeInvoke('sandbox:setup-runtime', undefined)).rejects.toThrow(
            'Invalid sandbox response.'
        )
    })

    it('authorizes pending root commands with the long-running bridge timeout', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node', started: true })

        const receipt = await handleServiceBridgeInvoke('sandbox:elevate-runtime', undefined)

        expect(receipt).toEqual({ nodeId: 'local-node', started: true })
        expectRelay('sandbox:setup-elevate', undefined, 15 * 60_000)
    })

    it('rejects an elevation receipt without the started flag', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ nodeId: 'local-node' })
        await expect(
            handleServiceBridgeInvoke('sandbox:elevate-runtime', undefined)
        ).rejects.toThrow('Invalid sandbox response.')
    })

    it('reads setup progress with steps and the root command block', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            setup: {
                running: false,
                finished: true,
                state: 'not-installed',
                error: 'Run the listed commands, then start the setup again.',
                steps: [
                    { name: 'system-packages', status: 'needs-user', detail: 'podman missing' },
                    { name: 'node', status: 'pending' },
                    { name: 'nemoclaw', status: 'skipped' }
                ],
                sudoCommands: ['sudo apt-get install -y podman']
            }
        })

        const status = await handleServiceBridgeInvoke('sandbox:get-setup-status', undefined)

        expect(status).toEqual({
            nodeId: 'local-node',
            running: false,
            finished: true,
            state: 'not-installed',
            error: 'Run the listed commands, then start the setup again.',
            steps: [
                { name: 'system-packages', status: 'needs-user', detail: 'podman missing' },
                { name: 'node', status: 'pending' },
                { name: 'nemoclaw', status: 'skipped' }
            ],
            sudoCommands: ['sudo apt-get install -y podman'],
            rebootRequired: false
        })
        expectRelay('sandbox:setup-status')
    })

    it('reads a stop that waits for a reboot after an image-based install', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            setup: {
                running: false,
                finished: true,
                state: 'not-installed',
                error: 'Reboot to finish the system package install.',
                rebootRequired: true,
                steps: [{ name: 'system-packages', status: 'succeeded' }]
            }
        })

        const status = await handleServiceBridgeInvoke('sandbox:get-setup-status', undefined)

        expect(status.rebootRequired).toBe(true)
        expect(status.error).toBe('Reboot to finish the system package install.')
        expect(status.sudoCommands).toEqual([])
    })

    it('keeps the failed step detail of a stopped flow', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            setup: {
                running: false,
                finished: true,
                state: 'not-installed',
                error: 'node: download failed',
                steps: [
                    { name: 'snap-openshell', status: 'skipped' },
                    { name: 'node', status: 'failed', detail: 'download failed' },
                    { name: 'nemoclaw', status: 'pending' }
                ]
            }
        })

        const status = await handleServiceBridgeInvoke('sandbox:get-setup-status', undefined)

        expect(status.error).toBe('node: download failed')
        expect(status.steps[1]).toEqual({
            name: 'node',
            status: 'failed',
            detail: 'download failed'
        })
        expect(status.rebootRequired).toBe(false)
    })

    it('rejects a setup status whose reboot flag is not a boolean', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            setup: { running: false, finished: true, rebootRequired: 'yes' }
        })
        await expect(
            handleServiceBridgeInvoke('sandbox:get-setup-status', undefined)
        ).rejects.toThrow('Invalid sandbox response.')
    })

    it('rejects a setup status whose steps are not a list', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            nodeId: 'local-node',
            setup: { running: true, finished: false, steps: 'pending' }
        })
        await expect(
            handleServiceBridgeInvoke('sandbox:get-setup-status', undefined)
        ).rejects.toThrow('Invalid sandbox response.')
    })

    it('runs an agent turn and parses the job it returns', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            id: 'job-123',
            kind: 'agent',
            command: '',
            exitCode: 0,
            stdout: 'the answer',
            stderr: '',
            truncated: false,
            timedOut: false,
            durationMs: 4200,
            startedAt: '2026-10-22T10:00:00Z'
        })

        const job = await handleServiceBridgeInvoke('sandbox:run-agent', {
            prompt: 'summarize the openshell docs',
            timeoutSeconds: 60,
            engine: 'ollama'
        })

        expect(job).toEqual({
            id: 'job-123',
            kind: 'agent',
            command: '',
            exitCode: 0,
            stdout: 'the answer',
            stderr: '',
            truncated: false,
            timedOut: false,
            durationMs: 4200,
            startedAt: '2026-10-22T10:00:00Z'
        })
        expectRelay(
            'sandbox:agent-run',
            {
                prompt: 'summarize the openshell docs',
                timeoutSeconds: 60,
                engine: 'ollama'
            },
            15 * 60_000
        )
    })

    it('keeps an optional job field absent instead of inventing one', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({
            id: 'job-1',
            command: 'uname -a',
            exitCode: -1,
            stdout: '',
            stderr: '',
            truncated: false,
            timedOut: true,
            durationMs: 0,
            startedAt: '2026-10-22T10:00:00Z'
        })

        const job = await handleServiceBridgeInvoke('sandbox:run-agent', { prompt: 'hi' })

        expect(job.exitCode).toBe(-1)
        expect(job.timedOut).toBe(true)
        expect('kind' in job).toBe(false)
        expect('engine' in job).toBe(false)
        expectRelay('sandbox:agent-run', { prompt: 'hi' }, 15 * 60_000)
    })

    it('rejects a job response missing its identity', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ startedAt: '2026-10-22T10:00:00Z' })
        await expect(
            handleServiceBridgeInvoke('sandbox:run-agent', { prompt: 'hi' })
        ).rejects.toThrow('Invalid sandbox response.')
    })

    it('surfaces the worker rejection for an unregistered namespace', async () => {
        mocks.supervisor.callProcess.mockRejectedValue(
            new Error('sandbox not available (code -32000)')
        )
        await expect(handleServiceBridgeInvoke('sandbox:get-env', undefined)).rejects.toThrow(
            'sandbox not available (code -32000)'
        )
    })
})
