// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package cv

func systemTotalMemory() int64 { return 0 }

func systemFreeMemory() int64 { return 0 }

func systemFreeDisk() int64 { return 0 }
