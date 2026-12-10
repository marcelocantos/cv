// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin

package cv

// Only macOS throttles a launchd agent's children by default; elsewhere
// a job's priority is not reported.
const foregroundPriority = 0

func processPriority(pid int) (int, bool) { return 0, false }
