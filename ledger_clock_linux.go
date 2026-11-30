// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// The kernel's random id for this boot.
const linuxBootIDFile = "/proc/sys/kernel/random/boot_id"

type systemClock struct{ bootID string }

func newSystemClock() (*systemClock, error) {
	data, err := os.ReadFile(linuxBootIDFile)
	if err != nil {
		return nil, fmt.Errorf("reading the boot id: %w", err)
	}
	id := strings.TrimSpace(string(data))
	if id == "" {
		return nil, fmt.Errorf("reading the boot id: %s is empty", linuxBootIDFile)
	}
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return nil, fmt.Errorf("reading the uptime clock: %w", err)
	}
	return &systemClock{bootID: id}, nil
}

// Uptime reads CLOCK_MONOTONIC, which on Linux stops while the machine is
// suspended. (CLOCK_BOOTTIME is the one that keeps counting.)
func (c *systemClock) Uptime() time.Duration {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		// newSystemClock read this clock successfully; it does not
		// stop working in a running process.
		panic("cv: uptime clock: " + err.Error())
	}
	return time.Duration(ts.Nano())
}

func (c *systemClock) BootID() string  { return c.bootID }
func (c *systemClock) Wall() time.Time { return time.Now() }
