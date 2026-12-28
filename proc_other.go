// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package cv

import (
	"errors"
	"os"
	"syscall"
	"time"
)

var errJobsUnsupported = errors.New("detached jobs are not supported on this platform")

func lockExclusive(*os.File) error            { return errJobsUnsupported }
func joinNoticeWaiters(*os.File) error        { return errJobsUnsupported }
func lastNoticeWaiter(*os.File) (bool, error) { return false, errJobsUnsupported }

func detachedProcAttr() *syscall.SysProcAttr { return nil }
func recipeProcAttr() *syscall.SysProcAttr   { return nil }
func pgidHasToken(pgid int, token string) bool {
	return false
}
func killVerifiedProcessGroup(pgid int, token string, grace time.Duration) error {
	return errJobsUnsupported
}
func pauseVerifiedProcessGroup(pgid int, token string) error  { return errJobsUnsupported }
func resumeVerifiedProcessGroup(pgid int, token string) error { return errJobsUnsupported }

// processGroupOf: process groups are not read on this platform.
func processGroupOf(pid int) int { return 0 }

func processBinary(pid int) string { return "" }
