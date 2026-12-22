// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// setup.go installs what detection found missing, at user level: the NemoClaw
// CLI (npm) and the pinned OpenShell runtime it provisions and checksum-verifies
// during onboarding. Two host steps genuinely need root — the host packages
// (Podman and the tools NemoClaw calls) and the link-local gateway address —
// and they are never run silently: the flow
// stops with a copy-ready list of sudo commands, and the operator either runs
// them by hand or authorizes them through pkexec's graphical prompt. The
// desktop snap shadow is handled the same way, since removing it is the
// operator's trust decision.
//
// Command output is discarded by design; only step names, statuses and static
// details are reported, so installer noise (and anything a command echoes)
// never reaches the panel or the log.

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
)

// ErrSetupRunning is returned by Start while another flow is in progress.
var ErrSetupRunning = errors.New("a sandbox setup is already running")

// ErrElevateRunning is returned by Elevate while a pkexec prompt is open.
var ErrElevateRunning = errors.New("administrator authorization is already in progress")

// errAutoBlocked is AutoStart's refusal after a flow stopped short: the worker
// does not retry a stop on its own (it would only stop again the same way); the
// operator's next start, or the next worker start, does.
var errAutoBlocked = errors.New("the last setup flow stopped; waiting for the operator")

// Step names are wire vocabulary shared with the desktop panel, in run order.
const (
	stepSystemPackages = "system-packages"
	stepPodmanSocket   = "podman-socket"
	stepGatewayAddress = "gateway-address"
	stepSnapOpenShell  = "snap-openshell"
	stepNode           = "node"
	stepNemoClaw       = "nemoclaw"
	stepOnboard        = "onboard"
	stepVerify         = "verify"
)

// Step statuses.
const (
	StepPending   = "pending"
	StepRunning   = "running"
	StepSucceeded = "succeeded"
	StepFailed    = "failed"
	StepSkipped   = "skipped"
	StepNeedsUser = "needs-user"
)

// setupNemoClawPackage installs NemoClaw's current release. The npm registry
// keeps only the latest published version (on 2026-10-28 it lists 0.1.0 alone;
// the 0.0.135 an earlier pin named answers 404), so any version pin fails on
// every fresh host at the next upstream publish. NemoClaw pins and
// checksum-verifies the OpenShell it provisions, and the verify step (detection)
// stays the referee for whatever release lands.
const setupNemoClawPackage = "nemoclaw@latest"

const (
	setupLinkLocalIP  = "169.254.2.2"
	setupQuickTimeout = 2 * time.Minute
	setupInstallWait  = 15 * time.Minute
	setupOnboardWait  = 40 * time.Minute
	// setupReadyWait bounds how long a recovered sandbox has to report Ready
	// before verify; the gateway restart tears the runtime down and back up.
	setupReadyWait = 60 * time.Second
	// setupReadyPoll paces the readiness check while a recovered sandbox boots.
	setupReadyPoll = 2 * time.Second
	// setupElevateWait bounds the graphical authorization prompt plus the
	// authorized command (an apt-get install can be slow on a cold cache).
	setupElevateWait = 15 * time.Minute
)

// The loopback address NemoClaw's rootless Podman gateway needs does not survive
// a reboot. On a systemd host the gateway-address step installs this oneshot
// unit, so one authorization covers every later boot. ExecStart names `ip`
// bare: systemd (239+, older than every glibc 2.28 distribution's) resolves it
// in its fixed system PATH, wherever the distribution keeps it.
const (
	loopbackUnitName = "nvpair-sandbox-loopback.service"
	loopbackUnitPath = "/etc/systemd/system/" + loopbackUnitName
)

func loopbackUnit() string {
	return "# Installed by NVIDIA PAIR's sandbox setup. NemoClaw's rootless Podman gateway\n" +
		"# reaches its sandbox through this loopback address, which a reboot clears.\n" +
		"[Unit]\n" +
		"Description=NVIDIA PAIR sandbox gateway address (" + setupLinkLocalIP + " on lo)\n\n" +
		"[Service]\n" +
		"Type=oneshot\n" +
		"RemainAfterExit=yes\n" +
		"ExecStart=ip address replace " + setupLinkLocalIP + "/32 dev lo\n\n" +
		"[Install]\n" +
		"WantedBy=multi-user.target\n"
}

// onboardOllamaURL is where NemoClaw looks for Ollama when it onboards with the
// ollama provider: 127.0.0.1:11434, which PAIR's Ollama facade serves.
const onboardOllamaURL = "http://127.0.0.1:11434/api/version"

// pkexecCandidates are fixed rather than resolved through PATH: an elevated
// action must never pick up a user-writable binary. /run/wrappers/bin is where
// NixOS keeps its setuid wrappers.
var pkexecCandidates = []string{"/usr/bin/pkexec", "/run/wrappers/bin/pkexec"}

// rootCommandDirs are where the root commands' programs are looked up before
// pkexec runs them. pkexec would otherwise resolve a bare name against the
// worker's PATH: a user-writable entry there could choose what runs as root,
// and on hosts whose desktop PATH lacks sbin, `ip` would not be found at all.
// /run/current-system/sw/bin is NixOS's system profile.
var rootCommandDirs = []string{
	"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin",
	"/run/current-system/sw/bin",
}

// SetupStep is one tracked installation step.
type SetupStep struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// SetupStatus is the whole flow as the panel sees it.
type SetupStatus struct {
	Running  bool        `json:"running"`
	Finished bool        `json:"finished"`
	State    string      `json:"state,omitempty"`
	Error    string      `json:"error,omitempty"`
	Steps    []SetupStep `json:"steps"`
	// RebootRequired: the authorized packages were staged into a new
	// deployment of an image-based host (rpm-ostree, transactional-update) and
	// take effect after a reboot; the worker resumes at its next start.
	RebootRequired bool `json:"rebootRequired,omitempty"`
	// SudoCommands is the operator's copy block: every root step the flow
	// refused to run silently.
	SudoCommands []string `json:"sudoCommands,omitempty"`
}

// Setup drives the install flow. The Detector supplies resolution and health
// probes; Run executes install commands with extra environment. Tests inject
// both.
type Setup struct {
	mu       sync.Mutex
	status   SetupStatus
	detector *Detector
	// pendingRoot holds the argv the flow stopped on, so Elevate runs exactly
	// those commands — never a string supplied by the renderer.
	pendingRoot [][]string
	elevating   bool
	// rebootPlan: the pending root commands stage packages into a new
	// deployment, so running them cannot let the flow continue before a reboot.
	rebootPlan bool
	// autoBlocked: the last flow stopped short of ready, so AutoStart waits for
	// the operator instead of repeating the same stop.
	autoBlocked bool

	// OnFinish runs after every flow settles with the verified runtime state
	// (empty when the flow stopped before verification).
	OnFinish func(state string)
	// Life bounds every flow: a flow is detached from the request that started
	// it (closing the panel must not abandon a half-finished install) but ends
	// with the worker. Nil means the flow is never cancelled.
	Life context.Context

	Run func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error)
	// RunRoot executes the pending root commands under one authorization.
	// Production uses pkexec.
	RunRoot func(ctx context.Context, commands [][]string) (string, error)
	// InstallNode installs PAIR's Node.js. Nil means the flow cannot, and a
	// Node.js gap stops it with the operator's instruction.
	InstallNode func(ctx context.Context) error
	// OllamaReachable reports whether an Ollama API answers where NemoClaw's
	// onboarding looks for it. Nil skips the check.
	OllamaReachable func(ctx context.Context) bool
	// OnboardModel is the Ollama model the operator chose for the sandbox, or
	// "" to let NemoClaw pick its default.
	OnboardModel func() string
	// WriteFile writes a user-owned file a root command then installs (the
	// loopback unit). Nil keeps the gateway address a one-off command.
	WriteFile func(path string, data []byte) error
}

// NewSetup wires the production installer runner.
func NewSetup(det *Detector) *Setup {
	return &Setup{
		detector: det,
		Run:      setupRun,
		RunRoot:  runWithPkexec,
		InstallNode: func(ctx context.Context) error {
			return installNode(ctx, det.homeDir(), det.goarch(), httpsFetch)
		},
		OllamaReachable: ollamaAnswers,
		WriteFile:       writeUserFile,
	}
}

// Ensure starts the install flow when detection finds the runtime missing or
// broken and autoInstall allows it. It reports whether a usable runtime can be
// expected right away: true when the host is ready or the OS has no install
// flow, false otherwise. autoInstall is the operator's standing approval: the
// first install waits for one click, after which the worker installs and
// repairs on its own. Root-only steps still stop the flow with the operator's
// copy-ready commands.
func (s *Setup) Ensure(ctx context.Context, autoInstall bool) bool {
	// Detect bounds its own run (detectBudget) and survives the caller.
	state := s.detector.Detect(ctx).State
	if state == RuntimeStateReady || state == RuntimeStateUnsupportedOS {
		return true
	}
	if !autoInstall {
		slog.Info("sandbox runtime is not ready; the first install waits for the operator", "state", state)
		return false
	}
	if err := s.AutoStart(ctx); err != nil {
		if !errors.Is(err, ErrSetupRunning) && !errors.Is(err, errAutoBlocked) {
			slog.Warn("sandbox runtime setup not started", "state", state, "err", err)
		}
		return false
	}
	slog.Info("sandbox runtime setup started", "state", state)
	return false
}

// AutoStart is Start on the worker's own initiative: at startup, when the
// switch turns on, and when a runtime read finds an approved runtime degraded.
// It declines after a flow that stopped short, until the operator starts one
// or the worker restarts, so a stop that needs the operator is not repeated.
func (s *Setup) AutoStart(ctx context.Context) error {
	s.mu.Lock()
	blocked := s.autoBlocked
	s.mu.Unlock()
	if blocked {
		return errAutoBlocked
	}
	return s.Start(ctx)
}

// Start begins the flow unless one is running. It returns once the steps are
// initialised; progress is polled through Status.
func (s *Setup) Start(ctx context.Context) error {
	if s.detector.GOOS != "" && s.detector.GOOS != "linux" {
		return errors.New("sandbox auto-install is supported on Linux only")
	}
	s.mu.Lock()
	if s.status.Running {
		s.mu.Unlock()
		return ErrSetupRunning
	}
	if s.elevating {
		// The authorized commands are changing the host; Elevate resumes the
		// flow itself once they finish.
		s.mu.Unlock()
		return ErrElevateRunning
	}
	s.pendingRoot = nil
	s.rebootPlan = false
	s.status = SetupStatus{
		Running: true,
		Steps: []SetupStep{
			{Name: stepSystemPackages, Status: StepPending},
			{Name: stepPodmanSocket, Status: StepPending},
			{Name: stepGatewayAddress, Status: StepPending},
			{Name: stepSnapOpenShell, Status: StepPending},
			{Name: stepNode, Status: StepPending},
			{Name: stepNemoClaw, Status: StepPending},
			{Name: stepOnboard, Status: StepPending},
			{Name: stepVerify, Status: StepPending},
		},
	}
	s.mu.Unlock()

	// Detached from the request: closing the panel must not abandon a
	// half-finished install. Shutdown (worker exit) does, through Life.
	runCtx := s.Life
	if runCtx == nil {
		runCtx = context.WithoutCancel(ctx)
	}
	go func() {
		s.run(runCtx)
		if s.OnFinish != nil {
			s.OnFinish(s.Status().State)
		}
	}()
	return nil
}

// Elevate runs the root commands the flow stopped on through pkexec, then
// resumes the flow. The command list is the flow's own (never request input),
// so the renderer cannot ask the service to elevate anything arbitrary.
func (s *Setup) Elevate(ctx context.Context) error {
	if s.detector.GOOS != "" && s.detector.GOOS != "linux" {
		return errors.New("administrator commands are supported on Linux only")
	}
	s.mu.Lock()
	if s.status.Running {
		s.mu.Unlock()
		return ErrSetupRunning
	}
	if s.elevating {
		s.mu.Unlock()
		return ErrElevateRunning
	}
	if len(s.pendingRoot) == 0 {
		s.mu.Unlock()
		return errors.New("no administrator commands are pending")
	}
	pending := make([][]string, len(s.pendingRoot))
	for i, argv := range s.pendingRoot {
		pending[i] = append([]string(nil), argv...)
	}
	rebootPlan := s.rebootPlan
	s.elevating = true
	s.mu.Unlock()

	// One authorization for the whole list: pkexec asks once per invocation,
	// and an apt index refresh plus an install, or the four commands of the
	// loopback unit, would otherwise mean several password prompts in a row.
	ectx, cancel := context.WithTimeout(ctx, setupElevateWait)
	err := s.runRoot(ectx, pending)
	cancel()
	if err != nil {
		s.mu.Lock()
		s.elevating = false
		s.mu.Unlock()
		return err
	}

	s.mu.Lock()
	s.elevating = false
	s.pendingRoot = nil
	s.status.SudoCommands = nil
	if rebootPlan {
		// The packages sit in a new deployment the running system cannot see;
		// resuming now would hand over the same commands again. The worker's
		// next start (after the reboot) resumes with the approval it has.
		s.rebootPlan = false
		s.autoBlocked = true
		s.status.RebootRequired = true
		s.status.Error = "The packages are staged for the next boot. Reboot, then reopen PAIR to finish the sandbox setup."
		// The authorized install did its part, so the step no longer asks for
		// the commands it just ran.
		for i := range s.status.Steps {
			if s.status.Steps[i].Name == stepSystemPackages {
				s.status.Steps[i].Status = StepSucceeded
				s.status.Steps[i].Detail = "staged for the next boot; reboot, then reopen PAIR"
				break
			}
		}
		s.mu.Unlock()
		return nil
	}
	// The host changed under the flow: re-probe and continue from the step that
	// stopped it, exactly as the operator's manual re-run does. The elevation
	// ends in the same critical section, so no Start slips in between.
	s.status.Error = ""
	s.mu.Unlock()
	return s.Start(ctx)
}

// Status returns a snapshot copy.
func (s *Setup) Status() SetupStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := s.status
	out.Steps = make([]SetupStep, len(s.status.Steps))
	copy(out.Steps, s.status.Steps)
	out.SudoCommands = append([]string(nil), s.status.SudoCommands...)
	return out
}

func (s *Setup) setStep(name, status, detail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.status.Steps {
		if s.status.Steps[i].Name == name {
			s.status.Steps[i].Status = status
			s.status.Steps[i].Detail = detail
			break
		}
	}
	s.status.Error = ""
	if status == StepNeedsUser {
		s.status.Error = "Run the listed commands, or authorize them with the administrator prompt."
	}
}

func (s *Setup) addSudo(display string, argv ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, existing := range s.status.SudoCommands {
		if existing == display {
			return
		}
	}
	s.status.SudoCommands = append(s.status.SudoCommands, display)
	s.pendingRoot = append(s.pendingRoot, append([]string(nil), argv...))
}

func (s *Setup) finish(errDetail string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.Running = false
	s.status.Finished = true
	// Set with Finished, under the same lock, so nothing that sees the flow
	// finished can auto-start again before the stop is recorded.
	s.autoBlocked = s.status.State != RuntimeStateReady
	if errDetail != "" {
		s.status.Error = errDetail
		return
	}
	// Every stop carries its reason: a failed step's own detail is it.
	if s.status.Error == "" {
		for _, step := range s.status.Steps {
			if step.Status == StepFailed {
				s.status.Error = step.Detail
				break
			}
		}
	}
}

func (s *Setup) setState(state string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status.State = state
}

// run walks the steps in order. A needs-user outcome stops the flow: the next
// Start re-probes the host and the completed prerequisites skip forward.
func (s *Setup) run(ctx context.Context) {
	det := s.detector

	// A musl host, or one with glibc older than the gateway's floor, cannot
	// finish onboarding no matter which packages are installed: OpenShell's
	// gateway is a glibc 2.28+ binary. Stop before handing the operator
	// commands that cannot make the runtime work.
	if reason, unsupported := det.unsupportedPlatformReason(ctx); unsupported {
		s.setStep(stepSystemPackages, StepFailed, reason)
		s.finish("")
		return
	}

	// 1. system-packages: every host prerequisite must exist and Podman must
	// answer on a cgroups v2 host. Installing them is a root operation the
	// flow only ever hands over, with the command this distribution actually
	// uses. Node.js is not a system package here: distribution versions are
	// usually below NemoClaw's floor, so the node step installs PAIR's own.
	podman := det.resolve("podman")
	if podman != "" && !det.probeOK(ctx, podman, "info") {
		s.setStep(stepSystemPackages, StepFailed, "`podman info` did not answer; check the Podman installation")
		s.finish("")
		return
	}
	if podman != "" && !det.cgroupsV2() {
		s.setStep(stepSystemPackages, StepFailed, cgroupsV1Reason)
		s.finish("")
		return
	}
	if missing := missingHostPackages(det); len(missing) > 0 {
		plan, ok := hostPackageCommands(det.Resolve, det.pathExists, missing)
		if !ok {
			s.setStep(stepSystemPackages, StepFailed,
				"no supported package manager found; install "+strings.Join(missing, ", ")+" with the system package manager")
			s.finish("")
			return
		}
		s.setStep(stepSystemPackages, StepNeedsUser, "missing host packages: "+strings.Join(missing, ", ")+rebootNote(plan))
		for _, command := range plan.Commands {
			s.addSudo(command.Display, command.Argv...)
		}
		if plan.RebootRequired {
			s.mu.Lock()
			s.rebootPlan = true
			s.mu.Unlock()
		}
		s.finish("")
		return
	}
	s.setStep(stepSystemPackages, StepSucceeded, "")

	// 2. podman.socket: rootless Podman needs a live socket, one command
	// without root on systemd hosts. A host without systemd — or with a user
	// bus that is not answering — can still be usable when its Podman API
	// socket is already running, so accept that instead of failing on systemctl.
	// Only a unit state from the user manager means `systemctl --user` can act:
	// the binary alone exists on WSL without systemd and on OpenRC hosts too.
	systemctl := det.resolve("systemctl")
	socketState := det.userUnitState(ctx, systemctl, "podman.socket")
	switch {
	case socketState == "active":
		s.setStep(stepPodmanSocket, StepSkipped, "")
	case det.podmanSocketAlive(ctx, podman):
		detail := "using the running Podman API socket"
		if socketState == "" {
			detail = noUserSystemdReason(systemctl) + "; " + detail
		}
		s.setStep(stepPodmanSocket, StepSkipped, detail)
	case socketState != "":
		s.setStep(stepPodmanSocket, StepRunning, "")
		sctx, scancel := context.WithTimeout(ctx, setupQuickTimeout)
		_, enableErr := s.call(sctx, nil, systemctl, "--user", "enable", "--now", "podman.socket")
		scancel()
		if det.userUnitState(ctx, systemctl, "podman.socket") != "active" && !det.podmanSocketAlive(ctx, podman) {
			s.setStep(stepPodmanSocket, StepFailed, withCause("the Podman user socket could not be enabled", enableErr))
			s.finish("")
			return
		}
		s.setStep(stepPodmanSocket, StepSucceeded, "")
	default:
		s.setStep(stepPodmanSocket, StepFailed,
			noUserSystemdReason(systemctl)+" and no Podman API socket is running; start one with `podman system service --time=0`")
		s.finish("")
		return
	}

	// 3. gateway-address: NemoClaw's rootless gateway reaches the sandbox
	// through this loopback address. Adding it is root-only. The check itself
	// is a detector probe, not an install command.
	ip := det.resolve("ip")
	if ip == "" {
		s.setStep(stepGatewayAddress, StepFailed,
			"the `ip` command is unavailable; install iproute2 (iproute on RPM distributions)")
		s.finish("")
		return
	}
	// Matched with its prefix length so 169.254.2.20-.29 on lo do not count.
	if det.probeOutputHas(ctx, ip, "inet "+setupLinkLocalIP+"/", "-o", "-4", "addr", "show", "dev", "lo") {
		s.setStep(stepGatewayAddress, StepSkipped, "")
	} else {
		s.handOverGatewayAddress(det)
		s.finish("")
		return
	}

	// 4. snap-openshell: a snap OpenShell shadows the user install for every
	// child process NemoClaw spawns, and its Docker driver is incompatible
	// with snap-confined Docker. Removal is the operator's call.
	if det.snapOpenShell() != "" {
		s.setStep(stepSnapOpenShell, StepNeedsUser, "the openshell snap must go before the user install can serve every caller")
		s.addSudo("sudo snap remove openshell", "snap", "remove", "openshell")
		s.finish("")
		return
	}
	s.setStep(stepSnapOpenShell, StepSkipped, "")

	// 5. node: NemoClaw's runtime. A host without a Node.js at NemoClaw's
	// floor gets PAIR's own, user-local and checksum-verified; detection
	// re-reads the versions afterwards, so the install is judged like any other.
	if _, nodeHealthy, nodeReason := det.nodeHealth(ctx); nodeHealthy {
		s.setStep(stepNode, StepSkipped, "")
	} else if s.InstallNode == nil || !det.nodeInstallable() {
		s.setStep(stepNode, StepFailed, nodeReason+manualNodeRemedy)
		s.finish("")
		return
	} else {
		s.setStep(stepNode, StepRunning, "installing Node.js "+strings.TrimPrefix(pairNodeVersion, "v"))
		ictx, icancel := context.WithTimeout(ctx, setupInstallWait)
		err := s.InstallNode(ictx)
		icancel()
		if _, healthy, reason := det.nodeHealth(ctx); err != nil || !healthy {
			if err == nil {
				err = errors.New(reason)
			}
			s.setStep(stepNode, StepFailed, withCause("Node.js "+strings.TrimPrefix(pairNodeVersion, "v")+" could not be installed", err))
			s.finish("")
			return
		}
		s.setStep(stepNode, StepSucceeded, "Node.js "+strings.TrimPrefix(pairNodeVersion, "v")+" installed under "+pairDataDir("~"))
	}

	// 6. nemoclaw: install the CLI with npm when it is absent. The npm
	// registry is the only source, and the package's own postinstall stays
	// unmodified.
	npm := det.resolve("npm")
	nemoclaw := det.resolve(orDefaultName(det.NemoClawCLI, "nemoclaw"))
	if nemoclaw != "" {
		s.setStep(stepNemoClaw, StepSkipped, "")
	} else if npm == "" {
		s.setStep(stepNemoClaw, StepFailed, "npm is required to install NemoClaw")
		s.finish("")
		return
	} else {
		s.setStep(stepNemoClaw, StepRunning, "")
		ictx, icancel := context.WithTimeout(ctx, setupInstallWait)
		// Pin npm's global prefix to the user-local dir detection already
		// prefers. Without this a distro npm owned by root asks for sudo or
		// installs where the user-local-first lookup will not find it.
		installEnv := map[string]string{}
		if home := det.homeDir(); home != "" {
			installEnv["NPM_CONFIG_PREFIX"] = filepath.Join(home, ".npm-global")
		}
		_, err := s.call(ictx, installEnv, npm, "install", "-g", setupNemoClawPackage)
		icancel()
		nemoclaw = det.resolve(orDefaultName(det.NemoClawCLI, "nemoclaw"))
		if err != nil || nemoclaw == "" {
			s.setStep(stepNemoClaw, StepFailed, withCause("the NemoClaw npm install did not complete", err))
			s.finish("")
			return
		}
		s.setStep(stepNemoClaw, StepSucceeded, "")
	}

	// 7. onboard: the sandbox itself. A registered sandbox whose phase is Ready
	// is left alone; a registered one that is not ready is recovered in place;
	// only an unregistered one is onboarded, so a completed install is never
	// overwritten.
	s.setStep(stepOnboard, StepRunning, "")
	sandboxes, listOK := det.registeredSandboxes(ctx, nemoclaw)
	if !listOK {
		// A failed `list` cannot tell "no sandbox" apart from "the gateway is
		// busy"; onboarding here could overwrite a sandbox that is running.
		s.setStep(stepOnboard, StepFailed, "`nemoclaw list --json` did not answer; retry the setup")
		s.finish("")
		return
	}
	sandbox := det.sandboxName()
	registered := sandboxes.has(sandbox)
	switch {
	case registered && det.sandboxReady(ctx, nemoclaw):
		s.setStep(stepOnboard, StepSkipped, "")
	case registered:
		// Recovery path: start + gateway restart, the two commands the local
		// runbook verified for a stopped sandbox. Their own failures are not
		// final: the bounded wait for the ready phase decides.
		rctx, rcancel := context.WithTimeout(ctx, setupQuickTimeout)
		_, startErr := s.call(rctx, nil, nemoclaw, sandbox, "start")
		rcancel()
		gctx, gcancel := context.WithTimeout(ctx, setupQuickTimeout)
		_, restartErr := s.call(gctx, nil, nemoclaw, sandbox, "gateway", "restart")
		gcancel()
		if !s.waitSandboxReady(ctx, nemoclaw) {
			s.setStep(stepOnboard, StepFailed,
				withCause("the registered sandbox did not become ready", errors.Join(startErr, restartErr)))
			s.finish("")
			return
		}
		s.setStep(stepOnboard, StepSucceeded, "")
	default:
		if onDefault, _ := det.registeredOnDefaultPort(ctx, nemoclaw); onDefault {
			// Not a fallback: nothing runs against the default port. The flow
			// stops instead of building a second sandbox and gateway beside
			// the operator's, and says how to point PAIR at the existing one.
			s.setStep(stepOnboard, StepFailed, fmt.Sprintf(
				"a NemoClaw sandbox named %s is already registered on NemoClaw's default gateway port %s, and PAIR uses port %s; "+
					"start PAIR with NEMOCLAW_GATEWAY_PORT=%s to use that sandbox, or remove it (nemoclaw %s destroy) for PAIR to onboard its own",
				sandbox, nemoclawDefaultGatewayPort, det.gatewayPort(), nemoclawDefaultGatewayPort, sandbox))
			s.finish("")
			return
		}
		if usesLocalOllama(onboardProvider()) && s.OllamaReachable != nil && !s.OllamaReachable(ctx) {
			// NemoClaw would otherwise install Ollama with sudo (impossible
			// without a terminal) or start a daemon of its own beside PAIR's.
			s.setStep(stepOnboard, StepFailed,
				"no Ollama answers on 127.0.0.1:11434; start the Ollama engine in PAIR (or Ollama itself), then run the setup again")
			s.finish("")
			return
		}
		model := ""
		if s.OnboardModel != nil && usesLocalOllama(onboardProvider()) {
			model = s.OnboardModel()
		}
		gpu := det.gpuPassthroughAvailable()
		ectx, ecancel := context.WithTimeout(ctx, setupOnboardWait)
		_, err := s.call(ectx, onboardEnv(model), nemoclaw, onboardArgs(sandbox, gpu)...)
		ecancel()
		note := onboardNote(gpu, model)
		if err != nil && gpu && strings.Contains(err.Error(), "--no-gpu") {
			// NemoClaw's own GPU proof failed and it says to rerun without
			// GPU passthrough: do that once rather than leave the host with no
			// sandbox, and say so.
			ectx, ecancel = context.WithTimeout(ctx, setupOnboardWait)
			_, err = s.call(ectx, onboardEnv(model), nemoclaw, onboardArgs(sandbox, false)...)
			ecancel()
			note = "GPU passthrough failed NemoClaw's check, so the sandbox runs on CPU" + modelNote(model)
		}
		if err != nil {
			s.setStep(stepOnboard, StepFailed, withCause("NemoClaw onboarding failed", err))
			s.finish("")
			return
		}
		s.setStep(stepOnboard, StepSucceeded, note)
	}

	// 8. verify: detection is the referee, not the installer's own optimism.
	rt := det.Detect(ctx)
	s.setState(rt.State)
	if rt.State == RuntimeStateReady {
		s.setStep(stepVerify, StepSucceeded, "")
		s.finish("")
		return
	}
	s.setStep(stepVerify, StepFailed, "runtime is "+rt.State)
	s.finish("")
}

// handOverGatewayAddress stops the flow on the loopback address with the root
// commands that add it. On a systemd host they install a oneshot unit, so the
// address comes back on every boot without asking again; elsewhere they add it
// once and the operator repeats that after a reboot.
func (s *Setup) handOverGatewayAddress(det *Detector) {
	unitSource := filepath.Join(pairDataDir(det.homeDir()), loopbackUnitName)
	if s.WriteFile != nil && det.pathExists("/run/systemd/system") && det.resolve("systemctl") != "" &&
		s.WriteFile(unitSource, []byte(loopbackUnit())) == nil {
		s.setStep(stepGatewayAddress, StepNeedsUser,
			"the NemoClaw gateway address is not on the loopback interface; the commands install a boot unit that keeps it there")
		for _, argv := range [][]string{
			{"install", "-m", "0644", unitSource, loopbackUnitPath},
			{"systemctl", "daemon-reload"},
			{"systemctl", "enable", loopbackUnitName},
			{"systemctl", "restart", loopbackUnitName},
		} {
			s.addSudo("sudo "+shellJoin(argv), argv...)
		}
		return
	}
	s.setStep(stepGatewayAddress, StepNeedsUser,
		"the NemoClaw gateway address is not on the loopback interface; add it again after each reboot")
	s.addSudo("sudo ip address replace "+setupLinkLocalIP+"/32 dev lo",
		"ip", "address", "replace", setupLinkLocalIP+"/32", "dev", "lo")
}

// onboardArgs is NemoClaw's non-interactive onboarding. --no-ollama-autostart
// keeps NemoClaw from starting an Ollama of its own beside PAIR's; the flow
// checks Ollama answers before it gets here.
func onboardArgs(sandbox string, gpu bool) []string {
	gpuFlag := "--no-gpu"
	if gpu {
		gpuFlag = "--sandbox-gpu"
	}
	return []string{
		"onboard", "--name", sandbox, "--agent", "openclaw", gpuFlag,
		"--non-interactive", "--yes", "--no-ollama-autostart", "--yes-i-accept-third-party-software",
	}
}

func onboardNote(gpu bool, model string) string {
	if gpu {
		return "GPU passthrough on" + modelNote(model)
	}
	return "CPU only: no NVIDIA container toolkit with a CDI spec on this host" + modelNote(model)
}

func modelNote(model string) string {
	if model == "" {
		return "; NemoClaw chose its default model"
	}
	return "; model " + model
}

// onboardProvider is the inference provider onboarding starts with: the
// operator's export when there is one, else PAIR's default.
func onboardProvider() string {
	if provider := strings.ToLower(strings.TrimSpace(os.Getenv("NEMOCLAW_PROVIDER"))); provider != "" {
		return provider
	}
	return nemoclawOnboardEnv["NEMOCLAW_PROVIDER"]
}

func usesLocalOllama(provider string) bool {
	return provider == "ollama" || provider == "ollama-local"
}

// gpuPassthroughAvailable reports the NVIDIA container toolkit with a CDI spec,
// which is what NemoClaw's Podman path hands the GPU through.
func (d *Detector) gpuPassthroughAvailable() bool {
	if d.resolve("nvidia-ctk") == "" {
		return false
	}
	return d.pathExists("/etc/cdi/nvidia.yaml") || d.pathExists("/var/run/cdi/nvidia.yaml")
}

// ollamaAnswers reports whether an Ollama API answers where NemoClaw's
// onboarding looks for it.
func ollamaAnswers(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, onboardOllamaURL, nil)
	if err != nil {
		return false
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// writeUserFile writes a file the operator owns, creating its directory.
func writeUserFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o644)
}

// waitSandboxReady gives a recovered sandbox a bounded chance to report the
// ready phase before verify. `gateway restart` tears the runtime down and back
// up; probing immediately after it races the restart and would fail verify on a
// sandbox that was about to become healthy.
func (s *Setup) waitSandboxReady(ctx context.Context, nemoclaw string) bool {
	deadline := time.Now().Add(setupReadyWait)
	for {
		if s.detector.sandboxReady(ctx, nemoclaw) {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(setupReadyPoll):
		}
	}
}

// call runs one install command. Output is discarded unless the error needs a
// bounded tail; the detail strings above stay static so the panel never shows
// raw installer output.
func (s *Setup) call(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
	if s.Run == nil {
		return "", errors.New("setup runner not configured")
	}
	return s.Run(ctx, env, bin, args...)
}

func (s *Setup) runRoot(ctx context.Context, commands [][]string) error {
	if s.RunRoot == nil {
		return errors.New("administrator runner not configured")
	}
	_, err := s.RunRoot(ctx, commands)
	return err
}

// runWithPkexec performs one pending root command through the desktop's polkit
// agent. The internal agent is disabled because the worker's stdio is the
// JSON-RPC channel; a prompt there would corrupt the protocol. pkexec strips
// the environment and asks the agent for authorization, so the command is still
// explicit and visible to the operator. The program is resolved to an absolute
// path in the system directories first, never through the worker's PATH.
//
// The authorized command runs as root, so neither the deadline nor the group
// kill can stop it once it started; WaitDelay still lets Wait return when the
// command ends even if something it started (a package's post-install daemon)
// holds the output pipe.
func runWithPkexec(ctx context.Context, commands [][]string) (string, error) {
	pkexec := firstExisting(pkexecCandidates, pathExists)
	if pkexec == "" {
		return "", errors.New("pkexec is not available; run the listed commands in a terminal")
	}
	args, err := pkexecArgs(commands)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, pkexec, args...)
	configureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	if err = ignoreWaitDelay(err); err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			switch exitErr.ExitCode() {
			case 126:
				return string(out), errors.New("administrator authorization was dismissed")
			case 127:
				return string(out), errors.New("no authorization agent answered (is a polkit agent running in this desktop session?); run the listed commands in a terminal")
			}
		}
		if detail := boundedTail(out); detail != "" {
			return string(out), fmt.Errorf("pkexec: %w: %s", err, detail)
		}
		return string(out), fmt.Errorf("pkexec: %w", err)
	}
	return string(out), nil
}

// pkexecArgs is pkexec's argv for the pending commands. One command runs as
// itself, so the authorization dialog names it; several run as one /bin/sh
// script that stops at the first failure, so one authorization covers them.
// Every program is resolved to an absolute path in the system dirs first and
// every word is shell-quoted; the commands are the flow's own, never request
// input.
func pkexecArgs(commands [][]string) ([]string, error) {
	resolved := make([][]string, 0, len(commands))
	for _, argv := range commands {
		if len(argv) == 0 {
			continue
		}
		program, err := resolveRootCommand(argv[0])
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, append([]string{program}, argv[1:]...))
	}
	switch len(resolved) {
	case 0:
		return nil, errors.New("no administrator command to run")
	case 1:
		return append([]string{"--disable-internal-agent"}, resolved[0]...), nil
	}
	lines := []string{"set -e"}
	for _, argv := range resolved {
		lines = append(lines, shellJoin(argv))
	}
	return []string{"--disable-internal-agent", "/bin/sh", "-c", strings.Join(lines, "\n")}, nil
}

// shellJoin renders argv as one POSIX shell command line.
func shellJoin(argv []string) string {
	words := make([]string, len(argv))
	for i, word := range argv {
		words[i] = shellQuote(word)
	}
	return strings.Join(words, " ")
}

// shellQuote leaves plain words alone and single-quotes anything else.
func shellQuote(word string) string {
	plain := word != "" && strings.IndexFunc(word, func(r rune) bool {
		return !(r < unicode.MaxASCII && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("-_./=:@+,%", r)))
	}) < 0
	if plain {
		return word
	}
	return "'" + strings.ReplaceAll(word, "'", `'\''`) + "'"
}

// resolveRootCommand finds a root command's program in rootCommandDirs.
func resolveRootCommand(name string) (string, error) {
	if filepath.IsAbs(name) {
		if fileExists(name) {
			return name, nil
		}
		return "", fmt.Errorf("%s is not installed; run the listed commands in a terminal", name)
	}
	for _, dir := range rootCommandDirs {
		if candidate := filepath.Join(dir, name); fileExists(candidate) {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("%s was not found in the system directories; run the listed commands in a terminal", name)
}

func firstExisting(paths []string, exists func(string) bool) string {
	for _, path := range paths {
		if exists(path) {
			return path
		}
	}
	return ""
}

// rebootNote tells the operator of an image-based host that the packages land
// in a new deployment.
func rebootNote(plan packagePlan) string {
	if !plan.RebootRequired {
		return ""
	}
	return "; this host is image-based: reboot after the command, then run the setup again"
}

// withCause appends a failed command's bounded error to a step's fixed detail,
// so the panel says why an install stopped instead of only that it did.
func withCause(detail string, err error) string {
	if err == nil {
		return detail
	}
	return detail + ": " + err.Error()
}

// setupRun executes an install command in the worker's child environment
// (childEnv): the user-local bin dirs lead PATH, so a binary installed by an
// earlier step is found by later ones (and by NemoClaw's own child processes),
// and every NemoClaw call shares one gateway port. env is applied last and
// wins. The command runs in its own process group so its deadline also ends
// what it started.
func setupRun(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = childEnv(env)
	configureProcessGroup(cmd)
	out, err := cmd.CombinedOutput()
	if err = ignoreWaitDelay(err); err != nil {
		if detail := boundedTail(out); detail != "" {
			return string(out), fmt.Errorf("%s: %w: %s", filepath.Base(bin), err, detail)
		}
		return string(out), fmt.Errorf("%s: %w", filepath.Base(bin), err)
	}
	return string(out), nil
}

func orDefaultName(value, fallback string) string {
	if value == "" {
		return fallback
	}
	return value
}
