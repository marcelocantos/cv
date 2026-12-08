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
// ID does not touch the hold.

// NoticeHold is the waiting cv's hold on its job's notice. A nil
// *NoticeHold is valid and does nothing.
type NoticeHold struct {
	l     *Ledger
	jobID string

	stop chan struct{}
	kept chan struct{}

	mu       sync.Mutex
	finished bool
}

// HoldNotice keeps job jobID's notice held, renewing the hold until
// Collect or Release. The hold itself was set when the notice was
// registered.
func HoldNotice(jobID string) (*NoticeHold, error) {
	l, err := OpenLedger("")
	if err != nil {
		return nil, err
	}
	h := &NoticeHold{l: l, jobID: jobID, stop: make(chan struct{}), kept: make(chan struct{})}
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
	if h == nil || !h.finish() {
		return nil
	}
	defer h.l.Close()
	return h.l.collectNotice(h.jobID, state, os.Getpid())
}

func (l *Ledger) collectNotice(jobID string, state JobState, pid int) error {
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`
			UPDATE job_notify
			SET sent_at = ?, sent_state = ?, collected_by = ?, last_error = '', token = '',
			    held_up_ms = 0, held_boot_id = '', claim_up_ms = 0, claim_boot_id = ''
			WHERE job_id = ? AND sent_at IS NULL AND held_boot_id <> ''
			  AND (claim_boot_id <> ? OR claim_up_ms <= ?)`,
			l.wallText(), string(state), pid, jobID, l.clock.BootID(), l.uptimeMS())
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: collecting job %s's notice: %w", jobID, err)
	}
	return nil
}

// Release gives the notice back without collecting it, and delivers it
// if the job has already ended.
func (h *NoticeHold) Release() {
	if h == nil || !h.finish() {
		return
	}
	defer h.l.Close()
	_ = h.l.releaseNoticeHold(h.jobID)
	h.l.DeliverJobNotice(h.jobID)
}

func (l *Ledger) releaseNoticeHold(jobID string) error {
	return l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE job_notify SET held_up_ms = 0, held_boot_id = '' WHERE job_id = ? AND sent_at IS NULL`, jobID)
		return err
	})
}
