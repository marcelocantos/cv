// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"syscall"
)

// insideSandbox reports whether this process is inside a sandbox that
// denies writes, by trying to create a file where no user can: the
// kernel answers EPERM for a sandbox and EACCES otherwise. Nothing is
// created either way. No variable is consulted, so a sandboxed process
// cannot say otherwise.
func insideSandbox() bool {
	fd, err := syscall.Open("/var/db/.cv-sandbox-probe", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, 0o600)
	if err == nil {
		// Only root gets here.
		syscall.Close(fd)
		syscall.Unlink("/var/db/.cv-sandbox-probe")
		return false
	}
	return errors.Is(err, syscall.EPERM)
}
