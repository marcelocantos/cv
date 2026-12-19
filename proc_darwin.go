// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package cv

import (
	"bytes"
	"os/exec"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// processBinary is the executable pid is running, or "" if it cannot be read.
func processBinary(pid int) string {
	if pid <= 0 {
		return ""
	}
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) <= 4 {
		return ""
	}
	rest := raw[4:]
	if i := bytes.IndexByte(rest, 0); i >= 0 {
		return string(rest[:i])
	}
	return ""
}

// processHasToken inspects pid's command line and environment via
// KERN_PROCARGS2 and reports whether token appears in them. Zombies and
// vanished processes return false.
func processHasToken(pid int, token string) bool {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil || len(raw) <= 4 {
		return false
	}
	return bytes.Contains(raw[4:], []byte(token))
}

// pgidMembers returns the PIDs currently in process group pgid.
func pgidMembers(pgid int) ([]int, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0, len(kps))
	for i := range kps {
		if pid := int(kps[i].Proc.P_pid); pid > 0 {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// foregroundPriority is the scheduling priority macOS gives a process
// started from an interactive shell (`ps -o pri`).
const foregroundPriority = 31

// processPriority returns pid's scheduling priority as `ps -o pri` shows
// it. A launchd agent without ProcessType Interactive, and everything it
// starts, runs lower (🎯T31).
func processPriority(pid int) (int, bool) {
	out, err := exec.Command("ps", "-o", "pri=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, false
	}
	pri, err := strconv.Atoi(strings.TrimSpace(string(out)))
	return pri, err == nil
}
