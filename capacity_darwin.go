// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build darwin

package cv

import "golang.org/x/sys/unix"

func systemTotalMemory() int64 {
	v, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0
	}
	return int64(v)
}

func systemFreeDisk() int64 {
	var st unix.Statfs_t
	if err := unix.Statfs("/", &st); err != nil {
		return 0
	}
	return int64(st.Bavail) * int64(st.Bsize)
}

func systemTotalDisk() int64 {
	var st unix.Statfs_t
	if err := unix.Statfs("/", &st); err != nil {
		return 0
	}
	return int64(st.Blocks) * int64(st.Bsize)
}
