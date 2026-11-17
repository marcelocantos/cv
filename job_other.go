// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package cv

import (
	"errors"
	"os"
	"syscall"
)

var errJobsUnsupported = errors.New("detached jobs are not supported on this platform")

func tryLockFile(f *os.File) (bool, error)    { return false, errJobsUnsupported }
func waitLockFile(f *os.File) error           { return errJobsUnsupported }
func detachedProcAttr() *syscall.SysProcAttr  { return nil }
func keepLockPrivate(fd int)                  {}
func signalJobGroup(pid int, kill bool) error { return errJobsUnsupported }
