<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# nvpair-sandbox

Runs a job inside an **OpenShell** sandbox under a **node-owned policy**, and
lets other nodes read that policy.

This is the sandbox tier, separate from PAIR's inference router: PAIR routes
model requests, this service routes *execution* and keeps it inside a policy the
receiving node owns.

> Broker-supervised worker, surfaced in the desktop node cards. See "Desktop
> integration".

## What the receiving node owns

| File | Owner | Contents |
|---|---|---|
| `sandbox/policy.yaml` | node operator | base OpenShell policy (`version: 1`, `filesystem_policy`, `process`, `network_policies`, ...) — governs every job unless an engine override exists |
| `sandbox/policy-<engine>.yaml` | node operator | optional complete policy for one engine (`policy-ollama.yaml`, `policy-lmstudio.yaml`, `policy-llamacpp.yaml`); overrides the base for that engine's jobs |
| `sandbox/limits.json` | node operator | `max_timeout_seconds` (default 120), `max_output_bytes` (per stream, default 256 KiB, capped at 1 MiB so a job's reply fits the broker's frame limit), `allowed_commands` |
| `sandbox/env.json` | node operator | non-secret env vars injected into every job (secrets belong to OpenShell providers) |
| `sandbox/settings.json` | node operator | `enabled` (accept sandbox jobs at all), `engines` (per-provider switches; an absent engine is enabled), `internetAccess` (let the NemoClaw sandbox browse public sites, default on), `inference` (`provider`, `model`, `sandbox` — what NemoClaw's sandbox should infer with) and `installApproved` (the operator's standing approval to install the runtime, default off) |

Both default under PAIR's app-data directory. A job cannot run without a policy:
the service refuses rather than letting OpenShell fall back to its default.
Overrides are whole policies, never patches, and are keyed by the canonical
engine names (`ollama`, `lmstudio`, `llamacpp`, `colibri`).

## RPC methods (JSON-RPC 2.0 over stdio)

| Method | Params | Result |
|---|---|---|
| `sandbox:policy-get` | `{engine?}` | `{nodeId, sha256, policy, engine, source}` |
| `sandbox:policy-set` | `{policy, engine?}` | `{nodeId, sha256, engine, source}` |
| `sandbox:policy-default` | – | `{nodeId, sha256, policy}` — the starter policy shown when none exists |
| `sandbox:env-get` | – | `{nodeId, env}` |
| `sandbox:env-set` | `{env}` | `{nodeId, count}` |
| `sandbox:settings-get` | – | `{nodeId, enabled, internetAccess, inference, engines, installApproved, nemoclawAvailable}` |
| `sandbox:settings-set` | `{enabled, internetAccess, inference, engines?, installApproved?}` | `{nodeId, enabled, internetAccess, inference, engines, installApproved, nemoclawAvailable, applied, applyError?, internetApplied, internetApplyError?}` — an absent `installApproved` keeps the stored one |
| `sandbox:job-run` | `{command, timeoutSeconds?, engine?}` | `{id, kind, command, engine?, exitCode, stdout, stderr, truncated, timedOut, sandboxId, startedAt}` |
| `sandbox:agent-run` | `{prompt, timeoutSeconds?, engine?}` | a job record: `{id, kind: "agent", command: "", exitCode, stdout, stderr, ...}` — the prompt is never kept on the record |
| `sandbox:job-list` | – | `{jobs: [...]}` (last 50) |
| `sandbox:runtime-get` | – | `{nodeId, state, components[]}` — probe of the host's sandbox runtime (platform, Node.js/npm, host tools, Podman, gateway, OpenShell, NemoClaw); `state` is `ready`, `not-installed`, `installed-broken`, or `unsupported-os` |
| `sandbox:setup-run` | – | `{nodeId, started}` — start the user-level install/repair of the runtime (glibc 2.28+ Linux only; refuses when one is already running); records `installApproved` |
| `sandbox:setup-elevate` | – | `{nodeId, started}` — run the flow's pending root commands under one `pkexec` authorization prompt, then resume the setup (or ask for a reboot); records `installApproved` |
| `sandbox:setup-status` | – | `{nodeId, setup: {running, finished, state?, error?, rebootRequired?, steps[], sudoCommands?}}` — progress of the running or last setup flow |
| `sandbox:policies` | `{peers?: [{nodeId, url}]}` | `{nodeId, local, peers[], reason?}` |

`engine` scopes the policy surface to one engine: a read returns the engine
override when one exists, else the base with `source: "default"` (inherited);
a write with `engine` creates or replaces that engine's override and never
touches the base policy. An empty/absent `engine` always means the base.
`source` is `"engine"` or `"default"` accordingly.

`sandbox:policy-default` returns the built-in starter document. It is a display
and prefill default only: nothing is written, and a job still refuses to run
until the operator saves a policy.

`sandbox:settings-set` persists first, then hands the configuration to NemoClaw
on the node:

- inference — `nemoclaw inference set --model <model> --provider <provider>
  --sandbox <name>`;
- internet access on — `nemoclaw <sandbox> policy add personal-open-internet
  --yes`, NemoClaw's broad public-egress preset (any host on ports 80/443, with
  loopback, link-local and unspecified ranges still blocked);
- internet access off — `nemoclaw <sandbox> policy remove
  personal-open-internet --yes`, which revokes the preset from a sandbox that is
  already browsing instead of only skipping future applies.

Internet access is **on by default** (`internetAccess: true`) and the saved
choice is enforced at startup, so a fresh node can browse without hand-writing a
policy and a node turned off stays offline across restarts. It is independent of
the inference selection: the preset is applied even when no provider/model is
chosen. A missing or failing NemoClaw CLI does not reject the write: the choices
are kept and the receipt carries `applied` / `applyError` and `internetApplied` /
`internetApplyError` (for either direction). While `enabled` is false,
`sandbox:job-run` is refused; reads and edits stay available so the switch can
be turned back on. `nemoclawAvailable` reports whether the CLI resolves on this
node. `engines` carries the per-provider switches: a write is a full replace,
so a caller that edits one provider's flag must send the others through too
(omitting `engines` entirely resets every provider to enabled). An engine
absent from the map is enabled, and the global `enabled` dominates: while it is
false every engine is off regardless of its own flag.

The enable flags are a **hard gate** on execution, not a hint: `sandbox:job-run`
and `sandbox:agent-run` refuse while the node switch is off
(`sandbox is disabled on this node`) or while the job's engine is off
(`sandbox is disabled for engine "<e>" on this node`, `-32000`). Reads, edits
and the settings write itself stay available, so the switch can always be
turned back on.

Installing the runtime fetches third-party software (NemoClaw and OpenShell
from npm, and Node.js when the host lacks a recent one), so the first install
waits for one explicit action: `sandbox:setup-run` or `sandbox:setup-elevate`
records `installApproved`. From then on, a node whose switch is on installs and
repairs its runtime without another click: at worker start, when a write turns
`enabled` on, and when a runtime read finds an approved runtime degraded (a
reboot cleared the gateway address, a sandbox stopped). The write itself is
answered first; detection and installation run off the request path, and
root-only steps still stop for the operator exactly as they do for a manual
start.

### Notifications

`sandbox:readiness {ready}` reports whether this node's sandbox can take jobs
now: `ready` is the switch (`enabled`) and a Ready runtime together. It is sent
on every change and never repeats an unchanged value. The runtime half comes
from each detection — the one at worker start, every `sandbox:runtime-get`, the
setup flow's verification, and a re-check every 5 minutes while the sandbox is
on — and a `sandbox:settings-set` reports the switch half at once. Nothing is
sent before the first detection. The broker turns it into the `sr` discovery
marker that the "prefer nodes with a ready sandbox" routing setting reads.

Each `sandbox:agent-run` turn is announced as a workload, so it appears in
PAIR's **Jobs** view: `workload:started` right before its sandboxed process
starts, then `workload:completed` (exit 0) or `workload:errored` (non-zero
exit, timeout, or a process that could not be waited for). The payload is the
engine proxy's `{workloadInfo}` shape from the `nvpair-workload-manager` spec
(§6) plus `kind: "agent"`:

| Field | Value |
|---|---|
| `id` | the job id the response carries |
| `kind` | `"agent"` |
| `engine`, `model` | the saved inference selection: `ollama-local` → `ollama`, `lmstudio`, `llamacpp`, `colibri` |
| `runId` | a nonce minted at worker start |
| `state` | `running`, then `completed` or `failed` |
| `originatedFrom` | `""` — the broker stamps this node, as it does for the proxy |
| `scheduledOn` | `--node-id` |
| `createdAt`, `startedAt`, `completedAt` | epoch ms of the turn |
| `error` | `exited with code N`, `timed out after N s`, or the wait error |
| `seq` | `1`, then `2` |

The prompt and the output (`stdout`, `stderr`) are never in the payload: the
broker stores, broadcasts and persists it. A turn refused before it starts (no
policy, no CLI, switch off) announces nothing, and neither does a turn whose
provider has no PAIR engine behind it (a hosted provider), since the Jobs view
files every workload under an engine. `sandbox:job-run` command jobs are not
announced. The broker routes these events exactly like the proxy's, so peers
receive them through `nvpair-workload-manager` too; that worker forwards the
spec's fields only, so a peer shows the turn as an ordinary job of that engine
and model, without the agent mark.

## Runtime detection and auto-install

`sandbox:runtime-get` probes the host pieces a sandboxed job needs — the Linux
platform, Node.js/npm, the host tools NemoClaw calls (`lsof`, `strings`, `zstd`,
`ip`), Podman and its user socket, the OpenShell CLI and gateway, NemoClaw and
the registered sandbox — and reports each component plus an overall state:
`ready`, `not-installed`, `installed-broken`, or `unsupported-os`. Binaries
resolve **user-local first** (`~/.npm-global/bin`, `~/.local/bin`, nvm's newest
installed Node, Volta, fnm, asdf, mise, and the Nix profile), then PATH and the
usual sbin directories: a GUI-launched app does not read the operator's shell rc
files, so a Node installed with a version manager must still resolve. The nvm
lookup covers `$NVM_DIR`, `~/.nvm` and the XDG location (`$XDG_CONFIG_HOME/nvm`,
`~/.config/nvm`); the Nix XDG profile (`~/.local/state/nix/profile/bin`) and
Homebrew on Linux are searched too. Probes run with those dirs prepended to
PATH and the sbin dirs appended, so an npm shim whose shebang is
`#!/usr/bin/env node` uses the same Node rather than failing to find it, and
NemoClaw finds `ip` on distributions that keep it out of a desktop user's PATH.
NemoClaw's current release (0.1.0) requires Node.js 22.19.0 or newer and npm 10
or newer. Distribution packages are usually older (Debian 13 ships 20, Ubuntu
24.04 ships 18), so where the host has no such pair the setup flow installs its
own Node.js (see the `node` step) rather than a distro package NemoClaw would
reject; its bin dir leads the user-local lookup above. Rootless Podman must run
on cgroups v2: a host without `/sys/fs/cgroup/cgroup.controllers` reports the
Podman component broken with that reason, since NemoClaw's preflight refuses it
and no package changes it. A musl host (Alpine and friends) or a
glibc host older than 2.28 is `unsupported-os` with a platform reason:
OpenShell's gateway is a glibc 2.28+ binary, so installing packages cannot make
it run. The libc is read from `ldd --version`; when `ldd` is missing (a minimal
Alpine image) or prints neither banner, a musl loader in `/lib` without a glibc
loader decides, so a glibc host that merely has Debian's `musl` package
installed stays supported.

Whether the sandbox is registered comes from `nemoclaw list --json`: a row whose
`name` is the sandbox's (`--nemoclaw-sandbox`, default `nemoclaw`). The
plain-text listing is never matched, because its empty form ("No sandboxes
registered. Run `nemoclaw onboard` ...") names the CLI itself; an output without
a sandbox list is an unhealthy CLI, never "no sandbox". The sandbox component
then reads the `Phase:` line from `nemoclaw <name> status`, not its exit
status: that command also exits non-zero when only the inference route is
unhealthy, and an inference selection is the panel's job, not a reason to
reinstall the runtime. Probe output has terminal colour sequences stripped
before it is matched (OpenShell colours even into a pipe). Concurrent reads share
one probe run: NemoClaw serializes its state operations behind a migration lock,
so overlapping probes would fail each other, and one `list` answers both the CLI
health and the registered-sandbox question. The NemoClaw reads are bounded at
15 s and the other probes at 5 s; every probe runs in its own process group, so
a deadline also ends what the probe started, and one that daemonizes cannot hold
the shared run open.

### NemoClaw environment

NemoClaw keys its state root (`~/.nemoclaw/gateways/<port>`), its sandbox
registry and its OpenShell gateway name (`nemoclaw-<port>`) on
`NEMOCLAW_GATEWAY_PORT`. Every child the worker starts — detection probes, setup
commands, `exec` jobs, agent turns, `inference set` and the internet-access
preset — therefore runs with `NEMOCLAW_GATEWAY_PORT=17670` and
`NEMOCLAW_GATEWAY_RUNTIME=podman`, plus `NO_COLOR=1`; onboarding alone adds
`NEMOCLAW_PROVIDER=ollama`. A non-empty value already in the worker's
environment wins, so an operator who exported their own port or provider keeps
it. Without this, a sandbox the flow onboarded on 17670 would be invisible to
the next probe and unreachable for jobs, because a call without the port opens
the default (8080) registry. The worker's own NemoClaw configuration calls take
turns, since NemoClaw fails the second of two overlapping state operations.

The gateway component asks OpenShell about that port's gateway by name
(`openshell status --gateway nemoclaw-17670`, or `nemoclaw` on port 8080):
plain `openshell status` reports whichever gateway is active, which can be a
different one that is up while PAIR's is down. A gateway OpenShell has no record
of ("No gateway configured.") is missing rather than broken, since onboarding
creates it.

A sandbox an operator onboarded by hand with NemoClaw's defaults lives in the
port-8080 registry, which PAIR's probes do not read. Before onboarding, the
setup flow therefore checks that registry once, without running anything
against it: when it already holds the sandbox, the onboard step stops with a
detail naming both ports instead of building a second sandbox and gateway beside
it. Start PAIR with `NEMOCLAW_GATEWAY_PORT=8080` (for example in
`~/.config/environment.d/`) to use that sandbox, or remove it with
`nemoclaw <name> destroy` for PAIR to onboard its own.

Once the install is approved, the flow starts **by itself** whenever the
sandbox is enabled and detection finds the runtime `not-installed` or
`installed-broken`: at worker startup, when `sandbox:settings-set` turns the
switch on, and when a `sandbox:runtime-get` finds the runtime degraded. It does
so once per degradation: a flow that stops short of `ready` (root commands, a
failed step, a reboot) is not repeated on the worker's own initiative until the
operator starts one or the worker restarts, so a stop that needs the operator
does not loop. A flow that reaches `ready` then re-applies the saved inference
and internet choices, since that is the first moment NemoClaw can accept them.
`unsupported-os` is terminal: the flow does not offer commands that cannot
change the platform.

`sandbox:setup-run` starts the same Linux-only, user-level install/repair flow
on demand, with ordered steps (system packages, podman socket, gateway address,
snap shadow, Node.js, NemoClaw npm install, onboard-or-recover, verify). The
system-packages step installs only the prerequisites detection found missing,
using the host's own package manager (`apt-get`, `dnf`/`yum`, `zypper`,
`pacman`, `xbps-install`, or `apk`, and on image-based hosts `rpm-ostree` or
`transactional-update`) instead of handing every distribution a Debian command.
Node.js and npm are deliberately not in that package list: distro versions are
often below NemoClaw's floor. The `node` step installs PAIR's own instead,
user-level and without root: the official Node.js 24.22.1 (the Active LTS line)
linux tarball for x86_64 or arm64, fetched over HTTPS from nodejs.org (or the
https mirror in `NODEJS_ORG_MIRROR`), checked against the `SHASUMS256.txt`
published beside it, and unpacked into `$XDG_DATA_HOME/nvidia-pair/node/v24.22.1`
(`~/.local/share/nvidia-pair/...` by default). Nothing is unpacked from a
download whose digest does not match, archive entries that would land outside
that tree fail the install, and the tree appears at its final path only once it
is complete. A host where Node.js already meets the floor skips the step; other
architectures stop there with the manual instruction. The podman-socket step asks
`systemctl --user is-active podman.socket` (not `is-enabled`) and reads the
printed state: a `systemctl` binary alone does not mean a user manager runs
(WSL without systemd, OpenRC or runit hosts, containers), so only a state from
the user bus lets the flow run `systemctl --user enable --now`. Without one it
accepts a live Podman API socket and otherwise stops with the manual fallback,
`podman system service --time=0`. The socket is located from
`podman info --format {{.Host.RemoteSocket.Path}}` (a `unix://` prefix, which
Podman prints when a remote URI is configured, is stripped), then
`$XDG_RUNTIME_DIR/podman/podman.sock`, then `/run/user/<uid>/podman/podman.sock`
(`/run/podman/podman.sock` for root). A musl host, or one whose glibc predates
2.28, stops before the root command block, because no package can make the
glibc gateway run.

The flow never runs anything requiring root silently: steps that do halt it and
surface the exact commands in `sudoCommands` for the operator to run by hand;
starting the flow again after that resumes where it stopped (satisfied steps
skip). `sandbox:setup-elevate` offers the other path: the worker runs that same
service-owned pending list through `pkexec --disable-internal-agent`, so the
desktop's polkit agent asks for authorization, and resumes the flow on success.
The whole list runs under one authorization: a single command runs as itself,
so the dialog names it; several run as one `/bin/sh -c` script that stops at the
first failure, every word shell-quoted. On an image-based host the authorized
packages land in a new deployment, so instead of resuming, the flow reports
`rebootRequired` and resumes at the worker's next start, after the reboot.
pkexec is taken from a fixed list (`/usr/bin/pkexec`, then NixOS's
`/run/wrappers/bin/pkexec`), and each command's program is resolved to an
absolute path in the system directories (`/usr/local/sbin` … `/bin`, NixOS's
`/run/current-system/sw/bin`) before pkexec sees it, so the worker's PATH never
decides what runs as root and an `ip` kept in `/usr/sbin` is still found. The
renderer never supplies a command, and a dismissed prompt (or a session without
a polkit agent) leaves the copy-ready block in place with the reason. The
gateway-address check matches `inet 169.254.2.2/` in
`ip -o -4 addr show dev lo`, so neighbouring addresses such as `169.254.2.20`
do not count. The address does not survive a reboot, so on a systemd host
(`/run/systemd/system` exists) the step writes a oneshot unit to
`~/.local/share/nvidia-pair/nvpair-sandbox-loopback.service`
(`ExecStart=ip address replace 169.254.2.2/32 dev lo`,
`WantedBy=multi-user.target`) and hands over the commands that install, enable
and start it as `/etc/systemd/system/nvpair-sandbox-loopback.service`: one
authorization covers every later boot. Other hosts get the single `ip` command
and need it again after a reboot. Purging the Debian package removes the unit. A registered sandbox whose `Phase:` is `Ready` is
skipped even when `status` exits non-zero for inference; a
registered-but-not-ready sandbox takes the recovery path (`start` + `gateway
restart`, then a bounded wait for `Ready`) instead of re-onboarding. A failed
`nemoclaw list --json` stops the step
rather than onboarding, because it cannot distinguish an absent sandbox from a
busy gateway. Onboarding runs non-interactively and accepts NemoClaw's
third-party notice as part of the operator's install approval, so a prompt
cannot end the flow. With the default `ollama` provider, NemoClaw needs an Ollama
API on `127.0.0.1:11434`, which PAIR's Ollama facade serves; the step checks
that it answers first and otherwise stops with "start the Ollama engine in
PAIR", because NemoClaw would install Ollama with sudo (impossible without a
terminal) or start a daemon of its own beside PAIR's. `--no-ollama-autostart`
keeps it from doing the latter. When the saved inference selection is an
Ollama model, onboarding gets it as `NEMOCLAW_MODEL`, so NemoClaw does not pick
and pull a default of its own; an operator's own `NEMOCLAW_PROVIDER` or
`NEMOCLAW_MODEL` wins, and a non-Ollama provider skips the check. GPU
passthrough is used when the host has the NVIDIA container toolkit (`nvidia-ctk`)
and a CDI spec (`/etc/cdi/nvidia.yaml` or `/var/run/cdi/nvidia.yaml`):
onboarding then passes `--sandbox-gpu` instead of `--no-gpu`. When NemoClaw's
own GPU check fails and advises `--no-gpu`, the step onboards once more on CPU
and says so. The step detail names GPU or CPU and the model. The flow installs `nemoclaw@latest`: the npm registry keeps only
the current release (on 2026-10-28 it lists 0.1.0 alone, and the 0.0.135 an
earlier pin named answers 404), so a pin fails on every fresh host at the next
upstream publish; NemoClaw pins the OpenShell it provisions, and the verify step
stays the referee. Install command output is never logged; a failed step's
detail is its fixed text plus the bounded tail (the last 512 bytes) of the
command's error, with colour stripped and credential-shaped values (`token=`,
`password:`, bearer headers, `nvapi-` keys) replaced by `[redacted]`. The flow
outlives the request that started it but not the worker: shutdown stops its
install commands with the rest.

### Linux distribution support

PAIR's detection and root-command handoff are distro-aware. NemoClaw itself is
not: upstream lists Ubuntu/Debian as the installer path and calls other Linux
distributions unsupported because its shell installer assumes `apt-get`. PAIR
installs NemoClaw with npm and performs its own package step, so it can prepare
other glibc hosts, but that is PAIR compatibility, not an upstream validation
claim. The commands below show the full prerequisite set; the flow installs only
the packages that are actually missing.

| Host family | Package manager | Commands PAIR hands over | Upstream NemoClaw |
|---|---|---|---|
| Debian/Ubuntu and derivatives | `apt-get` | `sudo apt-get update`, then `sudo apt-get install -y podman lsof binutils zstd iproute2` | Linux/Docker path tested on Ubuntu 24.04; Ubuntu 26.04 preflight only |
| Fedora/RHEL/Rocky/Alma | `dnf` (or `yum`) | `sudo dnf install -y podman lsof binutils zstd iproute` | Non-Debian distributions listed unsupported; unvalidated |
| Fedora Atomic (Silverblue, Kinoite, Bazzite) | `rpm-ostree` on a booted ostree deployment | `sudo rpm-ostree install --idempotent podman lsof binutils zstd iproute`, then a reboot | Unvalidated |
| openSUSE | `zypper` | `sudo zypper --non-interactive install podman lsof binutils zstd iproute2` | Unvalidated |
| openSUSE MicroOS/Aeon/Kalpa | `transactional-update` | `sudo transactional-update --non-interactive pkg install podman lsof binutils zstd iproute2`, then a reboot | Unvalidated |
| Arch/Manjaro | `pacman` | `sudo pacman -S --needed --noconfirm podman lsof binutils zstd iproute2` | Unvalidated |
| Void (glibc) | `xbps-install` | `sudo xbps-install -Sy podman lsof binutils zstd iproute2` | Unvalidated |
| Alpine and other musl hosts | `apk` (mapped) | Refused before the package step | Unsupported: OpenShell's gateway needs glibc 2.28+ |
| glibc older than 2.28 | Detected, but not used | Refused before the package step | Unsupported: OpenShell's gateway needs glibc 2.28+ |

The mapping is by package-manager binary rather than `/etc/os-release`, so
derivatives (Mint, Pop, Rocky, Manjaro, ...) inherit the right command. Image-based
hosts are the exception the binary alone cannot tell: `rpm-ostree` is chosen only
when `/run/ostree-booted` exists, `transactional-update` whenever it is installed,
and both come before the classic manager their images also carry, because that
manager cannot write the read-only root; the step's detail then asks for a reboot.
`apt-get update` comes first because a fresh install or an old image has empty or
stale package lists. `ip` is published as `iproute2` everywhere except dnf, yum and
rpm-ostree (`iproute`). A host with none of those managers (NixOS, Gentoo,
Slackware) is told which prerequisites are missing and to use its own package
manager, rather than being handed a command that cannot run. The `apk` mapping
remains so detection is complete, but a normal Alpine host is refused at the
platform gate before it is used.

Other limits that are real today:

- **glibc:** OpenShell 0.0.116's gateway binary requires glibc 2.28 or newer.
  That is why Alpine and other musl distributions cannot finish onboarding even
  though the OpenShell CLI itself is static. Hosts older than glibc 2.28 cannot
  run the native gateway either, so PAIR reports both cases as
  `unsupported-os` before offering any package command. NemoClaw offers only a
  Docker-only compatibility container for the old-glibc case, which PAIR's
  rootless-Podman path does not enable. NemoClaw's validated Linux baseline is
  Ubuntu 24.04; other glibc hosts may work but are not validated upstream.
- **Node.js/npm:** Node.js 22.19.0+ and npm 10+ are required. PAIR does not
  install them from distro packages, because Debian 13 ships Node 20, Rocky 9
  defaults below the floor, and a distro npm may be root-owned; it installs its
  own user-level Node.js 24.22.1 on x86_64 and arm64 instead. On other
  architectures, install a current Node with nvm or another version manager; the
  flow detects it and resumes.
- **Rootless Podman:** NemoClaw calls native rootless Podman on Linux "tested
  with limitations". It requires a qualified current-user socket, rootless
  service, cgroups v2, bridge networking and DNS, and `lsof` on `PATH`. PAIR
  installs `lsof`, checks the socket and refuses a cgroups v1 host up front, but
  does not configure cgroups or bridge networking; NemoClaw's own preflight
  remains the final gate and fails closed.

`sandbox:setup-status` reports the running or last flow so the panel can poll
it: `{running, finished, state, error, rebootRequired, steps: [{name, status, detail?}], sudoCommands}`.
Every stop carries `error`: the instruction for root commands, the reboot
request, or the failed step's own detail.

Unknown methods return `-32601`. There is no generic exec method. `sandbox:policies`
without `peers` fans out to the static `--peer` set; with `peers`, the request list
replaces it (the desktop passes cluster members this way). `sandbox:env-set` takes
the full replacement set — non-secret `NAME=value` pairs, max 64, single-line
values up to 4 KiB.

## Execution

Two containment paths, selected once at startup with `--backend`:

`--backend openshell` (the default) creates a fresh ephemeral sandbox per job:

```
openshell sandbox create --no-keep --output json \
  --policy <policy.yaml> -- /bin/sh -c "<command>"
```

The command is passed as a single argv element — PAIR never re-parses it — and
containment is OpenShell's kernel-enforced policy (filesystem via Landlock,
network via the sandbox proxy).

`--backend nemoclaw` instead runs each job inside the operator's already
registered NemoClaw sandbox, which NemoClaw itself configured and manages:

```
nemoclaw <sandbox> exec --timeout <seconds> -- /bin/sh -c "<command>"
```

`sandbox:agent-run` always uses NemoClaw — an agent turn only exists there:

```
nemoclaw <sandbox> agent -m "<prompt>" --agent main
```

The prompt is a distinct argv element (it can never be re-parsed as CLI
options), is never stored on the job record, and is never logged; the job's
`stdout` carries the agent's answer like any other job output.

Both paths add the same cost bounds:

- timeout clamped to `max_timeout_seconds`, process group killed on expiry
- stdout/stderr capped at `max_output_bytes` each (at most 1 MiB)
- the CLI runs with the NemoClaw environment (see "NemoClaw environment"), so
  `exec` and `agent` reach the sandbox the setup flow onboarded
- optional `allowed_commands` gate on the command's first token
- node-owned env vars appended as sorted `--env NAME=value` flags on the
  openshell path (the service logs variable names at most, never values); the
  NemoClaw sandbox keeps its own environment

A missing CLI for the selected path is a hard error
(`openshell-unavailable` / `nemoclaw` missing); there is no unconfined fallback,
and neither path ever runs the command on the host.

## Serving policy to peers

`--serve 127.0.0.1:14324` exposes `GET /v1/policy` returning
`{nodeId, sha256, policy}`. With `--cluster-dir` pointing at a clustered node it
serves TLS and requires a client certificate pinned to a known peer (403
otherwise). Without cluster identity the surface is plaintext and must stay on
loopback.

Fan-out is opt-in per peer:

```bash
nvpair-sandbox --peer node-b=https://10.0.0.5:14324 --cluster-dir ~/.config/.../cluster
```

`--allow-plaintext` exists only for a loopback test and is rejected for any
non-loopback peer URL.

Peers are read concurrently with a 5s budget each; a dead or unpinned peer is
reported `reachable: false` with an error and never fails the whole call. A
returned digest that does not match the policy bytes is treated as unreachable.

## Shutdown

The worker stops on stdin EOF (the broker closed its pipe, or died) or on
SIGINT/SIGTERM. It then cancels what is still running — jobs, probes and the
setup flow each run in their own process group, which the cancellation kills, so
nothing it started outlives it — and gives in-flight requests up to 2 s to
answer, inside the broker's 3 s stop grace. A request still running at EOF is
therefore cancelled, not finished: keep stdin open while a job runs, as the demo
below does.

## Demo

`--settings` points at a switched-off settings file so the demo does not start
the runtime install flow; job requests still need the switch on.

```bash
printf '{"enabled":false}\n' > /tmp/sbx/settings-off.json

# 1. policy round-trip
{ printf '%s\n' '{"jsonrpc":"2.0","id":1,"method":"sandbox:policy-set","params":{"policy":"version: 1\nfilesystem_policy:\n  read_only: [/usr]\n"}}'; sleep 1; } \
  | ./nvpair-sandbox --policy /tmp/sbx/policy.yaml --settings /tmp/sbx/settings-off.json

# 2. runtime detection on this host
{ printf '%s\n' '{"jsonrpc":"2.0","id":2,"method":"sandbox:runtime-get"}'; sleep 45; } \
  | ./nvpair-sandbox --policy /tmp/sbx/policy.yaml --settings /tmp/sbx/settings-off.json

# 3. allowed and denied jobs (with the switch on; the policy must block
#    /etc/shadow inside the sandbox)
{ printf '%s\n' '{"jsonrpc":"2.0","id":3,"method":"sandbox:job-run","params":{"command":"cat /etc/hostname"}}' \
                '{"jsonrpc":"2.0","id":4,"method":"sandbox:job-run","params":{"command":"cat /etc/shadow"}}'; sleep 130; } \
  | ./nvpair-sandbox --policy /tmp/sbx/policy.yaml
```

## Verification status

Verified on a Linux host: `go test ./...`, `go vet`, gofmt, build, the policy
round-trip above with a stable digest, refusal to run without a policy, `-32601`
for unknown methods, and two-instance fan-out including dead-peer isolation.

Re-verified 2026-10-28 after the Linux portability fixes (Go 1.25 container on
WSL2 Ubuntu 26.04): gofmt, `go vet`, `go test -race ./...`, and builds for
linux, darwin and windows on amd64 and arm64.

- **Windows host** (2026-10-29, Windows 10 22H2, Go 1.27): `go vet` clean and
  `go test ./...` green — 183 pass, 43 skip. The skipped tests drive Linux-only
  paths (shell-script fakes, the symlinks in a Node.js release, Unix directory
  layouts) and call `unixOnly`; the store round trips keep running there and
  skip only their `0600` mode check. The same tests cross-compiled for
  linux/amd64 and run on WSL2 Ubuntu: 226 pass, none skipped. The windows/amd64
  binary answers `sandbox:runtime-get` with `unsupported-os` and an empty
  `components` list, and refuses `sandbox:setup-run`.
- **Distro matrix**, the linux/amd64 binary in clean containers: Ubuntu 24.04,
  Debian 12 and 13, Fedora, Rocky 9, openSUSE Tumbleweed, Arch, Void (glibc,
  which ships no `ldd`), Alpine 3.22, Debian 10 (glibc 2.28) and Debian 9
  (glibc 2.24). Every glibc host from 2.28 up reported `not-installed` and got
  its own manager's command for exactly the missing packages (`apt-get update`
  first on Debian and Ubuntu); Alpine stopped at the musl gate and Debian 9 at
  the glibc 2.28 gate. Each container answered within its driver's waits.
- **Flow on a fake host** (Debian 12 with a real `systemctl` but no user bus,
  fake Podman/OpenShell/NemoClaw recording their calls): without a Podman socket
  the flow stops with the `podman system service --time=0` fallback instead of
  running `systemctl --user`; with a live socket that `podman info` reports as
  `unix://...`, an empty `list --json` behind a Node warning leads to
  onboarding (not recovery), a coloured `Phase: Ready` with exit status 1
  verifies `ready`, every NemoClaw call carries `NEMOCLAW_GATEWAY_PORT=17670` and
  `NEMOCLAW_GATEWAY_RUNTIME=podman`, and only onboarding carries
  `NEMOCLAW_PROVIDER=ollama`. The default-port registry is read once, before
  onboarding, and nothing else runs against it.
- **Real host** (WSL2 Ubuntu 26.04, rootless Podman 5.7, OpenShell 0.0.116,
  NemoClaw 0.1.0 under nvm, nothing onboarded): detection reports
  `not-installed`, with "no onboarded NemoClaw sandbox" and PAIR's gateway
  `nemoclaw-17670` missing. The previous build reported `installed-broken`
  ("registered but not running") on the same host, because the empty listing
  names the CLI, and counted a leftover default-port gateway as PAIR's. A spy CLI confirmed the gateway
  environment, and that an operator's exported port is kept. On stdin EOF the
  worker exits at once and leaves no probe running.

Automatic install, 2026-10-28, on the same WSL host (systemd, cgroups v2, NVIDIA
container toolkit with a CDI spec):

- **Node.js install for real**: v24.22.1 downloaded from nodejs.org, checked
  against `SHASUMS256.txt` and unpacked in about 10 s; `node` and `npm` (11.19.1)
  ran through the worker's child PATH and detection reported Node healthy.
- **Approved flow driven like the panel**: with `enabled` and `installApproved`
  saved, the worker started the flow by itself, stopped at the gateway address
  and handed over the boot-unit commands (install, `daemon-reload`, `enable`,
  `restart`); run with sudo, they left `nvpair-sandbox-loopback.service` enabled
  and active with `169.254.2.2/32` on `lo`, and "Done — recheck" resumed through
  to onboarding with `--sandbox-gpu`, `--no-ollama-autostart` and the chosen
  model. Onboarding then stopped because the host's own Ollama build could not
  load any model (no `llama-server` runner); the failed step and `error` carried
  NemoClaw's tail ("Ollama model 'qwen3:1.7b' unavailable"), as designed.

Not covered: a completed onboarding (on this host it needs a working Ollama),
the job and agent runs that follow it, the arm64 binary at runtime (built, not executed: no emulation on the
test host), and package availability in each distribution's repositories. The
matrix is a detection and command-mapping check, not end-to-end validation of
NemoClaw on each distribution.

Not yet verified — the OpenShell sandbox has never started on a host with the
snap Docker package (`/var/snap/docker/…`), which OpenShell 0.1.4 cannot drive
(NVIDIA/OpenShell#3880, #3842; the
[install docs](https://docs.nvidia.com/openshell/dev/about/installation) state
the snap is unsupported outright). Reproduced 2026-10-20: with the gateway up
and mTLS working, the sandbox and supervisor containers exit 255 immediately
after start, surfacing `ControlSupervisorStartFailed: Docker sandbox exited
before supervisor became ready`. Notes for a snap-Docker host: gateway
auto-detection finds no driver, so set `OPENSHELL_COMPUTE_DRIVER=docker` (e.g.
in `~/.config/openshell/gateway.env`), and the packaged user systemd unit fails
to reach the docker socket while a direct `openshell-gateway` run does not —
start the binary directly on the registered endpoint. Consequently:

- an allowed and a denied job executed inside a **real** sandbox — the runner's
  argv, timeout, output cap and fail-closed behaviour are covered only by unit
  tests against a fake CLI
- **two-node mTLS fan-out** with real cluster certificates — the peer path is
  covered with an injected client and loopback instances

Both need a container runtime OpenShell can drive (native Docker Engine or
rootless Podman). No code change is required for either.

## Desktop integration

### Feature: the Sandbox accordion

Every Linux node card has a **Sandbox** accordion below its engine settings.
Windows and macOS node cards have none, and neither does their Settings tab:
the runtime is Linux-only, so the desktop does not offer it there. The worker
still runs on those hosts, answers `unsupported-os`, and serves its policy to
peers. Expanding the accordion only reads state — opening it never writes a
policy.

On the node you are using:

- **Sandbox enabled** — the switch in the Sandbox title row is the node-wide
  flag: it accepts or refuses sandbox jobs for every agent and is the panel
  counterpart of the hard gate above. It saves immediately. At an engine scope
  the Policy scope row grows its own switch for that provider only.
- **Sandbox runtime** — the detected health of Node.js/npm, Podman, OpenShell
  and NemoClaw on this machine (Ready / Not installed / Needs repair), plus
  **Not supported on this platform** for musl distributions and glibc older than
  2.28, with the platform reason. The first install waits for
  **Install sandbox runtime**; after that, while the sandbox is on, the
  service installs a missing or broken runtime on its own; the panel shows each
  step's progress (a spinner in the title row while it installs) and steps that
  need root appear as a copy-ready command block. **Run with admin prompt** authorizes that block
  through the desktop's administrator dialog and resumes the flow automatically;
  **Done — recheck** resumes it after commands were run in a terminal, and
  **Install sandbox runtime** re-runs it by hand. Root steps are never executed
  silently, and an unsupported platform disables the install button rather than
  offering an unconfined fallback.
- **Agent** — shown once the runtime is Ready: a prompt box and **Run**, which
  call `sandbox:agent-run` with the selected policy scope as `engine` and a
  600-second request the worker clamps to `max_timeout_seconds`. Each turn shows
  the answer (`stdout`), diagnostics (`stderr`), the exit status, truncation,
  the duration and the sandbox id; the last ten turns stay on screen for the
  session only, and each turn also appears in **Jobs** with an **Agent** badge
  (see "Notifications"). Before sending, the panel names what would make the worker
  refuse: no saved provider and model, the scope's provider switch off, or no
  policy for the scope.
- **Agent job policy** — the OpenShell policy YAML in a mono-spaced editor, with
  its `sha256` digest shown beside the label. Edit and **Save policy**; the
  digest changes with the document, so you can tell a peer's copy is stale. With
  no policy configured yet, saving creates one.
- **Job environment** — the `NAME=value` pairs appended to every sandboxed job.
  Add, edit, remove, **Save environment**. These are not secret: the panel says
  so, and the node stores them in plain view. Keep real credentials with
  OpenShell providers.
- **Starter policy** — when the selected scope has no policy yet, the panel shows
  PAIR's built-in starter document read-only, with **Use starter policy** to copy
  it into the editor. Jobs are still refused until it is saved; opening the
  panel never writes a policy.
- **Agent inference (NemoClaw)** — the provider and model the NemoClaw sandbox
  should run agent turns with, plus the NemoClaw sandbox name. The provider list
  holds the engines running on this node (Ollama is handed over as
  `ollama-local`); choosing one resets the model, refreshes that engine's model
  inventory, and offers the models it reports. Saving hands the selection to
  NemoClaw. A missing CLI or a rejected selection is reported in the panel while
  the saved choice is kept.
- **Internet access** — on by default. It merges NemoClaw's
  `personal-open-internet` preset into the sandbox, which lets the agent reach
  any public host on ports 80 and 443; loopback, link-local and cloud-metadata
  ranges remain blocked. Turn it off to keep the sandbox offline, or edit the
  node policy for a narrower endpoint allowlist. This opens broad public egress
  for the agent — enable it only for trusted prompts and data.
- **Policy on other cluster nodes** — one read-only panel per cluster member:
  its name, a reachable/unreachable badge, its digest, and its policy text.
  A peer that is down or not pinned appears as unreachable with its error, and
  never hides the peers that answered.

On any other node's card: that node's policy, read-only, plus its digest. The
panel states where it is edited — on the node that runs the agent. A node that
is not a cluster member cannot be read from here at all.

Peer reads go through the **local** node's fan-out (`sandbox:policies`, mutual
TLS pinned to cluster membership), so the desktop holds no peer credentials and
edits only ever reach the local worker. A card whose node is unreachable shows
the error rather than an empty policy.

### Settings → Sandbox

The local node's **Settings → Service** tab carries a **Sandbox** card with the
node-wide on/off switch. It is per node: the state lives in that node's
`sandbox/settings.json`, so turning it off on one machine says nothing about its
peers. Off refuses new jobs and hides the node card's Sandbox accordion; the
policy, job environment and NemoClaw inference stay on disk and come back when
it is turned on again. The card also summarizes the saved NemoClaw provider and
model.

### How it is wired

The broker resolves the `nvpair-sandbox` sibling binary (override
`--sandbox-path`), spawns it with `--node-id` and — when a cluster dir is
configured — `--cluster-dir` plus `--serve :14324`, and advertises the policy
surface on the node's discovery record (`sb`). The listener is bound for the
life of the process and follows cluster membership live, so joining or leaving
a cluster needs no respawn. Requests under `sandbox:*` are relayed verbatim;
the worker is optional (a missing binary leaves the broker without the
namespace).

The renderer calls `window.pairApi.sandbox` — `getPolicy`, `setPolicy`,
`getDefaultPolicy`, `getEnv`, `setEnv`, `getClusterPolicies`, `getSettings`,
`setSettings`, `getRuntime`, `setupRuntime`, `elevateRuntime`, `getSetupStatus`,
`runAgent` —
each one channel in
`desktop/src/shared/types/ws-channels.ts`, response-validated in
`desktop/src/electron/service-bridge/sandbox.ts`, and relayed by
`desktop/src/electron/service-bridge/empty-handlers.ts` as a single
`sandbox:*` broker call. Peer URLs are built from cluster membership plus port
14324 (`MODULAR_SANDBOX_POLICY_PORT`), which matches `sandboxPolicyPort` in the
broker's `sandbox.go`.

The binary ships in the desktop bundle: `npm run build:modular-binaries` compiles
every `MODULAR_RUNTIME_BINARIES` entry, including this one, and stamps `0.0.0`
while `versions.json` has no component for it. `services/build.sh` and
`build.bat` read their list from `versions.json`, so they do not stage it yet —
running this service from a services-only `build/bin/` bundle needs a manual
`go build` until release automation versions the component.

Sandboxed job execution additionally needs a container runtime OpenShell can
drive — see "Verification status". Jobs themselves are submitted over
`sandbox:job-run`, not from the accordion; the panels here decide what a job is
allowed to touch. For the operator's view of the same feature, see
[`docs/sandbox-policy.mdx`](../../docs/sandbox-policy.mdx).
