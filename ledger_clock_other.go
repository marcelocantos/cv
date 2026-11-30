// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

//go:build !darwin && !linux

package cv

import "time"

// On platforms where cv does not know a clock that stops during sleep,
// leases are timed by the time of day. The cost is that a machine which
// sleeps for longer than a lease's term wakes to find every lease lapsed,
// and that setting the clock can lapse or extend them.
type systemClock struct{}

// The time of day does not start again at boot, so one boot id serves.
const wallClockBootID = "wall-clock"

func newSystemClock() (*systemClock, error) { return &systemClock{}, nil }

func (c *systemClock) Uptime() time.Duration { return time.Duration(time.Now().UnixNano()) }
func (c *systemClock) BootID() string        { return wallClockBootID }
func (c *systemClock) Wall() time.Time       { return time.Now() }
