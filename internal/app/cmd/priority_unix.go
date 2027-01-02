// Copyright 2027 Hanzo AI, Inc. All rights reserved.
// SPDX-License-Identifier: MIT

//go:build unix

package cmd

import "syscall"

// lowest is the nice value that gives way to every other program.
const lowest = 19

// yield puts the runner, and with it every job it starts, behind the other
// programs of the machine. A job has all the processor time they leave and
// takes none they need, so no fixed limit is needed for that.
//
// It names the process group: priority belongs to a thread, and the Go runtime
// has several by the time this runs. What they start later inherits it.
func yield() error {
	return syscall.Setpriority(syscall.PRIO_PGRP, 0, lowest)
}
