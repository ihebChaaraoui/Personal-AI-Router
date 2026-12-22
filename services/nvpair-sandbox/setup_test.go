// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// setupHost is a stateful fake: the detector sees only what the host map says,
// install commands are recorded (and can mutate the map, as a real install
// would), so step ordering and the needs-user handoff are fully observable.
type setupHost struct {
	bins   map[string]string
	probes map[string]string
	// failed holds output printed by a command that exits non-zero, the shape
	// `nemoclaw <name> status` takes when only a sub-check is unhealthy.
	failed   map[string]string
	files    map[string]string
	commands []setupCommand
	// cgroupsV1 hides /sys/fs/cgroup/cgroup.controllers.
	cgroupsV1 bool
}

type setupCommand struct {
	env  map[string]string
	args []string
}

func healthySetupHost() *setupHost {
	return &setupHost{
		files:  map[string]string{},
		failed: map[string]string{},
		bins: map[string]string{
			"npm": "/usr/bin/npm", "node": "/usr/bin/node",
			"podman": "/usr/bin/podman", "lsof": "/usr/bin/lsof",
			"strings": "/usr/bin/strings", "zstd": "/usr/bin/zstd",
			"apt-get":   "/usr/bin/apt-get",
			"systemctl": "/usr/bin/systemctl", "ip": "/usr/sbin/ip",
			"openshell": "/home/op/.local/bin/openshell",
			"nemoclaw":  "/home/op/.npm-global/bin/nemoclaw",
		},
		probes: map[string]string{
			"/usr/bin/node --version":                           "v22.19.0\n",
			"/usr/bin/npm --version":                            "10.9.0\n",
			"/usr/bin/podman info":                              "ok",
			"/usr/bin/systemctl --user is-active podman.socket": "active\n",
			ipProbe: ipLoopbackLine(setupLinkLocalIP),
			"/home/op/.local/bin/openshell --version": "0.0.116",
			gatewayProbe:  "  Status: Connected\n",
			nemoListProbe: nemoListJSON("nemoclaw"),
			"/home/op/.npm-global/bin/nemoclaw nemoclaw status": "  Phase: Ready\n",
		},
	}
}

// ipProbe is the gateway-address check; ipLoopbackLine is one line of its
// answer for an address on lo.
const ipProbe = "/usr/sbin/ip -o -4 addr show dev lo"

func ipLoopbackLine(addr string) string {
	return "1: lo    inet " + addr + "/32 scope global lo\\       valid_lft forever preferred_lft forever\n"
}

func (h *setupHost) detector() *Detector {
	return &Detector{
		OpenShellCLI: "openshell",
		NemoClawCLI:  "nemoclaw",
		GOOS:         "linux",
		Resolve: func(name string) (string, error) {
			if bin, ok := h.bins[name]; ok {
				return bin, nil
			}
			return "", errors.New("not found")
		},
		Run: func(ctx context.Context, bin string, args ...string) (string, error) {
			key := strings.Join(append([]string{bin}, args...), " ")
			if out, ok := h.failed[key]; ok {
				return out, errors.New("exit status 1")
			}
			if out, ok := h.probes[key]; ok {
				return out, nil
			}
			return "", errors.New("no probe for " + key)
		},
		Exists: func(path string) bool { _, ok := h.files[path]; return ok },
		PathExists: func(path string) bool {
			if path == cgroupControllers {
				return !h.cgroupsV1
			}
			_, ok := h.files[path]
			return ok
		},
		RunEnv: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
			key := "NEMOCLAW_GATEWAY_PORT=" + env["NEMOCLAW_GATEWAY_PORT"] + " " + strings.Join(append([]string{bin}, args...), " ")
			if out, ok := h.probes[key]; ok {
				return out, nil
			}
			return "", errors.New("no probe for " + key)
		},
		GatewayPort: "17670",
		Home:        func() string { return "/home/op" },
	}
}

func (h *setupHost) install(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
	h.commands = append(h.commands, setupCommand{env: env, args: append([]string{bin}, args...)})
	key := strings.Join(append([]string{bin}, args...), " ")
	if out, ok := h.probes[key]; ok {
		return out, nil
	}
	return "", errors.New("no probe for " + key)
}

// runSetup starts the flow and waits for it to settle; the fakes are
// instantaneous, so the polling bound is safety, not pace.
func runSetup(t *testing.T, s *Setup) SetupStatus {
	t.Helper()
	if err := s.Start(context.Background()); err != nil {
		t.Fatalf("start: %v", err)
	}
	return waitSetup(t, s)
}

func waitSetup(t *testing.T, s *Setup) SetupStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st := s.Status()
		if st.Finished {
			return st
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("setup did not finish")
	return SetupStatus{}
}

func stepStatus(t *testing.T, st SetupStatus, name string) SetupStep {
	t.Helper()
	for _, step := range st.Steps {
		if step.Name == name {
			return step
		}
	}
	t.Fatalf("step %q missing: %+v", name, st.Steps)
	return SetupStep{}
}

func TestSetupHappyPathVerifiesReady(t *testing.T) {
	host := healthySetupHost()
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
	for _, name := range []string{stepPodmanSocket, stepGatewayAddress, stepSnapOpenShell, stepNemoClaw, stepOnboard} {
		if got := stepStatus(t, st, name).Status; got != StepSkipped {
			t.Fatalf("step %s = %s, want skipped on a healthy host", name, got)
		}
	}
	if len(host.commands) != 0 {
		t.Fatalf("a healthy host must not run install commands: %+v", host.commands)
	}
	if len(st.SudoCommands) != 0 {
		t.Fatalf("a healthy host needs no operator steps: %v", st.SudoCommands)
	}
}

func TestSetupMissingPodmanStopsForTheOperator(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "podman")
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	sys := stepStatus(t, st, stepSystemPackages)
	if sys.Status != StepNeedsUser {
		t.Fatalf("system-packages = %s, want needs-user", sys.Status)
	}
	want := []string{"sudo apt-get update", "sudo apt-get install -y podman"}
	if strings.Join(st.SudoCommands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sudo block = %v, want %v", st.SudoCommands, want)
	}
	if st.Error == "" {
		t.Fatal("a needs-user stop must tell the panel what is owed")
	}
	// Nothing past the stop is attempted.
	if stepStatus(t, st, stepNemoClaw).Status != StepPending {
		t.Fatal("later steps must stay pending")
	}

	// Resume story: the operator installed Podman, so a second run skips the
	// completed prerequisite and reaches ready.
	host.bins["podman"] = "/usr/bin/podman"
	st = runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("resumed setup state = %s, want ready", st.State)
	}
}

func TestSetupUsesTheHostPackageManager(t *testing.T) {
	test := func(name, manager, want string) {
		t.Run(name, func(t *testing.T) {
			host := healthySetupHost()
			delete(host.bins, "podman")
			delete(host.bins, "apt-get")
			host.bins[manager] = "/usr/bin/" + manager
			s := &Setup{detector: host.detector(), Run: host.install}
			st := runSetup(t, s)
			if len(st.SudoCommands) != 1 || st.SudoCommands[0] != "sudo "+want {
				t.Fatalf("sudo block = %v, want [sudo %s]", st.SudoCommands, want)
			}
		})
	}

	test("fedora/rhel", "dnf", "dnf install -y podman")
	test("opensuse", "zypper", "zypper --non-interactive install podman")
	test("opensuse transactional", "transactional-update", "transactional-update --non-interactive pkg install podman")
	test("arch", "pacman", "pacman -S --needed --noconfirm podman")
	test("void", "xbps-install", "xbps-install -Sy podman")
	test("alpine", "apk", "apk add --no-cache podman")
}

func TestSetupOnAnImageBasedHostAsksForAReboot(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "podman")
	delete(host.bins, "apt-get")
	host.bins["dnf"] = "/usr/bin/dnf"
	host.bins["rpm-ostree"] = "/usr/bin/rpm-ostree"
	host.files[ostreeBootedMarker] = ""
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	want := "sudo rpm-ostree install --idempotent podman"
	if len(st.SudoCommands) != 1 || st.SudoCommands[0] != want {
		t.Fatalf("sudo block = %v, want [%s]: dnf cannot write an ostree root", st.SudoCommands, want)
	}
	if detail := stepStatus(t, st, stepSystemPackages).Detail; !strings.Contains(detail, "reboot") {
		t.Fatalf("detail should ask for a reboot: %q", detail)
	}

	// Without the boot marker the same binaries mean a classic Fedora host.
	delete(host.files, ostreeBootedMarker)
	st = runSetup(t, &Setup{detector: host.detector(), Run: host.install})
	if len(st.SudoCommands) != 1 || st.SudoCommands[0] != "sudo dnf install -y podman" {
		t.Fatalf("sudo block = %v, want dnf on a non-ostree host", st.SudoCommands)
	}
}

func TestSetupWithoutASupportedPackageManagerExplainsTheGap(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "podman")
	delete(host.bins, "apt-get")
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	sys := stepStatus(t, st, stepSystemPackages)
	if sys.Status != StepFailed {
		t.Fatalf("system-packages = %s, want failed", sys.Status)
	}
	if !strings.Contains(sys.Detail, "no supported package manager") {
		t.Fatalf("detail should name the missing support: %q", sys.Detail)
	}
	if len(st.SudoCommands) != 0 {
		t.Fatalf("no command can be offered without a package manager: %v", st.SudoCommands)
	}
}

func TestSetupRefusesMuslLinux(t *testing.T) {
	host := healthySetupHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	host.probes["/usr/bin/ldd --version"] = "musl libc (x86_64)\nVersion 1.2.5\n"
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	sys := stepStatus(t, st, stepSystemPackages)
	if sys.Status != StepFailed {
		t.Fatalf("system-packages = %s, want failed", sys.Status)
	}
	if !strings.Contains(sys.Detail, "glibc") {
		t.Fatalf("detail should explain the glibc requirement: %q", sys.Detail)
	}
	if len(host.commands) != 0 {
		t.Fatalf("a musl host must not run install commands: %+v", host.commands)
	}
	if len(st.SudoCommands) != 0 {
		t.Fatalf("a musl host has no package command that can fix it: %v", st.SudoCommands)
	}
}

func TestSetupRefusesOldGlibc(t *testing.T) {
	host := healthySetupHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	host.probes["/usr/bin/ldd --version"] = "ldd (GNU libc) 2.17\n"
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	sys := stepStatus(t, st, stepSystemPackages)
	if sys.Status != StepFailed {
		t.Fatalf("system-packages = %s, want failed", sys.Status)
	}
	if !strings.Contains(sys.Detail, "2.28") || !strings.Contains(sys.Detail, "2.17") {
		t.Fatalf("detail should name the floor and the found version: %q", sys.Detail)
	}
	if len(host.commands) != 0 {
		t.Fatalf("an old-glibc host must not run install commands: %+v", host.commands)
	}
	if len(st.SudoCommands) != 0 {
		t.Fatalf("an old-glibc host has no package command that can fix it: %v", st.SudoCommands)
	}
}

func TestSetupUsesARunningPodmanSocketWithoutSystemd(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "systemctl")
	const socketPath = "/run/user/1000/podman/podman.sock"
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = socketPath + "\n"
	det := host.detector()
	det.SocketExists = func(path string) bool { return path == socketPath }
	s := &Setup{detector: det, Run: host.install}
	st := runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
	if got := stepStatus(t, st, stepPodmanSocket).Status; got != StepSkipped {
		t.Fatalf("podman-socket = %s, want skipped", got)
	}
}

func TestSetupExplainsAMissingPodmanSocketWithoutSystemd(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "systemctl")
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = ""
	det := host.detector()
	det.SocketExists = func(string) bool { return false }
	s := &Setup{detector: det, Run: host.install}
	st := runSetup(t, s)
	socket := stepStatus(t, st, stepPodmanSocket)
	if socket.Status != StepFailed {
		t.Fatalf("podman-socket = %s, want failed", socket.Status)
	}
	if !strings.Contains(socket.Detail, "podman system service") {
		t.Fatalf("detail should name the non-systemd fallback: %q", socket.Detail)
	}
}

func TestSetupInstallsEveryMissingHostPackage(t *testing.T) {
	host := healthySetupHost()
	for _, bin := range []string{"lsof", "strings", "zstd", "ip"} {
		delete(host.bins, bin)
	}
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if len(st.SudoCommands) != 2 || st.SudoCommands[0] != "sudo apt-get update" {
		t.Fatalf("sudo block = %v, want an index refresh then the install", st.SudoCommands)
	}
	want := "sudo apt-get install -y lsof binutils zstd iproute2"
	if st.SudoCommands[1] != want {
		t.Fatalf("sudo block = %q, want %q", st.SudoCommands[1], want)
	}
}

func TestSetupStopsOnOldNodeWhenItCannotInstallOne(t *testing.T) {
	host := healthySetupHost()
	host.probes["/usr/bin/node --version"] = "v20.19.2\n"
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if got := stepStatus(t, st, stepSystemPackages).Status; got != StepSucceeded {
		t.Fatalf("system-packages = %s: an old Node is not a system package", got)
	}
	node := stepStatus(t, st, stepNode)
	if node.Status != StepFailed {
		t.Fatalf("node = %s, want failed without an installer: %+v", node.Status, st.Steps)
	}
	for _, want := range []string{"22.19.0", "20.19.2", "nvm"} {
		if !strings.Contains(node.Detail, want) {
			t.Fatalf("detail should mention %s: %q", want, node.Detail)
		}
	}
	if len(st.SudoCommands) != 0 {
		t.Fatalf("an old Node is not repaired by a root command: %v", st.SudoCommands)
	}
	if st.Error != node.Detail {
		t.Fatalf("error = %q, want the failed step's detail", st.Error)
	}
	if stepStatus(t, st, stepNemoClaw).Status != StepPending {
		t.Fatal("later steps must stay pending")
	}
}

// fakeNodeInstall stands in for PAIR's Node.js install: it makes a current
// node and npm resolve, the way the real one does by filling pairNodeDir.
func fakeNodeInstall(host *setupHost) func(context.Context) error {
	return func(context.Context) error {
		bin := "/home/op/.local/share/nvidia-pair/node/" + pairNodeVersion + "/bin/"
		host.bins["node"] = bin + "node"
		host.bins["npm"] = bin + "npm"
		host.probes[bin+"node --version"] = pairNodeVersion + "\n"
		host.probes[bin+"npm --version"] = "11.6.2\n"
		return nil
	}
}

func TestSetupInstallsNodeWhenTheHostHasNone(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "node")
	delete(host.bins, "npm")
	s := &Setup{detector: host.detector(), Run: host.install, InstallNode: fakeNodeInstall(host)}
	st := runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
	node := stepStatus(t, st, stepNode)
	if node.Status != StepSucceeded || !strings.Contains(node.Detail, strings.TrimPrefix(pairNodeVersion, "v")) {
		t.Fatalf("node = %+v, want installed", node)
	}
}

func TestSetupReportsAFailedNodeInstall(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "node")
	s := &Setup{detector: host.detector(), Run: host.install, InstallNode: func(context.Context) error {
		return errors.New("the Node.js download does not match its published sha256")
	}}
	st := runSetup(t, s)
	node := stepStatus(t, st, stepNode)
	if node.Status != StepFailed || !strings.Contains(node.Detail, "sha256") {
		t.Fatalf("node = %+v, want failed with the cause", node)
	}
	if !strings.Contains(st.Error, "sha256") {
		t.Fatalf("error = %q, want the cause", st.Error)
	}
}

func TestSetupUsesARunningPodmanSocketWithSystemdPresent(t *testing.T) {
	host := healthySetupHost()
	host.probes["/usr/bin/systemctl --user is-active podman.socket"] = "inactive\n"
	const socketPath = "/run/user/1000/podman/podman.sock"
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = socketPath + "\n"
	det := host.detector()
	det.SocketExists = func(path string) bool { return path == socketPath }
	s := &Setup{detector: det, Run: host.install}
	st := runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
	socket := stepStatus(t, st, stepPodmanSocket)
	if socket.Status != StepSkipped || !strings.Contains(socket.Detail, "Podman API socket") {
		t.Fatalf("podman-socket = %+v, want skipped with the live-socket detail", socket)
	}
}

func TestSetupHandsOverHostPackagesBeforeTheNodeStep(t *testing.T) {
	host := healthySetupHost()
	host.probes["/usr/bin/node --version"] = "v20.19.2\n"
	delete(host.bins, "podman")
	s := &Setup{detector: host.detector(), Run: host.install, InstallNode: fakeNodeInstall(host)}
	st := runSetup(t, s)
	sys := stepStatus(t, st, stepSystemPackages)
	if sys.Status != StepNeedsUser {
		t.Fatalf("system-packages = %s, want needs-user", sys.Status)
	}
	if strings.Contains(sys.Detail, "22.19.0") || !strings.Contains(sys.Detail, "podman") {
		t.Fatalf("detail should report the packages only; PAIR installs Node itself: %q", sys.Detail)
	}
	want := []string{"sudo apt-get update", "sudo apt-get install -y podman"}
	if strings.Join(st.SudoCommands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sudo block = %v, want %v", st.SudoCommands, want)
	}
}

func TestSetupSnapShadowStopsForRemoval(t *testing.T) {
	for _, snapPath := range snapOpenShellPaths {
		t.Run(snapPath, func(t *testing.T) {
			host := healthySetupHost()
			host.files[snapPath] = "snap"
			s := &Setup{detector: host.detector(), Run: host.install}
			st := runSetup(t, s)
			snap := stepStatus(t, st, stepSnapOpenShell)
			if snap.Status != StepNeedsUser {
				t.Fatalf("snap-openshell = %s, want needs-user", snap.Status)
			}
			want := "sudo snap remove openshell"
			if len(st.SudoCommands) != 1 || st.SudoCommands[0] != want {
				t.Fatalf("sudo block = %v, want [%s]", st.SudoCommands, want)
			}
		})
	}
}

func TestSetupElevateRunsPendingRootCommandsAndResumes(t *testing.T) {
	host := healthySetupHost()
	host.probes[ipProbe] = ipLoopbackLine("127.0.0.1")
	var ran [][]string
	s := &Setup{
		detector: host.detector(),
		Run:      host.install,
		RunRoot: func(ctx context.Context, commands [][]string) (string, error) {
			ran = append(ran, commands...)
			host.probes[ipProbe] = ipLoopbackLine(setupLinkLocalIP)
			return "", nil
		},
	}
	st := runSetup(t, s)
	if got := stepStatus(t, st, stepGatewayAddress).Status; got != StepNeedsUser {
		t.Fatalf("gateway-address = %s, want needs-user: %+v", got, st.Steps)
	}
	if len(ran) != 0 {
		t.Fatalf("root commands ran before the operator authorized them: %v", ran)
	}

	if err := s.Elevate(context.Background()); err != nil {
		t.Fatalf("elevate: %v", err)
	}
	want := []string{"ip", "address", "replace", setupLinkLocalIP + "/32", "dev", "lo"}
	if len(ran) != 1 || strings.Join(ran[0], " ") != strings.Join(want, " ") {
		t.Fatalf("root commands = %v, want [%s]", ran, strings.Join(want, " "))
	}
	st = waitSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("resumed state = %s, want ready: %+v", st.State, st.Steps)
	}
	if len(st.SudoCommands) != 0 {
		t.Fatalf("authorized commands must not remain pending: %v", st.SudoCommands)
	}
}

func TestSetupElevateKeepsCommandsWhenAuthorizationFails(t *testing.T) {
	host := healthySetupHost()
	host.probes[ipProbe] = ipLoopbackLine("127.0.0.1")
	s := &Setup{
		detector: host.detector(),
		Run:      host.install,
		RunRoot: func(context.Context, [][]string) (string, error) {
			return "", errors.New("administrator authorization was dismissed")
		},
	}
	st := runSetup(t, s)
	if len(st.SudoCommands) != 1 {
		t.Fatalf("expected the gateway command to be pending: %v", st.SudoCommands)
	}

	if err := s.Elevate(context.Background()); err == nil {
		t.Fatal("a refused authorization must fail")
	}
	st = s.Status()
	if st.Running {
		t.Fatal("a refused authorization must not resume the flow")
	}
	if len(st.SudoCommands) != 1 {
		t.Fatalf("a refused authorization must keep the copy-ready block: %v", st.SudoCommands)
	}
}

func TestSetupElevateRefusesWithoutPendingCommands(t *testing.T) {
	host := healthySetupHost()
	s := &Setup{detector: host.detector(), Run: host.install}
	if st := runSetup(t, s); st.State != RuntimeStateReady {
		t.Fatalf("setup state = %s, want ready", st.State)
	}
	err := s.Elevate(context.Background())
	if err == nil || !strings.Contains(err.Error(), "no administrator commands") {
		t.Fatalf("elevate without pending commands = %v", err)
	}
}

func TestSetupInstallsNemoclawAndOnboards(t *testing.T) {
	unixOnly(t)
	t.Setenv("NEMOCLAW_PROVIDER", "")
	host := healthySetupHost()
	delete(host.bins, "nemoclaw")
	delete(host.probes, "/home/op/.npm-global/bin/nemoclaw nemoclaw status")
	// The install lands the binary with no sandbox yet; onboarding creates one.
	host.probes[nemoListProbe] = nodeWarning + nemoListEmptyJSON
	installProbe := "/home/op/.npm-global/bin/nemoclaw onboard --name nemoclaw --agent openclaw --no-gpu --non-interactive --yes --no-ollama-autostart --yes-i-accept-third-party-software"
	host.probes["/usr/bin/npm install -g "+setupNemoClawPackage] = "added 1 package"
	s := &Setup{detector: host.detector(), Run: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
		if bin == "/usr/bin/npm" {
			host.bins["nemoclaw"] = "/home/op/.npm-global/bin/nemoclaw"
		}
		if bin == "/home/op/.npm-global/bin/nemoclaw" {
			host.probes[nemoListProbe] = nemoListJSON("nemoclaw")
			host.probes["/home/op/.npm-global/bin/nemoclaw nemoclaw status"] = "  Phase: Ready\n"
			host.probes[installProbe] = "onboarded"
		}
		return host.install(ctx, env, bin, args...)
	}}
	st := runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
	nemoStep := stepStatus(t, st, stepNemoClaw)
	if nemoStep.Status != StepSucceeded {
		t.Fatalf("nemoclaw step = %s, want succeeded", nemoStep.Status)
	}
	var sawInstall, sawOnboard, sawNpmPrefix bool
	for _, cmd := range host.commands {
		joined := strings.Join(cmd.args, " ")
		switch {
		case joined == "/usr/bin/npm install -g "+setupNemoClawPackage:
			sawInstall = true
			if cmd.env["NPM_CONFIG_PREFIX"] != "/home/op/.npm-global" {
				t.Fatalf("npm prefix = %q, want /home/op/.npm-global", cmd.env["NPM_CONFIG_PREFIX"])
			}
			sawNpmPrefix = true
		case joined == installProbe:
			sawOnboard = true
			// The gateway port and runtime reach every child through childEnv;
			// onboarding alone adds the starting provider.
			if cmd.env["NEMOCLAW_PROVIDER"] != "ollama" {
				t.Fatalf("onboard env NEMOCLAW_PROVIDER = %q, want ollama", cmd.env["NEMOCLAW_PROVIDER"])
			}
		}
	}
	if !sawInstall || !sawOnboard || !sawNpmPrefix {
		t.Fatalf("install/onboard commands missing: %+v", host.commands)
	}
}

func TestSetupReadySandboxDespiteNonZeroStatusIsNotRestarted(t *testing.T) {
	host := healthySetupHost()
	const statusProbe = "/home/op/.npm-global/bin/nemoclaw nemoclaw status"
	delete(host.probes, statusProbe)
	host.failed = map[string]string{
		statusProbe: "  Sandbox: nemoclaw\n  Phase: Ready\n" +
			"    Inference: unhealthy (https://inference.local/v1/models)\n",
	}
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if got := stepStatus(t, st, stepOnboard).Status; got != StepSkipped {
		t.Fatalf("onboard = %s, want skipped for a Ready sandbox", got)
	}
	if len(host.commands) != 0 {
		t.Fatalf("a Ready sandbox must not be restarted: %+v", host.commands)
	}
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
}

func TestSetupDoesNotOnboardWhenListFails(t *testing.T) {
	host := healthySetupHost()
	delete(host.probes, nemoListProbe)
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if got := stepStatus(t, st, stepOnboard).Status; got != StepFailed {
		t.Fatalf("onboard = %s, want failed when list cannot answer", got)
	}
	if len(host.commands) != 0 {
		t.Fatalf("a failed list must not onboard: %+v", host.commands)
	}
}

func TestSetupRecoveryPathNeverOverwritesARegisteredSandbox(t *testing.T) {
	host := healthySetupHost()
	delete(host.probes, "/home/op/.npm-global/bin/nemoclaw nemoclaw status")
	host.probes[gatewayProbe] = "  Status: Disconnected\n"
	host.probes["/home/op/.npm-global/bin/nemoclaw nemoclaw start"] = "started"
	host.probes["/home/op/.npm-global/bin/nemoclaw nemoclaw gateway restart"] = "restarted"
	s := &Setup{
		detector: host.detector(),
		Run: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
			joined := strings.Join(append([]string{bin}, args...), " ")
			if joined == bin+" nemoclaw gateway restart" {
				host.probes[gatewayProbe] = "  Status: Connected\n"
				host.probes["/home/op/.npm-global/bin/nemoclaw nemoclaw status"] = "  Phase: Ready\n"
			}
			return host.install(ctx, env, bin, args...)
		},
	}
	st := runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
	for _, cmd := range host.commands {
		if strings.Contains(strings.Join(cmd.args, " "), "onboard") {
			t.Fatalf("a registered sandbox must not be re-onboarded: %+v", host.commands)
		}
	}
}

func TestSetupRefusesNonLinuxAndDoubleStart(t *testing.T) {
	host := healthySetupHost()
	det := host.detector()
	det.GOOS = "windows"
	s := &Setup{detector: det, Run: host.install}
	if err := s.Start(context.Background()); err == nil || !strings.Contains(err.Error(), "Linux") {
		t.Fatalf("non-Linux start must refuse: %v", err)
	}

	// Double start: hold the flow in a slow step, then demand a second run.
	host = healthySetupHost()
	release := make(chan struct{})
	slow := &Setup{
		detector: host.detector(),
		Run: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
			<-release
			return host.install(ctx, env, bin, args...)
		},
	}
	delete(host.bins, "nemoclaw")
	delete(host.probes, nemoListProbe)
	delete(host.probes, "/home/op/.npm-global/bin/nemoclaw nemoclaw status")
	host.probes["/usr/bin/npm install -g "+setupNemoClawPackage] = "ok"
	if err := slow.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	for !slow.Status().Running {
		time.Sleep(time.Millisecond)
	}
	if err := slow.Start(context.Background()); err == nil {
		t.Fatal("a second setup must be refused while one runs")
	}
	close(release)
	deadline := time.Now().Add(5 * time.Second)
	for !slow.Status().Finished && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if !slow.Status().Finished {
		t.Fatal("released setup never settled")
	}
}

func TestSetupEnsureLeavesAReadyHostAlone(t *testing.T) {
	host := healthySetupHost()
	s := &Setup{detector: host.detector(), Run: host.install}
	if !s.Ensure(context.Background(), true) {
		t.Fatal("a ready host must be reported usable")
	}
	if st := s.Status(); st.Running || st.Finished {
		t.Fatalf("ensure started a flow on a ready host: %+v", st)
	}
	if len(host.commands) != 0 {
		t.Fatalf("ensure ran install commands on a ready host: %+v", host.commands)
	}
}

func TestSetupEnsureStartsForAMissingRuntime(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "podman")
	s := &Setup{detector: host.detector(), Run: host.install}
	if s.Ensure(context.Background(), true) {
		t.Fatal("a missing runtime cannot be reported usable")
	}
	st := waitSetup(t, s)
	if got := stepStatus(t, st, stepSystemPackages).Status; got != StepNeedsUser {
		t.Fatalf("system packages = %s, want needs-user", got)
	}
	if len(st.SudoCommands) == 0 {
		t.Fatal("the root step must be handed to the operator")
	}
}

func TestSetupEnsureLeavesUnsupportedHostsAlone(t *testing.T) {
	host := healthySetupHost()
	det := host.detector()
	det.GOOS = "darwin"
	s := &Setup{detector: det, Run: host.install}
	if !s.Ensure(context.Background(), true) {
		t.Fatal("an unsupported OS has no install flow to wait for")
	}
	if st := s.Status(); st.Running || st.Finished {
		t.Fatalf("ensure started a flow on an unsupported OS: %+v", st)
	}
}

func TestSetupEnsureLeavesAnOldGlibcHostAlone(t *testing.T) {
	host := healthySetupHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	host.probes["/usr/bin/ldd --version"] = "ldd (GNU libc) 2.17\n"
	s := &Setup{detector: host.detector(), Run: host.install}
	if !s.Ensure(context.Background(), true) {
		t.Fatal("an old-glibc host has no install flow to wait for")
	}
	if st := s.Status(); st.Running || st.Finished {
		t.Fatalf("ensure started a flow on an old-glibc host: %+v", st)
	}
	if len(host.commands) != 0 {
		t.Fatalf("ensure ran install commands on an old-glibc host: %+v", host.commands)
	}
}

func TestSetupReportsTheVerifiedStateOnFinish(t *testing.T) {
	host := healthySetupHost()
	s := &Setup{detector: host.detector(), Run: host.install}
	done := make(chan string, 1)
	s.OnFinish = func(state string) { done <- state }
	st := runSetup(t, s)
	select {
	case state := <-done:
		if state != st.State {
			t.Fatalf("OnFinish state = %q, want %q", state, st.State)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OnFinish was not called")
	}
}

// The fresh-host regression in the flow: NemoClaw is installed, nothing is
// registered, and the plain listing names the CLI. The flow must onboard, not
// try to recover a sandbox that does not exist.
func TestSetupOnboardsWhenTheRegistryIsEmpty(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nodeWarning + nemoListEmptyJSON
	delete(host.probes, "/home/op/.npm-global/bin/nemoclaw nemoclaw status")
	onboard := "/home/op/.npm-global/bin/nemoclaw onboard --name nemoclaw --agent openclaw --no-gpu --non-interactive --yes --no-ollama-autostart --yes-i-accept-third-party-software"
	host.probes[onboard] = "onboarded"
	s := &Setup{detector: host.detector(), Run: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
		if strings.Join(append([]string{bin}, args...), " ") == onboard {
			host.probes[nemoListProbe] = nemoListJSON("nemoclaw")
			host.probes["/home/op/.npm-global/bin/nemoclaw nemoclaw status"] = "  Phase: Ready\n"
		}
		return host.install(ctx, env, bin, args...)
	}}
	st := runSetup(t, s)
	if st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready: %+v", st.State, st.Steps)
	}
	for _, cmd := range host.commands {
		joined := strings.Join(cmd.args, " ")
		if strings.HasSuffix(joined, " start") || strings.Contains(joined, "gateway restart") {
			t.Fatalf("an empty registry must not take the recovery path: %+v", host.commands)
		}
	}
	if len(host.commands) != 1 || strings.Join(host.commands[0].args, " ") != onboard {
		t.Fatalf("commands = %+v, want exactly the onboarding", host.commands)
	}
}

func TestSetupPlainTextListDoesNotOnboard(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListPlainEmpty
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if got := stepStatus(t, st, stepOnboard).Status; got != StepFailed {
		t.Fatalf("onboard = %s, want failed when the list cannot be read", got)
	}
	if len(host.commands) != 0 {
		t.Fatalf("an unreadable list must not onboard: %+v", host.commands)
	}
}

func TestSetupOnboardsTheConfiguredSandbox(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	det := host.detector()
	det.Sandbox = "agent"
	onboard := "/home/op/.npm-global/bin/nemoclaw onboard --name agent --agent openclaw --no-gpu --non-interactive --yes --no-ollama-autostart --yes-i-accept-third-party-software"
	host.probes[onboard] = "onboarded"
	s := &Setup{detector: det, Run: host.install}
	runSetup(t, s)
	if len(host.commands) != 1 || strings.Join(host.commands[0].args, " ") != onboard {
		t.Fatalf("commands = %+v, want onboarding under the configured name", host.commands)
	}
}

func TestSetupFailedOnboardingSaysWhy(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	s := &Setup{detector: host.detector(), Run: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
		return "", errors.New("nemoclaw: exit status 1: preflight: cgroups v2 is required")
	}}
	st := runSetup(t, s)
	detail := stepStatus(t, st, stepOnboard).Detail
	if !strings.Contains(detail, "onboarding failed") || !strings.Contains(detail, "cgroups v2") {
		t.Fatalf("detail should keep the fixed text and the cause: %q", detail)
	}
}

// A systemctl binary whose user manager does not answer cannot enable the
// socket; the flow must not try and must hand over the manual fallback.
func TestSetupWithoutAUserBusExplainsTheFallback(t *testing.T) {
	host := healthySetupHost()
	delete(host.probes, "/usr/bin/systemctl --user is-active podman.socket")
	host.failed["/usr/bin/systemctl --user is-active podman.socket"] = "System has not been booted with systemd as init system (PID 1). Can't operate.\n"
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = ""
	det := host.detector()
	det.SocketExists = func(string) bool { return false }
	s := &Setup{detector: det, Run: host.install}
	st := runSetup(t, s)
	socket := stepStatus(t, st, stepPodmanSocket)
	if socket.Status != StepFailed || !strings.Contains(socket.Detail, "podman system service") {
		t.Fatalf("podman-socket = %+v, want failed with the manual fallback", socket)
	}
	if len(host.commands) != 0 {
		t.Fatalf("no systemctl command can work without a user bus: %+v", host.commands)
	}
}

func TestSetupGatewayAddressMatchesExactly(t *testing.T) {
	host := healthySetupHost()
	host.probes[ipProbe] = ipLoopbackLine(setupLinkLocalIP + "0")
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if got := stepStatus(t, st, stepGatewayAddress).Status; got != StepNeedsUser {
		t.Fatalf("gateway-address = %s, want needs-user: %s0 is another address", got, setupLinkLocalIP)
	}
}

func TestSetupStartRefusedWhileElevating(t *testing.T) {
	host := healthySetupHost()
	host.probes[ipProbe] = ipLoopbackLine("127.0.0.1")
	release := make(chan struct{})
	entered := make(chan struct{})
	s := &Setup{
		detector: host.detector(),
		Run:      host.install,
		RunRoot: func(ctx context.Context, commands [][]string) (string, error) {
			close(entered)
			<-release
			host.probes[ipProbe] = ipLoopbackLine(setupLinkLocalIP)
			return "", nil
		},
	}
	runSetup(t, s)
	elevated := make(chan error, 1)
	go func() { elevated <- s.Elevate(context.Background()) }()
	<-entered
	if err := s.Start(context.Background()); !errors.Is(err, ErrElevateRunning) {
		t.Fatalf("start during elevation = %v, want ErrElevateRunning", err)
	}
	close(release)
	if err := <-elevated; err != nil {
		t.Fatalf("elevate: %v", err)
	}
	if st := waitSetup(t, s); st.State != RuntimeStateReady {
		t.Fatalf("resumed state = %s, want ready: %+v", st.State, st.Steps)
	}
}

func TestSetupStopsWithItsLife(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	life, end := context.WithCancel(context.Background())
	started := make(chan struct{})
	s := &Setup{
		detector: host.detector(),
		Life:     life,
		Run: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
			close(started)
			<-ctx.Done()
			return "", ctx.Err()
		},
	}
	if err := s.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	<-started
	end()
	st := waitSetup(t, s)
	if got := stepStatus(t, st, stepOnboard).Status; got != StepFailed {
		t.Fatalf("onboard = %s, want failed once the worker shuts down", got)
	}
}

func TestSetupRunPassesTheChildEnvironment(t *testing.T) {
	unixOnly(t)
	isolateHome(t)
	t.Setenv("NEMOCLAW_GATEWAY_PORT", "")
	t.Setenv("NEMOCLAW_GATEWAY_RUNTIME", "")
	t.Setenv("NEMOCLAW_PROVIDER", "")
	cli := writeScript(t, "nemoclaw", `printf '%s %s %s %s\n' "$NEMOCLAW_GATEWAY_PORT" "$NEMOCLAW_GATEWAY_RUNTIME" "$NEMOCLAW_PROVIDER" "$NPM_CONFIG_PREFIX"`+"\n")
	out, err := setupRun(context.Background(), map[string]string{"NPM_CONFIG_PREFIX": "/p"}, cli)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out); got != "17670 podman  /p" {
		t.Fatalf("install env = %q: gateway defaults on every call, provider only for onboarding, extras applied", got)
	}
	out, err = setupRun(context.Background(), onboardEnv(""), cli)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(out); len(got) < 3 || got[2] != "ollama" {
		t.Fatalf("onboard env = %q, want the starting provider", out)
	}
}

func TestSetupRunErrorCarriesAScrubbedTail(t *testing.T) {
	unixOnly(t)
	cli := writeScript(t, "npm", "echo 'npm ERR! token=abc123 refused'\necho 'Authorization: Bearer xyz'\nexit 3\n")
	_, err := setupRun(context.Background(), nil, cli)
	if err == nil {
		t.Fatal("a failing install must fail")
	}
	msg := err.Error()
	if !strings.Contains(msg, "npm ERR!") || !strings.Contains(msg, "exit status 3") {
		t.Fatalf("error should carry the exit and the tail: %q", msg)
	}
	if strings.Contains(msg, "abc123") || strings.Contains(msg, "xyz") {
		t.Fatalf("credential-shaped values must be scrubbed: %q", msg)
	}
}

func TestResolveRootCommandUsesTheSystemDirs(t *testing.T) {
	unixOnly(t)
	dir := t.TempDir()
	ip := filepath.Join(dir, "ip")
	if err := os.WriteFile(ip, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	saved := rootCommandDirs
	rootCommandDirs = []string{filepath.Join(dir, "missing"), dir}
	t.Cleanup(func() { rootCommandDirs = saved })
	// A PATH entry must not decide what runs as root.
	t.Setenv("PATH", t.TempDir())

	got, err := resolveRootCommand("ip")
	if err != nil || got != ip {
		t.Fatalf("resolveRootCommand(ip) = %q, %v; want %s", got, err, ip)
	}
	if _, err := resolveRootCommand("apt-get"); err == nil {
		t.Fatal("a program outside the system dirs must not resolve")
	}
}

func TestFirstExistingChecksTheFixedPkexecCandidates(t *testing.T) {
	if got := firstExisting(pkexecCandidates, func(p string) bool { return p == "/run/wrappers/bin/pkexec" }); got != "/run/wrappers/bin/pkexec" {
		t.Fatalf("pkexec = %q, want the NixOS wrapper", got)
	}
	if got := firstExisting(pkexecCandidates, func(string) bool { return false }); got != "" {
		t.Fatalf("pkexec = %q, want none", got)
	}
}

// An operator who ran `nemoclaw onboard` by hand has the sandbox on NemoClaw's
// default port, which PAIR's registry cannot see. The flow must stop and
// explain rather than build a second sandbox and gateway beside it.
func TestSetupDoesNotOnboardBesideADefaultPortSandbox(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	host.probes["NEMOCLAW_GATEWAY_PORT=8080 /home/op/.npm-global/bin/nemoclaw list --json"] = nodeWarning + nemoListJSON("nemoclaw")
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	onboard := stepStatus(t, st, stepOnboard)
	if onboard.Status != StepFailed || !strings.Contains(onboard.Detail, "8080") || !strings.Contains(onboard.Detail, "17670") {
		t.Fatalf("onboard = %+v, want a stop that names both ports", onboard)
	}
	if len(host.commands) != 0 {
		t.Fatalf("no onboarding may run beside the operator's sandbox: %+v", host.commands)
	}
}

func TestSetupOnboardsWhenTheDefaultPortHasNoSandbox(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	host.probes["NEMOCLAW_GATEWAY_PORT=8080 /home/op/.npm-global/bin/nemoclaw list --json"] = nemoListJSON("someone-else")
	onboard := "/home/op/.npm-global/bin/nemoclaw onboard --name nemoclaw --agent openclaw --no-gpu --non-interactive --yes --no-ollama-autostart --yes-i-accept-third-party-software"
	host.probes[onboard] = "onboarded"
	s := &Setup{detector: host.detector(), Run: host.install}
	runSetup(t, s)
	if len(host.commands) != 1 || strings.Join(host.commands[0].args, " ") != onboard {
		t.Fatalf("commands = %+v, want PAIR's own onboarding", host.commands)
	}
}

func TestSetupEnsureWaitsForTheOperatorsApproval(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "podman")
	s := &Setup{detector: host.detector(), Run: host.install}
	if s.Ensure(context.Background(), false) {
		t.Fatal("a missing runtime cannot be reported usable")
	}
	if st := s.Status(); st.Running || st.Finished {
		t.Fatalf("an unapproved first install must not start: %+v", st)
	}
}

func TestAutoStartDeclinesAfterAFlowStoppedShort(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "podman")
	s := &Setup{detector: host.detector(), Run: host.install}
	if err := s.AutoStart(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitSetup(t, s)
	if err := s.AutoStart(context.Background()); !errors.Is(err, errAutoBlocked) {
		t.Fatalf("auto start after a stop = %v, want errAutoBlocked", err)
	}
	// The operator's own start is never blocked, and a ready finish clears it.
	host.bins["podman"] = "/usr/bin/podman"
	if st := runSetup(t, s); st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready", st.State)
	}
	if err := s.AutoStart(context.Background()); err != nil {
		t.Fatalf("auto start after a ready flow = %v", err)
	}
	waitSetup(t, s)
}

func TestSetupInstallsABootUnitForTheGatewayAddress(t *testing.T) {
	unixOnly(t)
	t.Setenv("XDG_DATA_HOME", "")
	host := healthySetupHost()
	host.probes[ipProbe] = ipLoopbackLine("127.0.0.1")
	host.files["/run/systemd/system"] = ""
	written := map[string]string{}
	var ran [][]string
	s := &Setup{
		detector: host.detector(),
		Run:      host.install,
		WriteFile: func(path string, data []byte) error {
			written[path] = string(data)
			return nil
		},
		RunRoot: func(ctx context.Context, commands [][]string) (string, error) {
			ran = commands
			host.probes[ipProbe] = ipLoopbackLine(setupLinkLocalIP)
			return "", nil
		},
	}
	st := runSetup(t, s)
	source := "/home/op/.local/share/nvidia-pair/" + loopbackUnitName
	if !strings.Contains(written[source], "ExecStart=ip address replace "+setupLinkLocalIP+"/32 dev lo") ||
		!strings.Contains(written[source], "WantedBy=multi-user.target") {
		t.Fatalf("unit written to %s = %q", source, written[source])
	}
	want := []string{
		"sudo install -m 0644 " + source + " " + loopbackUnitPath,
		"sudo systemctl daemon-reload",
		"sudo systemctl enable " + loopbackUnitName,
		"sudo systemctl restart " + loopbackUnitName,
	}
	if strings.Join(st.SudoCommands, "\n") != strings.Join(want, "\n") {
		t.Fatalf("sudo block = %v, want %v", st.SudoCommands, want)
	}
	if err := s.Elevate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(ran) != 4 {
		t.Fatalf("the four commands must run under one authorization, ran %v", ran)
	}
	if st := waitSetup(t, s); st.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready", st.State)
	}
}

func TestSetupAsksForARebootAfterImageBasedPackages(t *testing.T) {
	host := healthySetupHost()
	delete(host.bins, "podman")
	delete(host.bins, "apt-get")
	host.bins["rpm-ostree"] = "/usr/bin/rpm-ostree"
	host.files[ostreeBootedMarker] = ""
	var ran [][]string
	s := &Setup{detector: host.detector(), Run: host.install, RunRoot: func(ctx context.Context, commands [][]string) (string, error) {
		ran = commands
		return "", nil
	}}
	runSetup(t, s)
	if err := s.Elevate(context.Background()); err != nil {
		t.Fatal(err)
	}
	st := s.Status()
	if !st.RebootRequired || st.Running || !strings.Contains(st.Error, "Reboot") {
		t.Fatalf("status = %+v, want a reboot request and no resumed flow", st)
	}
	if len(ran) != 1 || ran[0][0] != "rpm-ostree" {
		t.Fatalf("ran %v, want the rpm-ostree install", ran)
	}
	// The authorized install did its part: the step must not still ask for the
	// commands it just ran, nor tell the operator to run the setup again.
	step := stepStatus(t, st, stepSystemPackages)
	if step.Status != StepSucceeded || !strings.Contains(step.Detail, "next boot") ||
		strings.Contains(step.Detail, "run the setup again") {
		t.Fatalf("system-packages step = %+v, want succeeded and staged for the next boot", step)
	}
	if err := s.AutoStart(context.Background()); !errors.Is(err, errAutoBlocked) {
		t.Fatalf("auto start before the reboot = %v, want errAutoBlocked", err)
	}
}

func TestSetupStopsOnACgroupsV1Host(t *testing.T) {
	host := healthySetupHost()
	host.cgroupsV1 = true
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	sys := stepStatus(t, st, stepSystemPackages)
	if sys.Status != StepFailed || !strings.Contains(sys.Detail, "cgroups v2") {
		t.Fatalf("system-packages = %+v, want the cgroups v2 stop", sys)
	}
	if st.Error != sys.Detail {
		t.Fatalf("error = %q, want the failed step's detail", st.Error)
	}
}

func onboardCommand(name, gpuFlag string) string {
	return "/home/op/.npm-global/bin/nemoclaw onboard --name " + name + " --agent openclaw " + gpuFlag +
		" --non-interactive --yes --no-ollama-autostart --yes-i-accept-third-party-software"
}

func TestSetupOnboardingNeedsAnOllama(t *testing.T) {
	t.Setenv("NEMOCLAW_PROVIDER", "")
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	s := &Setup{detector: host.detector(), Run: host.install, OllamaReachable: func(context.Context) bool { return false }}
	st := runSetup(t, s)
	onboard := stepStatus(t, st, stepOnboard)
	if onboard.Status != StepFailed || !strings.Contains(onboard.Detail, "11434") {
		t.Fatalf("onboard = %+v, want a stop that names Ollama's port", onboard)
	}
	if len(host.commands) != 0 {
		t.Fatalf("NemoClaw must not run without an Ollama: %+v", host.commands)
	}
}

func TestSetupOnboardingSkipsTheOllamaCheckForAnotherProvider(t *testing.T) {
	t.Setenv("NEMOCLAW_PROVIDER", "build")
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	host.probes[onboardCommand("nemoclaw", "--no-gpu")] = "onboarded"
	s := &Setup{detector: host.detector(), Run: host.install, OllamaReachable: func(context.Context) bool { return false }}
	runSetup(t, s)
	if len(host.commands) != 1 {
		t.Fatalf("an operator-chosen hosted provider needs no local Ollama: %+v", host.commands)
	}
}

func TestSetupOnboardingPassesTheChosenModel(t *testing.T) {
	t.Setenv("NEMOCLAW_PROVIDER", "")
	t.Setenv("NEMOCLAW_MODEL", "")
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	host.probes[onboardCommand("nemoclaw", "--no-gpu")] = "onboarded"
	s := &Setup{
		detector:        host.detector(),
		Run:             host.install,
		OllamaReachable: func(context.Context) bool { return true },
		OnboardModel:    func() string { return "qwen3.5:9b" },
	}
	runSetup(t, s)
	if len(host.commands) != 1 || host.commands[0].env["NEMOCLAW_MODEL"] != "qwen3.5:9b" {
		t.Fatalf("onboarding env = %+v, want the chosen model", host.commands)
	}
	if detail := stepStatus(t, s.Status(), stepOnboard).Detail; !strings.Contains(detail, "qwen3.5:9b") {
		t.Fatalf("onboard detail = %q, want the model named", detail)
	}
}

func TestSetupOnboardingUsesTheGPUWhenCDIIsPresent(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	host.bins["nvidia-ctk"] = "/usr/bin/nvidia-ctk"
	host.files["/etc/cdi/nvidia.yaml"] = ""
	host.probes[onboardCommand("nemoclaw", "--sandbox-gpu")] = "onboarded"
	s := &Setup{detector: host.detector(), Run: host.install}
	st := runSetup(t, s)
	if len(host.commands) != 1 || !strings.Contains(strings.Join(host.commands[0].args, " "), "--sandbox-gpu") {
		t.Fatalf("commands = %+v, want GPU passthrough", host.commands)
	}
	if detail := stepStatus(t, st, stepOnboard).Detail; !strings.Contains(detail, "GPU passthrough on") {
		t.Fatalf("onboard detail = %q", detail)
	}
}

func TestSetupOnboardingFallsBackToCPUWhenNemoClawRejectsTheGPU(t *testing.T) {
	host := healthySetupHost()
	host.probes[nemoListProbe] = nemoListEmptyJSON
	host.bins["nvidia-ctk"] = "/usr/bin/nvidia-ctk"
	host.files["/var/run/cdi/nvidia.yaml"] = ""
	host.probes[onboardCommand("nemoclaw", "--no-gpu")] = "onboarded"
	s := &Setup{detector: host.detector(), Run: func(ctx context.Context, env map[string]string, bin string, args ...string) (string, error) {
		if strings.Contains(strings.Join(args, " "), "--sandbox-gpu") {
			host.commands = append(host.commands, setupCommand{env: env, args: append([]string{bin}, args...)})
			return "", errors.New("nemoclaw: exit status 1: GPU proof failed. Rerun with --no-gpu to skip GPU passthrough.")
		}
		return host.install(ctx, env, bin, args...)
	}}
	st := runSetup(t, s)
	if len(host.commands) != 2 {
		t.Fatalf("commands = %+v, want the GPU attempt then the CPU one", host.commands)
	}
	onboard := stepStatus(t, st, stepOnboard)
	if onboard.Status != StepSucceeded || !strings.Contains(onboard.Detail, "CPU") {
		t.Fatalf("onboard = %+v, want success on CPU, said so", onboard)
	}
}

func TestPkexecArgsUseOneAuthorization(t *testing.T) {
	unixOnly(t)
	dir := t.TempDir()
	for _, name := range []string{"ip", "systemctl", "install"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	saved := rootCommandDirs
	rootCommandDirs = []string{dir}
	t.Cleanup(func() { rootCommandDirs = saved })

	one, err := pkexecArgs([][]string{{"ip", "address", "replace", "169.254.2.2/32", "dev", "lo"}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(one, " ") != "--disable-internal-agent "+filepath.Join(dir, "ip")+" address replace 169.254.2.2/32 dev lo" {
		t.Fatalf("single command argv = %q: it should run as itself", one)
	}

	many, err := pkexecArgs([][]string{
		{"install", "-m", "0644", "/home/o'p/my unit", "/etc/systemd/system/x.service"},
		{"systemctl", "daemon-reload"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(many) != 4 || many[1] != "/bin/sh" || many[2] != "-c" {
		t.Fatalf("argv = %q, want one /bin/sh -c script", many)
	}
	wantScript := "set -e\n" + filepath.Join(dir, "install") + ` -m 0644 '/home/o'\''p/my unit' /etc/systemd/system/x.service` +
		"\n" + filepath.Join(dir, "systemctl") + " daemon-reload"
	if many[3] != wantScript {
		t.Fatalf("script = %q, want %q", many[3], wantScript)
	}
	if _, err := pkexecArgs([][]string{{"curl", "x"}}); err == nil {
		t.Fatal("a program outside the system dirs must not resolve")
	}
}
