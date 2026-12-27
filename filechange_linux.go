// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// inodeChange returns a file's inode and the time its inode last changed.
// Unlike the mtime, no program can set the change time back.
func inodeChange(info fs.FileInfo) (id fileID, changed time.Time, ok bool) {
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fileID{}, time.Time{}, false
	}
	return fileID{uint64(st.Dev), st.Ino}, time.Unix(st.Ctim.Unix()), true
}

func directoryBirth(root *os.Root) (int64, error) {
	f, err := root.Open(".")
	if err != nil {
		return 0, err
	}
	defer f.Close()
	var st unix.Statx_t
	err = unix.Statx(int(f.Fd()), "", unix.AT_EMPTY_PATH, unix.STATX_BTIME, &st)
	if errors.Is(err, unix.ENOSYS) || (err == nil && st.Mask&unix.STATX_BTIME == 0) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return time.Unix(st.Btime.Sec, int64(st.Btime.Nsec)).UnixNano(), nil
}
