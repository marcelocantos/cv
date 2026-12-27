// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"time"
)

// A job started with cv -d -wait is waited for by the cv that started it,
// so a notice while that cv waits would only cost its caller a turn
// (🎯T21). Its notice is registered held (NotifySpec.Held): claimNotice
// skips it while the hold is live. The waiting cv renews the hold, as a
// lease is renewed, and once it has reported the job's end it marks the
// notice collected.
//
// The job is detached, so it outlives that cv, and then its notice is
// sent. A cv stopped by a signal releases the hold and delivers the
// notice itself. One killed outright stops renewing, the hold lapses
// within leaseTTL, and the next sweep sends the notice. A later cv -wait
// in the target thread can take the hold again before delivery (🎯T51).

// NoticeHold is the waiting cv's hold on its job's notice. A nil
// *NoticeHold is valid and does nothing.
type NoticeHold struct {
	l      *Ledger
	jobID  string
	thread string
	dir    *os.File
	// doneOnly is set for a waiter in another thread than the notice's: it
	// may collect only the notice of a job that succeeded.
	doneOnly bool

	stop chan struct{}
	kept chan struct{}

	mu       sync.Mutex
	finished bool
}

// HoldNotice keeps job jobID's notice held, renewing the hold until
// Collect or Release. The hold itself was set when the notice was
// registered.
func HoldNotice(jobID string) (*NoticeHold, error) {
	return holdNotice(jobID, "")
}

// HoldThreadNotice holds a pending T3 notice addressed to thread, or to a
// coordinator (coordinators.go) that thread waits on behalf of. A delivery
// already in progress belongs to its sender.
func HoldThreadNotice(jobID, thread string) (*NoticeHold, error) {
	if thread == "" {
		return nil, nil
	}
	list := coordinators()
	if len(list) == 0 {
		return holdNotice(jobID, thread)
	}
	target, err := noticeTarget(jobID)
	if err != nil || target == thread || !slices.Contains(list, target) {
		return holdNotice(jobID, thread)
	}
	h, err := holdNotice(jobID, target)
	if err != nil {
		// Another thread's notice is no reason for this wait to fail: it
		// is sent, as if nobody waited.
		return nil, nil
	}
	if h != nil {
		h.doneOnly = true
	}
	return h, nil
}

// noticeTarget is the T3 thread job jobID's pending notice is for, or "".
func noticeTarget(jobID string) (target string, err error) {
	l, err := OpenLedger("")
	if err != nil {
		return "", err
	}
	defer l.Close()
	err = l.db.QueryRow(`SELECT target FROM job_notify WHERE job_id = ? AND kind = ? AND sent_at IS NULL`, jobID, NotifyT3).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return target, err
}

// Ended gives a coordinator's notice back as soon as its job is known not to
// have succeeded, before the waiter reports anything: a report that blocks
// must not hold up another thread's news of a failure.
func (h *NoticeHold) Ended(state JobState) {
	if h != nil && h.doneOnly && state != JobDone {
		h.Release()
	}
}

func holdNotice(jobID, thread string) (*NoticeHold, error) {
	path, err := jobDir(jobID)
	if err != nil {
		return nil, err
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	l, err := OpenLedger("")
	if err != nil {
		dir.Close()
		return nil, err
	}
	// Waiters share the notice's existing renewable hold. A shared lock
	// lets a departing waiter tell whether it is the last one, even if a
	// peer was killed. Take it under the same SQLite write transaction
	// as the hold so acquisition and release cannot cross.
	var held bool
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		now, boot := l.uptimeMS(), l.clock.BootID()
		res, err := tx.Exec(`
			UPDATE job_notify SET held_boot_id = ?, held_up_ms = ?
			WHERE job_id = ? AND kind = ? AND sent_at IS NULL
			  AND (claim_boot_id <> ? OR claim_up_ms <= ?)
			  AND ((? <> '' AND target = ?) OR (? = '' AND held_boot_id <> ''))`,
			boot, now+leaseTTL.Milliseconds(), jobID, NotifyT3, boot, now, thread, thread, thread)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		held = n == 1
		if err != nil || !held {
			return err
		}
		return joinNoticeWaiters(dir)
	})
	if err != nil || !held {
		dir.Close()
		l.Close()
		return nil, err
	}
	h := &NoticeHold{l: l, jobID: jobID, thread: thread, dir: dir, stop: make(chan struct{}), kept: make(chan struct{})}
	go h.keep(l.clock.Uptime() + leaseTTL)
	return h, nil
}

// keep renews the hold until it is stopped or the hold is gone. A hold
// that lapses lets the notice go out, which is the safe direction, so a
// failure here is not reported.
func (h *NoticeHold) keep(expires time.Duration) {
	defer close(h.kept)
	for {
		select {
		case <-h.stop:
			return
		case <-time.After(h.l.jittered(leaseRenewAfter)):
		}
		held, next, err := h.l.renewNoticeHold(h.jobID, expires)
		if err != nil || !held {
			return
		}
		expires = next
	}
}

// renewNoticeHold pushes the hold on jobID's notice a full term ahead and
// reports whether it is still held. A notice not yet registered (the job
// is still being launched) counts as held: its registration sets the
// first term. Like Renew, it retries every kind of failure until
// deadline, the hold's current expiry.
func (l *Ledger) renewNoticeHold(jobID string, deadline time.Duration) (held bool, expires time.Duration, err error) {
	retryAll := func(error) bool { return true }
	err = l.withBackoff(deadline, retryAll, func() error {
		tx, err := l.db.Begin()
		if err != nil {
			return err
		}
		defer tx.Rollback() // a no-op once committed
		now := l.uptimeMS()
		next := now + leaseTTL.Milliseconds()
		res, err := tx.Exec(`
			UPDATE job_notify SET held_up_ms = ?
			WHERE job_id = ? AND sent_at IS NULL AND held_boot_id = ? AND held_up_ms > ?`,
			next, jobID, l.clock.BootID(), now)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n == 0 {
			var registered int
			if err := tx.QueryRow(`SELECT COUNT(*) FROM job_notify WHERE job_id = ?`, jobID).Scan(&registered); err != nil {
				return err
			}
			n = int64(1 - registered)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		held, expires = n == 1, time.Duration(next)*time.Millisecond
		return nil
	})
	if err != nil {
		return false, 0, fmt.Errorf("ledger: renewing the hold on job %s's notice: %w", jobID, err)
	}
	return held, expires, nil
}

// finish stops the renewal, once. It reports false if the hold was
// already finished.
func (h *NoticeHold) finish() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.finished {
		return false
	}
	h.finished = true
	close(h.stop)
	<-h.kept
	return true
}

// Collect records that the waiting cv has reported the job's end, in
// state. Call it only after the report is written. The notice is marked
// collected instead of being sent, unless it has already gone out or a
// delivery has claimed it.
func (h *NoticeHold) Collect(state JobState) error {
	return h.collect(state, 0)
}

// CollectResult collects only the attempt the caller reported. A resume
// may already have moved the pending notice to a new lease.
func (h *NoticeHold) CollectResult(st *JobStatus) error {
	if h == nil {
		return nil
	}
	if st.ID != h.jobID || st.State == JobRunning || st.LeaseID == 0 {
		h.Release()
		return fmt.Errorf("no final result for job %s", h.jobID)
	}
	return h.collect(st.State, st.LeaseID)
}

func (h *NoticeHold) collect(state JobState, leaseID int64) error {
	h.Ended(state)
	if h == nil || !h.finish() {
		return nil
	}
	defer h.l.Close()
	defer h.dir.Close()
	collected, err := h.l.collectNotice(h.jobID, state, os.Getpid(), leaseID, h.thread)
	if err == nil && !collected {
		// A resumed attempt still needs its notice. Give it back now,
		// even on a machine with no daemon to sweep lapsed holds.
		h.giveBack()
	}
	return err
}

func (l *Ledger) collectNotice(jobID string, state JobState, pid int, leaseID int64, thread string) (bool, error) {
	var collected bool
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		res, err := tx.Exec(`
			UPDATE job_notify
			SET sent_at = ?, sent_state = ?, collected_by = ?, last_error = '', token = '',
			    held_up_ms = 0, held_boot_id = '', claim_up_ms = 0, claim_boot_id = ''
			WHERE job_id = ? AND kind = ? AND sent_at IS NULL AND held_boot_id <> ''
			  AND (? = 0 OR lease_id = ?) AND (? = '' OR target = ?)
			  AND (claim_boot_id <> ? OR claim_up_ms <= ?)`,
			l.wallText(), string(state), pid, jobID, NotifyT3, leaseID, leaseID, thread, thread, l.clock.BootID(), l.uptimeMS())
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		collected = n == 1
		return err
	})
	if err != nil {
		return false, fmt.Errorf("ledger: collecting job %s's notice: %w", jobID, err)
	}
	return collected, nil
}

// Release gives the notice back without collecting it, and delivers it
// if the job has already ended.
func (h *NoticeHold) Release() {
	if h == nil || !h.finish() {
		return
	}
	defer h.l.Close()
	defer h.dir.Close()
	h.giveBack()
}

func (h *NoticeHold) giveBack() {
	// A failure leaves the hold to expire, as for a killed waiter.
	_ = h.l.write(h.l.patience(), func(tx *sql.Tx) error {
		last, err := lastNoticeWaiter(h.dir)
		if err != nil || !last {
			return err
		}
		_, err = tx.Exec(`UPDATE job_notify SET held_up_ms = 0, held_boot_id = '' WHERE job_id = ? AND sent_at IS NULL`, h.jobID)
		return err
	})
	h.l.DeliverJobNotice(h.jobID)
}
