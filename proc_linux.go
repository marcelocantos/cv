// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package cv

import (
	"bytes"
	"os"
	"strconv"
	"strings"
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

// pgidMembers returns the PIDs currently in process group pgid.
func pgidMembers(pgid int) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	var pids []int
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
		// state (0), ppid (1), pgrp (2).
		idx := bytes.LastIndexByte(stat, ')')
		if idx < 0 || idx+2 >= len(stat) {
			continue
		}
		fields := strings.Fields(string(stat[idx+2:]))
		if len(fields) < 3 {
			continue
		}
		if pgrp, err := strconv.Atoi(fields[2]); err == nil && pgrp == pgid {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}
