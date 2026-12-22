// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"runtime"
	"testing"
)

// unixOnly skips a test that drives one of this package's Linux-only paths:
// fake CLIs written as shell scripts, the symlinks inside a Node.js release,
// and the home and system directory layouts the install flow probes. None of
// them runs on Windows — the runtime is Linux-only and the worker answers
// unsupported-os there — and CI runs this package on Linux. A skip on Windows
// is untested, not passing.
func unixOnly(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("drives a Linux-only path: shell-script fakes, symlinks, or a Unix directory layout")
	}
}

// posixModes reports whether file permission bits mean anything on this host.
// Windows has no owner-only mode, so a file written 0600 reads back as 0666;
// the stores still write and replace atomically there, which the round trips
// keep checking.
var posixModes = runtime.GOOS != "windows"
