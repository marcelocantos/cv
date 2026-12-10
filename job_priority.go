// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// throttleWarning starts the line a throttled job's log begins with.
const throttleWarning = "cv: warning: this job runs at "

// throttleNote describes pri if it is below a foreground run's, or "".
func throttleNote(pri int) string {
	if foregroundPriority == 0 || pri >= foregroundPriority {
		return ""
	}
	return fmt.Sprintf("CPU priority %d, below a foreground run's %d: the process that started it is throttled (for cvd, give its LaunchAgent ProcessType Interactive; see cv --help-agent)", pri, foregroundPriority)
}

// warnIfThrottled tells the job's log, at its start, that its processes
// run below foreground priority and so may run many times slower (🎯T31).
func warnIfThrottled() {
	if pri, ok := processPriority(os.Getpid()); ok {
		if note := throttleNote(pri); note != "" {
			fmt.Fprintf(os.Stderr, "%s%s\n", throttleWarning, note)
		}
	}
}

// JobPriority describes the CPU priority of running job id's worker, for
// cv -status ID and cv_job: "31", or "20 (… throttled …)". It is "" when
// the job is not running or the platform does not report it.
func JobPriority(st *JobStatus) string {
	if st.State != JobRunning {
		return ""
	}
	dir, err := jobDir(st.ID)
	if err != nil {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(dir, "pid"))
	if err != nil {
		return ""
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		return ""
	}
	pri, ok := processPriority(pid)
	if !ok {
		return ""
	}
	if note := throttleNote(pri); note != "" {
		return fmt.Sprintf("%d (%s)", pri, note)
	}
	return strconv.Itoa(pri)
}
