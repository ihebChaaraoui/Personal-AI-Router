// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// detectStub drives a Detector without touching the real host: resolution comes
// from a name map, probes from a script keyed by "bin args".
type detectStub struct {
	bins   map[string]string
	files  map[string]bool
	probes map[string]string // expected output; a missing key errors
	// failed holds output printed by a command that exits non-zero, the shape
	// `nemoclaw <name> status` takes when only a sub-check is unhealthy.
	failed map[string]string
	// cgroupsV1 hides /sys/fs/cgroup/cgroup.controllers.
	cgroupsV1 bool
}

// cgroupControllers marks a cgroups v2 host.
const cgroupControllers = "/sys/fs/cgroup/cgroup.controllers"

func (st *detectStub) pathExists(path string) bool {
	if path == cgroupControllers {
		return !st.cgroupsV1
	}
	return st.files[path]
}

func (st *detectStub) resolve(name string) (string, error) {
	if bin, ok := st.bins[name]; ok {
		return bin, nil
	}
	return "", errors.New("not found")
}

func (st *detectStub) run(ctx context.Context, bin string, args ...string) (string, error) {
	key := strings.Join(append([]string{bin}, args...), " ")
	if out, ok := st.failed[key]; ok {
		return out, errors.New("exit status 1")
	}
	if out, ok := st.probes[key]; ok {
		return out, nil
	}
	return "", errors.New("probe failed: " + key)
}

func (st *detectStub) exists(path string) bool { return st.files[path] }

// nemoListJSON is `nemoclaw list --json` with one row per name, shaped like the
// CLI's own output.
func nemoListJSON(names ...string) string {
	rows := make([]string, 0, len(names))
	for _, name := range names {
		rows = append(rows, `{"name":"`+name+`","model":"qwen3.5:9b","provider":"ollama-local","agent":"openclaw","isDefault":true}`)
	}
	return `{"schemaVersion":1,"defaultSandbox":null,"recovery":{"recoveredFromSession":false,"recoveredFromGateway":0},` +
		`"lastOnboardedSandbox":null,"incompleteOnboarding":null,"sandboxes":[` + strings.Join(rows, ",") + `]}` + "\n"
}

// nemoListEmptyJSON is the CLI's real answer on a host with no sandbox.
var nemoListEmptyJSON = nemoListJSON()

// nemoListPlainEmpty is the plain-text listing on a host with no sandbox. It
// names the CLI, which is why it must never count as a registration.
const nemoListPlainEmpty = "\n  No sandboxes registered. Run `nemoclaw onboard` to get started.\n\n"

// nodeWarning is what Node can print ahead of the document in combined output.
const nodeWarning = "(node:1765) ExperimentalWarning: SQLite is an experimental feature and might change at any time\n" +
	"(Use `node --trace-warnings ...` to show where the warning was created)\n"

// isolateHome points every user-local lookup at a fresh home, so an nvm or
// XDG install on the machine running the tests cannot win resolution.
func isolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("NVM_DIR", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	return home
}

func (st *detectStub) detector() *Detector {
	return &Detector{
		OpenShellCLI: "openshell",
		NemoClawCLI:  "nemoclaw",
		GOOS:         "linux",
		Resolve:      st.resolve,
		Run:          st.run,
		Exists:       st.exists,
		PathExists:   st.pathExists,
		GatewayPort:  "17670",
		Home:         func() string { return "/home/op" },
	}
}

func healthyHost() *detectStub {
	return &detectStub{
		bins: map[string]string{
			"npm": "/usr/bin/npm", "node": "/usr/bin/node",
			"lsof": "/usr/bin/lsof", "strings": "/usr/bin/strings", "zstd": "/usr/bin/zstd",
			"podman":    "/usr/bin/podman",
			"systemctl": "/usr/bin/systemctl", "ip": "/usr/sbin/ip",
			"openshell": "/home/op/.local/bin/openshell", "nemoclaw": "/home/op/.npm-global/bin/nemoclaw",
		},
		probes: map[string]string{
			"/usr/bin/node --version":                           "v22.19.0\n",
			"/usr/bin/npm --version":                            "10.9.0\n",
			"/usr/bin/podman info":                              "host ok",
			"/usr/bin/systemctl --user is-active podman.socket": "active\n",
			"/home/op/.local/bin/openshell --version":           "openshell 0.0.116",
			gatewayProbe:  "  Gateway: nemoclaw-17670\n  Status: Connected\n",
			nemoListProbe: nemoListJSON("nemoclaw"),
			"/home/op/.npm-global/bin/nemoclaw nemoclaw status": "  Sandbox: nemoclaw\n  Phase: Ready\n    OpenClaw: running\n",
		},
		failed: map[string]string{},
	}
}

const nemoListProbe = "/home/op/.npm-global/bin/nemoclaw list --json"

// gatewayProbe asks OpenShell about PAIR's own gateway by name.
const gatewayProbe = "/home/op/.local/bin/openshell status --gateway nemoclaw-17670"

func componentOf(t *testing.T, rt RuntimeStatus, name string) RuntimeComponent {
	t.Helper()
	for _, c := range rt.Components {
		if c.Name == name {
			return c
		}
	}
	t.Fatalf("component %q missing from %+v", name, rt.Components)
	return RuntimeComponent{}
}

func TestDetectAllHealthyIsReady(t *testing.T) {
	rt := healthyHost().detector().Detect(context.Background())
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
	}
}

func TestDetectReadsNemoClawListOnce(t *testing.T) {
	host := healthyHost()
	det := host.detector()
	run := det.Run
	var listCalls atomic.Int32
	det.Run = func(ctx context.Context, bin string, args ...string) (string, error) {
		if strings.Join(append([]string{bin}, args...), " ") == nemoListProbe {
			listCalls.Add(1)
		}
		return run(ctx, bin, args...)
	}

	rt := det.Detect(context.Background())
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("`nemoclaw list` ran %d times, want one shared read", got)
	}
}

func TestDetectCoalescesConcurrentRuns(t *testing.T) {
	host := healthyHost()
	det := host.detector()
	run := det.Run
	var listCalls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{})
	det.Run = func(ctx context.Context, bin string, args ...string) (string, error) {
		if strings.Join(append([]string{bin}, args...), " ") == nemoListProbe {
			if listCalls.Add(1) == 1 {
				close(started)
			}
			<-release
		}
		return run(ctx, bin, args...)
	}

	results := make(chan RuntimeStatus, 2)
	go func() { results <- det.Detect(context.Background()) }()
	<-started
	go func() { results <- det.Detect(context.Background()) }()

	// Give the second caller time to arrive while the first probe is blocked.
	deadline := time.Now().Add(200 * time.Millisecond)
	for listCalls.Load() < 2 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	close(release)

	for i := 0; i < 2; i++ {
		rt := <-results
		if rt.State != RuntimeStateReady {
			t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
		}
	}
	if got := listCalls.Load(); got != 1 {
		t.Fatalf("`nemoclaw list` ran %d times, want one shared run", got)
	}
}

func TestDetectMissingPodmanIsNotInstalled(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "podman")
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateNotInstalled {
		t.Fatalf("state = %s, want not-installed", rt.State)
	}
	podman := componentOf(t, rt, compPodman)
	if podman.Present || podman.Installable {
		t.Fatalf("podman must be absent and root-only: %+v", podman)
	}
	if podman.Reason == "" {
		t.Fatal("absent podman must explain the operator step")
	}
}

func TestDetectMissingHostToolIsInstalledBroken(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "zstd")
	rt := host.detector().Detect(context.Background())
	tools := componentOf(t, rt, compHostTools)
	if !tools.Present || tools.Healthy {
		t.Fatalf("a partly installed host-tool group must be present-but-unhealthy: %+v", tools)
	}
	if tools.Installable {
		t.Fatalf("host packages need root and are not app-installable: %+v", tools)
	}
	if !strings.Contains(tools.Reason, "zstd") {
		t.Fatalf("reason should name the missing tool: %q", tools.Reason)
	}
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
}

func TestDetectMissingEveryHostToolIsNotInstalled(t *testing.T) {
	host := healthyHost()
	for _, bin := range []string{"lsof", "strings", "zstd", "ip"} {
		delete(host.bins, bin)
	}
	rt := host.detector().Detect(context.Background())
	tools := componentOf(t, rt, compHostTools)
	if tools.Present || tools.Healthy {
		t.Fatalf("an absent host-tool group must be absent and unhealthy: %+v", tools)
	}
	for _, want := range []string{"lsof", "binutils", "zstd", "iproute"} {
		if !strings.Contains(tools.Reason, want) {
			t.Fatalf("reason should name %s: %q", want, tools.Reason)
		}
	}
	if rt.State != RuntimeStateNotInstalled {
		t.Fatalf("state = %s, want not-installed", rt.State)
	}
}

func TestDetectPartialHostToolsOnAFreshHostAreNotInstalled(t *testing.T) {
	host := healthyHost()
	for _, bin := range []string{"node", "npm", "podman", "systemctl", "openshell", "nemoclaw"} {
		delete(host.bins, bin)
	}
	// lsof, strings and ip remain, so the host-tool group is partly present.
	delete(host.bins, "zstd")
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateNotInstalled {
		t.Fatalf("state = %s, want not-installed (%+v)", rt.State, rt.Components)
	}
	tools := componentOf(t, rt, compHostTools)
	if !tools.Present || tools.Healthy {
		t.Fatalf("the fixture must have a partly present host-tool group: %+v", tools)
	}
}

func TestDetectSnapShadowIsInstalledBroken(t *testing.T) {
	unixOnly(t)
	host := healthyHost()
	host.bins["openshell"] = "/snap/bin/openshell"
	host.files = map[string]bool{"/home/op/.local/bin/openshell": true}
	delete(host.probes, "/snap/bin/openshell --version")
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
	os := componentOf(t, rt, compOpenShell)
	if !os.Present || os.Healthy {
		t.Fatalf("snap-shadowed openshell must be present-but-broken: %+v", os)
	}
	if !strings.Contains(os.Reason, "snap") {
		t.Fatalf("reason should name the snap: %q", os.Reason)
	}
}

func TestDetectGatewayDownIsInstalledBroken(t *testing.T) {
	host := healthyHost()
	host.probes[gatewayProbe] = "  Status: Not Connected\n"
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
	gw := componentOf(t, rt, compGateway)
	if !gw.Present || gw.Healthy || !gw.Installable {
		t.Fatalf("dead gateway must be repairable by setup: %+v", gw)
	}
}

func TestDetectEnabledButStoppedPodmanSocketIsBroken(t *testing.T) {
	host := healthyHost()
	host.probes["/usr/bin/systemctl --user is-active podman.socket"] = "inactive\n"
	rt := host.detector().Detect(context.Background())
	socket := componentOf(t, rt, compPodmanSocket)
	if socket.Healthy {
		t.Fatalf("a stopped socket must not be healthy: %+v", socket)
	}
	if !strings.Contains(socket.Reason, "not active") {
		t.Fatalf("reason should say the socket is not active: %q", socket.Reason)
	}
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
}

func TestDetectFallsBackToRunningPodmanSocketWithoutSystemd(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "systemctl")
	const socketPath = "/run/user/1000/podman/podman.sock"
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = socketPath + "\n"
	det := host.detector()
	det.SocketExists = func(path string) bool { return path == socketPath }
	rt := det.Detect(context.Background())
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
	}
	socket := componentOf(t, rt, compPodmanSocket)
	if !socket.Healthy || socket.Installable {
		t.Fatalf("a running non-systemd socket must be healthy and not installable: %+v", socket)
	}
}

func TestDetectMissingPodmanSocketWithoutSystemdIsBroken(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "systemctl")
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = ""
	det := host.detector()
	det.SocketExists = func(string) bool { return false }
	rt := det.Detect(context.Background())
	socket := componentOf(t, rt, compPodmanSocket)
	if socket.Healthy {
		t.Fatalf("a missing socket must not be healthy: %+v", socket)
	}
	if !strings.Contains(socket.Reason, "systemd is unavailable") {
		t.Fatalf("reason should explain the non-systemd fallback: %q", socket.Reason)
	}
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
}

func TestDetectRegisteredStoppedSandbox(t *testing.T) {
	host := healthyHost()
	delete(host.probes, "/home/op/.npm-global/bin/nemoclaw nemoclaw status")
	rt := host.detector().Detect(context.Background())
	sb := componentOf(t, rt, compSandboxExists)
	if !sb.Present {
		t.Fatal("a registered sandbox must be present even while stopped")
	}
	if sb.Healthy {
		t.Fatal("a stopped sandbox must not be healthy")
	}
	if !strings.Contains(sb.Reason, "registered") {
		t.Fatalf("reason should say registered-but-stopped: %q", sb.Reason)
	}
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
}

func TestDetectReadySandboxDespiteNonZeroStatus(t *testing.T) {
	host := healthyHost()
	const probe = "/home/op/.npm-global/bin/nemoclaw nemoclaw status"
	delete(host.probes, probe)
	host.failed = map[string]string{
		probe: "  Sandbox: nemoclaw\n  Phase: Ready\n" +
			"    Inference: unhealthy (https://inference.local/v1/models)\n",
	}
	rt := host.detector().Detect(context.Background())
	sb := componentOf(t, rt, compSandboxExists)
	if !sb.Healthy {
		t.Fatalf("a Ready sandbox must be healthy even when status exits 1 for inference: %+v", sb)
	}
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
	}
}

func TestDetectStoppedSandboxStaysBroken(t *testing.T) {
	host := healthyHost()
	host.probes["/home/op/.npm-global/bin/nemoclaw nemoclaw status"] = "  Sandbox: nemoclaw\n  Phase: Stopped\n"
	rt := host.detector().Detect(context.Background())
	sb := componentOf(t, rt, compSandboxExists)
	if !sb.Present || sb.Healthy {
		t.Fatalf("a Stopped sandbox must be present-but-unhealthy: %+v", sb)
	}
	if !strings.Contains(sb.Reason, "registered") {
		t.Fatalf("reason should say registered-but-stopped: %q", sb.Reason)
	}
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
}

func TestDetectMissingNodeIsNotInstalled(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "node")
	rt := host.detector().Detect(context.Background())
	node := componentOf(t, rt, compNode)
	if node.Present || node.Healthy {
		t.Fatalf("an absent node must be absent and unhealthy: %+v", node)
	}
	if !strings.Contains(node.Reason, "22.19.0") {
		t.Fatalf("reason should name the required version: %q", node.Reason)
	}
	if !strings.Contains(node.Reason, "the setup flow installs Node.js") || !node.Installable {
		t.Fatalf("a missing Node is PAIR's to install: %+v", node)
	}
	if rt.State != RuntimeStateNotInstalled {
		t.Fatalf("state = %s, want not-installed", rt.State)
	}
}

func TestDetectOldNodeIsInstalledBroken(t *testing.T) {
	host := healthyHost()
	host.probes["/usr/bin/node --version"] = "v20.19.2\n"
	rt := host.detector().Detect(context.Background())
	node := componentOf(t, rt, compNode)
	if !node.Present || node.Healthy {
		t.Fatalf("an old node must be present-but-unhealthy: %+v", node)
	}
	for _, want := range []string{"22.19.0", "20.19.2"} {
		if !strings.Contains(node.Reason, want) {
			t.Fatalf("reason should mention %s: %q", want, node.Reason)
		}
	}
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
	if !componentOf(t, rt, compNemoClaw).Installable {
		t.Fatal("nemoclaw is installable: the setup flow brings its Node first")
	}
}

func TestDetectNodeOnAnArchitecturePAIRCannotServe(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "node")
	det := host.detector()
	det.GOARCH = "riscv64"
	rt := det.Detect(context.Background())
	node := componentOf(t, rt, compNode)
	if node.Installable || !strings.Contains(node.Reason, "nvm") {
		t.Fatalf("without a PAIR build the operator installs Node: %+v", node)
	}
	if componentOf(t, rt, compNemoClaw).Installable {
		t.Fatal("nemoclaw cannot be installed without a Node")
	}
}

func TestDetectCgroupsV1PodmanIsBroken(t *testing.T) {
	host := healthyHost()
	host.cgroupsV1 = true
	rt := host.detector().Detect(context.Background())
	podman := componentOf(t, rt, compPodman)
	if !podman.Present || podman.Healthy || !strings.Contains(podman.Reason, "cgroups v2") {
		t.Fatalf("podman on cgroups v1 = %+v, want present-but-broken with the reason", podman)
	}
}

func TestDetectOldNpmIsInstalledBroken(t *testing.T) {
	host := healthyHost()
	host.probes["/usr/bin/npm --version"] = "9.2.0\n"
	rt := host.detector().Detect(context.Background())
	node := componentOf(t, rt, compNode)
	if !node.Present || node.Healthy {
		t.Fatalf("an old npm must be present-but-unhealthy: %+v", node)
	}
	for _, want := range []string{"npm 10.0.0", "9.2.0"} {
		if !strings.Contains(node.Reason, want) {
			t.Fatalf("reason should mention %s: %q", want, node.Reason)
		}
	}
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
}

func TestDetectWithoutNpmBlocksTheNemoclawOffer(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "npm")
	delete(host.bins, "nemoclaw")
	det := host.detector()
	det.GOARCH = "riscv64"
	rt := det.Detect(context.Background())
	if rt.State != RuntimeStateInstalledBroken {
		t.Fatalf("state = %s, want installed-broken", rt.State)
	}
	node := componentOf(t, rt, compNode)
	if !node.Present || node.Healthy || !strings.Contains(node.Reason, "npm") {
		t.Fatalf("node without npm must be a repair, not a reinstall: %+v", node)
	}
	if componentOf(t, rt, compNemoClaw).Installable {
		t.Fatal("nemoclaw cannot be installed without npm")
	}
}

func TestDetectMuslLinuxIsUnsupported(t *testing.T) {
	host := healthyHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	// Alpine's ldd wrapper prints the version and then exits 1.
	host.failed["/usr/bin/ldd --version"] = "musl libc (x86_64)\nVersion 1.2.5\n"
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateUnsupportedOS {
		t.Fatalf("state = %s, want unsupported-os", rt.State)
	}
	platform := componentOf(t, rt, compPlatform)
	if !platform.Present || platform.Healthy || platform.Installable {
		t.Fatalf("musl platform must be present-but-unsupported: %+v", platform)
	}
	if !strings.Contains(platform.Reason, "glibc") {
		t.Fatalf("reason should explain the glibc requirement: %q", platform.Reason)
	}
}

func TestDetectGlibcLinuxProbesNormally(t *testing.T) {
	host := healthyHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	host.probes["/usr/bin/ldd --version"] = "ldd (Ubuntu GLIBC 2.43-2ubuntu2.4) 2.43\n"
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
	}
}

func TestDetectOldGlibcIsUnsupported(t *testing.T) {
	host := healthyHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	host.probes["/usr/bin/ldd --version"] = "ldd (GNU libc) 2.17\n"
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateUnsupportedOS {
		t.Fatalf("state = %s, want unsupported-os", rt.State)
	}
	platform := componentOf(t, rt, compPlatform)
	if !strings.Contains(platform.Reason, "2.28") || !strings.Contains(platform.Reason, "2.17") {
		t.Fatalf("reason should name the floor and the found version: %q", platform.Reason)
	}
}

func TestDetectGlibcAtTheGatewayFloorProbesNormally(t *testing.T) {
	host := healthyHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	host.probes["/usr/bin/ldd --version"] = "ldd (GNU libc) 2.28\n"
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
	}
}

func TestParseGlibcVersion(t *testing.T) {
	test := func(name, out string, want [3]int) {
		t.Run(name, func(t *testing.T) {
			got, ok := parseGlibcVersion(out)
			if !ok {
				t.Fatalf("parseGlibcVersion(%q) did not find a version", out)
			}
			if got != want {
				t.Fatalf("version = %v, want %v", got, want)
			}
		})
	}
	test("gnu libc", "ldd (GNU libc) 2.36\n", [3]int{2, 36, 0})
	test("ubuntu suffix", "ldd (Ubuntu GLIBC 2.35-0ubuntu3.8) 2.35\n", [3]int{2, 35, 0})
	test("debian suffix", "ldd (Debian GLIBC 2.41-12) 2.41\n", [3]int{2, 41, 0})
	test("gentoo banner without glibc", "ldd (Gentoo 2.39-r6 (patchset 7)) 2.39\nCopyright (C) 2024\n", [3]int{2, 39, 0})
	test("old gentoo", "ldd (Gentoo 2.24-r1 p7) 2.24\n", [3]int{2, 24, 0})

	if version, ok := parseGlibcVersion("musl libc (x86_64)\nVersion 1.2.5\n"); ok {
		t.Fatalf("musl output parsed as glibc %v", version)
	}
}

func TestDetectNonLinuxIsUnsupported(t *testing.T) {
	host := healthyHost()
	det := host.detector()
	det.GOOS = "darwin"
	rt := det.Detect(context.Background())
	if rt.State != RuntimeStateUnsupportedOS || len(rt.Components) != 0 {
		t.Fatalf("non-Linux must be a plain refusal: %+v", rt)
	}
}

func TestRunBoundedFindsNodeForAnNpmInstalledCLI(t *testing.T) {
	unixOnly(t)
	home := isolateHome(t)
	// No system node on PATH: the CLI's `#!/usr/bin/env node` must use the
	// version-manager install that resolution found.
	t.Setenv("PATH", t.TempDir())

	nodeDir := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(nodeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	node := filepath.Join(nodeDir, "node")
	if err := os.WriteFile(node, []byte("#!/bin/sh\necho user-node\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	cliDir := filepath.Join(home, ".npm-global", "bin")
	if err := os.MkdirAll(cliDir, 0o700); err != nil {
		t.Fatal(err)
	}
	cli := filepath.Join(cliDir, "nemoclaw")
	if err := os.WriteFile(cli, []byte("#!/usr/bin/env node\nignored by the fake node\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	out, err := runBounded(context.Background(), cli)
	if err != nil {
		t.Fatalf("run %s: %v", cli, err)
	}
	if got := strings.TrimSpace(out); got != "user-node" {
		t.Fatalf("output = %q, want the user-local node to run the CLI", got)
	}
}

func TestResolveRuntimeExecutableFindsNewestNvmNode(t *testing.T) {
	unixOnly(t)
	home := isolateHome(t)
	old := filepath.Join(home, ".nvm", "versions", "node", "v18.20.0", "bin")
	newer := filepath.Join(home, ".nvm", "versions", "node", "v22.12.0", "bin")
	for _, dir := range []string{old, newer} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "node"), []byte("#!/bin/sh\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", "")
	bin, err := resolveRuntimeExecutable("node")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(newer, "node")
	if bin != want {
		t.Fatalf("resolved %s, want newest nvm node %s", bin, want)
	}
}

func TestResolveRuntimeExecutableFindsVoltaNode(t *testing.T) {
	unixOnly(t)
	home := isolateHome(t)
	volta := filepath.Join(home, ".volta", "bin")
	if err := os.MkdirAll(volta, 0o700); err != nil {
		t.Fatal(err)
	}
	node := filepath.Join(volta, "node")
	if err := os.WriteFile(node, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", "")
	bin, err := resolveRuntimeExecutable("node")
	if err != nil {
		t.Fatal(err)
	}
	if bin != node {
		t.Fatalf("resolved %s, want %s", bin, node)
	}
}

func TestResolveRuntimeExecutablePrefersUserLocalBins(t *testing.T) {
	unixOnly(t)
	home := isolateHome(t)
	pathDir := t.TempDir()
	local := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(local, 0o700); err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(pathDir, "openshell")
	good := filepath.Join(local, "openshell")
	for _, p := range []string{bad, good} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", pathDir)
	bin, err := resolveRuntimeExecutable("openshell")
	if err != nil {
		t.Fatal(err)
	}
	if bin != good {
		t.Fatalf("PATH won: %s, want %s", bin, good)
	}
}

func TestParseNemoClawList(t *testing.T) {
	test := func(name, out string, wantOK bool, registered string, wantHas bool) {
		t.Run(name, func(t *testing.T) {
			list, ok := parseNemoClawList(out)
			if ok != wantOK {
				t.Fatalf("ok = %v, want %v for %q", ok, wantOK, out)
			}
			if got := list.has(registered); got != wantHas {
				t.Fatalf("has(%q) = %v, want %v", registered, got, wantHas)
			}
		})
	}
	test("no sandboxes", nemoListEmptyJSON, true, "nemoclaw", false)
	test("registered", nemoListJSON("nemoclaw"), true, "nemoclaw", true)
	test("another sandbox only", nemoListJSON("nemoclaw-dev"), true, "nemoclaw", false)
	test("node warning first", nodeWarning+nemoListJSON("other", "nemoclaw"), true, "nemoclaw", true)
	test("trailing text", nemoListJSON("nemoclaw")+"\nUpdate available\n", true, "nemoclaw", true)
	test("plain-text empty listing", nemoListPlainEmpty, false, "nemoclaw", false)
	test("document without sandboxes", `{"schemaVersion":1}`, false, "nemoclaw", false)
	test("brace in a warning first", "warning {not json}\n"+nemoListJSON("nemoclaw"), true, "nemoclaw", true)
}

// TestDetectEmptyListIsNotInstalled is the fresh-host regression: the plain
// listing says "Run `nemoclaw onboard`", which a substring test took for a
// registered sandbox named nemoclaw, sending detection to installed-broken and
// the setup flow to a recovery that could never succeed.
func TestDetectEmptyListIsNotInstalled(t *testing.T) {
	host := healthyHost()
	host.probes[nemoListProbe] = nodeWarning + nemoListEmptyJSON
	delete(host.probes, "/home/op/.npm-global/bin/nemoclaw nemoclaw status")
	det := host.detector()
	run := det.Run
	var statusCalls atomic.Int32
	det.Run = func(ctx context.Context, bin string, args ...string) (string, error) {
		if strings.Join(args, " ") == "nemoclaw status" {
			statusCalls.Add(1)
		}
		return run(ctx, bin, args...)
	}
	rt := det.Detect(context.Background())
	if rt.State != RuntimeStateNotInstalled {
		t.Fatalf("state = %s, want not-installed (%+v)", rt.State, rt.Components)
	}
	sb := componentOf(t, rt, compSandboxExists)
	if sb.Present || !strings.Contains(sb.Reason, "no onboarded") {
		t.Fatalf("an empty registry must report no sandbox: %+v", sb)
	}
	if !componentOf(t, rt, compNemoClaw).Healthy {
		t.Fatal("a CLI that listed an empty registry is healthy")
	}
	if got := statusCalls.Load(); got != 0 {
		t.Fatalf("status ran %d times for an unregistered sandbox", got)
	}
}

func TestDetectPlainTextListIsUnhealthy(t *testing.T) {
	host := healthyHost()
	host.probes[nemoListProbe] = nemoListPlainEmpty
	rt := host.detector().Detect(context.Background())
	nemo := componentOf(t, rt, compNemoClaw)
	if !nemo.Present || nemo.Healthy {
		t.Fatalf("a list without a JSON document cannot be read: %+v", nemo)
	}
	if componentOf(t, rt, compSandboxExists).Present {
		t.Fatal("an unreadable list must never mean registered")
	}
}

func TestDetectListNamingAnotherSandboxIsNotRegistered(t *testing.T) {
	host := healthyHost()
	host.probes[nemoListProbe] = nemoListJSON("nemoclaw-dev")
	rt := host.detector().Detect(context.Background())
	if componentOf(t, rt, compSandboxExists).Present {
		t.Fatal("a different sandbox name must not count as ours")
	}
}

func TestDetectUsesTheConfiguredSandboxName(t *testing.T) {
	host := healthyHost()
	host.probes[nemoListProbe] = nemoListJSON("agent")
	host.probes["/home/op/.npm-global/bin/nemoclaw agent status"] = "  Phase: Ready\n"
	det := host.detector()
	det.Sandbox = "agent"
	rt := det.Detect(context.Background())
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready for the configured sandbox (%+v)", rt.State, rt.Components)
	}
}

func TestDetectReadsThePhaseThroughColour(t *testing.T) {
	host := healthyHost()
	host.probes["/home/op/.npm-global/bin/nemoclaw nemoclaw status"] =
		"  \x1b[2mSandbox:\x1b[0m nemoclaw\n  \x1b[2mPhase:\x1b[0m \x1b[32mReady\x1b[39m\n"
	rt := host.detector().Detect(context.Background())
	if !componentOf(t, rt, compSandboxExists).Healthy {
		t.Fatalf("a coloured Ready phase is still ready (%+v)", rt.Components)
	}
}

func TestDetectAcceptsAUnixSchemeSocketPath(t *testing.T) {
	host := healthyHost()
	delete(host.bins, "systemctl")
	const socketPath = "/run/user/1000/podman/podman.sock"
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = "unix://" + socketPath + "\n"
	det := host.detector()
	det.SocketExists = func(path string) bool { return path == socketPath }
	rt := det.Detect(context.Background())
	if !componentOf(t, rt, compPodmanSocket).Healthy {
		t.Fatalf("a unix:// remote socket URI names the same socket (%+v)", rt.Components)
	}
}

func TestPodmanSocketPathWithoutARuntimeDir(t *testing.T) {
	unixOnly(t)
	host := healthyHost()
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = "\n"
	t.Setenv("XDG_RUNTIME_DIR", "")
	got := host.detector().podmanSocketPath(context.Background(), "/usr/bin/podman")
	want := "/run/podman/podman.sock"
	if uid := os.Getuid(); uid > 0 {
		want = fmt.Sprintf("/run/user/%d/podman/podman.sock", uid)
	}
	if got != want {
		t.Fatalf("socket path = %q, want %q", got, want)
	}
}

// A systemctl binary on a host whose user manager does not answer (WSL without
// systemd, OpenRC, a container) cannot enable the socket, so detection must not
// offer that and must name the manual fallback instead.
func TestDetectWithoutAUserBusDoesNotOfferSystemctl(t *testing.T) {
	host := healthyHost()
	delete(host.probes, "/usr/bin/systemctl --user is-active podman.socket")
	host.failed["/usr/bin/systemctl --user is-active podman.socket"] = "Failed to connect to bus: No medium found\n"
	host.probes["/usr/bin/podman info --format {{.Host.RemoteSocket.Path}}"] = ""
	det := host.detector()
	det.SocketExists = func(string) bool { return false }
	rt := det.Detect(context.Background())
	socket := componentOf(t, rt, compPodmanSocket)
	if socket.Healthy || socket.Installable {
		t.Fatalf("no user bus and no socket: unhealthy and not installable: %+v", socket)
	}
	if !strings.Contains(socket.Reason, "did not answer") || !strings.Contains(socket.Reason, "podman system service") {
		t.Fatalf("reason should explain the missing user session and the fallback: %q", socket.Reason)
	}
}

func TestDetectSnapShadowUnderVarLibSnapd(t *testing.T) {
	unixOnly(t)
	host := healthyHost()
	host.files = map[string]bool{
		"/home/op/.local/bin/openshell":     true,
		"/var/lib/snapd/snap/bin/openshell": true,
	}
	rt := host.detector().Detect(context.Background())
	osc := componentOf(t, rt, compOpenShell)
	if osc.Healthy || !strings.Contains(osc.Reason, "snap") {
		t.Fatalf("a snap under /var/lib/snapd must be reported like /snap: %+v", osc)
	}
}

func TestDetectMuslLoaderWithoutLddIsUnsupported(t *testing.T) {
	host := healthyHost()
	host.files = map[string]bool{"/lib/ld-musl-x86_64.so.1": true}
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateUnsupportedOS {
		t.Fatalf("state = %s, want unsupported-os for a musl loader without ldd", rt.State)
	}
}

// Debian's `musl` package puts its loader in /lib on a glibc host; that host
// stays supported.
func TestDetectGlibcHostWithAMuslPackageIsSupported(t *testing.T) {
	host := healthyHost()
	host.files = map[string]bool{
		"/lib/ld-musl-x86_64.so.1":    true,
		"/lib64/ld-linux-x86-64.so.2": true,
	}
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateReady {
		t.Fatalf("state = %s, want ready (%+v)", rt.State, rt.Components)
	}
}

func TestDetectOldGentooGlibcIsUnsupported(t *testing.T) {
	host := healthyHost()
	host.bins["ldd"] = "/usr/bin/ldd"
	host.probes["/usr/bin/ldd --version"] = "ldd (Gentoo 2.24-r1 p7) 2.24\n"
	rt := host.detector().Detect(context.Background())
	if rt.State != RuntimeStateUnsupportedOS {
		t.Fatalf("a Gentoo glibc 2.24 host is below the floor: %s", rt.State)
	}
}

func TestUserLocalPathOrdersUserDirsPathThenSbin(t *testing.T) {
	unixOnly(t)
	home := isolateHome(t)
	t.Setenv("PATH", "/usr/bin:/bin")
	got := filepath.SplitList(userLocalPath(home))
	if len(got) < 5 || got[0] != filepath.Join(home, ".local", "share", "nvidia-pair", "node", pairNodeVersion, "bin") ||
		got[1] != filepath.Join(home, ".npm-global", "bin") {
		t.Fatalf("PAIR's Node, then the user-local dirs, must lead PATH: %v", got)
	}
	tail := strings.Join(got[len(got)-5:], ":")
	if tail != "/usr/bin:/bin:/usr/local/sbin:/usr/sbin:/sbin" {
		t.Fatalf("PATH must keep the inherited dirs, then sbin: %v", got)
	}
}

func TestNvmBinDirsReadsTheXDGLocation(t *testing.T) {
	home := isolateHome(t)
	cfg := filepath.Join(home, "cfg")
	t.Setenv("XDG_CONFIG_HOME", cfg)
	classic := filepath.Join(home, ".nvm", "versions", "node", "v22.19.0", "bin")
	xdg := filepath.Join(cfg, "nvm", "versions", "node", "v24.1.0", "bin")
	for _, dir := range []string{classic, xdg} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	got := nvmBinDirs(home)
	if len(got) != 2 || got[0] != xdg || got[1] != classic {
		t.Fatalf("nvm dirs = %v, want the XDG v24 first, then ~/.nvm", got)
	}
}

// writeScript writes an executable shell script into a fresh dir.
func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunBoundedPassesNemoClawEnvToProbes(t *testing.T) {
	unixOnly(t)
	isolateHome(t)
	t.Setenv("NEMOCLAW_GATEWAY_PORT", "")
	t.Setenv("NEMOCLAW_GATEWAY_RUNTIME", "")
	cli := writeScript(t, "nemoclaw", `printf '%s %s %s\n' "$NEMOCLAW_GATEWAY_PORT" "$NEMOCLAW_GATEWAY_RUNTIME" "$NO_COLOR"`+"\n")
	out, err := runBounded(context.Background(), cli, "list", "--json")
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out); got != "17670 podman 1" {
		t.Fatalf("probe env = %q, want the gateway defaults and NO_COLOR", got)
	}
}

func TestRunBoundedKeepsAnOperatorGatewayPort(t *testing.T) {
	unixOnly(t)
	isolateHome(t)
	t.Setenv("NEMOCLAW_GATEWAY_PORT", "8080")
	cli := writeScript(t, "nemoclaw", `printf '%s\n' "$NEMOCLAW_GATEWAY_PORT"`+"\n")
	out, err := runBounded(context.Background(), cli)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(out); got != "8080" {
		t.Fatalf("operator port = %q, want 8080 kept", got)
	}
}

// A probe whose descendant keeps the output pipe must still return once the
// probe itself exits, and report the probe's own success.
func TestRunBoundedReturnsWhenADescendantHoldsThePipe(t *testing.T) {
	unixOnly(t)
	cli := writeScript(t, "daemonizing", "sleep 30 &\necho started\nexit 0\n")
	start := time.Now()
	out, err := runBounded(context.Background(), cli)
	if err != nil {
		t.Fatalf("a clean exit with a lingering descendant is a success: %v", err)
	}
	if !strings.Contains(out, "started") {
		t.Fatalf("output = %q", out)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("probe took %s; the pipe held it", elapsed)
	}
}

func TestRunBoundedKillsTheGroupOnTimeout(t *testing.T) {
	cli := writeScript(t, "hung", "sleep 30 &\nsleep 30\n")
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := runBounded(ctx, cli); err == nil {
		t.Fatal("a probe past its deadline must fail")
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Fatalf("timed-out probe took %s to return", elapsed)
	}
}

func TestDetectStopsWithTheWorker(t *testing.T) {
	host := healthyHost()
	det := host.detector()
	life, end := context.WithCancel(context.Background())
	det.Life = life
	run := det.Run
	det.Run = func(ctx context.Context, bin string, args ...string) (string, error) {
		if strings.Join(append([]string{bin}, args...), " ") == nemoListProbe {
			end()
			<-ctx.Done()
			return "", ctx.Err()
		}
		return run(ctx, bin, args...)
	}
	done := make(chan RuntimeStatus, 1)
	go func() { done <- det.Detect(context.Background()) }()
	select {
	case rt := <-done:
		if componentOf(t, rt, compNemoClaw).Healthy {
			t.Fatal("a probe cut short by shutdown cannot report healthy")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("detection kept running after the worker's life ended")
	}
}

func TestNemoClawGatewayName(t *testing.T) {
	if got := nemoclawGatewayName("8080"); got != "nemoclaw" {
		t.Fatalf("default port gateway = %q, want nemoclaw", got)
	}
	if got := nemoclawGatewayName("17670"); got != "nemoclaw-17670" {
		t.Fatalf("PAIR port gateway = %q, want nemoclaw-17670", got)
	}
}

// Plain `openshell status` reports the active gateway, which can be another
// one. Detection must ask about PAIR's gateway by name.
func TestDetectChecksPairsOwnGateway(t *testing.T) {
	host := healthyHost()
	host.probes["/home/op/.local/bin/openshell status"] = "  Gateway: nemoclaw\n  Status: Connected\n"
	host.probes[gatewayProbe] = "  Status: No gateway configured.\n"
	rt := host.detector().Detect(context.Background())
	gw := componentOf(t, rt, compGateway)
	if gw.Healthy || !strings.Contains(gw.Reason, "nemoclaw-17670") {
		t.Fatalf("another connected gateway must not stand in for PAIR's: %+v", gw)
	}
	if gw.Present {
		t.Fatalf("a gateway OpenShell has no record of is missing, not broken: %+v", gw)
	}
}

func TestDetectUsesTheOperatorsGatewayPort(t *testing.T) {
	host := healthyHost()
	host.probes["/home/op/.local/bin/openshell status --gateway nemoclaw"] = "  Status: Connected\n"
	det := host.detector()
	det.GatewayPort = "8080"
	rt := det.Detect(context.Background())
	if !componentOf(t, rt, compGateway).Healthy {
		t.Fatalf("on port 8080 the gateway is plain nemoclaw (%+v)", rt.Components)
	}
}
