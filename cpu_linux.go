// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// clockTicks is USER_HZ, the unit of /proc/<pid>/stat's times, which
// Linux fixes at 100 for user space.
const clockTicks = 100

// treeCPU returns the CPU time used so far by root and every process
// below it: each live process's own time and that of the children it has
// reaped, so a process that has ended is counted once, in its parent.
func treeCPU(root int) (time.Duration, error) {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	children := map[int][]int{}
	ticks := map[int]uint64{}
	for _, path := range stats {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		// The command name, field 2, is in parentheses and may hold spaces.
		end := strings.LastIndexByte(string(data), ')')
		if end < 0 {
			continue
		}
		pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(path)))
		f := strings.Fields(string(data)[end+1:])
		if len(f) < 15 {
			continue
		}
		// After the name: state ppid ... utime(14) stime(15) cutime(16) cstime(17).
		ppid, _ := strconv.Atoi(f[1])
		var sum uint64
		for _, i := range []int{11, 12, 13, 14} {
			v, _ := strconv.ParseUint(f[i], 10, 64)
			sum += v
		}
		children[ppid] = append(children[ppid], pid)
		ticks[pid] = sum
	}
	if _, ok := ticks[root]; !ok {
		return 0, fmt.Errorf("process %d is gone", root)
	}
	var total uint64
	for queue := []int{root}; len(queue) > 0; queue = queue[1:] {
		total += ticks[queue[0]]
		queue = append(queue, children[queue[0]]...)
	}
	return time.Duration(total) * time.Second / clockTicks, nil
}

func cpuTicks() (busy, total uint64, err error) {
	data, err := os.ReadFile("/proc/stat")
	if err != nil {
		return 0, 0, err
	}
	line, _, _ := strings.Cut(string(data), "\n")
	fields := strings.Fields(line)
	if len(fields) < 5 || fields[0] != "cpu" {
		return 0, 0, fmt.Errorf("/proc/stat: no cpu line")
	}
	var vals []uint64
	for _, f := range fields[1:] {
		v, err := strconv.ParseUint(f, 10, 64)
		if err != nil {
			return 0, 0, err
		}
		vals = append(vals, v)
		total += v
	}
	idle := vals[3]
	if len(vals) > 4 {
		idle += vals[4] // iowait
	}
	if total < idle {
		return 0, 0, fmt.Errorf("/proc/stat: idle exceeds total")
	}
	return total - idle, total, nil
}

// loadAverage is the machine's one-minute load average.
func loadAverage() (float64, error) {
	data, err := os.ReadFile("/proc/loadavg")
	if err != nil {
		return 0, err
	}
	f := strings.Fields(string(data))
	if len(f) == 0 {
		return 0, fmt.Errorf("/proc/loadavg is empty")
	}
	return strconv.ParseFloat(f[0], 64)
}
