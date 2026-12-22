// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

import { useCallback, useEffect, useMemo, useRef, useState, type ReactNode } from 'react'
import {
    Badge,
    Button,
    Divider,
    Dropdown,
    Flex,
    FormField,
    Stack,
    Switch,
    Text,
    TextArea,
    TextInput,
    type DropdownEntry
} from '@nvidia/foundations-react-core'
import { MODULAR_SANDBOX_POLICY_PORT } from '@/shared/constants/modular-runtime'
import {
    SandboxPolicyEngines,
    type SandboxInference,
    type SandboxJob,
    type SandboxPeerTarget,
    type SandboxPolicy,
    type SandboxPolicyEngine,
    type SandboxRemotePolicy,
    type SandboxRuntimeState,
    type SandboxRuntimeStatus,
    type SandboxSettings,
    type SandboxSettingsReceipt,
    type SandboxSetupStatus,
    type SandboxSetupStepStatus
} from '@/shared/types/sandbox'
import type { EngineType } from '@/shared/types/engines'
import { engineManagerName, engineTypeFromManagerName } from '@/shared/utils/engines'
import { useClusterInvitationsStore } from '@/ui/stores/cluster-invitations.store'
import { useConnectionStore } from '@/ui/stores/connection.store'
import { useEngineModelsStore } from '@/ui/stores/engine-models.store'
import { useEngineStatusStore } from '@/ui/stores/engine-status.store'
import { ExpandMore } from '@/ui/components/icons'
import { InlineErrorBanner } from '@/ui/components/InlineErrorBanner'
import getErrorString from '@/shared/utils/get-error-string'

interface EnvRow {
    name: string
    value: string
}

function rowsFromEnv(env: Record<string, string>): EnvRow[] {
    return Object.entries(env).map(([name, value]) => ({ name, value }))
}
function envFromRows(rows: EnvRow[]): Record<string, string> {
    const out: Record<string, string> = {}
    for (const row of rows) {
        if (row.name) out[row.name] = row.value
    }
    return out
}
function sameRows(a: EnvRow[], b: EnvRow[]): boolean {
    return (
        a.length === b.length &&
        a.every((row, i) => row.name === b[i].name && row.value === b[i].value)
    )
}

function peerUrl(ipAddress: string): string {
    return `https://${ipAddress}:${MODULAR_SANDBOX_POLICY_PORT}`
}

function shortSha(sha256: string): string {
    return sha256.slice(0, 12)
}

/** The sandbox name NemoClaw registers by default on a node. */
const defaultNemoClawSandbox = 'nemoclaw'

function emptyInference(): SandboxInference {
    return { provider: '', model: '', sandbox: defaultNemoClawSandbox }
}

function sameInference(a: SandboxInference, b: SandboxInference): boolean {
    return a.provider === b.provider && a.model === b.model && a.sandbox === b.sandbox
}

/**
 * Map a NemoClaw provider name onto a PAIR engine so the panel can suggest that
 * engine's models: `ollama-local` belongs to Ollama, `lmstudio` to LM Studio.
 * A hosted provider matches nothing, which is fine — the model is free text.
 */
function engineTypeForProvider(provider: string): EngineType | null {
    for (const engine of SandboxPolicyEngines) {
        if (provider === engine || provider.startsWith(`${engine}-`)) {
            return engineTypeFromManagerName(engine)
        }
    }
    return null
}

// Scope selector: '' is the node base policy, the rest are the engines PAIR
// knows, matching the slugs nvpair-sandbox accepts for overrides.
const engineLabels: Record<SandboxPolicyEngine, string> = {
    ollama: 'Ollama',
    lmstudio: 'LM Studio',
    llamacpp: 'llama.cpp',
    colibri: 'Colibri'
}
const defaultScopeLabel = 'Default (all agents)'

const runtimeStateLabels: Record<SandboxRuntimeState, string> = {
    ready: 'Ready',
    'not-installed': 'Not installed',
    'installed-broken': 'Needs repair',
    'unsupported-os': 'Not supported on this platform'
}

function runtimeBadgeColor(
    runtime: SandboxRuntimeStatus | null,
    checkFailed: boolean
): 'green' | 'red' | 'gray' {
    if (!runtime) return checkFailed ? 'red' : 'gray'
    if (runtime.state === 'ready') return 'green'
    return runtime.state === 'installed-broken' ? 'red' : 'gray'
}

const setupStepLabels: Record<SandboxSetupStepStatus, string> = {
    pending: 'Waiting',
    running: 'Running…',
    succeeded: 'Done',
    failed: 'Failed',
    skipped: 'Already in place',
    'needs-user': 'Needs your commands'
}

/** A step still pending once the flow has stopped will not run in this flow. */
function setupStepLabel(status: SandboxSetupStepStatus, flowRunning: boolean): string {
    return status === 'pending' && !flowRunning ? 'Not started' : setupStepLabels[status]
}

/** The worker's step names, in run order. An unknown name is shown as sent. */
const setupStepNames: Readonly<Record<string, string>> = {
    'system-packages': 'System packages',
    'podman-socket': 'Podman socket',
    'gateway-address': 'Gateway address',
    'snap-openshell': 'OpenShell snap',
    node: 'Node.js',
    nemoclaw: 'NemoClaw',
    onboard: 'Sandbox',
    verify: 'Verification'
}

interface SummaryBadge {
    label: string
    color: 'red' | 'gray'
}

/**
 * What one agent turn asks for. The node clamps it to its own
 * `max_timeout_seconds` (120 s unless the operator raised it), so this only
 * has to stay inside the desktop bridge's 15-minute window for the call.
 */
const agentTimeoutSeconds = 10 * 60
/** Turns kept on screen; older ones drop off. */
const agentHistoryLength = 10

/**
 * One agent turn of this session. The prompt stays in memory only: the job the
 * worker returns never carries it, and nothing here logs it.
 */
interface AgentTurn {
    prompt: string
    job: SandboxJob
}

function agentTurnLabel(job: SandboxJob): string {
    if (job.timedOut) return 'Timed out'
    return job.exitCode === 0 ? 'Done' : `Exit ${job.exitCode}`
}

function AgentTurnResult({ turn }: { turn: AgentTurn }) {
    const { job } = turn
    const answerLines = job.stdout.split('\n').length
    return (
        <Stack gap="2" className="p-2 rounded border-base bg-surface-sunken">
            <Flex align="center" gap="2" wrap="wrap">
                <Badge color={!job.timedOut && job.exitCode === 0 ? 'green' : 'red'} kind="solid">
                    {agentTurnLabel(job)}
                </Badge>
                {job.truncated && (
                    <Badge color="gray" kind="solid">
                        Output truncated
                    </Badge>
                )}
                <Text kind="body/regular/xs" className="text-subtle-color">
                    {(job.durationMs / 1000).toFixed(1)} s
                    {job.sandboxId ? ` · ${job.sandboxId}` : ''}
                </Text>
            </Flex>
            <Text
                kind="body/regular/xs"
                className="text-subtle-color whitespace-pre-wrap wrap-break-word"
            >
                {turn.prompt}
            </Text>
            {job.stdout ? (
                <TextArea
                    size="small"
                    aria-label="Agent answer"
                    value={job.stdout}
                    readOnly
                    rows={Math.min(12, Math.max(3, answerLines))}
                    className="font-mono"
                />
            ) : (
                <Text kind="body/regular/sm">The agent returned no output.</Text>
            )}
            {job.stderr && (
                <details>
                    <summary className="pair-accordion-summary">
                        <Text kind="body/regular/xs" className="text-subtle-color">
                            Diagnostics (stderr)
                        </Text>
                    </summary>
                    <TextArea
                        size="small"
                        aria-label="Agent diagnostics"
                        value={job.stderr}
                        readOnly
                        rows={4}
                        className="font-mono"
                    />
                </details>
            )}
        </Stack>
    )
}

/**
 * NemoClaw's provider name for each PAIR engine. Ollama's local provider is
 * registered as `ollama-local`; the other engines use their PAIR slug. NemoClaw
 * owns this vocabulary — a name it rejects is reported in the panel instead of
 * being guessed at here.
 */
const nemoClawProviders: Record<SandboxPolicyEngine, string> = {
    ollama: 'ollama-local',
    lmstudio: 'lmstudio',
    llamacpp: 'llamacpp',
    colibri: 'colibri'
}

function providerLabel(provider: string): string {
    if (!provider) return 'Select a provider'
    const engine = SandboxPolicyEngines.find(entry => nemoClawProviders[entry] === provider)
    return engine ? engineLabels[engine] : provider
}

/** Read-only view of one node's policy as reported by the peer fan-out. */
function PeerPolicy({ policy, name }: { policy: SandboxRemotePolicy; name: string }) {
    return (
        <Stack gap="2" className="p-2 rounded border-base bg-surface-sunken">
            <Flex align="center" gap="2" wrap="wrap">
                <Text kind="body/semibold/sm">{name}</Text>
                <Badge color={policy.reachable ? 'green' : 'gray'} kind="solid">
                    {policy.reachable ? 'reachable' : 'unreachable'}
                </Badge>
                {policy.sha256 && (
                    <Text kind="body/regular/xs" className="text-subtle-color font-mono">
                        {shortSha(policy.sha256)}
                    </Text>
                )}
            </Flex>
            {policy.reachable ? (
                <TextArea
                    size="small"
                    aria-label={`Sandbox policy of ${name}`}
                    value={policy.policy ?? ''}
                    readOnly
                    rows={6}
                    className="font-mono"
                />
            ) : (
                <Text kind="body/regular/sm">{policy.error || 'No policy reported.'}</Text>
            )}
        </Stack>
    )
}

/**
 * One collapsed editor inside the Sandbox panel. The outer panel and each
 * editor use the same accordion markup as the engine cards' Models/Settings
 * rows, so opening Sandbox only adds a handful of summary rows.
 */
function SandboxSubsection({
    title,
    badge,
    children
}: {
    title: string
    badge?: ReactNode
    children: ReactNode
}) {
    return (
        <details className="pair-accordion translucent-bg-accordion">
            <summary className="pair-accordion-summary">
                <Text kind="body/semibold/sm">{title}</Text>
                {badge}
            </summary>
            <Stack gap="3" className="p-3">
                {children}
            </Stack>
        </details>
    )
}

/**
 * Sandbox accordion in a node card: this node's agent-job policy and env vars
 * (editable only on the local node), plus the policy each cluster peer reports.
 * Everything reads through the broker's `sandbox:*` relay; peer reads are the
 * local node's pin-gated mTLS fan-out, so a remote card is read-only.
 */
export function NodeSandboxSection({ nodeId }: { nodeId: string }) {
    const connected = useConnectionStore(state => state.connected)
    const selfId = useConnectionStore(state => state.selfId)
    const members = useClusterInvitationsStore(state => state.members)
    const isLocal = selfId === nodeId

    const [open, setOpen] = useState(false)
    const [loading, setLoading] = useState(false)
    const [error, setError] = useState('')
    const [scope, setScope] = useState<SandboxPolicyEngine | ''>('')
    const [policy, setPolicy] = useState<SandboxPolicy | null>(null)
    const [policyDraft, setPolicyDraft] = useState('')
    const [rows, setRows] = useState<EnvRow[]>([])
    const [savedRows, setSavedRows] = useState<EnvRow[]>([])
    const [peerPolicies, setPeerPolicies] = useState<SandboxRemotePolicy[]>([])
    const [noPeersReason, setNoPeersReason] = useState('')
    const [remote, setRemote] = useState<SandboxRemotePolicy | null>(null)
    const [settings, setSettings] = useState<SandboxSettings | null>(null)
    const [settingsError, setSettingsError] = useState('')
    const [settingsAttempt, setSettingsAttempt] = useState(0)
    const [inference, setInference] = useState<SandboxInference>(emptyInference)
    const [savedInference, setSavedInference] = useState<SandboxInference>(emptyInference)
    const [internetAccess, setInternetAccess] = useState(true)
    const [enabled, setEnabled] = useState<boolean>(true)
    const [engines, setEngines] = useState<Record<string, boolean>>({})
    const [starterPolicy, setStarterPolicy] = useState('')
    const [applyError, setApplyError] = useState('')
    const [internetApplyError, setInternetApplyError] = useState('')
    const [runtime, setRuntime] = useState<SandboxRuntimeStatus | null>(null)
    const [setup, setSetup] = useState<SandboxSetupStatus | null>(null)
    const [readError, setReadError] = useState('')
    const [startingSetup, setStartingSetup] = useState(false)
    const [setupError, setSetupError] = useState('')
    const [elevating, setElevating] = useState(false)
    const [elevateError, setElevateError] = useState('')
    const [refreshingModels, setRefreshingModels] = useState(false)
    const [saving, setSaving] = useState(false)
    const [agentPrompt, setAgentPrompt] = useState('')
    const [agentRunning, setAgentRunning] = useState(false)
    const [agentError, setAgentError] = useState('')
    const [agentTurns, setAgentTurns] = useState<AgentTurn[]>([])

    // Subscribe to the local node's model list so the picker offers exactly the
    // models this provider serves; the selection itself stays NemoClaw's
    // vocabulary. A provider with no PAIR engine (hosted) keeps a text field.
    const providerEngine = engineTypeForProvider(inference.provider)
    const providerModelNames = useEngineModelsStore(state => {
        if (!providerEngine) return ''
        const models = state.models.get(`${nodeId}:${providerEngine}`)
        return models ? models.models.map(model => model.name).join('|') : ''
    })
    const providerModels = providerModelNames ? providerModelNames.split('|') : []

    // Only engines running on this node are offered: a stopped provider cannot
    // serve the sandbox, and listing it would invite a selection that fails when
    // it is applied. The saved provider is still shown when it is not active.
    const activeProviderNames = useEngineStatusStore(state => {
        const statuses = state.statusByNode.get(nodeId)
        if (!statuses) return ''
        const active: string[] = []
        for (const [engineType, status] of statuses) {
            if (status.processStatus === 'running') active.push(engineManagerName(engineType))
        }
        return active.join('|')
    })
    const activeProviderSlugs = activeProviderNames ? activeProviderNames.split('|') : []
    const activeProviders = SandboxPolicyEngines.filter(engine =>
        activeProviderSlugs.includes(engine)
    )

    // Opening the panel or switching provider asks the engine for a fresh model
    // inventory; the list arrives as an `engines:state-changed` push, so a
    // provider whose list was never pulled still shows its models here.
    useEffect(() => {
        if (!open || !isLocal || !connected || !providerEngine) return
        let cancelled = false
        setRefreshingModels(true)
        void window.pairApi.engines
            .refreshModels(providerEngine)
            .catch(() => undefined)
            .finally(() => {
                if (!cancelled) setRefreshingModels(false)
            })
        return () => {
            cancelled = true
        }
    }, [open, isLocal, connected, providerEngine])

    // The enable switch lives in the collapsed summary, so the stored settings
    // are read as soon as the node is available — not only when the panel opens.
    // A failed read is shown with a retry rather than leaving the switch dead.
    useEffect(() => {
        if (!isLocal || !connected) return
        let cancelled = false
        window.pairApi.sandbox
            .getSettings()
            .then(next => {
                if (cancelled) return
                setSettings(next)
                setSettingsError('')
                setEnabled(next.enabled)
                setEngines(next.engines)
                setInference(next.inference)
                setSavedInference(next.inference)
                setInternetAccess(next.internetAccess)
            })
            .catch(cause => {
                if (!cancelled) setSettingsError(getErrorString(cause))
            })
        return () => {
            cancelled = true
        }
    }, [isLocal, connected, settingsAttempt])

    const peerTargets = useMemo<SandboxPeerTarget[]>(
        () =>
            members
                .filter(member => member.state === 'member' && member.nodeUuid !== selfId)
                .map(member => ({ nodeId: member.nodeUuid, url: peerUrl(member.ipAddress) })),
        [members, selfId]
    )
    const memberName = (id: string): string =>
        members.find(member => member.nodeUuid === id)?.name || id

    // A remote card reads exactly one peer — the card's own node — through the
    // local fan-out. Not a cluster member means there is nothing to read.
    const remoteTarget = useMemo<SandboxPeerTarget | null>(() => {
        const member = members.find(entry => entry.nodeUuid === nodeId)
        if (!member) return null
        return { nodeId, url: peerUrl(member.ipAddress) }
    }, [members, nodeId])

    const scopeLabel = scope ? engineLabels[scope] : defaultScopeLabel
    // Default is the node-wide switch in the panel title; only an engine scope
    // gets its own switch beside the dropdown.
    const engineScope = scope === '' ? null : scope

    // The dropdown items are built once but must always call the current
    // loadScope, so the latest one is parked in a ref during render.
    const loadScopeRef = useRef<(next: SandboxPolicyEngine | '') => Promise<void>>(
        async () => undefined
    )

    async function load(): Promise<void> {
        if (!connected) return
        setLoading(true)
        setError('')
        try {
            if (isLocal) {
                const [policyResult, envResult, clusterResult, settingsResult, starterResult] =
                    await Promise.all([
                        window.pairApi.sandbox.getPolicy(scope).catch(() => null),
                        window.pairApi.sandbox.getEnv(),
                        window.pairApi.sandbox.getClusterPolicies(peerTargets),
                        window.pairApi.sandbox.getSettings(),
                        window.pairApi.sandbox.getDefaultPolicy().catch(() => null)
                    ])
                setPolicy(policyResult)
                setPolicyDraft(policyResult?.policy ?? '')
                setRows(rowsFromEnv(envResult.env))
                setSavedRows(rowsFromEnv(envResult.env))
                setPeerPolicies(clusterResult?.peers ?? [])
                setNoPeersReason(clusterResult?.reason ?? '')
                setSettings(settingsResult)
                setSettingsError('')
                setInference(settingsResult.inference)
                setSavedInference(settingsResult.inference)
                setInternetAccess(settingsResult.internetAccess)
                setEnabled(settingsResult.enabled)
                setEngines(settingsResult.engines)
                setStarterPolicy(starterResult?.policy ?? '')
            } else {
                if (!remoteTarget) {
                    setRemote(null)
                    return
                }
                const cluster = await window.pairApi.sandbox.getClusterPolicies([remoteTarget])
                setRemote(cluster.peers.find(peer => peer.nodeId === nodeId) ?? null)
            }
        } catch (cause) {
            setError(getErrorString(cause))
        } finally {
            setLoading(false)
        }
    }

    // Reading one scope needs only its policy; env and peer fan-out are
    // scope-independent and already loaded.
    async function loadScope(next: SandboxPolicyEngine | ''): Promise<void> {
        if (!connected) return
        setScope(next)
        setError('')
        try {
            const result = await window.pairApi.sandbox.getPolicy(next).catch(() => null)
            setPolicy(result)
            setPolicyDraft(result?.policy ?? '')
        } catch (cause) {
            setError(getErrorString(cause))
        }
    }
    loadScopeRef.current = loadScope

    const scopeItems = useMemo<DropdownEntry[]>(
        () => [
            { children: defaultScopeLabel, onSelect: () => void loadScopeRef.current('') },
            ...SandboxPolicyEngines.map(engine => ({
                children: engineLabels[engine],
                onSelect: () => void loadScopeRef.current(engine)
            }))
        ],
        []
    )

    const providerItems: DropdownEntry[] = activeProviders.map(engine => ({
        children: engineLabels[engine],
        onSelect: () => selectProvider(nemoClawProviders[engine])
    }))
    const modelItems: DropdownEntry[] = providerModels.map(model => ({
        children: model,
        onSelect: () => setInference(current => ({ ...current, model }))
    }))

    // The model belongs to one provider, so a new provider starts with an empty
    // model and the operator picks from that provider's list.
    function selectProvider(provider: string): void {
        setInference(current =>
            current.provider === provider ? current : { ...current, provider, model: '' }
        )
    }

    async function savePolicy(): Promise<void> {
        setSaving(true)
        setError('')
        try {
            const receipt = await window.pairApi.sandbox.setPolicy(policyDraft, scope)
            setPolicy({
                nodeId: receipt.nodeId,
                sha256: receipt.sha256,
                policy: policyDraft,
                engine: receipt.engine,
                source: receipt.source
            })
        } catch (cause) {
            setError(getErrorString(cause))
        } finally {
            setSaving(false)
        }
    }

    // One write path for the switchboard. A received receipt reports what was
    // stored; a CLI that refused the selection is surfaced without losing it.
    async function persistSettings(
        nextEnabled: boolean,
        nextInternetAccess: boolean,
        nextInference: SandboxInference,
        nextEngines: Record<string, boolean>
    ): Promise<SandboxSettingsReceipt | null> {
        setSaving(true)
        setError('')
        setApplyError('')
        setInternetApplyError('')
        try {
            const receipt = await window.pairApi.sandbox.setSettings(
                nextEnabled,
                nextInternetAccess,
                nextInference,
                nextEngines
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
            setSettingsError('')
            setEnabled(receipt.enabled)
            setEngines(receipt.engines)
            if (!receipt.applied && receipt.applyError) setApplyError(receipt.applyError)
            if (!receipt.internetApplied && receipt.internetApplyError) {
                setInternetApplyError(receipt.internetApplyError)
            }
            return receipt
        } catch (cause) {
            setError(getErrorString(cause))
            return null
        } finally {
            setSaving(false)
        }
    }

    // The header switch persists at once; a failed write flips it back so the
    // control never disagrees with the node.
    async function toggleEnabled(next: boolean): Promise<void> {
        const previous = enabled
        setEnabled(next)
        const receipt = await persistSettings(
            next,
            settings?.internetAccess ?? internetAccess,
            savedInference,
            engines
        )
        if (receipt === null) setEnabled(previous)
    }

    async function toggleEngine(engine: SandboxPolicyEngine, next: boolean): Promise<void> {
        const previous = engines
        setEngines({ ...engines, [engine]: next })
        const receipt = await persistSettings(
            enabled,
            settings?.internetAccess ?? internetAccess,
            savedInference,
            { ...engines, [engine]: next }
        )
        if (receipt === null) setEngines(previous)
    }

    async function saveInference(): Promise<void> {
        const receipt = await persistSettings(enabled, internetAccess, inference, engines)
        if (receipt === null) return
        setInference(receipt.inference)
        setSavedInference(receipt.inference)
        setInternetAccess(receipt.internetAccess)
    }

    // Once the operator approved the first install, the service installs and
    // repairs the runtime on its own and may start a flow at any moment, so
    // while the runtime needs attention both the flow status and the runtime
    // are polled — even with the panel collapsed. A running flow is polled
    // faster; a ready runtime, or a host that must reboot first, is read once.
    const sandboxOn = isLocal && (settings?.enabled ?? false)
    const installApproved = settings?.installApproved ?? false
    const setupRunning = setup?.running ?? false
    const rebootRequired = setup !== null && !setup.running && setup.rebootRequired
    const hasRootCommands =
        setup !== null && !setup.running && !setup.rebootRequired && setup.sudoCommands.length > 0
    const failedStep = setup?.steps.find(step => step.status === 'failed')
    // Every stop carries `error`; one that is neither a reboot nor a root
    // hand-off is a failure the operator retries.
    const setupFailed =
        setup !== null &&
        !setup.running &&
        !rebootRequired &&
        !hasRootCommands &&
        (failedStep !== undefined || Boolean(setup.error))
    const runtimeNeedsAttention =
        runtime !== null &&
        (runtime.state === 'not-installed' || runtime.state === 'installed-broken')
    const pollMode: 'running' | 'awaiting' | 'once' = setupRunning
        ? 'running'
        : runtimeNeedsAttention && !rebootRequired
          ? 'awaiting'
          : 'once'

    // Settings-only re-read, so the editors keep their drafts. On failure the
    // last good settings stay on screen beside the error and its retry.
    const rereadSettings = useCallback(async (): Promise<void> => {
        try {
            setSettings(await window.pairApi.sandbox.getSettings())
            setSettingsError('')
        } catch (cause) {
            setSettingsError(getErrorString(cause))
        }
    }, [])

    // Reads are numbered so a slow runtime probe that started earlier never
    // overwrites what a later read reported. A poll tick is skipped while a
    // read is still out; an explicit re-read never is.
    const readSeq = useRef(0)
    const readsInFlight = useRef(0)
    const refreshSetup = useCallback(
        async (fromPoll: boolean): Promise<void> => {
            if (fromPoll && readsInFlight.current > 0) return
            readSeq.current += 1
            const seq = readSeq.current
            readsInFlight.current += 1
            try {
                const nextSetup = await window.pairApi.sandbox.getSetupStatus()
                if (seq !== readSeq.current) return
                setSetup(nextSetup)
                if (nextSetup.running) {
                    // A running flow supersedes a refused start ("a sandbox
                    // setup is already running") or a dismissed prompt.
                    setSetupError('')
                    setElevateError('')
                    setReadError('')
                    return
                }
                const nextRuntime = await window.pairApi.sandbox.getRuntime()
                if (seq !== readSeq.current) return
                setRuntime(nextRuntime)
                setReadError('')
                // NemoClaw availability changes when the install completes, so
                // re-read it and drop a stale "not found" banner.
                if (nextRuntime.state === 'ready') void rereadSettings()
            } catch (cause) {
                if (seq === readSeq.current) setReadError(getErrorString(cause))
            } finally {
                readsInFlight.current -= 1
            }
        },
        [rereadSettings]
    )

    // Turning the switch on (the stored value, not the optimistic one) and
    // opening the panel both read at once; the interval below only keeps up.
    useEffect(() => {
        if (!sandboxOn || !connected) return
        void refreshSetup(false)
    }, [sandboxOn, connected, open, refreshSetup])

    useEffect(() => {
        if (!sandboxOn || !connected || pollMode === 'once') return
        const timer = setInterval(
            () => void refreshSetup(true),
            pollMode === 'running' ? 2500 : 5000
        )
        return () => clearInterval(timer)
    }, [sandboxOn, connected, pollMode, refreshSetup])

    // Starts the install (the operator's one approval for the first one),
    // retries a failed flow, and doubles as "Done — recheck" after the root
    // steps: a new flow re-probes the host and skips what is already in place.
    // The status is re-read whether or not the call succeeded, because a
    // refused start may mean a flow is already running.
    async function startSetup(): Promise<void> {
        setStartingSetup(true)
        setSetupError('')
        setElevateError('')
        try {
            await window.pairApi.sandbox.setupRuntime()
        } catch (cause) {
            setSetupError(getErrorString(cause))
        }
        await refreshSetup(false)
        void rereadSettings()
        setStartingSetup(false)
    }

    // The service runs its own pending root list through pkexec; the renderer
    // never supplies a command. On success the flow has already resumed; either
    // way the re-read status drives the progress polling.
    async function elevateRoot(): Promise<void> {
        setElevating(true)
        setSetupError('')
        setElevateError('')
        try {
            await window.pairApi.sandbox.elevateRuntime()
        } catch (cause) {
            setElevateError(getErrorString(cause))
        }
        await refreshSetup(false)
        void rereadSettings()
        setElevating(false)
    }

    // One agent turn under the selected policy scope. The prompt is kept in the
    // field so a failed turn can be retried as typed.
    async function runAgentTurn(): Promise<void> {
        const prompt = agentPrompt.trim()
        if (!prompt) return
        setAgentRunning(true)
        setAgentError('')
        try {
            const job = await window.pairApi.sandbox.runAgent(prompt, {
                timeoutSeconds: agentTimeoutSeconds,
                engine: scope
            })
            setAgentTurns(current => [{ prompt, job }, ...current].slice(0, agentHistoryLength))
        } catch (cause) {
            setAgentError(getErrorString(cause))
        } finally {
            setAgentRunning(false)
        }
    }

    async function saveEnv(): Promise<void> {
        setSaving(true)
        setError('')
        try {
            await window.pairApi.sandbox.setEnv(envFromRows(rows))
            setSavedRows(rows)
        } catch (cause) {
            setError(getErrorString(cause))
        } finally {
            setSaving(false)
        }
    }

    const policyDirty = policy === null ? policyDraft !== '' : policyDraft !== policy.policy
    const envDirty = !sameRows(rows, savedRows)
    const inferenceDirty = !sameInference(inference, savedInference)
    const internetDirty = internetAccess !== (settings?.internetAccess ?? true)
    const nemoClawDirty = inferenceDirty || internetDirty
    const inferenceIncomplete = inference.provider !== '' && inference.model === ''
    const noPeers = peerPolicies.length === 0
    // With the switch off the editors are hidden; the header switch stays
    // reachable so this panel can turn the node back on in place.
    const localDisabled = isLocal && settings !== null && !settings.enabled
    // A read that failed before anything was known: no switch state, or no
    // runtime state to show.
    const runtimeUnknown = runtime === null && (readError !== '' || settingsError !== '')
    const checkFailed = isLocal && (settings === null ? settingsError !== '' : runtimeUnknown)
    // The first install waits for the operator's one click; nothing spins
    // until a flow actually runs.
    const showInstallIntro =
        runtimeNeedsAttention &&
        !installApproved &&
        !setupRunning &&
        !rebootRequired &&
        !hasRootCommands &&
        !setupFailed
    // The agent runs on the stored inference selection and under the selected
    // scope's policy; the service refuses a turn without either, so say why
    // before sending one.
    const agentAvailable = sandboxOn && runtime?.state === 'ready' && !setupRunning
    let agentBlocker = ''
    if (!savedInference.provider || !savedInference.model) {
        agentBlocker =
            'Choose a provider and a model under Agent inference and save them before running the agent.'
    } else if (engineScope !== null && engines[engineScope] === false) {
        agentBlocker = `Sandbox jobs are turned off for ${engineLabels[engineScope]}. Turn its switch on beside Policy scope, or pick another scope.`
    } else if (!loading && policy === null) {
        agentBlocker = `No policy is configured for ${scopeLabel}, so the agent cannot run. Save one under Policy first.`
    }
    // Readable with the panel collapsed: what the runtime is waiting on.
    let summaryBadge: SummaryBadge | null = null
    if (checkFailed) summaryBadge = { label: 'Check failed', color: 'red' }
    else if (sandboxOn && runtimeNeedsAttention && !setupRunning) {
        if (rebootRequired) summaryBadge = { label: 'Reboot required', color: 'red' }
        else if (hasRootCommands) summaryBadge = { label: 'Needs your commands', color: 'red' }
        else if (setupFailed) summaryBadge = { label: 'Install failed', color: 'red' }
        else if (!installApproved) summaryBadge = { label: 'Install needed', color: 'gray' }
    }

    return (
        <details
            className="pair-paper w-full"
            onToggle={event => {
                const next = event.currentTarget.open
                setOpen(next)
                if (next && connected && !loading) void load()
            }}
        >
            <summary className="pair-accordion-summary justify-between p-4">
                <Flex align="center" gap="2">
                    <Flex align="center" gap="1">
                        <ExpandMore
                            style={{ fontSize: 14 }}
                            className={`transition-transform ${open ? 'rotate-180' : ''}`}
                        />
                        <Text kind="body/semibold/md">Sandbox</Text>
                    </Flex>
                    {summaryBadge && (
                        <Badge color={summaryBadge.color} kind="solid">
                            {summaryBadge.label}
                        </Badge>
                    )}
                </Flex>
                {isLocal && (
                    <Flex
                        align="center"
                        gap="2"
                        className="shrink-0"
                        onClick={event => event.stopPropagation()}
                    >
                        {(startingSetup || elevating || setupRunning) && (
                            <span
                                className="spinner-element-small"
                                role="status"
                                aria-label="Installing the sandbox runtime"
                            />
                        )}
                        <Text kind="body/regular/xs" className="text-subtle-color">
                            Sandbox enabled
                        </Text>
                        <Switch
                            size="small"
                            checked={enabled}
                            onCheckedChange={next => void toggleEnabled(next)}
                            onClick={event => event.stopPropagation()}
                            disabled={!connected || saving || settings === null}
                            aria-label="Enable sandbox jobs on this node"
                        />
                    </Flex>
                )}
            </summary>
            <Divider className="mx-4" />
            <Stack gap="3" className="p-4">
                {error && (
                    <InlineErrorBanner
                        severity="error"
                        message={error}
                        onClose={() => setError('')}
                    />
                )}
                {isLocal && settingsError && (
                    <InlineErrorBanner
                        severity="error"
                        message={`Could not read this node's sandbox settings: ${settingsError}`}
                    >
                        {/* Nothing loaded yet: read everything, editors
                            included. Otherwise re-read only the stored
                            settings, so unsaved drafts survive. */}
                        <Button
                            kind="secondary"
                            size="small"
                            disabled={!connected}
                            onClick={() =>
                                settings === null
                                    ? setSettingsAttempt(attempt => attempt + 1)
                                    : void rereadSettings()
                            }
                        >
                            Retry
                        </Button>
                    </InlineErrorBanner>
                )}
                {!isLocal && !remoteTarget && open && (
                    <Text kind="body/regular/sm">
                        This node is not a cluster member, so its sandbox policy cannot be read from
                        here.
                    </Text>
                )}
                {!isLocal && remoteTarget && (
                    <SandboxSubsection title="Sandbox policy (read-only)">
                        {remote ? (
                            <PeerPolicy policy={remote} name={memberName(nodeId)} />
                        ) : (
                            <Text kind="body/regular/sm">
                                {loading ? 'Loading…' : 'No policy reported by this node.'}
                            </Text>
                        )}
                        <Text kind="body/regular/sm" className="text-subtle-color">
                            Policies and job environment variables are edited on the node that runs
                            the agent.
                        </Text>
                    </SandboxSubsection>
                )}
                {localDisabled && (
                    <Text kind="body/regular/sm">
                        Sandbox is disabled on this node. Turn it on with the switch beside the
                        Sandbox title to edit its policy, job environment and NemoClaw inference
                        selection.
                    </Text>
                )}
                {isLocal && !localDisabled && (
                    <>
                        <FormField
                            slotLabel="Policy scope"
                            slotHelp={
                                engineScope
                                    ? 'Each provider can run agent jobs under its own sandbox policy. Without an override a provider inherits the default. The switch beside the dropdown enables or disables jobs for that provider.'
                                    : 'Each provider can run agent jobs under its own sandbox policy. Without an override a provider inherits the default. The switch beside the Sandbox title enables or disables jobs on this node.'
                            }
                        >
                            <Flex gap="3" align="center" wrap="wrap">
                                <Dropdown
                                    items={scopeItems}
                                    size="small"
                                    aria-label="Sandbox policy scope"
                                >
                                    {scopeLabel}
                                </Dropdown>
                                {engineScope !== null && (
                                    <Flex gap="2" align="center">
                                        <Text kind="body/regular/xs" className="text-subtle-color">
                                            Sandbox enabled — {engineLabels[engineScope]}
                                        </Text>
                                        <Switch
                                            size="small"
                                            checked={engines[engineScope] ?? true}
                                            onCheckedChange={next =>
                                                void toggleEngine(engineScope, next)
                                            }
                                            disabled={!connected || saving}
                                            aria-label={`Enable sandbox jobs for ${engineLabels[engineScope]}`}
                                        />
                                    </Flex>
                                )}
                            </Flex>
                        </FormField>
                        {(runtime === null ||
                            runtime.state !== 'ready' ||
                            setupRunning ||
                            rebootRequired) && (
                            <SandboxSubsection
                                title="Sandbox runtime"
                                badge={
                                    <Badge
                                        color={runtimeBadgeColor(runtime, runtimeUnknown)}
                                        kind="solid"
                                    >
                                        {runtime
                                            ? runtimeStateLabels[runtime.state]
                                            : runtimeUnknown
                                              ? 'Check failed'
                                              : 'Checking…'}
                                    </Badge>
                                }
                            >
                                {readError && (
                                    <InlineErrorBanner
                                        severity="error"
                                        message={`Could not check the sandbox runtime: ${readError}`}
                                    >
                                        <Button
                                            kind="secondary"
                                            size="small"
                                            disabled={!connected}
                                            onClick={() => void refreshSetup(false)}
                                        >
                                            Retry
                                        </Button>
                                    </InlineErrorBanner>
                                )}
                                {showInstallIntro && (
                                    <Stack gap="1">
                                        <Text kind="body/regular/sm">
                                            PAIR installs the sandbox runtime on this node once you
                                            start it here.
                                        </Text>
                                        <Text kind="body/regular/xs" className="text-subtle-color">
                                            NemoClaw and OpenShell are third-party software,
                                            installed from npm. Node.js 22 is installed under your
                                            home directory if it is missing. The sandbox
                                            agent&apos;s internet access follows the Internet access
                                            switch under Agent inference.
                                        </Text>
                                    </Stack>
                                )}
                                {runtime &&
                                    runtime.components
                                        .filter(component => !component.healthy)
                                        .map(component => (
                                            <Text
                                                key={component.name}
                                                kind="body/regular/xs"
                                                className="text-subtle-color"
                                            >
                                                {component.name}:{' '}
                                                {component.reason ||
                                                    (component.present
                                                        ? 'not healthy'
                                                        : 'not installed')}
                                            </Text>
                                        ))}
                                {setup &&
                                    setup.steps.map(step => (
                                        <Text
                                            key={step.name}
                                            kind="body/regular/xs"
                                            className={
                                                step.status === 'failed'
                                                    ? undefined
                                                    : 'text-subtle-color'
                                            }
                                            style={
                                                step.status === 'failed'
                                                    ? { color: 'var(--text-color-feedback-danger)' }
                                                    : undefined
                                            }
                                        >
                                            {setupStepNames[step.name] ?? step.name}:{' '}
                                            {setupStepLabel(step.status, setupRunning)}
                                            {step.detail ? ` — ${step.detail}` : ''}
                                        </Text>
                                    ))}
                                {rebootRequired && (
                                    <InlineErrorBanner
                                        severity="warning"
                                        message="The system packages were installed into a new system image, which only takes effect after a restart. Reboot this computer, then reopen PAIR: the install continues by itself."
                                    />
                                )}
                                {hasRootCommands && setup && (
                                    <>
                                        <Text kind="body/regular/xs" className="text-subtle-color">
                                            These commands need root. Use Run with admin prompt to
                                            authorize them now, or run them in a terminal and press
                                            Done — recheck.
                                        </Text>
                                        <TextArea
                                            size="small"
                                            aria-label="Commands requiring root"
                                            value={setup.sudoCommands.join('\n')}
                                            readOnly
                                            rows={setup.sudoCommands.length}
                                            className="font-mono"
                                        />
                                    </>
                                )}
                                {elevateError && (
                                    <InlineErrorBanner
                                        severity="error"
                                        message={`Run with admin prompt failed: ${elevateError}`}
                                        onClose={() => setElevateError('')}
                                    />
                                )}
                                {/* The service's own hand-off line repeats the
                                    two ways out; after a failed prompt the
                                    banner above says what happened instead. */}
                                {hasRootCommands && !elevateError && setup?.error && (
                                    <Text kind="body/regular/xs" className="text-subtle-color">
                                        {setup.error}
                                    </Text>
                                )}
                                {setupFailed && (
                                    <InlineErrorBanner
                                        severity="error"
                                        message={
                                            setup?.error ||
                                            failedStep?.detail ||
                                            'The install stopped before the runtime was ready.'
                                        }
                                    />
                                )}
                                {setupError && (
                                    <InlineErrorBanner
                                        severity="error"
                                        message={`The install did not start: ${setupError}`}
                                        onClose={() => setSetupError('')}
                                    />
                                )}
                                <Flex justify="end" gap="2">
                                    {hasRootCommands && (
                                        <Button
                                            kind="secondary"
                                            size="small"
                                            disabled={!connected || startingSetup || elevating}
                                            onClick={() => void startSetup()}
                                        >
                                            Done — recheck
                                        </Button>
                                    )}
                                    <Button
                                        kind="primary"
                                        color="brand"
                                        size="small"
                                        disabled={
                                            !connected ||
                                            startingSetup ||
                                            elevating ||
                                            setupRunning ||
                                            rebootRequired ||
                                            runtime === null ||
                                            runtime.state === 'unsupported-os'
                                        }
                                        onClick={() =>
                                            void (hasRootCommands ? elevateRoot() : startSetup())
                                        }
                                    >
                                        {runtime?.state === 'unsupported-os'
                                            ? 'Not supported on this platform'
                                            : setupRunning
                                              ? 'Installing…'
                                              : rebootRequired
                                                ? 'Reboot, then reopen PAIR'
                                                : elevating
                                                  ? 'Waiting for authorization…'
                                                  : startingSetup
                                                    ? 'Starting…'
                                                    : hasRootCommands
                                                      ? 'Run with admin prompt'
                                                      : setupFailed
                                                        ? 'Retry'
                                                        : 'Install sandbox runtime'}
                                    </Button>
                                </Flex>
                            </SandboxSubsection>
                        )}
                        {agentAvailable && (
                            <SandboxSubsection
                                title="Agent"
                                badge={
                                    agentRunning ? (
                                        <span
                                            className="spinner-element-small"
                                            role="status"
                                            aria-label="The agent is running"
                                        />
                                    ) : undefined
                                }
                            >
                                <Text kind="body/regular/xs" className="text-subtle-color">
                                    Ask NemoClaw&apos;s agent to do something on this node. It runs
                                    inside the sandbox under the {scopeLabel} policy, with{' '}
                                    {savedInference.model || 'the saved model'}
                                    {savedInference.provider
                                        ? ` from ${providerLabel(savedInference.provider)}`
                                        : ''}
                                    , and its internet access follows the Internet access switch.
                                    Prompts and answers stay on this screen only.
                                </Text>
                                {agentBlocker && (
                                    <InlineErrorBanner severity="warning" message={agentBlocker} />
                                )}
                                <TextArea
                                    size="small"
                                    aria-label="Agent prompt"
                                    placeholder="List the files in the sandbox's working directory and summarise them."
                                    value={agentPrompt}
                                    onValueChange={setAgentPrompt}
                                    resizeable="auto"
                                    rows={3}
                                    maxLength={16384}
                                    disabled={!connected || agentRunning}
                                />
                                {agentError && (
                                    <InlineErrorBanner
                                        severity="error"
                                        message={`The agent did not run: ${agentError}`}
                                        onClose={() => setAgentError('')}
                                    >
                                        <Button
                                            kind="secondary"
                                            size="small"
                                            disabled={!connected || agentRunning}
                                            onClick={() => void runAgentTurn()}
                                        >
                                            Retry
                                        </Button>
                                    </InlineErrorBanner>
                                )}
                                <Flex justify="end">
                                    <Button
                                        kind="primary"
                                        color="brand"
                                        size="small"
                                        disabled={
                                            !connected ||
                                            agentRunning ||
                                            agentPrompt.trim() === '' ||
                                            agentBlocker !== ''
                                        }
                                        onClick={() => void runAgentTurn()}
                                    >
                                        {agentRunning ? 'Running…' : 'Run'}
                                    </Button>
                                </Flex>
                                {agentTurns.map(turn => (
                                    <AgentTurnResult key={turn.job.id} turn={turn} />
                                ))}
                            </SandboxSubsection>
                        )}
                        <SandboxSubsection title="Policy">
                            <FormField
                                slotLabel={
                                    scope
                                        ? `Agent job policy (YAML) — ${engineLabels[scope]}`
                                        : 'Agent job policy (YAML)'
                                }
                                slotHelp={
                                    policy && scope
                                        ? policy.source === 'engine'
                                            ? `Own override — sha256 ${shortSha(policy.sha256)}`
                                            : `Inherits the default policy (sha256 ${shortSha(policy.sha256)}); saving here creates ${engineLabels[scope]}'s own override.`
                                        : policy
                                          ? `sha256 ${shortSha(policy.sha256)}`
                                          : "No policy is configured yet, so jobs are refused. PAIR's starter policy is shown below."
                                }
                            >
                                <TextArea
                                    size="small"
                                    aria-label="Sandbox policy YAML"
                                    placeholder={
                                        'version: 1\nfilesystem_policy:\n  read_only:\n    - /usr\n'
                                    }
                                    value={policyDraft}
                                    onValueChange={setPolicyDraft}
                                    resizeable="auto"
                                    rows={8}
                                    maxLength={65536}
                                    disabled={!connected || saving}
                                    className="font-mono"
                                />
                            </FormField>
                            {policy === null && starterPolicy !== '' && (
                                <Stack gap="2">
                                    <Text kind="body/semibold/sm">Starter policy</Text>
                                    <Text kind="body/regular/xs" className="text-subtle-color">
                                        No policy is configured for {scopeLabel}, so jobs are
                                        refused. This is PAIR&apos;s starter policy — copy it into
                                        the editor, then adjust it for this node.
                                    </Text>
                                    <TextArea
                                        size="small"
                                        aria-label="Starter sandbox policy"
                                        value={starterPolicy}
                                        readOnly
                                        rows={6}
                                        className="font-mono"
                                    />
                                    <Flex justify="end">
                                        <Button
                                            kind="secondary"
                                            size="small"
                                            disabled={!connected || saving}
                                            onClick={() => setPolicyDraft(starterPolicy)}
                                        >
                                            Use starter policy
                                        </Button>
                                    </Flex>
                                </Stack>
                            )}
                            <Flex gap="2" justify="end">
                                <Button
                                    kind="secondary"
                                    size="small"
                                    disabled={loading || saving}
                                    onClick={() => void load()}
                                >
                                    Reload
                                </Button>
                                <Button
                                    kind="primary"
                                    color="brand"
                                    size="small"
                                    disabled={!connected || saving || !policyDirty}
                                    onClick={() => void savePolicy()}
                                >
                                    Save policy
                                </Button>
                            </Flex>
                        </SandboxSubsection>
                        <SandboxSubsection title="Agent inference">
                            <Text kind="body/regular/xs" className="text-subtle-color">
                                The provider and model NemoClaw&apos;s sandbox uses for agent turns
                                — the model you chose for that provider. Saving runs `nemoclaw
                                inference set` on this node.
                            </Text>
                            {settings && !settings.nemoclawAvailable && (
                                <InlineErrorBanner
                                    severity="warning"
                                    message="The nemoclaw CLI was not found on this node. The selection is saved, but it cannot be applied until NemoClaw is installed."
                                />
                            )}
                            {applyError && (
                                <InlineErrorBanner
                                    severity="warning"
                                    message={`NemoClaw did not apply the selection: ${applyError}`}
                                    onClose={() => setApplyError('')}
                                />
                            )}
                            {internetApplyError && (
                                <InlineErrorBanner
                                    severity="warning"
                                    message={`NemoClaw did not change internet access: ${internetApplyError}`}
                                    onClose={() => setInternetApplyError('')}
                                />
                            )}
                            <FormField
                                slotLabel="Provider"
                                slotHelp={
                                    activeProviders.length === 0
                                        ? 'No provider is running on this node. Start one in Engine settings to choose it here.'
                                        : inference.provider
                                          ? `Applied to NemoClaw as ${inference.provider}. Only providers running on this node are listed.`
                                          : 'Only providers running on this node are listed.'
                                }
                            >
                                <Dropdown
                                    items={providerItems}
                                    size="small"
                                    aria-label="NemoClaw provider"
                                >
                                    {providerLabel(inference.provider)}
                                </Dropdown>
                            </FormField>
                            <FormField
                                slotLabel="Model"
                                slotHelp={
                                    providerModels.length > 0
                                        ? `Models this node reports for the selected provider: ${providerModels.slice(0, 6).join(', ')}${providerModels.length > 6 ? ', …' : ''}.`
                                        : providerEngine !== null && refreshingModels
                                          ? 'Refreshing the model list from this provider…'
                                          : providerEngine !== null
                                            ? 'No models reported by this provider yet. Reopen this panel or reselect the provider to refresh; you can still type the model.'
                                            : 'The model the sandbox agent runs with for that provider.'
                                }
                            >
                                {providerModels.length > 0 ? (
                                    <Dropdown
                                        items={modelItems}
                                        size="small"
                                        aria-label="NemoClaw model"
                                    >
                                        {inference.model || 'Select a model'}
                                    </Dropdown>
                                ) : (
                                    <TextInput
                                        size="small"
                                        aria-label="NemoClaw model"
                                        placeholder="qwen3.5:9b"
                                        value={inference.model}
                                        onValueChange={value =>
                                            setInference(current => ({ ...current, model: value }))
                                        }
                                        disabled={!connected || saving}
                                        className="font-mono"
                                    />
                                )}
                            </FormField>
                            <FormField
                                slotLabel="Sandbox name"
                                slotHelp="The NemoClaw sandbox the selection is applied to."
                            >
                                <TextInput
                                    size="small"
                                    aria-label="NemoClaw sandbox name"
                                    placeholder={defaultNemoClawSandbox}
                                    value={inference.sandbox}
                                    onValueChange={value =>
                                        setInference(current => ({ ...current, sandbox: value }))
                                    }
                                    disabled={!connected || saving}
                                    className="font-mono"
                                />
                            </FormField>{' '}
                            <Flex justify="between" align="center" gap="4" wrap="wrap">
                                <Stack gap="1">
                                    <Text kind="body/semibold/sm">Internet access</Text>
                                    <Text kind="body/regular/xs" className="text-subtle-color">
                                        Allow the sandbox agent to reach public sites on ports 80
                                        and 443 through NemoClaw&apos;s personal-open-internet
                                        policy preset; turning it off removes the preset. Loopback,
                                        link-local and cloud-metadata ranges stay blocked. On by
                                        default.
                                    </Text>
                                    {internetAccess && (
                                        <Text kind="body/regular/xs" className="text-subtle-color">
                                            This lets the agent reach any public site. If it only
                                            needs a few hosts, turn this off and allow those hosts
                                            under network_policies in the Policy section instead.
                                        </Text>
                                    )}
                                </Stack>
                                <Switch
                                    size="small"
                                    checked={internetAccess}
                                    onCheckedChange={setInternetAccess}
                                    disabled={!connected || saving}
                                    aria-label="Allow sandbox internet access"
                                />
                            </Flex>
                            <Flex justify="end">
                                <Button
                                    kind="primary"
                                    color="brand"
                                    size="small"
                                    disabled={
                                        !connected ||
                                        saving ||
                                        settings === null ||
                                        !nemoClawDirty ||
                                        inferenceIncomplete
                                    }
                                    onClick={() => void saveInference()}
                                >
                                    Save NemoClaw settings
                                </Button>
                            </Flex>
                        </SandboxSubsection>
                        <SandboxSubsection title="Job environment">
                            <Text kind="body/regular/xs" className="text-subtle-color">
                                NAME=value pairs passed to every sandboxed job. Not secret — the
                                node stores them in plain view; keep real credentials with OpenShell
                                providers.
                            </Text>
                            {rows.map((row, index) => (
                                <Flex key={index} gap="2" align="center">
                                    <TextInput
                                        size="small"
                                        aria-label="Variable name"
                                        placeholder="NAME"
                                        value={row.name}
                                        onValueChange={value =>
                                            setRows(current =>
                                                current.map((entry, i) =>
                                                    i === index ? { ...entry, name: value } : entry
                                                )
                                            )
                                        }
                                        disabled={!connected || saving}
                                        className="font-mono grow"
                                    />
                                    <TextInput
                                        size="small"
                                        aria-label="Variable value"
                                        placeholder="value"
                                        value={row.value}
                                        onValueChange={value =>
                                            setRows(current =>
                                                current.map((entry, i) =>
                                                    i === index ? { ...entry, value } : entry
                                                )
                                            )
                                        }
                                        disabled={!connected || saving}
                                        className="font-mono grow"
                                    />
                                    <Button
                                        kind="tertiary"
                                        color="neutral"
                                        size="small"
                                        aria-label="Remove variable"
                                        disabled={!connected || saving}
                                        onClick={() =>
                                            setRows(current =>
                                                current.filter((_, i) => i !== index)
                                            )
                                        }
                                    >
                                        Remove
                                    </Button>
                                </Flex>
                            ))}
                            <Flex gap="2" justify="end" align="center">
                                <Button
                                    kind="secondary"
                                    size="small"
                                    disabled={!connected || saving}
                                    onClick={() =>
                                        setRows(current => [...current, { name: '', value: '' }])
                                    }
                                >
                                    Add variable
                                </Button>
                                <Button
                                    kind="primary"
                                    color="brand"
                                    size="small"
                                    disabled={!connected || saving || !envDirty}
                                    onClick={() => void saveEnv()}
                                >
                                    Save environment
                                </Button>
                            </Flex>
                        </SandboxSubsection>
                        <SandboxSubsection title="Cluster peers">
                            {noPeers && (
                                <Text kind="body/regular/sm" className="text-subtle-color">
                                    {noPeersReason || 'No other cluster members to read.'}
                                </Text>
                            )}
                            {peerPolicies.map(peer => (
                                <PeerPolicy
                                    key={peer.nodeId}
                                    policy={peer}
                                    name={memberName(peer.nodeId)}
                                />
                            ))}
                        </SandboxSubsection>
                    </>
                )}
                {open && loading && (
                    <Text kind="body/regular/sm" className="text-subtle-color">
                        Loading…
                    </Text>
                )}
            </Stack>
        </details>
    )
}
