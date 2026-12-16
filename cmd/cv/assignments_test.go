// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
)

const configAssignments = `
common = -Wall
flags = $common
flags += -Wextra
number = $[shell echo evaluated >> count; echo 1]
another += $[shell echo appended >> count; echo 2]
config asan:
    flags += -fsanitize=address
!show:
    echo "$flags" > flags
`

func TestConfiguredAssignmentsRunOnceInOrder(t *testing.T) {
	dir := project(t, configAssignments)
	if out, err := runCV(dir, "show:asan").CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for file, want := range map[string]string{"flags": "-Wall -Wextra -fsanitize=address\n", "count": "evaluated\nappended\n"} {
		if data, err := os.ReadFile(filepath.Join(dir, file)); err != nil || string(data) != want {
			t.Errorf("%s: %q %v, want %q", file, data, err, want)
		}
	}
}
