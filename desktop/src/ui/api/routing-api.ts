// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

/**
 * Routing API — this node's routing preferences. Stored by nvpair-node-settings
 * and relayed by the broker, which hands each change to its scheduler.
 */
import type { PreloadServiceTransport as ServiceTransport } from '@/shared/types/service-bridge'

export interface IRoutingApi {
    /** Whether requests entering through this node go first to cluster nodes
     * whose sandbox is on with a Ready runtime. */
    getPreferSandboxNodes(): Promise<boolean>
    /** Store the preference; resolves with the stored value. */
    setPreferSandboxNodes(value: boolean): Promise<boolean>
}

export function createRoutingApi(transport: ServiceTransport): IRoutingApi {
    return {
        getPreferSandboxNodes: async () =>
            (await transport.invoke('routing:get-prefer-sandbox-nodes')).value,
        setPreferSandboxNodes: async value =>
            (await transport.invoke('routing:set-prefer-sandbox-nodes', { value })).value
    }
}
