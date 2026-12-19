// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build darwin && cgo

package cv

/*
#include <libproc.h>
#include <sys/resource.h>
#include <mach/mach_time.h>
#include <mach/mach.h>
#include <mach/mach_host.h>
#include <mach/processor_info.h>
#include <mach/vm_statistics.h>

static int cv_free_mem(uint64_t *bytes) {
	mach_msg_type_number_t count = HOST_VM_INFO64_COUNT;
	vm_statistics64_data_t vm;
	if (host_statistics64(mach_host_self(), HOST_VM_INFO64, (host_info64_t)&vm, &count) != KERN_SUCCESS) {
		return -1;
	}
	// free_count already includes speculative pages.
	*bytes = (uint64_t)(vm.free_count + vm.inactive_count) * (uint64_t)vm_page_size;
	return 0;
}

static int cv_cpu_ticks(uint64_t *busy, uint64_t *total) {
	natural_t ncpu = 0;
	processor_info_array_t info = NULL;
	mach_msg_type_number_t count = 0;
	if (host_processor_info(mach_host_self(), PROCESSOR_CPU_LOAD_INFO, &ncpu, &info, &count) != KERN_SUCCESS) {
		return -1;
	}
	uint64_t b = 0, t = 0;
	for (natural_t i = 0; i < ncpu; i++) {
		integer_t *cpu = info + (i * CPU_STATE_MAX);
		uint64_t user = (uint64_t)cpu[CPU_STATE_USER];
		uint64_t sys = (uint64_t)cpu[CPU_STATE_SYSTEM];
		uint64_t idle = (uint64_t)cpu[CPU_STATE_IDLE];
		uint64_t nice = (uint64_t)cpu[CPU_STATE_NICE];
		b += user + sys + nice;
		t += user + sys + nice + idle;
	}
	vm_deallocate(mach_task_self(), (vm_address_t)info, count * sizeof(integer_t));
	*busy = b;
	*total = t;
	return 0;
}

static int cv_pid_cpu(int pid, uint64_t *self, uint64_t *children) {
	struct rusage_info_v2 ri;
	if (proc_pid_rusage(pid, RUSAGE_INFO_V2, (rusage_info_t *)&ri) != 0) {
		return -1;
	}
	*self = ri.ri_user_time + ri.ri_system_time;
	*children = ri.ri_child_user_time + ri.ri_child_system_time;
	return 0;
}

static void cv_timebase(uint32_t *numer, uint32_t *denom) {
	mach_timebase_info_data_t tb;
	mach_timebase_info(&tb);
	*numer = tb.numer;
	*denom = tb.denom;
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

// treeCPU returns the CPU time used so far by root and every process
// below it: each live process's own time and that of the children it has
// reaped, so a process that has ended is counted once, in its parent.
func treeCPU(root int) (time.Duration, error) {
	procs, err := unix.SysctlKinfoProcSlice("kern.proc.all")
	if err != nil {
		return 0, err
	}
	children := map[int][]int{}
	for _, p := range procs {
		children[int(p.Eproc.Ppid)] = append(children[int(p.Eproc.Ppid)], int(p.Proc.P_pid))
	}
	// rusage_info times are in mach absolute time units, which are not
	// nanoseconds on Apple silicon.
	var numer, denom C.uint32_t
	C.cv_timebase(&numer, &denom)
	var ticks uint64
	found := false
	for queue := []int{root}; len(queue) > 0; queue = queue[1:] {
		pid := queue[0]
		var self, reaped C.uint64_t
		if C.cv_pid_cpu(C.int(pid), &self, &reaped) == 0 {
			ticks += uint64(self) + uint64(reaped)
			found = true
		}
		queue = append(queue, children[pid]...)
	}
	if !found {
		return 0, fmt.Errorf("process %d is gone", root)
	}
	return time.Duration(float64(ticks) * float64(numer) / float64(denom)), nil
}

// loadAverage is the machine's one-minute load average.
func loadAverage() (float64, error) {
	raw, err := unix.SysctlRaw("vm.loadavg")
	if err != nil {
		return 0, err
	}
	// struct loadavg { fixpt_t ldavg[3]; long fscale; }
	var la struct {
		Ldavg  [3]uint32
		_      uint32
		Fscale int64
	}
	if err := binary.Read(bytes.NewReader(raw), binary.LittleEndian, &la); err != nil || la.Fscale == 0 {
		return 0, fmt.Errorf("vm.loadavg: %v", err)
	}
	return float64(la.Ldavg[0]) / float64(la.Fscale), nil
}

func systemFreeMemory() int64 {
	var n C.uint64_t
	if C.cv_free_mem(&n) != 0 {
		return 0
	}
	return int64(n)
}

func cpuTicks() (busy, total uint64, err error) {
	var b, t C.uint64_t
	if C.cv_cpu_ticks(&b, &t) != 0 {
		return 0, 0, fmt.Errorf("host_processor_info failed")
	}
	return uint64(b), uint64(t), nil
}
