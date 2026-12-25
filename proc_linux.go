// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package cv

import (
	"bytes"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// processBinary is the executable pid is running, or "" if it cannot be read.
func processBinary(pid int) string {
	if pid <= 0 {
		return ""
	}
	path, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	if err != nil {
		return ""
	}
	return path
}

// processHasToken inspects /proc/<pid>/cmdline and /proc/<pid>/environ
// and reports whether token appears in them. Zombies and vanished
// processes have empty files and return false.
func processHasToken(pid int, token string) bool {
	needle := []byte(token)
	base := "/proc/" + strconv.Itoa(pid)
	if raw, err := os.ReadFile(base + "/cmdline"); err == nil && bytes.Contains(raw, needle) {
		return true
	}
	if raw, err := os.ReadFile(base + "/environ"); err == nil && bytes.Contains(raw, needle) {
		return true
	}
	return false
}

// startTick is the unit of the start times in /proc in microseconds:
// USER_HZ is 100 on every architecture Go runs on.
const startTick = 10_000

// startClock reads the clock of groupMember.started: on Linux the time since
// boot, sleep included, in microseconds. If it cannot be read it is 0, by
// which no unknown process is taken for a group's own.
func startClock() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &ts); err != nil {
		return 0
	}
	return uint64(ts.Nano() / 1000)
}

// groupMembers returns the processes currently in process group pgid.
func groupMembers(pgid int) ([]groupMember, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var members []groupMember
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || pid <= 0 {
			continue
		}
		stat, err := os.ReadFile("/proc/" + e.Name() + "/stat")
		if err != nil {
			continue
		}
		// Process comm is in parentheses and may itself contain spaces or
		// parentheses, so locate the last ')'. Fields after ") " are:
		// state (0), ppid (1), pgrp (2), … num_threads (17),
		// itrealvalue (18), starttime (19).
		idx := bytes.LastIndexByte(stat, ')')
		if idx < 0 || idx+2 >= len(stat) {
			continue
		}
		fields := strings.Fields(string(stat[idx+2:]))
		if len(fields) < 20 {
			continue
		}
		if pgrp, err := strconv.Atoi(fields[2]); err != nil || pgrp != pgid {
			continue
		}
		ticks, err := strconv.ParseUint(fields[19], 10, 64)
		if err != nil {
			continue
		}
		// A process whose first thread has ended also reads Z while its
		// other threads run on.
		threads, _ := strconv.Atoi(fields[17])
		dead := fields[0] == "X" || fields[0] == "Z" && threads <= 1
		members = append(members, groupMember{pid: pid, started: ticks * startTick, dead: dead})
	}
	return members, nil
}
