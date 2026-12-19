// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !linux && !(darwin && cgo)

package cv

import "time"

func treeCPU(int) (time.Duration, error) { return 0, errNoCPUReading }

func loadAverage() (float64, error) { return 0, errNoCPUReading }

func systemFreeMemory() int64 { return 0 }
