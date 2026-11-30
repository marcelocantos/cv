// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"time"

	"golang.org/x/sys/unix"
)

type systemClock struct{ bootID string }

func newSystemClock() (*systemClock, error) {
	// A fresh UUID at every boot.
	id, err := unix.Sysctl("kern.bootsessionuuid")
	if err != nil || id == "" {
		return nil, fmt.Errorf("reading the boot id: %w", err)
	}
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &ts); err != nil {
		return nil, fmt.Errorf("reading the uptime clock: %w", err)
	}
	return &systemClock{bootID: id}, nil
}

// Uptime reads CLOCK_UPTIME_RAW, which on macOS stops while the machine
// sleeps. (CLOCK_MONOTONIC here keeps counting through sleep.)
func (c *systemClock) Uptime() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_UPTIME_RAW, &ts); err != nil {
		// newSystemClock read this clock successfully; it does not
		// stop working in a running process.
		panic("cv: uptime clock: " + err.Error())
	}
	return time.Duration(ts.Nano())
}

func (c *systemClock) BootID() string  { return c.bootID }
func (c *systemClock) Wall() time.Time { return time.Now() }
