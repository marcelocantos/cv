// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"testing"
)

// The variables through which a job started by a test would reach
// beyond it: the caller's T3 thread, a webhook, a running daemon. These
// tests start real jobs, and on 2026-12-05 a test run from an agent's
// thread posted a notice into that thread for every job it started.
var outsideWorld = []string{
	"T3CODE_THREAD_ID",
	"T3CODE_CLI_PATH",
	"CV_WEBHOOK_URL",
	"CV_WEBHOOK_TOKEN",
	"CV_DAEMON_SOCKET",
}

func TestMain(m *testing.M) {
	for _, name := range outsideWorld {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "clearing %s: %v\n", name, err)
			os.Exit(1)
		}
	}
	os.Exit(m.Run())
}
