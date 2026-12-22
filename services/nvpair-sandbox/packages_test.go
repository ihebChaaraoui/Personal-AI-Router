// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"strings"
	"testing"
)

// packageResolver returns only the named manager, the way a host with one
// package manager behaves.
func packageResolver(manager string) func(string) (string, error) {
	return func(name string) (string, error) {
		if name == manager {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
}

// noMarkers is a host without image-based boot markers.
func noMarkers(string) bool { return false }

func TestHostPackageCommandsUseTheHostManager(t *testing.T) {
	test := func(name, manager string, want ...string) {
		t.Run(name, func(t *testing.T) {
			plan, ok := hostPackageCommands(packageResolver(manager), noMarkers, []string{pkgPodman, pkgLsof, pkgBinutils, pkgZstd, pkgIPRoute})
			if !ok {
				t.Fatal("package manager was not recognized")
			}
			if plan.RebootRequired {
				t.Fatal("a classic package manager applies without a reboot")
			}
			if len(plan.Commands) != len(want) {
				t.Fatalf("commands = %v, want %v", plan.Commands, want)
			}
			for i, command := range plan.Commands {
				if command.Display != "sudo "+want[i] {
					t.Fatalf("display = %q, want %q", command.Display, "sudo "+want[i])
				}
				if got := strings.Join(command.Argv, " "); got != want[i] {
					t.Fatalf("argv = %q, want %q", got, want[i])
				}
			}
		})
	}

	test("debian/ubuntu apt", "apt-get",
		"apt-get update",
		"apt-get install -y podman lsof binutils zstd iproute2")
	test("fedora/rhel dnf", "dnf",
		"dnf install -y podman lsof binutils zstd iproute")
	test("older rhel yum", "yum",
		"yum install -y podman lsof binutils zstd iproute")
	test("opensuse zypper", "zypper",
		"zypper --non-interactive install podman lsof binutils zstd iproute2")
	test("arch pacman", "pacman",
		"pacman -S --needed --noconfirm podman lsof binutils zstd iproute2")
	test("void xbps", "xbps-install",
		"xbps-install -Sy podman lsof binutils zstd iproute2")
	test("alpine apk", "apk",
		"apk add --no-cache podman lsof binutils zstd iproute2")
}

func TestHostPackageCommandsOnImageBasedHosts(t *testing.T) {
	both := func(names ...string) func(string) (string, error) {
		return func(name string) (string, error) {
			for _, n := range names {
				if n == name {
					return "/usr/bin/" + name, nil
				}
			}
			return "", errors.New("not found")
		}
	}
	booted := func(path string) bool { return path == ostreeBootedMarker }

	plan, ok := hostPackageCommands(both("rpm-ostree", "dnf"), booted, []string{pkgPodman, pkgIPRoute})
	if !ok || !plan.RebootRequired || len(plan.Commands) != 1 ||
		strings.Join(plan.Commands[0].Argv, " ") != "rpm-ostree install --idempotent podman iproute" {
		t.Fatalf("ostree host plan = %+v, want rpm-ostree with a reboot", plan)
	}

	plan, ok = hostPackageCommands(both("rpm-ostree", "dnf"), noMarkers, []string{pkgPodman})
	if !ok || plan.RebootRequired || strings.Join(plan.Commands[0].Argv, " ") != "dnf install -y podman" {
		t.Fatalf("rpm-ostree without a booted deployment must not win: %+v", plan)
	}

	plan, ok = hostPackageCommands(both("transactional-update", "zypper"), noMarkers, []string{pkgPodman, pkgIPRoute})
	if !ok || !plan.RebootRequired ||
		strings.Join(plan.Commands[0].Argv, " ") != "transactional-update --non-interactive pkg install podman iproute2" {
		t.Fatalf("transactional host plan = %+v, want transactional-update with a reboot", plan)
	}
}

func TestHostPackageCommandsPreferTheModernManager(t *testing.T) {
	resolve := func(name string) (string, error) {
		switch name {
		case "dnf", "yum":
			return "/usr/bin/" + name, nil
		default:
			return "", errors.New("not found")
		}
	}
	plan, ok := hostPackageCommands(resolve, noMarkers, []string{pkgPodman})
	if !ok {
		t.Fatal("package manager was not recognized")
	}
	if got := strings.Join(plan.Commands[0].Argv, " "); !strings.HasPrefix(got, "dnf ") {
		t.Fatalf("argv = %q, want dnf before yum", got)
	}
}

func TestHostPackageCommandsWithoutAManager(t *testing.T) {
	plan, ok := hostPackageCommands(func(string) (string, error) {
		return "", errors.New("not found")
	}, noMarkers, []string{pkgPodman})
	if ok {
		t.Fatalf("plan = %+v, want no resolution", plan)
	}
}

func TestMissingHostPackagesOnlyListsAbsentPrerequisites(t *testing.T) {
	det := &Detector{
		Resolve: func(name string) (string, error) {
			if name == "podman" || name == "ip" {
				return "/usr/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
	}
	got := strings.Join(missingHostPackages(det), " ")
	want := "lsof binutils zstd"
	if got != want {
		t.Fatalf("missing = %q, want %q", got, want)
	}
}

func TestMissingHostPackagesLeaveNodeToItsVersionCheck(t *testing.T) {
	det := &Detector{
		Resolve: func(name string) (string, error) {
			switch name {
			case "podman", "lsof", "strings", "zstd", "ip":
				return "/usr/bin/" + name, nil
			default:
				return "", errors.New("not found")
			}
		},
	}
	if got := missingHostPackages(det); len(got) != 0 {
		t.Fatalf("missing = %v, want none: Node.js is reported by detection, not installed blindly", got)
	}
}
