// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package cv

// kernelGuardState is macOS only: the guard shell's kernel guard is
// seatbelt. Elsewhere a job is guarded only when asked (GuardedEnv).
func kernelGuardState() guardState { return noGuard }
