// SPDX-FileCopyrightText: Copyright (c) 2026 NVIDIA CORPORATION & AFFILIATES. All rights reserved.
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package main

import (
	"errors"
	"os/exec"
	"syscall"
	"time"
)

// configureProcessGroup puts the child in its own process group and cancels it
// with a group kill. Without this, a timed-out `openshell` or `nemoclaw` leaves
// its children holding pipes, so Wait blocks past the deadline. WaitDelay is the
// second bound: once the child is gone, Wait returns even if a descendant that
// left the group (or that the worker may not signal) still holds a pipe.
func configureProcessGroup(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) || errors.Is(err, syscall.EPERM) {
			// ESRCH: the group already exited. EPERM: its members run as
			// another user (pkexec's root command); WaitDelay still releases
			// the pipes once that command ends.
			return nil
		}
		return err
	}
	cmd.WaitDelay = 3 * time.Second
}
