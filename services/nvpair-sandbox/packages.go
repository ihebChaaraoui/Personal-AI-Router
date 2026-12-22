// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

// packages.go maps the host prerequisites a sandbox runtime needs onto the
// package manager the node actually has. The setup flow used to hand every
// host a Debian `apt-get` line, which is wrong on Fedora, Arch, openSUSE and
// Alpine; this file is the single place that decides the command an operator
// (or pkexec) runs.
//
// Resolution is by package-manager binary rather than by parsing
// /etc/os-release: derivatives (Mint, Pop, Rocky, Manjaro, ...) inherit the
// right command without maintaining a distro list. Image-based hosts are the
// exception the binary alone cannot tell: Fedora Atomic desktops (Silverblue,
// Kinoite, Bazzite) are recognised by ostree's boot marker, openSUSE's
// transactional systems (MicroOS, Aeon, Kalpa) by transactional-update, and
// both stage packages into a deployment that takes effect after a reboot.

import "strings"

// Logical prerequisites. Each manager below maps these to the package names it
// publishes; PAIR only installs the ones that are actually missing.
const (
	pkgPodman   = "podman"
	pkgLsof     = "lsof"
	pkgBinutils = "binutils"
	pkgZstd     = "zstd"
	pkgIPRoute  = "iproute"
)

// ostreeBootedMarker exists only on a host booted from an ostree deployment.
const ostreeBootedMarker = "/run/ostree-booted"

// packageCommand is one root command the setup flow hands to the operator.
// Display is what the panel shows (with sudo); Argv is what pkexec runs.
type packageCommand struct {
	Display string
	Argv    []string
}

// packagePlan is the root handoff for the missing packages: the commands in
// order, and whether the host only applies them after a reboot.
type packagePlan struct {
	Commands       []packageCommand
	RebootRequired bool
}

// packageManager describes one host package manager. names maps the logical
// prerequisite to that manager's package name; missing entries mean the
// logical name is the package name.
type packageManager struct {
	binary string
	// marker, when set, must exist as well: the binary alone does not make the
	// manager the right one (rpm-ostree only owns the host on a booted image).
	marker string
	// imageBased managers stage packages into a new deployment.
	imageBased bool
	names      map[string]string
	commands   func(packages []string) [][]string
}

// hostPackageManagers is ordered most-specific first. Image-based managers come
// before the classic ones their images also carry (a Silverblue host may ship
// dnf, a MicroOS host ships zypper, and neither can write the read-only root).
// A host that ships more than one classic manager (Fedora's yum is a dnf shim,
// RHEL carries both) gets the modern command.
var hostPackageManagers = []packageManager{
	{
		binary:     "rpm-ostree",
		marker:     ostreeBootedMarker,
		imageBased: true,
		names:      map[string]string{pkgIPRoute: "iproute"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"rpm-ostree", "install", "--idempotent"}, packages...)}
		},
	},
	{
		binary:     "transactional-update",
		imageBased: true,
		names:      map[string]string{pkgIPRoute: "iproute2"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"transactional-update", "--non-interactive", "pkg", "install"}, packages...)}
		},
	},
	{
		binary: "apt-get",
		names:  map[string]string{pkgIPRoute: "iproute2"},
		commands: func(packages []string) [][]string {
			// A fresh install or an old image has stale or empty package lists,
			// and `install` then fails with "Unable to locate package".
			return [][]string{
				{"apt-get", "update"},
				append([]string{"apt-get", "install", "-y"}, packages...),
			}
		},
	},
	{
		binary: "dnf",
		names:  map[string]string{pkgIPRoute: "iproute"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"dnf", "install", "-y"}, packages...)}
		},
	},
	{
		binary: "yum",
		names:  map[string]string{pkgIPRoute: "iproute"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"yum", "install", "-y"}, packages...)}
		},
	},
	{
		binary: "zypper",
		names:  map[string]string{pkgIPRoute: "iproute2"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"zypper", "--non-interactive", "install"}, packages...)}
		},
	},
	{
		binary: "pacman",
		names:  map[string]string{pkgIPRoute: "iproute2"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"pacman", "-S", "--needed", "--noconfirm"}, packages...)}
		},
	},
	{
		binary: "xbps-install",
		names:  map[string]string{pkgIPRoute: "iproute2"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"xbps-install", "-Sy"}, packages...)}
		},
	},
	{
		binary: "apk",
		names:  map[string]string{pkgIPRoute: "iproute2"},
		commands: func(packages []string) [][]string {
			return [][]string{append([]string{"apk", "add", "--no-cache"}, packages...)}
		},
	},
}

// hostTools are the utilities the setup flow and NemoClaw's installer call.
// They are separate from the runtime itself but onboarding cannot finish
// without them, so detection reports the same gap the setup flow would stop on.
type hostTool struct {
	pkg    string
	binary string
}

var hostTools = []hostTool{
	{pkgLsof, "lsof"},
	{pkgBinutils, "strings"},
	{pkgZstd, "zstd"},
	{pkgIPRoute, "ip"},
}

// missingHostTools lists the logical host-tool packages absent from the host.
// The order is stable so the operator's copy block does not churn between
// reads.
func missingHostTools(det *Detector) []string {
	var missing []string
	for _, tool := range hostTools {
		if det.resolve(tool.binary) == "" {
			missing = append(missing, tool.pkg)
		}
	}
	return missing
}

// missingHostPackages lists the logical prerequisites absent from the host, in
// the order the setup flow installs them. Node.js and npm are not in this list:
// distro packages are frequently older than NemoClaw's engines floor, so the
// flow reports that gap separately instead of installing a version NemoClaw
// will reject.
func missingHostPackages(det *Detector) []string {
	var missing []string
	if det.resolve("podman") == "" {
		missing = append(missing, pkgPodman)
	}
	return append(missing, missingHostTools(det)...)
}

// hostPackageCommands builds the root commands that install the missing
// packages with this host's package manager. exists answers for the image
// markers. ok is false when no supported manager is present, so the caller can
// hand the operator guidance instead of a command that cannot run.
func hostPackageCommands(resolve func(string) (string, error), exists func(string) bool, missing []string) (packagePlan, bool) {
	if len(missing) == 0 {
		return packagePlan{}, resolve != nil
	}
	if resolve == nil {
		return packagePlan{}, false
	}
	for _, manager := range hostPackageManagers {
		if _, err := resolve(manager.binary); err != nil {
			continue
		}
		if manager.marker != "" && (exists == nil || !exists(manager.marker)) {
			continue
		}
		packages := make([]string, 0, len(missing))
		for _, logical := range missing {
			packages = append(packages, manager.packageName(logical))
		}
		plan := packagePlan{RebootRequired: manager.imageBased}
		for _, argv := range manager.commands(packages) {
			plan.Commands = append(plan.Commands, packageCommand{
				Display: "sudo " + strings.Join(argv, " "),
				Argv:    argv,
			})
		}
		return plan, true
	}
	return packagePlan{}, false
}

func (m packageManager) packageName(logical string) string {
	if name, ok := m.names[logical]; ok {
		return name
	}
	return logical
}
