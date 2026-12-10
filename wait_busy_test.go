// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
)

// A wait outlasts a ledger that stays locked past its patience: the job's
// state is not known yet, so the wait goes on instead of failing with
// "database is locked" (seen at a load average of 700).
func TestAWaitTreatsABusyLedgerAsStillRunning(t *testing.T) {
	clock := newFakeClock()
	path := filepath.Join(t.TempDir(), "ledger.db")
	l, err := openLedger(path, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	l.sleep = func(d time.Duration) { clock.up += d }

	other, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	conn, err := other.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(t.Context(), "BEGIN EXCLUSIVE"); err != nil {
		t.Fatal(err)
	}

	if _, err := jobIsRunningWithLedger(l, "1"); !isBusy(err) {
		t.Fatalf("jobIsRunningWithLedger on a locked ledger: %v, want a busy error (the test's premise)", err)
	}
	running, err := jobStillRunning(l, "1")
	if err != nil || !running {
		t.Fatalf("jobStillRunning on a locked ledger = %v, %v; want still running, no error", running, err)
	}

	if _, err := conn.ExecContext(t.Context(), "ROLLBACK"); err != nil {
		t.Fatal(err)
	}
	if running, err := jobStillRunning(l, "1"); err != nil || running {
		t.Fatalf("jobStillRunning once the lock is gone = %v, %v; want not running", running, err)
	}
}
