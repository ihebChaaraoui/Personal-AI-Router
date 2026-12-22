// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useEffect, useState } from 'react'
import { Flex, Stack, Switch, Text } from '@nvidia/foundations-react-core'
import type { SandboxRuntimeStatus, SandboxSettings } from '@/shared/types/sandbox'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { InlineErrorBanner } from '@/ui/components/InlineErrorBanner'
import getErrorString from '@/shared/utils/get-error-string'

function inferenceSummary(settings: SandboxSettings | null): string {
    if (!settings) return 'Reading the sandbox configuration…'
    const internet = settings.internetAccess ? 'internet on' : 'internet off'
    const { provider, model } = settings.inference
    if (provider && model) return `NemoClaw: ${provider} / ${model} · ${internet}`
    return `NemoClaw inference is not set · ${internet}`
}

function runtimeSummary(runtime: SandboxRuntimeStatus | null, runtimeError: string): string {
    if (runtimeError) return `The sandbox runtime could not be checked: ${runtimeError}`
    if (!runtime) return 'Checking the sandbox runtime…'
    switch (runtime.state) {
        case 'ready':
            return 'Sandbox runtime: ready.'
        case 'unsupported-os':
            return 'Sandbox runtime: not supported on this platform.'
        case 'not-installed':
            return "Sandbox runtime: not installed. Start the install from the Sandbox panel on this node's card."
        case 'installed-broken':
            return "Sandbox runtime: needs repair. Repair it from the Sandbox panel on this node's card."
    }
}

/**
 * Settings → Sandbox: the node-wide on/off switch for sandbox jobs. Off refuses
 * new jobs and hides the Sandbox panel on this node's card; the policy, job
 * environment, NemoClaw inference selection and runtime install live there.
 * The selection is stored on the node (nvpair-sandbox `settings.json`), so this
 * switch only ever speaks for this machine.
 */
export default function SandboxSettingsCard() {
    const connected = useConnectionStore(state => state.connected)
    const [settings, setSettings] = useState<SandboxSettings | null>(null)
    const [runtime, setRuntime] = useState<SandboxRuntimeStatus | null>(null)
    const [runtimeError, setRuntimeError] = useState('')
    const [error, setError] = useState('')
    const [saving, setSaving] = useState(false)

    useEffect(() => {
        if (!connected) return
        let cancelled = false
        window.pairApi.sandbox
            .getSettings()
            .then(next => {
                if (!cancelled) setSettings(next)
            })
            .catch(cause => {
                if (!cancelled) setError(getErrorString(cause))
            })
        window.pairApi.sandbox
            .getRuntime()
            .then(next => {
                if (cancelled) return
                setRuntime(next)
                setRuntimeError('')
            })
            .catch(cause => {
                if (!cancelled) setRuntimeError(getErrorString(cause))
            })
        return () => {
            cancelled = true
        }
    }, [connected])

    async function toggle(enabled: boolean): Promise<void> {
        if (!settings) return
        setSaving(true)
        setError('')
        try {
            // The card only ever edits the global switch; the per-engine flags
            // travel through untouched so this write cannot erase them.
            const receipt = await window.pairApi.sandbox.setSettings(
                enabled,
                settings.internetAccess,
                settings.inference,
                settings.engines
            )
            setSettings({
                nodeId: receipt.nodeId,
                enabled: receipt.enabled,
                internetAccess: receipt.internetAccess,
                inference: receipt.inference,
                engines: receipt.engines,
                nemoclawAvailable: receipt.nemoclawAvailable,
                installApproved: receipt.installApproved
            })
            // Re-enabling re-applies the saved NemoClaw configuration; it may
            // refuse it, and the switch should say so rather than look clean.
            if (!receipt.internetApplied && receipt.internetApplyError) {
                setError(`NemoClaw did not change internet access: ${receipt.internetApplyError}`)
            } else if (!receipt.applied && receipt.applyError) {
                setError(`NemoClaw did not apply the saved selection: ${receipt.applyError}`)
            }
        } catch (cause) {
            setError(getErrorString(cause))
        } finally {
            setSaving(false)
        }
    }

    return (
        <div className="settings-card settings-card-compact pair-paper p-4">
            <Stack gap="4">
                <Stack gap="1">
                    <Text kind="body/semibold/md">Sandbox</Text>
                    <Text kind="body/regular/sm" className="text-subtle-color">
                        Run agent jobs inside an OpenShell sandbox on this node, under this
                        node&apos;s policy. Turning it off refuses new jobs and hides the Sandbox
                        panel on this node.
                    </Text>
                </Stack>

                {error && (
                    <InlineErrorBanner
                        severity="error"
                        message={error}
                        onClose={() => setError('')}
                    />
                )}

                <Flex justify="between" align="center" gap="4" wrap="wrap">
                    <Stack gap="1">
                        <Text kind="body/semibold/sm">
                            {settings?.enabled ? 'Enabled' : 'Disabled'}
                        </Text>
                        <Text kind="body/regular/xs" className="text-subtle-color">
                            {inferenceSummary(settings)}
                        </Text>
                        <Text kind="body/regular/xs" className="text-subtle-color">
                            {runtimeSummary(runtime, runtimeError)}
                        </Text>
                    </Stack>
                    <Switch
                        size="small"
                        checked={settings?.enabled ?? false}
                        disabled={!connected || !settings || saving}
                        onCheckedChange={next => void toggle(next)}
                        aria-label="Enable sandbox"
                    />
                </Flex>
            </Stack>
        </div>
    )
}
