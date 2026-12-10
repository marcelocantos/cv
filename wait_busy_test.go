// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"os"
	"path/filepath"
	"sync"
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

// 🎯T25: a waiter for a pool slot keeps waiting through a ledger that
// stays locked past its patience, and takes the slot once it can.
func TestAPoolWaiterSurvivesALockedLedger(t *testing.T) {
	clock := newFakeClock()
	path := filepath.Join(t.TempDir(), "ledger.db")
	l, err := openLedger(path, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	var mu sync.Mutex
	l.sleep = func(d time.Duration) { mu.Lock(); clock.up += d; mu.Unlock(); time.Sleep(time.Millisecond) }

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
	go func() {
		time.Sleep(3 * time.Second) // past the waiter's patience: each try waits 50 ms on SQLite
		_, _ = conn.ExecContext(t.Context(), "ROLLBACK")
	}()

	lease, err := l.Acquire(&AcquireArgs{LeaseRequest: LeaseRequest{Pool: "default", Owner: "waiter"}, Size: 1})
	if err != nil {
		t.Fatalf("Acquire through a locked ledger: %v, want it to wait and then hold", err)
	}
	lease.Release()
}

// A wait does not end on "interrupted" while the job's worker is still
// alive: its lease lapsed in a stall and it will reclaim it (🎯T22).
func TestAWaitDoesNotEndWhileTheWorkerLives(t *testing.T) {
	l := testLedger(t, newFakeClock())
	token := filepath.Base(os.Args[0]) // in this process's command line
	if _, err := l.db.Exec(`
		INSERT INTO lease (pool, priority, state, owner, pid, token, boot_id, queued_up_ms, expires_up_ms, queued_at, admitted_at)
		VALUES ('job:7', 0, 'holding', 'job 7', ?, ?, 'boot-1', 0, 1, 'x', 'x')`, os.Getpid(), token); err != nil {
		t.Fatal(err)
	}
	if !jobWorkerAlive(l, "7") {
		t.Fatal("this test's own process, named by its token, does not count as alive")
	}
	if waitIsOver(l, "7", &JobStatus{State: JobInterrupted}) {
		t.Fatal("a wait ended on 'interrupted' while the job's worker was alive")
	}
	if waitIsOver(l, "7", &JobStatus{State: JobRunning}) {
		t.Fatal("a wait ended on 'running'")
	}
	if !waitIsOver(l, "7", &JobStatus{State: JobFailed}) {
		t.Fatal("a wait did not end on 'failed'")
	}
	if _, err := l.db.Exec(`UPDATE lease SET token = 'not-in-any-process' WHERE pool = 'job:7'`); err != nil {
		t.Fatal(err)
	}
	if !waitIsOver(l, "7", &JobStatus{State: JobInterrupted}) {
		t.Fatal("a wait did not end on 'interrupted' once the worker was gone")
	}
}
