// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { beforeEach, describe, expect, it, vi } from 'vitest'

const mocks = vi.hoisted(() => ({
    supervisor: { callProcess: vi.fn() }
}))

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))
vi.mock('@/electron/service-bridge/modular-supervisor', () => ({
    getModularSupervisor: () => mocks.supervisor
}))
vi.mock('@/electron/service-bridge/model-catalog', () => ({ getEngineHubModels: vi.fn() }))

import { handleServiceBridgeInvoke } from '@/electron/service-bridge/empty-handlers'
import { getModularBridgeState } from '@/electron/service-bridge/modular-state'

// The "prefer nodes with a ready sandbox" switch is stored by nvpair-node-settings;
// the broker relays settings/* to it verbatim.
describe('routing preference bridge', () => {
    beforeEach(() => {
        vi.clearAllMocks()
    })

    it('reads the stored preference', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ value: true })
        await expect(
            handleServiceBridgeInvoke('routing:get-prefer-sandbox-nodes', undefined)
        ).resolves.toEqual({ value: true })
        expect(mocks.supervisor.callProcess).toHaveBeenCalledWith(
            'broker',
            'settings/get-prefer-sandbox-nodes'
        )
    })

    it('writes the preference and reports what was stored', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ ok: true })
        await expect(
            handleServiceBridgeInvoke('routing:set-prefer-sandbox-nodes', { value: true })
        ).resolves.toEqual({ value: true })
        expect(mocks.supervisor.callProcess).toHaveBeenCalledWith(
            'broker',
            'settings/set-prefer-sandbox-nodes',
            { value: true }
        )
    })

    it('rejects a read without a boolean value', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({ value: 'yes' })
        await expect(
            handleServiceBridgeInvoke('routing:get-prefer-sandbox-nodes', undefined)
        ).rejects.toThrow('Invalid routing response.')
    })

    it('rejects a write that was not acknowledged', async () => {
        mocks.supervisor.callProcess.mockResolvedValue({})
        await expect(
            handleServiceBridgeInvoke('routing:set-prefer-sandbox-nodes', { value: false })
        ).rejects.toThrow('Invalid routing response.')
    })
})

describe('sandbox-ready discovery flag', () => {
    it('keeps the broker flag across the proxy merge and reports it', () => {
        const state = getModularBridgeState()
        state.handleNotification({
            source: 'broker',
            method: 'discovery:nodes-changed',
            params: {
                nodes: [
                    {
                        hostUuid: 'uuid-sandbox-ready',
                        name: 'ubuntu',
                        ipAddress: '192.0.2.21',
                        port: 14318,
                        sandboxReady: true
                    },
                    {
                        hostUuid: 'uuid-no-sandbox',
                        name: 'windows',
                        ipAddress: '192.0.2.22',
                        port: 14318
                    }
                ]
            }
        })
        state.handleNotification({
            source: 'ollama-proxy',
            method: 'node/discovered',
            params: {
                id: 'uuid-sandbox-ready',
                host: 'ubuntu',
                port: 11434,
                addresses: ['192.0.2.21'],
                ip: '192.0.2.21'
            }
        })

        const nodes = state.getAvailableNodes()
        expect(nodes.find(node => node.id === 'uuid-sandbox-ready')).toMatchObject({
            sandboxReady: true
        })
        const plain = nodes.find(node => node.id === 'uuid-no-sandbox')
        expect(plain).toBeDefined()
        expect(plain && 'sandboxReady' in plain).toBe(false)
    })
})
