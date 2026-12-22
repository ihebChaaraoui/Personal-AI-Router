// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build windows

package main

import (
	"os/exec"
	"time"
)

// configureProcessGroup is a no-op on Windows: the default CommandContext kill
// applies to the child, and WaitDelay keeps a wedged pipe from hanging Wait.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.WaitDelay = 3 * time.Second
}
