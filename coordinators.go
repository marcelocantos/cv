// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Coordinator threads: T3 threads that hand jobs to workers. A worker often
// runs with its coordinator's T3CODE_THREAD_ID, or the coordinator starts
// the job and a worker waits for it, so the coordinator was sent a notice of
// every healthy job that somebody else was already waiting for, and each one
// cost it a turn. A coordinator hears of a job that failed, was cancelled or
// was interrupted, and of any job nobody waited for to its end.
//
// It is a list, not the rule for every thread: a thread that ended its turn
// to be woken by its own job's notice must get it, whoever else looks on.

package cv

import (
	"os"
	"path/filepath"
	"strings"
)

const coordinatorsFileName = "coordinators"

// CoordinatorsFile returns the machine-wide list next to pools.yaml: one T3
// thread id per line, with # comments.
func CoordinatorsFile() (string, error) {
	pools, err := PoolsFile()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(pools), coordinatorsFileName), nil
}

// coordinators reads the list. A file that cannot be read names nobody, and
// then every notice is sent.
func coordinators() []string {
	path, err := CoordinatorsFile()
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var ids []string
	for line := range strings.Lines(string(data)) {
		line, _, _ = strings.Cut(line, "#")
		if id := strings.TrimSpace(line); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}
