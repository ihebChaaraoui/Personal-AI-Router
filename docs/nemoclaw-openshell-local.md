<!--
SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
SPDX-License-Identifier: Apache-2.0
-->

# OpenShell + NemoClaw on this machine

Verified on 2026-10-21 on this host (Ubuntu 26.04 "resolute", 8 vCPU, 30 GB RAM,
GTX 980M). Versions in place:

| Component | Version | Where |
| --- | --- | --- |
| Podman (rootless) | 5.7.0 | `/usr/bin/podman` |
| OpenShell CLI + gateway | 0.0.116 | `~/.local/bin/openshell`, `~/.local/bin/openshell-gateway` |
| NemoClaw | 0.0.135 (npm now serves only 0.1.0; PAIR installs `nemoclaw@latest`) | `~/.npm-global/bin/nemoclaw` |
| Ollama | 0.40.7 | `ollama.service` (system) |
| Sandbox | `nemoclaw` (OpenClaw 2026.9.2) | OpenShell podman driver |

## Why this stack, not Docker

Three earlier setups were dead ends on this machine, and it helps to know why:

1. **Docker is the snap package** (`Docker Root Dir: /var/snap/docker/...`). OpenShell's
   Docker driver is incompatible with snap-confined Docker, so every sandbox died with
   `ControlSupervisorStartFailed: Docker sandbox exited before supervisor became ready`.
2. **The `openshell` snap (0.1.5) is strictly confined** and only plugs `docker`, so it
   cannot talk to the Podman socket at all. Its user gateway service is disabled here.
3. **NemoClaw pins OpenShell to `<= 0.0.116`**; the distro 0.1.4 package was above that
   ceiling and was removed.

The working combination is therefore: **NemoClaw-managed OpenShell 0.0.116 running on the
rootless Podman driver**.

## One-time prerequisites (already done here)

```bash
sudo apt-get install -y podman lsof binutils zstd
systemctl --user enable --now podman.socket

# NemoClaw's rootless Podman gateway reaches the sandbox through this loopback address.
# Needs root and does not survive a reboot (NemoClaw itself runs this during
# `nemoclaw onboard` when it has a terminal to ask for sudo). PAIR's setup instead
# installs nvpair-sandbox-loopback.service on systemd hosts, which restores it at boot.
sudo ip address replace 169.254.2.2/32 dev lo
```

PAIR's setup detects the host package manager and hands over the matching
command instead of this Debian one. On Fedora/RHEL use
`sudo dnf install -y podman lsof binutils zstd iproute`, on openSUSE
`sudo zypper --non-interactive install podman lsof binutils zstd iproute2`, and
on Arch `sudo pacman -S --needed --noconfirm podman lsof binutils zstd
iproute2`. Alpine and other musl hosts, and glibc hosts older than 2.28, are
refused: OpenShell's gateway needs glibc 2.28+. See
[Sandbox policy](../docs/sandbox-policy.mdx#linux-distribution-support) for the
full matrix.

`NEMOCLAW_GATEWAY_PORT=17670` is exported from `~/.bashrc` because this host already uses
port 8080 (NemoClaw's default) for another service. PAIR's sandbox worker does not
rely on that export: it runs every NemoClaw call with `NEMOCLAW_GATEWAY_PORT=17670`
and `NEMOCLAW_GATEWAY_RUNTIME=podman` unless the variable is already set, because
NemoClaw keeps a separate sandbox registry per gateway port. The export is still
what a terminal needs to see the same sandboxes.

## Daily use

```bash
# Sandbox lifecycle
nemoclaw list                      # registered sandboxes, model, dashboard URL
nemoclaw nemoclaw start            # start container + gateway + host forwards
nemoclaw nemoclaw status
nemoclaw nemoclaw stop             # keeps workspace state

# After a stop/start cycle the in-sandbox OpenClaw gateway needs this once:
nemoclaw nemoclaw gateway restart

# Talk to the agent
nemoclaw launch nemoclaw                          # interactive OpenClaw session
nemoclaw nemoclaw agent -m "hello" --agent main   # one non-interactive turn
nemoclaw nemoclaw exec -- uname -a                # run any command in the sandbox
nemoclaw nemoclaw logs -n 100
nemoclaw nemoclaw dashboard-url                   # http://127.0.0.1:18789/
```

A verified turn:

```console
$ nemoclaw nemoclaw agent -m "Reply with exactly: NEMOCLAW_OK" --agent main
  Checking whether the Ollama model is loaded...
  Ollama model 'qwen3.5:9b' is already loaded.
NEMOCLAW_OK
```

## OpenShell on its own

The gateway NemoClaw starts is a normal OpenShell gateway on `https://127.0.0.1:17670`
(mTLS), so the OpenShell CLI works against it directly:

```console
$ openshell status
  Gateway: nemoclaw-17670
  Server: https://127.0.0.1:17670
  Status: Connected
  Version: 0.0.116

$ openshell sandbox list
NAME      CREATED              PHASE
nemoclaw  2026-10-21 09:35:17  Ready

$ openshell policy list
VERSION  HASH           STATUS       CREATED
1        9b274313586d   Loaded       1792575478167
```

Create and enter sandboxes through `nemoclaw` (`nemoclaw nemoclaw exec -- ...`), not
`openshell sandbox create`: a bare sandbox built from the community base image
(`ghcr.io/nvidia/openshell-community/sandboxes/base:latest`) starts and then immediately
fails on this host with

```
MainProcessExited: Canonical main process exited
```

NemoClaw-built images include the supervisor/agent wiring those sandboxes need, so the
NemoClaw path is the supported one here.

## Internet access

PAIR turns NemoClaw's public internet access **on by default**: the sandbox
worker applies the `personal-open-internet` preset on startup and whenever the
Sandbox panel saves its settings. That lets the agent reach any public host on
ports 80 and 443; loopback, link-local and cloud-metadata ranges stay blocked.
Turning the switch off removes the preset, so a sandbox that was already
browsing goes back offline instead of keeping the access until it is rebuilt.

Apply or remove it by hand with:

```bash
nemoclaw nemoclaw policy add personal-open-internet --yes
nemoclaw nemoclaw policy remove personal-open-internet --yes
nemoclaw nemoclaw policy list
```

The preset lives in the live OpenShell policy, so `nemoclaw nemoclaw rebuild`
carries it forward. NemoClaw's own `personal` onboarding tier applies the same
preset to every future sandbox; the PAIR setting only configures this running
sandbox and does not re-run onboarding.

> Browsing is not model inference: the agent runtime inside the sandbox also
> needs a web-fetch/web-search tool and a model that supports tool calls.

## Repair through the PAIR app

The Sandbox panel (and `sandbox:runtime-get` underneath it) probes exactly the
stack above and classifies the host as `ready`, `not-installed`,
`installed-broken`, or `unsupported-os`. **Install sandbox runtime**
(`sandbox:setup-run`) walks the same repair steps in order: system packages,
`podman.socket`, the loopback gateway address, the snap shadow, the NemoClaw
npm install, and onboard-or-recover, then re-detects. Verified 2026-10-22 after
a reboot: detection reported `installed-broken` with
`no OpenShell gateway is connected` and the sandbox `registered but not
running` — both true — and the setup flow halted at the one step that needs
root, handing over exactly:

```bash
sudo ip address replace 169.254.2.2/32 dev lo
```

The flow now hands over the boot unit instead on a systemd host (install,
`daemon-reload`, `enable`, `restart` of `nvpair-sandbox-loopback.service`, under
one authorization), so this stop no longer recurs after every reboot.
Starting the flow again after that resumes where it stopped; the sandbox step
then takes the recovery path (`nemoclaw nemoclaw start` +
`gateway restart`) rather than re-onboarding. One-off turns can also be driven
from PAIR: `sandbox:agent-run` is the same grammar as
`nemoclaw nemoclaw agent -m "<prompt>" --agent main`, and command jobs with
`--backend nemoclaw` map to `nemoclaw nemoclaw exec --timeout <s> -- /bin/sh -c "<command>"`.

## Inference

The sandbox uses the host Ollama daemon:

- Provider: `ollama-local`, proxy on `127.0.0.1:11435` with a token.
- Model: `qwen3.5:9b` (6.1 GB). Onboarding rejected `qwen3.6:35b` because 35 B does not fit
  the 8 GB GPU; it falls back to the largest model that fits.
- Context window is raised to 16 384 tokens for the agent.

Switch model or provider at any time:

```bash
nemoclaw inference set --model <model> --provider <provider> --sandbox nemoclaw
nemoclaw nemoclaw rebuild        # rebuild the image when the agent version changes
```

To use hosted NVIDIA inference instead of the local GPU, re-run onboarding with
`NEMOCLAW_PROVIDER=build` (uses the NVIDIA API key already staged in
`~/.nemoclaw/credentials.json`), or `NEMOCLAW_PROVIDER=openrouter|openai|anthropic|custom`.

## Re-onboarding from scratch

```bash
export NEMOCLAW_GATEWAY_RUNTIME=podman
export NEMOCLAW_PROVIDER=ollama
export NEMOCLAW_GATEWAY_PORT=17670
# Keep public internet access as a tier default as well as PAIR's live preset.
export NEMOCLAW_POLICY_TIER=personal
nemoclaw onboard --fresh --name nemoclaw --no-gpu --agent openclaw
```

`--no-gpu` is deliberate: the GTX 980M is Maxwell-generation and is not usable for modern
CUDA work, and NemoClaw's GPU path wants the NVIDIA Container Toolkit + CDI. Add it only
after installing `nvidia-container-toolkit` and generating `/etc/cdi/nvidia.yaml`.

## Troubleshooting

| Symptom | Fix |
| --- | --- |
| `nemoclaw list` shows "No sandboxes registered" | `export NEMOCLAW_GATEWAY_PORT=17670` in the terminal (it scopes state by gateway port; PAIR sets it for its own calls) |
| PAIR's onboard step says a sandbox is registered on port 8080 | It was onboarded with NemoClaw's default port. Start PAIR with `NEMOCLAW_GATEWAY_PORT=8080` to use it, or `nemoclaw <name> destroy` it so PAIR onboards its own on 17670 |
| `Port 8080 could not be observed completely` during onboarding | 8080 is taken; keep `NEMOCLAW_GATEWAY_PORT=17670` |
| `Configuring the native Podman gateway address failed` | `sudo ip address replace 169.254.2.2/32 dev lo` |
| `Docker sandbox exited before supervisor became ready` | Something started the Docker driver; force `OPENSHELL_COMPUTE_DRIVER=podman` / `NEMOCLAW_GATEWAY_RUNTIME=podman` |
| `openshell status` → `BadSignature` | A stale gateway registration points at the port with old certs: `openshell gateway list`, remove the stale entry |
| Sandbox stuck in `Provisioning` | `openshell sandbox delete <name>` then retry; check `~/.local/state/nemoclaw/openshell-docker-gateway-17670/openshell-gateway.log` |
| After `nemoclaw nemoclaw stop` → `start`, probe fails at `failedStage=processes` | The in-sandbox OpenClaw gateway does not come back on its own in this version: run `nemoclaw nemoclaw gateway restart` (verified) |

## Security notes

- The gateway listens on `0.0.0.0:17670` with mTLS, and the Ollama auth proxy on
  `0.0.0.0:11435` is token-protected. On an untrusted network, bind them to loopback or
  firewall the ports.
- The sandbox runs as rootless Podman under your UID with OpenShell's Landlock/seccomp
  policy; the workload has no network interface of its own — egress goes through the
  supervisor and the sandbox policy.
- `~/.nemoclaw/credentials.json` holds the staged NVIDIA API key. Keep it at mode 600 and
  out of version control.
