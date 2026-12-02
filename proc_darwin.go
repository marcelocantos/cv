// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package cv

import (
	"bytes"

	"golang.org/x/sys/unix"
)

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
