// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"testing"
	"time"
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
	// Recorded as a job's origin. A test that wants one sets it, so the
	// session or cv job running the suite does not show up in its jobs.
	"CLAUDE_CODE_SESSION_ID",
	"CODEX_THREAD_ID",
	"CV_JOB_ID",
	// A job the suite submits is guarded only where a test asks.
	"CV_GUARDED",
	"CV_GUARD_SHELL",
}

// testWaitLimit bounds a wait for something that should happen, so that a
// hang fails with a message. It is far longer than any such wait takes: a
// tighter bound fails on a loaded machine and proves nothing more.
const testWaitLimit = 2 * time.Minute

// guardStateEnv makes this test binary print what the kernel says about
// the sandbox it was started in, and nothing else (guard_mark_test.go).
const guardStateEnv = "CV_TEST_GUARD_STATE"

func TestMain(m *testing.M) {
	if os.Getenv(guardStateEnv) != "" {
		fmt.Println(guardStateName(kernelGuardState()))
		os.Exit(0)
	}
	for _, name := range outsideWorld {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "clearing %s: %v\n", name, err)
			os.Exit(1)
		}
	}
	// No test reaches the machine's own ledger and registry: a test that
	// sets no state home of its own gets this one, which is thrown away.
	// The ledger's schema is migrated by whoever opens it, and a ledger
	// migrated by a cv under test cannot be read by the cv that is
	// installed.
	state, err := os.MkdirTemp("", "cv-test-state")
	if err != nil {
		fmt.Fprintf(os.Stderr, "making a state home for the tests: %v\n", err)
		os.Exit(1)
	}
	os.Setenv("CV_STATE_HOME", state)
	code := m.Run()
	os.RemoveAll(state)
	os.Exit(code)
}
