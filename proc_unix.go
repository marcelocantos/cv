// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cv

import (
	"errors"
	"os"
	"syscall"
	"time"
)

// Waiters share the lock on the job directory. Upgrade without blocking
// to find out whether this is the last waiter. Both operations run inside
// a ledger write transaction, so concurrent departures are serialized.
func joinNoticeWaiters(dir *os.File) error {
	return syscall.Flock(int(dir.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
}

func lastNoticeWaiter(dir *os.File) (bool, error) {
	fd := int(dir.Fd())
	err := syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
	// Drop either lock before the transaction lets the next waiter in.
	if unlockErr := syscall.Flock(fd, syscall.LOCK_UN); unlockErr != nil {
		return false, unlockErr
	}
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return false, nil
	}
	return err == nil, err
}

// detachedProcAttr puts a detached job in a new session: no controlling
// terminal, and a process group of its own that the caller's signals do
// not reach.
func detachedProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setsid: true}
}

// recipeProcAttr puts a pool recipe in its own process group so losing
// its lease (or a later holder taking over a lapsed exclusive slot) can
// stop that recipe without touching unrelated recipes or cv itself.
func recipeProcAttr() *syscall.SysProcAttr {
	return &syscall.SysProcAttr{Setpgid: true}
}

// pgidHasToken reports whether any live process in process group pgid
// carries token in its command line or environment. It refuses PID <= 1
// and this process's own group.
func pgidHasToken(pgid int, token string) bool {
	if pgid <= 1 || token == "" {
		return false
	}
	if pgid == syscall.Getpgrp() {
		return false
	}
	if processHasToken(pgid, token) {
		return true
	}
	members, err := pgidMembers(pgid)
	if err != nil {
		return false
	}
	for _, pid := range members {
		if pid != pgid && processHasToken(pid, token) {
			return true
		}
	}
	return false
}

// killVerifiedProcessGroup terminates process group pgid only if a live
// process in that group still carries token in its command line or
// environment. If the group has already exited or its PID/PGID was
// reused by an unrelated process, nothing is signalled.
func killVerifiedProcessGroup(pgid int, token string, grace time.Duration) error {
	if !pgidHasToken(pgid, token) {
		return nil
	}
	if err := signalGroup(pgid, syscall.SIGTERM); err != nil {
		return err
	}
	deadline := time.Now().Add(grace)
	for {
		if !pgidHasToken(pgid, token) {
			return nil
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	if !pgidHasToken(pgid, token) {
		return nil
	}
	if err := signalGroup(pgid, syscall.SIGKILL); err != nil {
		return err
	}
	killDeadline := time.Now().Add(2 * time.Second)
	for pgidHasToken(pgid, token) && time.Now().Before(killDeadline) {
		time.Sleep(20 * time.Millisecond)
	}
	return nil
}

func signalGroup(pgid int, sig syscall.Signal) error {
	err := syscall.Kill(-pgid, sig)
	if errors.Is(err, syscall.ESRCH) {
		return nil
	}
	return err
}

// pauseVerifiedProcessGroup sends SIGSTOP to process group pgid only if a
// live process in that group still carries token.
func pauseVerifiedProcessGroup(pgid int, token string) error {
	if !pgidHasToken(pgid, token) {
		return nil
	}
	return signalGroup(pgid, syscall.SIGSTOP)
}

// resumeVerifiedProcessGroup sends SIGCONT to process group pgid only if a
// live process in that group still carries token.
func resumeVerifiedProcessGroup(pgid int, token string) error {
	if !pgidHasToken(pgid, token) {
		return nil
	}
	return signalGroup(pgid, syscall.SIGCONT)
}

// processGroupOf returns pid's process group, or 0 when it cannot be read.
func processGroupOf(pid int) int {
	pgid, err := syscall.Getpgid(pid)
	if err != nil {
		return 0
	}
	return pgid
}
