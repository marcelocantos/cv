// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"fmt"
	"os"
	"sync"
	"time"
)

// A cv -wait run from the T3 thread that a job will notify reports the
// job's end to that thread itself, so the notice would only cost the
// thread a turn (🎯T20). Such a waiter registers in the ledger's
// job_waiter table while it waits, renewing the registration as a lease
// is renewed. While the registration is live, claimNotice holds that
// thread's notice back. Once the waiter has reported the job's end, it
// marks the notice collected.
//
// The notice is never lost. A waiter that stops without reporting (an
// error, or a signal from `timeout`) ends its registration and delivers
// the notice itself. A waiter killed outright stops renewing, its
// registration lapses within leaseTTL, and the next sweep sends the
// notice. A waiter from another thread, or none, registers nothing.

// A waiter registration counts while it has not ended, was written in
// this boot, and its expiry is still ahead. Bound values: boot id,
// uptime now. The table is aliased w.
const waiterCounts = `w.ended_at IS NULL AND w.boot_id = ? AND w.expires_up_ms > ?`

// JobWaiter is a live registration of a cv -wait for one job, from one
// T3 thread. A nil *JobWaiter is valid and does nothing.
type JobWaiter struct {
	l      *Ledger
	id     int64
	jobID  string
	thread string

	stop chan struct{}
	kept chan struct{}

	mu       sync.Mutex
	finished bool
}

// AttendJob registers the calling process as waiting for jobID from T3
// thread, and keeps the registration live until Collect or Leave. It
// returns nil when thread is empty: only the thread a notice goes to
// can collect it.
func AttendJob(jobID, thread string) (*JobWaiter, error) {
	if thread == "" {
		return nil, nil
	}
	l, err := OpenLedger("")
	if err != nil {
		return nil, err
	}
	w, err := l.attendJob(jobID, thread)
	if err != nil {
		l.Close()
		return nil, err
	}
	w.stop, w.kept = make(chan struct{}), make(chan struct{})
	go w.keep(l.clock.Uptime() + leaseTTL)
	return w, nil
}

// attendJob writes the registration. It does not keep it live.
func (l *Ledger) attendJob(jobID, thread string) (*JobWaiter, error) {
	var id int64
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		res, err := tx.Exec(`
			INSERT INTO job_waiter (job_id, thread, pid, boot_id, expires_up_ms, started_at)
			VALUES (?, ?, ?, ?, ?, ?)`,
			jobID, thread, os.Getpid(), l.clock.BootID(), now+leaseTTL.Milliseconds(), l.wallText())
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return nil, fmt.Errorf("ledger: registering a wait for job %s: %w", jobID, err)
	}
	return &JobWaiter{l: l, id: id, jobID: jobID, thread: thread}, nil
}

// keep renews the registration until it is stopped or cannot be renewed.
// A registration that lapses lets the notice go out, which is the safe
// direction, so a failure here is not reported.
func (w *JobWaiter) keep(expires time.Duration) {
	defer close(w.kept)
	for {
		select {
		case <-w.stop:
			return
		case <-time.After(w.l.jittered(leaseRenewAfter)):
		}
		held, next, err := w.l.renewWaiter(w.id, expires)
		if err != nil || !held {
			return
		}
		expires = next
	}
}

// renewWaiter pushes a live registration's expiry a full term ahead and
// reports whether it was still live. Like Renew, it retries every kind
// of failure until deadline, the registration's current expiry.
func (l *Ledger) renewWaiter(id int64, deadline time.Duration) (held bool, expires time.Duration, err error) {
	retryAll := func(error) bool { return true }
	err = l.withBackoff(deadline, retryAll, func() error {
		tx, err := l.db.Begin()
		if err != nil {
			return err
		}
		now := l.uptimeMS()
		next := now + leaseTTL.Milliseconds()
		res, err := tx.Exec(`UPDATE job_waiter SET expires_up_ms = ? WHERE id = ? AND ended_at IS NULL AND boot_id = ? AND expires_up_ms > ?`,
			next, id, l.clock.BootID(), now)
		if err != nil {
			_ = tx.Rollback() // abandoned; the update's error is the one to report
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		held, expires = n == 1, time.Duration(next)*time.Millisecond
		return nil
	})
	if err != nil {
		return false, 0, fmt.Errorf("ledger: renewing wait %d: %w", id, err)
	}
	return held, expires, nil
}

// finish stops the renewal, once. It reports false if the waiter was
// already finished.
func (w *JobWaiter) finish() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished {
		return false
	}
	w.finished = true
	if w.stop != nil {
		close(w.stop)
		<-w.kept
	}
	return true
}

// Collect records that the waiter has reported the job's end, in state,
// to its thread. Call it only after the report is written. The thread's
// notice is marked collected instead of being sent, unless it has
// already gone out or a delivery has claimed it, and the registration
// ends.
func (w *JobWaiter) Collect(state JobState) error {
	if w == nil || !w.finish() {
		return nil
	}
	defer w.l.Close()
	return w.l.collectNotice(w.id, w.jobID, w.thread, state)
}

func (l *Ledger) collectNotice(waiterID int64, jobID, thread string, state JobState) error {
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()
		wall := l.wallText()
		if _, err := tx.Exec(`
			UPDATE job_notify
			SET sent_at = ?, sent_state = ?, collected_by = ?, last_error = '', token = '', claim_up_ms = 0, claim_boot_id = ''
			WHERE job_id = ? AND kind = ? AND target = ? AND sent_at IS NULL
			  AND (claim_boot_id <> ? OR claim_up_ms <= ?)`,
			wall, string(state), waiterID, jobID, NotifyT3, thread, boot, now); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE job_waiter SET ended_at = ? WHERE id = ? AND ended_at IS NULL`, wall, waiterID)
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: collecting job %s's notice: %w", jobID, err)
	}
	return nil
}

// Leave ends the registration without collecting the notice, and
// delivers the notice if the job has already ended.
func (w *JobWaiter) Leave() {
	if w == nil || !w.finish() {
		return
	}
	defer w.l.Close()
	_ = w.l.endWaiter(w.id)
	w.l.DeliverJobNotice(w.jobID)
}

func (l *Ledger) endWaiter(id int64) error {
	return l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE job_waiter SET ended_at = ? WHERE id = ? AND ended_at IS NULL`, l.wallText(), id)
		return err
	})
}
