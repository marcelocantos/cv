// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// requireWorkspaceFS checks the file system dir is, or would be, on.
func requireWorkspaceFS(dir string) error {
	kernel, err := os.ReadFile("/proc/sys/kernel/osrelease")
	if err != nil {
		return err
	}
	for at := dir; ; at = filepath.Dir(at) {
		var st syscall.Statfs_t
		err := syscall.Statfs(at, &st)
		if errors.Is(err, fs.ErrNotExist) && at != filepath.Dir(at) {
			continue
		}
		if err != nil {
			return err
		}
		return checkWorkspaceFS(dir, string(kernel), int64(st.Type))
	}
}
