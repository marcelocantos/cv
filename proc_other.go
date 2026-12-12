// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package cv

import (
	"errors"
	"syscall"
	"time"
)

var errJobsUnsupported = errors.New("detached jobs are not supported on this platform")

func childCPUTime() (time.Duration, bool)    { return 0, false }
func tryLockFile(string) (func(), bool)      { return func() {}, true }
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
