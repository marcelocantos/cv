// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"strings"
)

// ext4Magic is statfs's type for ext4 (and ext2 and ext3, which share it).
const ext4Magic = 0xEF53

// checkWorkspaceFS refuses a workspace that WSL keeps anywhere but ext4. A
// Windows drive (/mnt/c) has no real modes, links or change times, folds
// case, and is read by Windows programs.
func checkWorkspaceFS(dir, kernel string, fsType int64) error {
	if !strings.Contains(strings.ToLower(kernel), "microsoft") || fsType == ext4Magic {
		return nil
	}
	return fmt.Errorf("workspace %s is not on ext4: under WSL a runner's workspaces belong in the Linux file system, not under /mnt/c", dir)
}
