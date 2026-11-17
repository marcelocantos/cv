// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"errors"
	"os"
	"syscall"
)

// tryLockFile takes an exclusive lock on f without waiting. It reports
// false when another open file already holds it.
func tryLockFile(f *os.File) (bool, error) {
	err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// waitLockFile blocks until no other open file holds the lock on f.
func waitLockFile(f *os.File) error {
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH)
		if !errors.Is(err, syscall.EINTR) {
			return err
		}
	}
}

// detachedProcAttr puts the job in a new session: no controlling terminal,
// and a process group of its own that the caller's signals do not reach.
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

// keepLockPrivate stops fd from being inherited by processes this one runs.
func keepLockPrivate(fd int) {
	syscall.CloseOnExec(fd)
}

// signalJobGroup signals the process group led by pid: SIGTERM, or SIGKILL
// when kill is set. A group that has already gone is not an error.
func signalJobGroup(pid int, kill bool) error {
	sig := syscall.SIGTERM
	if kill {
		sig = syscall.SIGKILL
	}
	err := syscall.Kill(-pid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}
