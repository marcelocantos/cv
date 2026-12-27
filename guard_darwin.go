// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"errors"
	"syscall"
)

// kernelGuardState asks the kernel which sandbox this process is in. No
// variable is consulted, and macOS applies no second sandbox inside a
// first, so a process inside safesh's guard cannot get another answer.
//
//	probe            mark      this process is
//	EACCES, created  (unasked) in no sandbox that denies writes: not safesh's guard
//	EPERM            EACCES    inside safesh's guard
//	EPERM            EPERM     inside another sandbox
//
// Only two answers say "not safesh's guard": the probe not refused by a
// sandbox, and the mark refused by one. Every other answer, one cv does
// not expect included (a file left at either path, no descriptor to
// spare), counts as inside the guard: a job guarded that need not have
// been says so and can be submitted again, and a job that escaped the
// guard cannot be taken back.
func kernelGuardState() guardState {
	probe := tryCreate(guardProbePath)
	if probe == nil || errors.Is(probe, syscall.EACCES) {
		return noGuard
	}
	if errors.Is(tryCreate(guardMarkPath), syscall.EPERM) {
		return otherSandbox
	}
	return safeshGuard
}

// tryCreate tries to create the file at path and returns the kernel's
// refusal. Root is not refused where no sandbox is: the file is removed
// again, and the answer is nil.
func tryCreate(path string) error {
	fd, err := syscall.Open(path, syscall.O_WRONLY|syscall.O_CREAT|syscall.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	syscall.Close(fd)
	syscall.Unlink(path)
	return nil
}
