// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import type { JsonValue } from './json-rpc-subprocess'

/**
 * Parsers for the routing preference nvpair-node-settings stores
 * (`settings/get-prefer-sandbox-nodes` / `settings/set-prefer-sandbox-nodes`).
 */

function invalid(): Error {
    return new Error('Invalid routing response.')
}

export function parsePreferSandboxNodes(value: JsonValue | undefined): { value: boolean } {
    if (!value || typeof value !== 'object' || Array.isArray(value)) throw invalid()
    if (typeof value.value !== 'boolean') throw invalid()
    return { value: value.value }
}

/** The write answers `{ok: true}`; the stored value is the one requested. */
export function parsePreferSandboxNodesReceipt(
    value: JsonValue | undefined,
    requested: boolean
): { value: boolean } {
    if (!value || typeof value !== 'object' || Array.isArray(value)) throw invalid()
    if (value.ok !== true) throw invalid()
    return { value: requested }
}
