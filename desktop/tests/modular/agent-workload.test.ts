// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { describe, expect, it, vi } from 'vitest'

vi.mock('electron', () => ({ BrowserWindow: { getAllWindows: () => [] } }))
vi.mock('@/electron/window', () => ({ createOverviewWindow: vi.fn() }))

import { parseWorkloadsInitial } from '@/electron/service-bridge/modular-state'

const base = {
    engine: 'ollama',
    state: 'running',
    model: 'qwen3:4b',
    originatedFrom: 'uuid-self',
    createdAt: 100
}

// nvpair-sandbox announces agent turns as workloads with kind "agent"; the
// engine proxy's own requests carry no kind.
describe('agent workloads', () => {
    it('keeps the agent kind on a sandbox turn', () => {
        const [agent] = parseWorkloadsInitial({
            workloads: [{ ...base, id: 'job-1', kind: 'agent' }]
        })
        expect(agent).toMatchObject({ id: 'job-1', kind: 'agent', engine: 'ollama' })
    })

    it('leaves an inference request without a kind', () => {
        const [request] = parseWorkloadsInitial({ workloads: [{ ...base, id: '7' }] })
        expect(request.id).toBe('7')
        expect('kind' in request).toBe(false)
    })

    it('does not carry a kind it does not know', () => {
        const [other] = parseWorkloadsInitial({ workloads: [{ ...base, id: '8', kind: 'batch' }] })
        expect('kind' in other).toBe(false)
    })
})
