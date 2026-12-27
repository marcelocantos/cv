// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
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
	if alive, err := jobWorkerAlive(l, "7"); err != nil || !alive {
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

// 🎯T28: a job whose lease lapsed in a stall while its worker lives on is
// not notified as interrupted; once the worker is gone, it is.
func TestAStalledJobIsNotNotifiedAsInterrupted(t *testing.T) {
	t3, record := fakeT3(t, 0, 0)
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	dir := filepath.Join(state, "jobs", "1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(dir, "job.json"), &Job{ID: "1", Args: []string{"build"}}); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	lease, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("1"), Owner: "test", JobID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	// The worker is this test process, named by a token in its command line.
	if err := l.SetProcess(lease, os.Getpid(), os.Getpid(), filepath.Base(os.Args[0])); err != nil {
		t.Fatal(err)
	}
	if err := l.RegisterJobNotice("1", lease, &NotifySpec{Kind: NotifyT3, Target: "thread-1", CLIPath: t3}); err != nil {
		t.Fatal(err)
	}
	if _, err := l.db.Exec(`UPDATE lease SET expires_up_ms = 0 WHERE id = ?`, lease); err != nil {
		t.Fatal(err)
	}
	l.SweepJobNotices()
	if n := sends(t, record); n != 0 {
		t.Fatalf("a stalled job with a live worker was notified %d times", n)
	}
	if _, err := l.db.Exec(`UPDATE lease SET token = 'not-in-any-process' WHERE id = ?`, lease); err != nil {
		t.Fatal(err)
	}
	l.SweepJobNotices()
	if n := sends(t, record); n != 1 {
		t.Fatalf("an interrupted job whose worker is gone was notified %d times, want 1", n)
	}
}

// 🎯T28: the status of a job whose lease lapsed while its worker lives is
// running, so nothing (a resume above all) treats it as interrupted.
func TestAStalledJobWithALiveWorkerIsRunning(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	dir := filepath.Join(state, "jobs", "1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(dir, "job.json"), &Job{ID: "1", Args: []string{"build"}}); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	lease, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("1"), Owner: "test", JobID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetProcess(lease, os.Getpid(), os.Getpid(), filepath.Base(os.Args[0])); err != nil {
		t.Fatal(err)
	}
	if _, err := l.db.Exec(`UPDATE lease SET expires_up_ms = 0 WHERE id = ?`, lease); err != nil {
		t.Fatal(err)
	}
	st, err := readJobStatusWithLedger(l, dir)
	if err != nil || st.State != JobRunning {
		t.Fatalf("stalled job with a live worker: state %v, %v; want running", st.State, err)
	}
	if _, err := l.db.Exec(`UPDATE lease SET token = 'not-in-any-process' WHERE id = ?`, lease); err != nil {
		t.Fatal(err)
	}
	if st, err := readJobStatusWithLedger(l, dir); err != nil || st.State != JobInterrupted {
		t.Fatalf("job whose worker is gone: state %v, %v; want interrupted", st.State, err)
	}
}

// 🎯T30: resuming a job whose lease lapsed while its runner lives is
// refused, rather than starting a second attempt that collides with it.
func TestResumingAStalledJobWithALiveRunnerIsRefused(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	dir := filepath.Join(state, "jobs", "1")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeJSONFile(filepath.Join(dir, "job.json"), &Job{ID: "1", Args: []string{"build"}}); err != nil {
		t.Fatal(err)
	}
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	lease, err := l.ClaimImmediate(&LeaseRequest{Pool: jobPool("1"), Owner: "test", JobID: "1"})
	if err != nil {
		t.Fatal(err)
	}
	if err := l.SetProcess(lease, os.Getpid(), os.Getpid(), filepath.Base(os.Args[0])); err != nil {
		t.Fatal(err)
	}
	if _, err := l.db.Exec(`UPDATE lease SET expires_up_ms = 0 WHERE id = ?`, lease); err != nil {
		t.Fatal(err)
	}
	if _, _, err := resumeJobProcess("/nonexistent/cv", "1", false, false); !errors.Is(err, errJobRunning) {
		t.Fatalf("resume of a stalled job with a live runner: %v, want errJobRunning", err)
	}
	if n, err := l.Launches(jobPool("1")); err != nil || n != 1 {
		t.Fatalf("launches = %d, %v; want the one original launch", n, err)
	}
}

// 🎯T31: a priority below a foreground run's is called out, with what to
// do about it; a normal one is not.
func TestAThrottledPriorityIsNamed(t *testing.T) {
	if foregroundPriority == 0 {
		t.Skip("this platform does not report priority")
	}
	if note := throttleNote(foregroundPriority); note != "" {
		t.Fatalf("foreground priority noted as %q", note)
	}
	note := throttleNote(20)
	if !strings.Contains(note, "20") || !strings.Contains(note, "ProcessType Interactive") {
		t.Fatalf("priority 20 noted as %q, want the priority and the fix", note)
	}
	if pri, ok := processPriority(os.Getpid()); !ok || pri <= 0 {
		t.Fatalf("processPriority(self) = %d, %v", pri, ok)
	}
}
