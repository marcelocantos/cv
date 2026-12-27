// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package cv

import (
	"bytes"
	"os/exec"
	"strconv"
	"strings"
	"time"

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

// groupMembers returns the processes currently in process group pgid.
func groupMembers(pgid int) ([]groupMember, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pgrp", pgid)
	if err != nil {
		return nil, err
	}
	const zombie = 5 // SZOMB in sys/proc.h
	members := make([]groupMember, 0, len(kps))
	for i := range kps {
		p := &kps[i].Proc
		if p.P_pid <= 0 {
			continue
		}
		members = append(members, groupMember{
			pid:     int(p.P_pid),
			started: uint64(p.P_starttime.Sec)*1e6 + uint64(p.P_starttime.Usec),
			dead:    p.P_stat == zombie,
		})
	}
	return members, nil
}

// startClock reads the clock of groupMember.started: on macOS the time of
// day, in microseconds.
func startClock() uint64 { return uint64(time.Now().UnixMicro()) }

// foregroundPriority is the scheduling priority macOS gives a process
// started from an interactive shell (`ps -o pri`).
const foregroundPriority = 31

// processPriority returns pid's scheduling priority as `ps -o pri` shows
// it. A launchd agent without ProcessType Interactive, and everything it
// starts, runs lower (🎯T31).
func processPriority(pid int) (int, bool) {
	out, err := exec.Command("/bin/ps", "-o", "pri=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return 0, false
	}
	pri, err := strconv.Atoi(strings.TrimSpace(string(out)))
	return pri, err == nil
}
