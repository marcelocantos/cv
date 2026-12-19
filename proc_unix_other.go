// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build unix && !darwin && !linux

package cv

// Conservative fallback on Unix platforms without process inspection:
// never signal a process whose identity cannot be verified.
func processHasToken(pid int, token string) bool { return false }
func pgidMembers(pgid int) ([]int, error)        { return nil, nil }
func processBinary(pid int) string               { return "" }
