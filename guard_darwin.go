// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"os/exec"
	"syscall"
)

// insideSandbox reports whether this process is inside a sandbox that
// denies writes. No variable is consulted, so a sandboxed process
// cannot say otherwise.
//
// Two questions are put to the kernel, and either answer is enough.
// First, a file is created where no user can: the kernel answers EPERM
// for a sandbox that denies the write and EACCES otherwise, and nothing
// is created either way. That is the cheap one, and it misses a sandbox
// that happens to allow writes there. So second, a sandbox that allows
// everything is applied to a program that does nothing. Inside a
// sandbox that denies any file write, macOS refuses to apply another
// (seen on macOS 26 with a rule denying one folder that does not
// exist, and with writes denied everywhere but where the first probe
// writes); inside one that denies no write (allow everything, or deny
// only the network) it applies, and such a sandbox is no write guard
// to keep. A probe that cannot be run counts as inside.
func insideSandbox() bool {
	fd, err := syscall.Open("/var/db/.cv-sandbox-probe", syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, 0o600)
	if err == nil {
		// Only root gets here.
		syscall.Close(fd)
		syscall.Unlink("/var/db/.cv-sandbox-probe")
	} else if errors.Is(err, syscall.EPERM) {
		return true
	}
	return exec.Command("/usr/bin/sandbox-exec", "-p", "(version 1)(allow default)", "/usr/bin/true").Run() != nil
}
