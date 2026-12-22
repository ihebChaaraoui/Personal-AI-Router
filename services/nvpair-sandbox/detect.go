// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// detect.go answers one question for the desktop Sandbox panel: is this node's
// agent runtime (Podman + OpenShell + NemoClaw) usable, and when it is not, is
// the gap missing software the app can install or a broken install the operator
// must repair? Detection runs per request — there is no background loop — and
// every probe is bounded by a short timeout, so a hung CLI delays one panel
// read, never the worker. Output of the probes is discarded: only presence and
// health are reported.
//
// Resolution prefers the user-local bin dirs (~/.npm-global/bin, ~/.local/bin)
// over PATH. That is deliberate: a snap-installed OpenShell can shadow the
// NemoClaw-managed user install in PATH, and trusting PATH would probe the
// wrong binary. The shadow itself is reported as a repairable failure.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// Runtime states, in wire vocabulary shared with the desktop panel.
const (
	RuntimeStateReady           = "ready"
	RuntimeStateNotInstalled    = "not-installed"
	RuntimeStateInstalledBroken = "installed-broken"
	RuntimeStateUnsupportedOS   = "unsupported-os"
)

// Component names are the wire vocabulary the panel lists.
const (
	compPlatform      = "platform"
	compNode          = "node"
	compHostTools     = "host-tools"
	compPodman        = "podman"
	compPodmanSocket  = "podman-socket"
	compOpenShell     = "openshell"
	compGateway       = "openshell-gateway"
	compNemoClaw      = "nemoclaw"
	compSandboxExists = "nemoclaw-sandbox"
)

// RuntimeComponent is one probed part of the agent runtime.
type RuntimeComponent struct {
	Name string `json:"name"`
	// Present: the software exists on this node.
	Present bool `json:"present"`
	// Healthy: it works (not just installed). Absent implies unhealthy.
	Healthy bool `json:"healthy"`
	// Installable: the app's setup flow can install or repair this part
	// without root. False means the panel must show copy-ready operator steps.
	Installable bool `json:"installable"`
	// Reason explains an unhealthy or absent component in one line.
	Reason string `json:"reason,omitempty"`
}

// RuntimeStatus is the aggregate answer for the panel.
type RuntimeStatus struct {
	State      string             `json:"state"`
	Components []RuntimeComponent `json:"components"`
}

// Detector probes the runtime. main.go builds it with the flag-supplied CLI
// paths; tests inject every edge (resolution, execution, filesystem, OS).
type Detector struct {
	OpenShellCLI string
	NemoClawCLI  string
	// Sandbox is the registered NemoClaw sandbox the runtime is checked and
	// onboarded under (--nemoclaw-sandbox). Empty means defaultNemoclawSandbox.
	Sandbox string
	// GOARCH decides whether PAIR can install Node.js here. Empty means the
	// worker's own architecture.
	GOARCH string
	// GatewayPort is the NemoClaw gateway port the worker's children use
	// (nemoclawGatewayPort). Empty means that same live value.
	GatewayPort string
	GOOS        string

	// Resolve finds a binary by name or explicit path, preferring user-local
	// bin dirs over PATH.
	Resolve func(name string) (string, error)
	// Run executes a resolved binary and returns its combined output. Errors
	// include context.Canceled/DeadlineExceeded on timeouts.
	Run func(ctx context.Context, bin string, args ...string) (string, error)
	// RunEnv is Run with extra environment, which wins over the child defaults.
	// Only the duplicate-onboarding guard needs it; nil skips that guard.
	RunEnv func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error)
	// Exists reports whether an executable file is present on disk.
	Exists func(path string) bool
	// PathExists reports whether any file is present (a marker such as
	// /run/ostree-booted is not executable).
	PathExists func(path string) bool
	// SocketExists reports whether a path is a live UNIX socket. Tests inject
	// it so a non-systemd host can be exercised without a real Podman daemon.
	SocketExists func(path string) bool
	// Home returns the operator's home dir for user-local path checks.
	Home func() string
	// Life bounds every shared detection run. A run is detached from the
	// caller that started it (others wait on it) but not from the worker: on
	// shutdown its probes are stopped. Nil means runs are never cancelled.
	Life context.Context
	// OnResult, when set, receives the state of every finished run, once per
	// run however many callers shared it. The worker feeds its readiness
	// report from it.
	OnResult func(state string)

	// detectMu guards detectInflight. NemoClaw serializes its state operations
	// behind a migration lock, so concurrent probes must share one run instead
	// of racing each other into "another state operation owns ..." failures.
	detectMu       sync.Mutex
	detectInflight *detectCall
}

// detectCall is one in-flight detection that concurrent callers wait on.
type detectCall struct {
	done   chan struct{}
	status RuntimeStatus
}

// NewDetector wires the production probes: user-local-first resolution and
// bounded execution against the real binaries.
func NewDetector(openshellCLI, nemoclawCLI string) *Detector {
	return &Detector{
		OpenShellCLI: openshellCLI,
		NemoClawCLI:  nemoclawCLI,
		GOOS:         runtime.GOOS,
		GOARCH:       runtime.GOARCH,
		Resolve:      resolveRuntimeExecutable,
		Run:          runBounded,
		RunEnv:       runBoundedEnv,
		Exists:       fileExists,
		PathExists:   pathExists,
		SocketExists: unixSocketExists,
		Home:         func() string { home, _ := os.UserHomeDir(); return home },
	}
}

// homeBinDirs are the user-local install locations probed before PATH, matching
// how NemoClaw's installer and common Node version managers lay binaries down.
// A GUI-launched desktop app does not read the user's shell rc files, so nvm,
// Volta, fnm, asdf and mise installs would otherwise look absent even though
// the operator has a working Node.
func homeBinDirs(home string) []string {
	if home == "" {
		return nil
	}
	// The Node.js PAIR installed comes first: it exists only because the host
	// had no usable one when the setup flow ran, and the npm shims NemoClaw
	// installs (`#!/usr/bin/env node`) must keep finding it.
	dirs := []string{
		filepath.Join(pairNodeDir(home), "bin"),
		filepath.Join(home, ".npm-global", "bin"),
		filepath.Join(home, ".local", "bin"),
	}
	dirs = append(dirs, nvmBinDirs(home)...)
	return append(dirs,
		filepath.Join(home, ".volta", "bin"),
		filepath.Join(home, ".fnm", "aliases", "default", "bin"),
		filepath.Join(home, ".local", "share", "fnm", "aliases", "default", "bin"),
		filepath.Join(home, ".asdf", "shims"),
		filepath.Join(home, ".local", "share", "mise", "shims"),
		filepath.Join(home, ".nix-profile", "bin"),
		// Nix with use-xdg-base-directories keeps the profile here instead.
		filepath.Join(home, ".local", "state", "nix", "profile", "bin"),
		// Homebrew on Linux: the shared prefix, then a per-user one.
		"/home/linuxbrew/.linuxbrew/bin",
		filepath.Join(home, ".linuxbrew", "bin"),
	)
}

// nvmRoots are where nvm keeps its installs: $NVM_DIR when the operator set it,
// the classic ~/.nvm, and the XDG location nvm's installer picks when
// XDG_CONFIG_HOME is set.
func nvmRoots(home string) []string {
	var roots []string
	if dir := os.Getenv("NVM_DIR"); dir != "" {
		roots = append(roots, dir)
	}
	roots = append(roots, filepath.Join(home, ".nvm"))
	if cfg := os.Getenv("XDG_CONFIG_HOME"); cfg != "" {
		roots = append(roots, filepath.Join(cfg, "nvm"))
	}
	return append(roots, filepath.Join(home, ".config", "nvm"))
}

// nvmBinDirs returns the installed nvm Node bins, newest version first, so a
// host with an old and a current Node does not resolve the old one by accident.
func nvmBinDirs(home string) []string {
	seen := map[string]bool{}
	var matches []string
	for _, root := range nvmRoots(home) {
		found, err := filepath.Glob(filepath.Join(root, "versions", "node", "*", "bin"))
		if err != nil {
			continue
		}
		for _, dir := range found {
			if !seen[dir] {
				seen[dir] = true
				matches = append(matches, dir)
			}
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		return compareVersions(nodeBinDirVersion(matches[i]), nodeBinDirVersion(matches[j])) > 0
	})
	return matches
}

func nodeBinDirVersion(binDir string) [3]int {
	version, _ := parseVersion(filepath.Base(filepath.Dir(binDir)))
	return version
}

// systemSbinDirs hold `ip`, `lsof` and friends on distributions that keep them
// out of a desktop user's PATH (Debian, openSUSE). Resolution searches them
// after PATH, and children get them on the same terms.
var systemSbinDirs = []string{"/usr/local/sbin", "/usr/sbin", "/sbin"}

// userLocalPath returns PATH with the user-local dirs first and the sbin dirs
// last. Npm installs its CLI shims with `#!/usr/bin/env node`, so both the probe
// process and the NemoClaw child processes need the same dirs resolution uses;
// a GUI-launched app does not inherit nvm, Volta, fnm, asdf or mise from the
// shell, and NemoClaw calls `ip` by name.
func userLocalPath(home string) string {
	var parts []string
	if extras := homeBinDirs(home); len(extras) > 0 {
		parts = append(parts, strings.Join(extras, string(os.PathListSeparator)))
	}
	if path := os.Getenv("PATH"); path != "" {
		parts = append(parts, path)
	}
	if runtime.GOOS != "windows" {
		parts = append(parts, strings.Join(systemSbinDirs, string(os.PathListSeparator)))
	}
	return strings.Join(parts, string(os.PathListSeparator))
}

func compareVersions(a, b [3]int) int {
	for i := range a {
		switch {
		case a[i] > b[i]:
			return 1
		case a[i] < b[i]:
			return -1
		}
	}
	return 0
}

// NemoClaw 0.1.0 (verified 2026-10-28) declares these minimums: Node
// >=22.19.0 in package.json's engines, and npm 10 in its prerequisites.
// Detection has to answer before npm runs, so it cannot read the package
// metadata from the registry; it enforces the same numbers here and refuses to
// hand over a distro Node that NemoClaw would reject minutes later.
var (
	minimumNodeVersion = [3]int{22, 19, 0}
	minimumNPMVersion  = [3]int{10, 0, 0}
)

// OpenShell 0.0.116's gateway is linked against GLIBC_2.28. Older glibc hosts
// cannot load it, and Node 22's official binaries target the same floor.
var minimumGlibcVersion = [3]int{2, 28, 0}

// nodeHealth reports whether Node.js and npm are installed and new enough for
// NemoClaw. present means Node exists; healthy means both binaries answered
// with versions at or above the pinned minimums.
func (d *Detector) nodeHealth(ctx context.Context) (present, healthy bool, reason string) {
	nodeBin := d.resolve("node")
	if nodeBin == "" {
		return false, false, "Node.js " + formatVersion(minimumNodeVersion) + " or newer is required to install NemoClaw"
	}
	current, ok := d.binaryVersion(ctx, nodeBin, "--version")
	if !ok {
		return true, false, "`node --version` did not answer; Node.js " + formatVersion(minimumNodeVersion) + " or newer is required"
	}
	if compareVersions(current, minimumNodeVersion) < 0 {
		return true, false, "Node.js " + formatVersion(minimumNodeVersion) + " or newer is required (found " +
			formatVersion(current) + ")"
	}

	npmBin := d.resolve("npm")
	if npmBin == "" {
		return true, false, "npm " + formatVersion(minimumNPMVersion) + " or newer is required to install NemoClaw"
	}
	current, ok = d.binaryVersion(ctx, npmBin, "--version")
	if !ok {
		return true, false, "`npm --version` did not answer; npm " + formatVersion(minimumNPMVersion) + " or newer is required"
	}
	if compareVersions(current, minimumNPMVersion) < 0 {
		return true, false, "npm " + formatVersion(minimumNPMVersion) + " or newer is required (found " + formatVersion(current) + ")"
	}
	return true, true, ""
}

func (d *Detector) goarch() string {
	if d.GOARCH != "" {
		return d.GOARCH
	}
	return runtime.GOARCH
}

// nodeInstallable reports whether the setup flow can install Node.js here.
func (d *Detector) nodeInstallable() bool {
	_, ok := nodeArch(d.goarch())
	return ok
}

// nodeRemedy is the way forward appended to a Node.js gap: PAIR's own install
// where it has a build for this host, the operator's otherwise.
func (d *Detector) nodeRemedy() string {
	if d.nodeInstallable() {
		return "; the setup flow installs Node.js " + strings.TrimPrefix(pairNodeVersion, "v") + " for PAIR under " + pairDataDir("~")
	}
	return manualNodeRemedy
}

// manualNodeRemedy is the operator's way forward when PAIR cannot install
// Node.js on this host.
var manualNodeRemedy = "; install Node.js " + formatVersion(minimumNodeVersion) + " or newer with nvm or a versioned package"

// binaryVersion runs a version probe and parses the first semver-looking token.
func (d *Detector) binaryVersion(ctx context.Context, bin string, args ...string) ([3]int, bool) {
	out, ok := d.probeOutput(ctx, bin, args...)
	if !ok {
		return [3]int{}, false
	}
	return parseVersion(out)
}

func parseVersion(out string) ([3]int, bool) {
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		token := strings.TrimPrefix(fields[0], "v")
		var major, minor, patch int
		if n, err := fmt.Sscanf(token, "%d.%d.%d", &major, &minor, &patch); err == nil && n == 3 {
			return [3]int{major, minor, patch}, true
		}
	}
	return [3]int{}, false
}

func formatVersion(version [3]int) string {
	return fmt.Sprintf("%d.%d.%d", version[0], version[1], version[2])
}

// formatMajorMinor matches how glibc states its own version: 2.28, not 2.28.0.
func formatMajorMinor(version [3]int) string {
	return fmt.Sprintf("%d.%d", version[0], version[1])
}

// resolveRuntimeExecutable finds a binary with the user-local dirs searched
// first, then PATH. A name containing a separator is an explicit path.
func resolveRuntimeExecutable(name string) (string, error) {
	if strings.ContainsRune(name, os.PathSeparator) {
		if fileExists(name) {
			return name, nil
		}
		return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
	}
	home, _ := os.UserHomeDir()
	var dirs []string
	dirs = append(dirs, homeBinDirs(home)...)
	dirs = append(dirs, filepath.SplitList(os.Getenv("PATH"))...)
	// Some distributors keep `ip`, `lsof` and friends in sbin, which is not
	// always on a desktop user's PATH. Search it after PATH so a user-local or
	// PATH install still wins.
	if runtime.GOOS != "windows" {
		dirs = append(dirs, systemSbinDirs...)
	}
	for _, dir := range dirs {
		if dir == "" {
			dir = "."
		}
		candidate := filepath.Join(dir, name)
		if fileExists(candidate) {
			return candidate, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir() && info.Mode()&0o111 != 0
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func unixSocketExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode()&os.ModeSocket != 0
}

// runBounded executes one probe in the worker's child environment (childEnv):
// the user-local dirs on PATH, so an npm-installed shim's `#!/usr/bin/env node`
// resolves the same Node that detection found under a GUI launch, and the
// NemoClaw gateway port, so `nemoclaw list` reads the registry the setup flow
// onboarded into. The probe runs in its own process group, so its deadline also
// ends anything it started.
func runBounded(ctx context.Context, bin string, args ...string) (string, error) {
	return runBoundedEnv(ctx, nil, bin, args...)
}

// runBoundedEnv is runBounded with extra environment applied last.
func runBoundedEnv(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = childEnv(env)
	configureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	return string(out), ignoreWaitDelay(err)
}

// muslUnsupportedReason is the one-line explanation shown when the host uses
// musl. NemoClaw's OpenShell CLI is a static binary, but its gateway is a
// glibc 2.28+ binary, so Alpine and other musl distributions cannot finish
// onboarding.
const muslUnsupportedReason = "NemoClaw's OpenShell gateway requires glibc 2.28 or newer; Alpine and other musl distributions are not supported"

// glibcUnsupportedReason names both the floor and the version that missed it,
// so an old but otherwise supported distribution is told why the flow stops
// instead of failing later during onboarding.
func glibcUnsupportedReason(found [3]int) string {
	return "NemoClaw's OpenShell gateway requires glibc " + formatMajorMinor(minimumGlibcVersion) +
		" or newer (found " + formatMajorMinor(found) + "); this host cannot run the sandbox runtime"
}

// probeTimeout bounds one component probe. `podman info` and gateway reads are
// daemons round-trips; 5 s is generous for a healthy host and short enough that
// a dead one cannot stall the panel.
const probeTimeout = 5 * time.Second

// nemoclawProbeTimeout bounds the NemoClaw reads. The CLI is a Node program that
// loads its state and asks the gateway before it answers: `nemoclaw list --json`
// takes about 2.3 s on a fast idle host, so the generic bound would turn a slow
// laptop's healthy runtime into a broken one.
const nemoclawProbeTimeout = 15 * time.Second

// detectBudget bounds one shared detection run. Individual probes still carry
// probeTimeout; this is the outer bound for the run detached from its first
// caller.
const detectBudget = 40 * time.Second

// Detect probes every component once and aggregates a state. Concurrent callers
// share one run: NemoClaw serializes its state operations behind a lock, and
// two probes started together make one fail rather than wait. The run is
// detached from the first caller's request so closing the panel cannot turn the
// shared answer into a failed probe; it ends with the worker (Life).
func (d *Detector) Detect(ctx context.Context) RuntimeStatus {
	d.detectMu.Lock()
	if call := d.detectInflight; call != nil {
		d.detectMu.Unlock()
		<-call.done
		return call.status
	}
	call := &detectCall{done: make(chan struct{})}
	d.detectInflight = call
	d.detectMu.Unlock()

	base := d.Life
	if base == nil {
		base = context.WithoutCancel(ctx)
	}
	runCtx, cancel := context.WithTimeout(base, detectBudget)
	call.status = d.detect(runCtx)
	cancel()

	d.detectMu.Lock()
	d.detectInflight = nil
	// Publish the result and release the slot together, so a caller that finds
	// no in-flight run starts fresh only after this one is complete.
	close(call.done)
	d.detectMu.Unlock()
	if d.OnResult != nil {
		d.OnResult(call.status.State)
	}
	return call.status
}

// detect probes every component once and aggregates a state. Callers pass a
// context with an overall deadline; each probe also carries its own bound.
func (d *Detector) detect(ctx context.Context) RuntimeStatus {
	if d.GOOS == "" {
		d.GOOS = runtime.GOOS
	}
	if d.GOOS != "linux" {
		// The install flow is Linux-only; other hosts are told so plainly
		// rather than shown a wall of not-installed components.
		return RuntimeStatus{State: RuntimeStateUnsupportedOS}
	}
	if reason, unsupported := d.unsupportedPlatformReason(ctx); unsupported {
		// A Linux host can still be outside the stack's reach: the OpenShell
		// gateway is linked against glibc 2.28. Say that once, with the reason
		// the panel needs, instead of probing components that cannot make it
		// work.
		return RuntimeStatus{
			State: RuntimeStateUnsupportedOS,
			Components: []RuntimeComponent{{
				Name: compPlatform, Present: true, Healthy: false, Installable: false,
				Reason: reason,
			}},
		}
	}
	home := ""
	if d.Home != nil {
		home = d.Home()
	}

	var components []RuntimeComponent

	// node/npm: the carrier for the NemoClaw install. Distro packages are often
	// older than NemoClaw's engines floor, so the versions matter as much as
	// presence.
	nodePresent, nodeHealthy, nodeReason := d.nodeHealth(ctx)
	if !nodeHealthy {
		nodeReason += d.nodeRemedy()
	}
	components = append(components, RuntimeComponent{
		Name:        compNode,
		Present:     nodePresent,
		Healthy:     nodeHealthy,
		Installable: d.nodeInstallable(),
		Reason:      nodeReason,
	})

	// host-tools: utilities the setup flow and NemoClaw's installer call. A
	// host can have every runtime binary and still drop out of onboarding
	// without these, so the panel reports the same gap the setup flow stops
	// on. Present means at least one of the group exists; Healthy means all of
	// them do.
	missingTools := missingHostTools(d)
	components = append(components, RuntimeComponent{
		Name:        compHostTools,
		Present:     len(missingTools) < len(hostTools),
		Healthy:     len(missingTools) == 0,
		Installable: false,
		Reason:      hostToolsReason(missingTools),
	})

	// podman: the sandbox driver. Installing it needs root, so it is never
	// installable here; the panel hands the operator the apt line instead.
	podmanBin := d.resolve("podman")
	podmanHealthy := false
	podmanReason := ""
	if podmanBin == "" {
		podmanReason = "Podman is not installed; it is installed with the system package manager (sudo required)"
	} else {
		podmanHealthy = d.probeOK(ctx, podmanBin, "info")
		switch {
		case !podmanHealthy:
			podmanReason = "`podman info` failed; rootless Podman needs subordinate IDs for this user in /etc/subuid and /etc/subgid (then `podman system migrate`)"
		case !d.cgroupsV2():
			podmanHealthy = false
			podmanReason = cgroupsV1Reason
		}
	}
	components = append(components, RuntimeComponent{
		Name: compPodman, Present: podmanBin != "", Healthy: podmanHealthy,
		Installable: false, Reason: podmanReason,
	})

	// podman.socket: rootless Podman needs a live API socket. On a systemd host
	// the user unit is the normal way; elsewhere a socket the operator (or the
	// distro's init) already started is just as good. The active check matters:
	// an enabled-but-stopped socket still leaves OpenShell with nothing to talk
	// to. A systemctl binary alone does not mean a user manager is running (WSL
	// without systemd, OpenRC and runit hosts, containers), so only a unit state
	// from the user bus makes the socket installable here.
	systemctlBin := d.resolve("systemctl")
	socketState := d.userUnitState(ctx, systemctlBin, "podman.socket")
	socketHealthy := socketState == "active"
	if !socketHealthy && podmanHealthy {
		socketHealthy = d.podmanSocketAlive(ctx, podmanBin)
	}
	socketReason := ""
	switch {
	case podmanBin == "":
		socketReason = "the Podman socket requires Podman"
	case socketHealthy:
	case socketState != "":
		socketReason = "the user Podman socket is not active (systemctl --user enable --now podman.socket)"
	default:
		socketReason = noUserSystemdReason(systemctlBin) + " and no Podman API socket was found; start one with `podman system service --time=0`"
	}
	components = append(components, RuntimeComponent{
		Name: compPodmanSocket, Present: podmanBin != "", Healthy: socketHealthy,
		Installable: socketState != "", Reason: socketReason,
	})

	// openshell CLI: NemoClaw installs it in ~/.local/bin. A snap build can
	// shadow it in PATH; resolution above already prefers the user dir, so a
	// snap at the resolved path means the operator must remove the snap.
	osBin := d.resolve(d.orDefault(d.OpenShellCLI, "openshell"))
	openshellHealthy := false
	openshellReason := ""
	if osBin == "" {
		openshellReason = "OpenShell is not installed; NemoClaw installs it during onboarding"
	} else if d.snapShadowsUserInstall(osBin, home) {
		openshellHealthy = false
		openshellReason = "a snap OpenShell shadows the user install at ~/.local/bin/openshell (sudo snap remove openshell)"
	} else {
		openshellHealthy = d.probeOK(ctx, osBin, "--version")
		if !openshellHealthy {
			openshellReason = "openshell did not answer `--version`"
		}
	}
	components = append(components, RuntimeComponent{
		Name: compOpenShell, Present: osBin != "", Healthy: openshellHealthy,
		Installable: true, Reason: openshellReason,
	})

	// gateway: the OpenShell gateway NemoClaw runs for this worker's port,
	// named explicitly: plain `openshell status` reports whichever gateway is
	// active, which can be another one (a leftover default-port gateway) that
	// is up while PAIR's is down, or down while PAIR's is up. A Connected
	// status line is the only health signal that matters to the panel.
	gatewayPresent, gatewayHealthy, gatewayReason := false, false, ""
	if osBin != "" && openshellHealthy {
		gatewayPresent = true
		gatewayName := nemoclawGatewayName(d.gatewayPort())
		out, ok := d.probeOutput(ctx, osBin, "status", "--gateway", gatewayName)
		gatewayHealthy = ok && gatewayConnected.MatchString(out)
		switch {
		case gatewayHealthy:
		case ok && strings.Contains(out, "No gateway configured"):
			// Never created on this port: missing, not broken. Onboarding
			// registers it.
			gatewayPresent = false
			gatewayReason = "the OpenShell gateway " + gatewayName + " does not exist yet; NemoClaw onboarding creates it"
		default:
			gatewayReason = "the OpenShell gateway " + gatewayName + " is not connected"
		}
	} else if osBin == "" {
		gatewayReason = "the gateway comes with OpenShell"
	} else {
		gatewayPresent = true
		gatewayReason = "the gateway cannot be checked while OpenShell is unhealthy"
	}
	components = append(components, RuntimeComponent{
		Name: compGateway, Present: gatewayPresent, Healthy: gatewayHealthy,
		Installable: true, Reason: gatewayReason,
	})

	// nemoclaw CLI + registered sandbox. One `list` answers both questions
	// below: whether the CLI can read the gateway state, and which sandboxes
	// are registered.
	nemoBin := d.resolve(d.orDefault(d.NemoClawCLI, "nemoclaw"))
	nemoHealthy := false
	nemoReason := ""
	var sandboxes nemoclawList
	if nemoBin == "" {
		nemoReason = "NemoClaw is not installed; the setup flow installs it with npm"
	} else {
		sandboxes, nemoHealthy = d.registeredSandboxes(ctx, nemoBin)
		if !nemoHealthy {
			nemoReason = "`nemoclaw list --json` did not answer with a sandbox list; the gateway state may be stale"
		}
	}
	components = append(components, RuntimeComponent{
		Name: compNemoClaw, Present: nemoBin != "", Healthy: nemoHealthy,
		Installable: nodeHealthy || d.nodeInstallable(), Reason: nemoReason,
	})

	// The sandbox itself. A row named after it in `nemoclaw list --json` marks
	// it registered (present even while stopped); the status phase says it
	// actually runs. The distinction drives the setup flow: registered-but-dead
	// is recovered, unregistered is onboarded — never silently overwritten. The
	// phase, not the exit status, is the liveness signal: `nemoclaw status` also
	// exits non-zero for an unconfigured or unhealthy inference route, which the
	// panel configures separately and must not turn into a runtime reinstall.
	sandboxName := d.sandboxName()
	registered := false
	sandboxHealthy := false
	sandboxReason := ""
	if nemoHealthy {
		registered = sandboxes.has(sandboxName)
		if registered {
			sandboxHealthy = d.sandboxReady(ctx, nemoBin)
			if !sandboxHealthy {
				sandboxReason = "the " + sandboxName + " sandbox is registered but not running"
			}
		} else {
			sandboxReason = "no onboarded NemoClaw sandbox named " + sandboxName
		}
	}
	components = append(components, RuntimeComponent{
		Name: compSandboxExists, Present: registered, Healthy: sandboxHealthy,
		Installable: nemoBin != "", Reason: sandboxReason,
	})

	return RuntimeStatus{State: aggregateRuntimeState(components), Components: components}
}

func hostToolsReason(missing []string) string {
	if len(missing) == 0 {
		return ""
	}
	return "missing host tools: " + strings.Join(missing, ", ") +
		" (installed with the system package manager; sudo required)"
}

func aggregateRuntimeState(components []RuntimeComponent) string {
	broken, missing := false, false
	// Host tools are one grouped component: a distribution that ships
	// `strings` and `zstd` but not `lsof` must not look like a half-installed
	// runtime when Podman, OpenShell and NemoClaw are all absent. Partial tools
	// are a repair signal only after some other part of the runtime exists.
	runtimePresent := false
	for _, c := range components {
		if c.Name != compHostTools && c.Present {
			runtimePresent = true
			break
		}
	}
	for _, c := range components {
		if c.Healthy {
			continue
		}
		if c.Present {
			if c.Name == compHostTools && !runtimePresent {
				missing = true
				continue
			}
			broken = true
		} else {
			missing = true
		}
	}
	switch {
	case broken:
		// Repair first: a half-installed stack is what the operator is in when
		// something is present but not working.
		return RuntimeStateInstalledBroken
	case missing:
		return RuntimeStateNotInstalled
	default:
		return RuntimeStateReady
	}
}

func (d *Detector) resolve(name string) string {
	if d.Resolve == nil {
		return ""
	}
	bin, err := d.Resolve(name)
	if err != nil {
		return ""
	}
	return bin
}

func (d *Detector) exists(path string) bool {
	return d.Exists != nil && d.Exists(path)
}

func (d *Detector) pathExists(path string) bool {
	return d.PathExists != nil && d.PathExists(path)
}

func (d *Detector) orDefault(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}

func (d *Detector) homeDir() string {
	if d.Home != nil {
		if home := d.Home(); home != "" {
			return home
		}
	}
	home, _ := os.UserHomeDir()
	return home
}

// gatewayConnected matches the status line of a connected gateway, and not
// "Not Connected" or "Disconnected".
var gatewayConnected = regexp.MustCompile(`(?m)^\s*Status:\s*Connected\b`)

func (d *Detector) gatewayPort() string {
	if d.GatewayPort != "" {
		return d.GatewayPort
	}
	return nemoclawGatewayPort()
}

// registeredOnDefaultPort reports whether the sandbox is registered under
// NemoClaw's default gateway port while this worker uses another one: the
// state an operator's own `nemoclaw onboard` leaves. NemoClaw keeps one
// registry per port, so PAIR's probes cannot see that sandbox, and onboarding
// on PAIR's port would build a second one beside it. ok is false when the
// question does not apply or cannot be answered.
func (d *Detector) registeredOnDefaultPort(ctx context.Context, nemoBin string) (registered, ok bool) {
	if d.RunEnv == nil || d.gatewayPort() == nemoclawDefaultGatewayPort {
		return false, false
	}
	pctx, cancel := context.WithTimeout(ctx, nemoclawProbeTimeout)
	defer cancel()
	out, err := d.RunEnv(pctx, map[string]string{"NEMOCLAW_GATEWAY_PORT": nemoclawDefaultGatewayPort}, nemoBin, "list", "--json")
	if err != nil {
		return false, false
	}
	list, ok := parseNemoClawList(stripANSI(out))
	return ok && list.has(d.sandboxName()), ok
}

// cgroupsV1Reason explains the one Podman gap no package fixes: NemoClaw's
// rootless Podman path refuses a host without the unified cgroup hierarchy.
const cgroupsV1Reason = "rootless Podman needs cgroups v2 (the unified hierarchy); boot with systemd.unified_cgroup_hierarchy=1 or move to a distribution release that uses cgroups v2"

// cgroupsV2 reports a unified cgroup hierarchy, which NemoClaw's Podman
// preflight requires.
func (d *Detector) cgroupsV2() bool {
	return d.pathExists("/sys/fs/cgroup/cgroup.controllers")
}

func (d *Detector) sandboxName() string {
	if d.Sandbox != "" {
		return d.Sandbox
	}
	return defaultNemoclawSandbox
}

// runWithin runs one probe under its own deadline and returns its output as
// plain text: colour sequences are stripped so a phrase match cannot be split
// by them.
func (d *Detector) runWithin(ctx context.Context, timeout time.Duration, bin string, args ...string) (string, error) {
	if d.Run == nil {
		return "", errors.New("no probe runner configured")
	}
	pctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out, err := d.Run(pctx, bin, args...)
	return stripANSI(out), err
}

// probeOK runs one command and reports exit status only; output is discarded so
// probe bodies never reach the panel or the log.
func (d *Detector) probeOK(ctx context.Context, bin string, args ...string) bool {
	_, err := d.runWithin(ctx, probeTimeout, bin, args...)
	return err == nil
}

func (d *Detector) probeOutputHas(ctx context.Context, bin, want string, args ...string) bool {
	out, ok := d.probeOutput(ctx, bin, args...)
	return ok && strings.Contains(out, want)
}

// probeText returns a probe's output regardless of its exit status.
// `nemoclaw <name> status` exits non-zero whenever any sub-check is unhealthy —
// an unconfigured inference route, for example — while still printing the
// sandbox phase, and musl's `ldd` wrapper exits non-zero after printing its
// version, so the exit code cannot stand in for the content.
func (d *Detector) probeText(ctx context.Context, bin string, args ...string) string {
	out, _ := d.runWithin(ctx, probeTimeout, bin, args...)
	return out
}

func (d *Detector) probeOutput(ctx context.Context, bin string, args ...string) (string, bool) {
	out, err := d.runWithin(ctx, probeTimeout, bin, args...)
	if err != nil {
		return "", false
	}
	return out, true
}

// systemdUnitStates are the words `systemctl --user is-active` prints when the
// user manager answered. Without a user bus (WSL without systemd, OpenRC or
// runit hosts, containers, a session without logind) systemctl prints an error
// instead, which is the signal that `systemctl --user` cannot manage the socket
// even though the binary exists.
var systemdUnitStates = map[string]bool{
	"active": true, "inactive": true, "failed": true, "activating": true,
	"deactivating": true, "reloading": true, "maintenance": true, "refreshing": true,
}

// userUnitState returns a unit's state from the user's systemd manager, or ""
// when systemctl is absent or the user bus did not answer. `is-active` exits
// non-zero for any state but active, so the printed word is read, not the exit
// status.
func (d *Detector) userUnitState(ctx context.Context, systemctl, unit string) string {
	if systemctl == "" {
		return ""
	}
	state := strings.TrimSpace(d.probeText(ctx, systemctl, "--user", "is-active", unit))
	if systemdUnitStates[state] {
		return state
	}
	return ""
}

// noUserSystemdReason names why `systemctl --user` cannot start the socket.
func noUserSystemdReason(systemctl string) string {
	if systemctl == "" {
		return "systemd is unavailable"
	}
	return "the systemd user session did not answer"
}

// snapOpenShellPaths are where snapd publishes the openshell snap: /snap/bin on
// Debian and Ubuntu, /var/lib/snapd/snap/bin where the distribution keeps /snap
// off the root filesystem (Fedora, Arch, openSUSE).
var snapOpenShellPaths = []string{"/snap/bin/openshell", "/var/lib/snapd/snap/bin/openshell"}

// snapOpenShell returns the installed openshell snap binary, or "".
func (d *Detector) snapOpenShell() string {
	for _, path := range snapOpenShellPaths {
		if d.exists(path) {
			return path
		}
	}
	return ""
}

// snapShadowsUserInstall reports a snap OpenShell next to the NemoClaw-managed
// user install. Resolution prefers ~/.local/bin, so the resolved path alone
// rarely shows the snap; its presence is what the setup flow stops on, and
// detection reports the same gap.
func (d *Detector) snapShadowsUserInstall(resolved, home string) bool {
	if !d.exists(filepath.Join(home, ".local", "bin", "openshell")) {
		return false
	}
	return strings.Contains(resolved, "/snap/") || d.snapOpenShell() != ""
}

// nemoclawList is the part of `nemoclaw list --json` detection reads. The
// pointer tells "no sandboxes" ([]) apart from a document without the field.
type nemoclawList struct {
	Sandboxes *[]struct {
		Name string `json:"name"`
	} `json:"sandboxes"`
}

func (l nemoclawList) has(name string) bool {
	if l.Sandboxes == nil {
		return false
	}
	for _, row := range *l.Sandboxes {
		if row.Name == name {
			return true
		}
	}
	return false
}

// parseNemoClawList decodes `nemoclaw list --json`. The CLI is a Node program:
// runtime warnings can reach the combined output ahead of the document, so
// decoding starts at each opening brace in turn and stops after one value. The
// plain-text listing is never matched: its empty form ("No sandboxes
// registered. Run `nemoclaw onboard` ...") names the CLI, so a substring test
// would call every fresh host registered.
func parseNemoClawList(out string) (nemoclawList, bool) {
	for offset := 0; offset < len(out); {
		start := strings.IndexByte(out[offset:], '{')
		if start < 0 {
			break
		}
		start += offset
		var list nemoclawList
		if err := json.NewDecoder(strings.NewReader(out[start:])).Decode(&list); err == nil && list.Sandboxes != nil {
			return list, true
		}
		offset = start + 1
	}
	return nemoclawList{}, false
}

// registeredSandboxes runs `nemoclaw list --json` once. ok is false when the
// CLI failed or printed no sandbox list; callers treat that as "cannot tell",
// never as "no sandbox".
func (d *Detector) registeredSandboxes(ctx context.Context, nemoBin string) (nemoclawList, bool) {
	out, err := d.runWithin(ctx, nemoclawProbeTimeout, nemoBin, "list", "--json")
	if err != nil {
		return nemoclawList{}, false
	}
	return parseNemoClawList(out)
}

// readyPhase matches the phase line of `nemoclaw <name> status`.
var readyPhase = regexp.MustCompile(`(?m)^\s*Phase:\s*Ready\s*$`)

// sandboxReady reads the sandbox phase from `nemoclaw <name> status`, ignoring
// the exit status: the command also exits non-zero when only the inference
// route is unhealthy, which is not a runtime fault.
func (d *Detector) sandboxReady(ctx context.Context, nemoBin string) bool {
	out, _ := d.runWithin(ctx, nemoclawProbeTimeout, nemoBin, d.sandboxName(), "status")
	return readyPhase.MatchString(out)
}

// muslLoaderPaths and glibcLoaderPaths are each libc's dynamic loader. They
// identify the libc when `ldd` cannot (a minimal Alpine image ships none), and
// the glibc list keeps a glibc host that merely has a musl package installed
// (Debian's `musl` puts its loader in /lib) from being taken for a musl one.
var (
	muslLoaderPaths = []string{
		"/lib/ld-musl-x86_64.so.1", "/lib/ld-musl-aarch64.so.1",
		"/lib/ld-musl-armhf.so.1", "/lib/ld-musl-riscv64.so.1",
	}
	glibcLoaderPaths = []string{
		"/lib64/ld-linux-x86-64.so.2", "/lib/ld-linux-aarch64.so.1",
		"/lib/ld-linux-armhf.so.3", "/lib/ld-linux-riscv64-lp64d.so.1",
	}
)

// unsupportedPlatformReason reports the libc cases where no package command can
// make the sandbox runtime work. `ldd --version` is the portable probe: glibc
// prints "ldd (GNU libc ...) 2.36", musl prints "musl libc". When `ldd` is
// missing or prints neither, the dynamic loaders decide; a host that shows no
// musl loader is left to the rest of detection rather than refused on a guess.
func (d *Detector) unsupportedPlatformReason(ctx context.Context) (string, bool) {
	if ldd := d.resolve("ldd"); ldd != "" {
		out := d.probeText(ctx, ldd, "--version")
		if strings.Contains(out, "musl libc") {
			return muslUnsupportedReason, true
		}
		if version, ok := parseGlibcVersion(out); ok {
			if compareVersions(version, minimumGlibcVersion) < 0 {
				return glibcUnsupportedReason(version), true
			}
			return "", false
		}
	}
	if d.anyExists(muslLoaderPaths) && !d.anyExists(glibcLoaderPaths) {
		return muslUnsupportedReason, true
	}
	return "", false
}

func (d *Detector) anyExists(paths []string) bool {
	for _, path := range paths {
		if d.exists(path) {
			return true
		}
	}
	return false
}

// parseGlibcVersion reads the version from `ldd --version`. Distributions
// prefix it differently — "ldd (GNU libc) 2.36", "ldd (Ubuntu GLIBC
// 2.35-0ubuntu3.8) 2.35", "ldd (Debian GLIBC 2.41-12) 2.41" — so the token is
// matched by line and trimmed of a packaging suffix before major.minor is read.
// A banner that names neither GNU nor glibc ("ldd (Gentoo 2.39-r6 (patchset
// 7)) 2.39") still ends with the version, so the first `ldd (` line's last field
// is the fallback.
func parseGlibcVersion(out string) ([3]int, bool) {
	lines := strings.Split(out, "\n")
	for _, line := range lines {
		lower := strings.ToLower(line)
		if !strings.Contains(lower, "glibc") && !strings.Contains(lower, "gnu libc") {
			continue
		}
		for _, field := range strings.Fields(line) {
			if version, ok := majorMinor(field); ok {
				return version, true
			}
		}
	}
	for _, line := range lines {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "ldd" || !strings.HasPrefix(fields[1], "(") {
			continue
		}
		return majorMinor(fields[len(fields)-1])
	}
	return [3]int{}, false
}

// majorMinor reads "2.39" out of a banner token such as "2.39-r6" or "2.35)".
func majorMinor(field string) ([3]int, bool) {
	token := strings.Trim(field, "(),")
	if suffix := strings.IndexAny(token, "-+"); suffix > 0 {
		token = token[:suffix]
	}
	var major, minor int
	if n, err := fmt.Sscanf(token, "%d.%d", &major, &minor); err == nil && n == 2 {
		return [3]int{major, minor, 0}, true
	}
	return [3]int{}, false
}

// podmanSocketAlive reports whether Podman exposes a live API socket. It asks
// Podman for the socket path so rootless, system and custom configurations are
// all covered, then falls back to the runtime location rootless (or, for root,
// rootful) Podman uses when the CLI does not report one.
func (d *Detector) podmanSocketAlive(ctx context.Context, podmanBin string) bool {
	if podmanBin == "" || d.SocketExists == nil {
		return false
	}
	path := d.podmanSocketPath(ctx, podmanBin)
	return path != "" && d.SocketExists(path)
}

func (d *Detector) podmanSocketPath(ctx context.Context, podmanBin string) string {
	if podmanBin == "" {
		return ""
	}
	if out, ok := d.probeOutput(ctx, podmanBin, "info", "--format", "{{.Host.RemoteSocket.Path}}"); ok {
		// Podman reports the configured remote URI when one is set
		// ("unix:///run/user/1000/podman/podman.sock") and the bare path
		// otherwise; only the path can be checked on disk.
		if path := strings.TrimPrefix(strings.TrimSpace(out), "unix://"); path != "" {
			return path
		}
	}
	if runtimeDir := os.Getenv("XDG_RUNTIME_DIR"); runtimeDir != "" {
		return filepath.Join(runtimeDir, "podman", "podman.sock")
	}
	// No session runtime dir (an `su` or `ssh -T` shell, an init without
	// logind): Podman still uses /run/user/<uid>, or /run/podman for root.
	switch uid := os.Getuid(); {
	case uid == 0:
		return "/run/podman/podman.sock"
	case uid > 0:
		return fmt.Sprintf("/run/user/%d/podman/podman.sock", uid)
	}
	return ""
}
