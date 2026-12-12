// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"fmt"
	"os"
	"path/filepath"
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
	// Recorded as a job's origin. A test that wants one sets it, so the
	// session or cv job running the suite does not show up in its jobs.
	"CLAUDE_CODE_SESSION_ID",
	"CODEX_THREAD_ID",
	"CV_JOB_ID",
}

func TestMain(m *testing.M) {
	for _, name := range outsideWorld {
		if err := os.Unsetenv(name); err != nil {
			fmt.Fprintf(os.Stderr, "clearing %s: %v\n", name, err)
			os.Exit(1)
		}
	}
	cleanup, err := isolateAdmission()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// roomyAdmission is a budget that binds, but loosely: 32 cores, and jobs of
// no known cost taken for a quarter of a core, at most a thousand at once.
// The jobs of tests about something else go through admission, and the
// tests of admission write their own.
const roomyAdmission = "cores: 32\ndefault_cores: 0.25\nunknown_jobs: 1000\n"

// isolateAdmission points every cv the suite starts at a config directory
// holding roomyAdmission, and at a loadmon address nothing answers, so a
// loadmon running on this machine decides nothing in a test.
func isolateAdmission() (cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "cv-config-")
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "admission.yaml"), []byte(roomyAdmission), 0o644); err != nil {
		return nil, err
	}
	if err := os.Setenv("CV_CONFIG_HOME", dir); err != nil {
		return nil, err
	}
	if err := os.Setenv("CV_LOADMON_URL", "http://127.0.0.1:1"); err != nil {
		return nil, err
	}
	return func() { os.RemoveAll(dir) }, nil
}
