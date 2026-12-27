// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"io/fs"
	"os"
	"syscall"
	"time"
)

// inodeChange returns a file's inode and the time its inode last changed.
// Unlike the mtime, no program can set the change time back.
func inodeChange(info fs.FileInfo) (id fileID, changed time.Time, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, time.Time{}, false
	}
	return fileID{uint64(st.Dev), st.Ino}, time.Unix(st.Ctimespec.Unix()), true
}

func directoryBirth(root *os.Root) (int64, error) {
	info, err := root.Stat(".")
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || st == nil {
		return 0, nil
	}
	return st.Birthtimespec.Nano(), nil
}
