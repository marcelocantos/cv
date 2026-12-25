// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"io/fs"
	"syscall"
	"time"
)

// inodeChange returns a file's inode and the time its inode last changed.
// Unlike the mtime, no program can set the change time back.
func inodeChange(info fs.FileInfo) (ino uint64, changed time.Time, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, time.Time{}, false
	}
	return st.Ino, time.Unix(st.Ctimespec.Unix()), true
}
