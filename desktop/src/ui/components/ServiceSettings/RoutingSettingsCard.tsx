// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from 'react'
import { Button, Flex, Stack, Switch, Text } from '@nvidia/foundations-react-core'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useDiscoveredNodesStore } from '@/ui/stores/discovered-nodes.store'
import { InlineErrorBanner } from '@/ui/components/InlineErrorBanner'
import getErrorString from '@/shared/utils/get-error-string'

/**
 * Settings → Routing: this node's "prefer nodes with a ready sandbox" switch.
 * It steers the requests that enter through this machine; every OS shows it,
 * since a Windows node routes to Linux sandbox nodes like any other. The
 * scheduler applies it as a load bonus, so a busy sandbox node still yields.
 */
export default function RoutingSettingsCard() {
    const connected = useConnectionStore(state => state.connected)
    // Joined so the selector returns a stable value between renders.
    const readyNodeNames = useDiscoveredNodesStore(state =>
        state.nodes
            .filter(node => node.sandboxReady)
            .map(node => node.name)
            .join(', ')
    )
    const [prefer, setPrefer] = useState<boolean | null>(null)
    const [error, setError] = useState('')
    const [attempt, setAttempt] = useState(0)
    const [saving, setSaving] = useState(false)

    useEffect(() => {
        if (!connected) return
        let cancelled = false
        window.pairApi.routing
            .getPreferSandboxNodes()
            .then(next => {
                if (cancelled) return
                setPrefer(next)
                setError('')
            })
            .catch(cause => {
                if (!cancelled) setError(getErrorString(cause))
            })
        return () => {
            cancelled = true
        }
    }, [connected, attempt])

    // A failed write flips the switch back so it never disagrees with the node.
    async function toggle(next: boolean): Promise<void> {
        const previous = prefer
        setPrefer(next)
        setSaving(true)
        setError('')
        try {
            setPrefer(await window.pairApi.routing.setPreferSandboxNodes(next))
        } catch (cause) {
            setPrefer(previous)
            setError(getErrorString(cause))
        } finally {
            setSaving(false)
        }
    }

    return (
        <div className="settings-card settings-card-compact pair-paper p-4">
            <Stack gap="4">
                <Stack gap="1">
                    <Text kind="body/semibold/md">Routing</Text>
                    <Text kind="body/regular/sm" className="text-subtle-color">
                        Requests that enter through this node can go first to cluster nodes whose
                        sandbox is on and ready, and to the others when those are busier or do not
                        have the model. Inference itself does not run in the sandbox.
                    </Text>
                </Stack>

                {error && prefer === null && (
                    <InlineErrorBanner
                        severity="error"
                        message={`Could not read the routing preference: ${error}`}
                    >
                        <Button
                            kind="secondary"
                            size="small"
                            disabled={!connected}
                            onClick={() => setAttempt(current => current + 1)}
                        >
                            Retry
                        </Button>
                    </InlineErrorBanner>
                )}
                {error && prefer !== null && (
                    <InlineErrorBanner
                        severity="error"
                        message={`The routing preference was not saved: ${error}`}
                        onClose={() => setError('')}
                    />
                )}

                <Flex justify="between" align="center" gap="4" wrap="wrap">
                    <Stack gap="1">
                        <Text kind="body/semibold/sm">Prefer nodes with a ready sandbox</Text>
                        <Text kind="body/regular/xs" className="text-subtle-color">
                            {readyNodeNames
                                ? `Ready now: ${readyNodeNames}.`
                                : 'No node PAIR sees has a ready sandbox yet.'}
                        </Text>
                    </Stack>
                    <Switch
                        size="small"
                        checked={prefer ?? false}
                        disabled={!connected || prefer === null || saving}
                        onCheckedChange={next => void toggle(next)}
                        aria-label="Prefer nodes with a ready sandbox"
                    />
                </Flex>
            </Stack>
        </div>
    )
}
