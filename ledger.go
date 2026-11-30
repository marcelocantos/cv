// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// The ledger: one SQLite database per machine in which cv processes record
// what they are waiting for and what they hold.
//
// A claim on a shared resource is a lease: a row that is valid until its
// expiry and no longer. Its owner keeps it by coming back and pushing the
// expiry forward. Nothing else keeps count. There is no daemon and no
// cleanup: every reader works out for itself which rows are still valid,
// so an owner that dies simply stops being counted once its expiry passes.
//
// Rows are never deleted. A row that ended is marked with how it ended,
// and the table is the record of what held what, and when. A row with no
// end mark and a past expiry lapsed: its owner stopped turning up.
//
// SQLite's part is to decide who gets to say what. Admission is one write
// transaction, and SQLite runs write transactions one at a time, so of two
// processes that both want the last slot exactly one sees it free.

package cv

import (
	"database/sql"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

const (
	// How long a lease is valid after it is taken or renewed.
	leaseTTL = 30 * time.Second
	// How long after a successful renewal the owner starts trying to
	// renew again. This is not a schedule of windows: an owner that gets
	// there late renews at once, and the only deadline is the expiry. The
	// rest of the lease is slack for a loaded machine or a busy database.
	leaseRenewAfter = leaseTTL / 3

	// A busy database is retried after a random pause of up to a ceiling
	// that starts at backoffStart and doubles to backoffCap.
	backoffStart = 100 * time.Millisecond
	backoffCap   = 2 * time.Second
	// How long SQLite itself waits for a lock. Short, so the backoff
	// above governs the timing and the two do not stack.
	ledgerBusyTimeout = 50 * time.Millisecond
	// A retry that would otherwise wake at its deadline wakes this much
	// before it, so the last attempt can still finish in time.
	finalAttemptMargin = 2 * ledgerBusyTimeout
	// How long an operation with no lease behind it keeps retrying a busy
	// database before it gives up.
	ledgerPatience = leaseTTL

	// Regular intervals (renewal, polling) vary by this fraction either
	// way, so processes started together do not visit the database in
	// the same instant every cycle.
	scheduleJitter = 0.1

	// A waiter gains one level of priority for each interval it has
	// waited, so a stream of high-priority arrivals cannot hold a
	// low-priority waiter out for ever.
	agingInterval = time.Minute

	ledgerFileName      = "ledger.db"
	ledgerDriver        = "sqlite3" // github.com/mattn/go-sqlite3: SQLite itself, linked through cgo
	ledgerSchemaVersion = 1
)

// States of a lease that has not ended.
const (
	leaseWaiting = "waiting" // queued for a slot in its pool
	leaseHolding = "holding" // occupying a slot in its pool
)

// How a lease ended. A lease that lapsed needs no mark: nobody has to
// notice. An owner that comes back to find its lease lapsed records it.
const (
	endReleased = "released" // its owner gave it back
	endRevoked  = "revoked"  // taken away for higher-priority work
	endLapsed   = "lapsed"   // its owner returned after the expiry
)

// The schema enforces what must never happen, whoever writes the row:
// nothing is deleted, an ended lease does not change, and a holder does
// not go back to waiting.
const ledgerSchema = `
CREATE TABLE lease (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    pool          TEXT    NOT NULL CHECK (pool <> ''),
    priority      INTEGER NOT NULL,
    state         TEXT    NOT NULL CHECK (state IN ('waiting', 'holding')),
    owner         TEXT    NOT NULL,
    pid           INTEGER NOT NULL,
    boot_id       TEXT    NOT NULL CHECK (boot_id <> ''),
    queued_up_ms  INTEGER NOT NULL,
    expires_up_ms INTEGER NOT NULL,
    queued_at     TEXT    NOT NULL,
    admitted_at   TEXT,
    ended_at      TEXT,
    end_reason    TEXT    CHECK (end_reason IN ('released', 'revoked', 'lapsed')),
    CHECK ((ended_at IS NULL) = (end_reason IS NULL)),
    CHECK ((state = 'holding') = (admitted_at IS NOT NULL))
) STRICT;

CREATE INDEX lease_open ON lease (pool) WHERE ended_at IS NULL;

CREATE TRIGGER lease_never_deleted BEFORE DELETE ON lease
BEGIN
    SELECT RAISE(ABORT, 'lease rows are never deleted');
END;

CREATE TRIGGER lease_ended_is_final BEFORE UPDATE ON lease
WHEN old.ended_at IS NOT NULL
BEGIN
    SELECT RAISE(ABORT, 'an ended lease does not change');
END;

CREATE TRIGGER lease_holder_stays_holder BEFORE UPDATE ON lease
WHEN old.state = 'holding' AND new.state <> 'holding'
BEGIN
    SELECT RAISE(ABORT, 'a holder does not go back to waiting');
END;
`

// machineClock is what the ledger needs to know about time on this
// machine. Tests substitute their own.
type machineClock interface {
	// Uptime is how long this boot has been awake. It does not advance
	// while the machine sleeps, so sleep expires no lease.
	Uptime() time.Duration
	// BootID changes on every boot. Uptime starts again at each boot, so
	// an expiry only means something to the boot that wrote it.
	BootID() string
	// Wall is the time of day, recorded for people reading the history.
	// Nothing is decided by it.
	Wall() time.Time
}

// Ledger is this process's connection to the machine's ledger.
type Ledger struct {
	db    *sql.DB
	clock machineClock
	rand  func() float64      // uniform in [0, 1)
	sleep func(time.Duration) // how a retry or a waiter pauses
}

// LedgerFile returns the machine's ledger: ledger.db beside the jobs
// directory, under $CV_STATE_HOME, else $XDG_STATE_HOME/cv, else
// ~/.local/state/cv.
func LedgerFile() (string, error) {
	jobs, err := JobsHome()
	if err != nil {
		return "", err
	}
	return filepath.Join(filepath.Dir(jobs), ledgerFileName), nil
}

// OpenLedger opens the ledger at path, creating it if need be. An empty
// path means LedgerFile.
func OpenLedger(path string) (*Ledger, error) {
	clock, err := newSystemClock()
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	return openLedger(path, clock)
}

func openLedger(path string, clock machineClock) (*Ledger, error) {
	if path == "" {
		var err error
		if path, err = LedgerFile(); err != nil {
			return nil, err
		}
	}
	// The driver takes its settings after a '?', so a path containing one
	// would be cut short.
	if strings.Contains(path, "?") {
		return nil, fmt.Errorf("ledger: path %q contains '?'", path)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}

	// Every transaction begins as a write transaction (_txlock), because
	// each one decides something from what it reads and must not have
	// the ground move between the read and the write.
	dsn := fmt.Sprintf("%s?_txlock=immediate&_busy_timeout=%d&_journal_mode=WAL&_synchronous=NORMAL",
		path, ledgerBusyTimeout.Milliseconds())
	db, err := sql.Open(ledgerDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	// One connection: the recipes of one cv process take turns here, in
	// Go, rather than contending inside SQLite.
	db.SetMaxOpenConns(1)

	l := &Ledger{db: db, clock: clock, rand: rand.Float64, sleep: time.Sleep}
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		var version int
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		switch {
		case version == ledgerSchemaVersion:
			return nil
		case version > ledgerSchemaVersion:
			return fmt.Errorf("%s was written by a newer cv (schema %d, this cv knows %d)", path, version, ledgerSchemaVersion)
		}
		if _, err := tx.Exec(ledgerSchema); err != nil {
			return err
		}
		// PRAGMA takes no bound parameters; the value is a constant.
		_, err := tx.Exec(fmt.Sprintf("PRAGMA user_version = %d", ledgerSchemaVersion))
		return err
	})
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("ledger: %w", err)
	}
	return l, nil
}

// Close releases the connection. Leases this process holds are not ended
// by it; they lapse unless released first.
func (l *Ledger) Close() error {
	// Keeps the query planner's statistics fresh; a no-op when nothing
	// has changed enough to matter.
	_, _ = l.db.Exec("PRAGMA optimize")
	return l.db.Close()
}

// uptimeMS is the clock every expiry is written and read against.
func (l *Ledger) uptimeMS() int64 { return l.clock.Uptime().Milliseconds() }

func (l *Ledger) wallText() string { return l.clock.Wall().UTC().Format(time.RFC3339Nano) }

// patience is the deadline for an operation that has no lease behind it.
func (l *Ledger) patience() time.Duration { return l.clock.Uptime() + ledgerPatience }

// jittered returns d varied by scheduleJitter either way.
func (l *Ledger) jittered(d time.Duration) time.Duration {
	return d + time.Duration((2*l.rand()-1)*scheduleJitter*float64(d))
}

// isBusy reports whether err is SQLite saying another connection has the
// database locked, which is the one failure worth retrying as it stands.
func isBusy(err error) bool {
	var se sqlite3.Error
	if !errors.As(err, &se) {
		return false
	}
	// Code is the primary result code; the extended code, which says
	// which kind of busy, does not matter here.
	return se.Code == sqlite3.ErrBusy || se.Code == sqlite3.ErrLocked
}

// withBackoff runs op until it succeeds, fails in a way retry declines,
// or deadline (on the uptime clock) arrives. Between attempts it pauses
// for a random time up to a ceiling that doubles, and never past the
// deadline: the last pause is cut short so a final attempt lands inside.
func (l *Ledger) withBackoff(deadline time.Duration, retry func(error) bool, op func() error) error {
	ceiling := backoffStart
	for {
		err := op()
		if err == nil || !retry(err) {
			return err
		}
		left := deadline - l.clock.Uptime()
		if left <= finalAttemptMargin {
			return err
		}
		pause := time.Duration(l.rand() * float64(ceiling))
		if pause > left-finalAttemptMargin {
			pause = left - finalAttemptMargin
		}
		l.sleep(pause)
		if ceiling *= 2; ceiling > backoffCap {
			ceiling = backoffCap
		}
	}
}

// write runs fn in one write transaction, retrying while the database is
// busy. fn may run more than once and must not keep anything from a run
// that did not commit.
func (l *Ledger) write(deadline time.Duration, fn func(tx *sql.Tx) error) error {
	return l.withBackoff(deadline, isBusy, func() error {
		tx, err := l.db.Begin()
		if err != nil {
			return err
		}
		if err := fn(tx); err != nil {
			_ = tx.Rollback() // the transaction is being abandoned; fn's error is the one to report
			return err
		}
		return tx.Commit()
	})
}

// A lease counts while it has not ended, was written in this boot, and
// its expiry is still ahead. Each query below spells this out with the
// same three bound values: boot id, uptime now.
const leaseCounts = `ended_at IS NULL AND boot_id = ? AND expires_up_ms > ?`

// LeaseRequest describes a claim on a pool.
type LeaseRequest struct {
	Pool     string
	Priority int    // higher is admitted first
	Owner    string // who is asking, for people reading the ledger
}

// Enqueue joins the queue for a pool and returns the new lease's id. The
// lease starts as a waiter with a full term; TryAdmit turns it into a
// holder when its turn comes.
func (l *Ledger) Enqueue(req *LeaseRequest) (int64, error) {
	var id int64
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		res, err := tx.Exec(`
			INSERT INTO lease (pool, priority, state, owner, pid, boot_id, queued_up_ms, expires_up_ms, queued_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			req.Pool, req.Priority, leaseWaiting, req.Owner, os.Getpid(), l.clock.BootID(),
			now, now+leaseTTL.Milliseconds(), l.wallText())
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("ledger: joining pool %q: %w", req.Pool, err)
	}
	return id, nil
}

// Standing is where a lease stands after its owner has visited.
type Standing int

const (
	StandingWaiting Standing = iota // still queued
	StandingHolding                 // occupying a slot
	StandingLapsed                  // no longer counts; the owner must start again
)

// TryAdmit is a waiter's visit. In one transaction it looks at who holds
// the pool and who is queued, and takes a slot if the waiter is among the
// first of the queue that the free slots can take: highest priority
// first, earliest arrival among equals. A waiter that is not admitted has
// its lease renewed when that is due.
func (l *Ledger) TryAdmit(id int64, size int) (Standing, error) {
	var standing Standing
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()

		var pool, state string
		var expires int64
		err := tx.QueryRow(`SELECT pool, state, expires_up_ms FROM lease WHERE id = ? AND `+leaseCounts,
			id, boot, now).Scan(&pool, &state, &expires)
		if errors.Is(err, sql.ErrNoRows) {
			standing = StandingLapsed
			return nil
		}
		if err != nil {
			return err
		}
		if state == leaseHolding {
			standing = StandingHolding
			return nil
		}

		var holders int
		err = tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts,
			pool, leaseHolding, boot, now).Scan(&holders)
		if err != nil {
			return err
		}
		if free := size - holders; free > 0 {
			queue, err := queueOrder(tx, pool, boot, now)
			if err != nil {
				return err
			}
			for place, waiter := range queue {
				if place >= free {
					break
				}
				if waiter != id {
					continue
				}
				_, err := tx.Exec(`UPDATE lease SET state = ?, admitted_at = ?, expires_up_ms = ? WHERE id = ?`,
					leaseHolding, l.wallText(), now+leaseTTL.Milliseconds(), id)
				standing = StandingHolding
				return err
			}
		}

		standing = StandingWaiting
		if expires-now <= (leaseTTL - leaseRenewAfter).Milliseconds() {
			_, err = tx.Exec(`UPDATE lease SET expires_up_ms = ? WHERE id = ?`, now+leaseTTL.Milliseconds(), id)
		}
		return err
	})
	if err != nil {
		return 0, fmt.Errorf("ledger: lease %d: %w", id, err)
	}
	return standing, nil
}

// queueOrder returns the waiters of a pool in the order they are to be
// admitted. A waiter's standing in the queue is its priority plus one
// level for each agingInterval it has waited; arrival order (the row id)
// settles ties.
func queueOrder(tx *sql.Tx, pool, boot string, now int64) ([]int64, error) {
	rows, err := tx.Query(`SELECT id, priority, queued_up_ms FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts,
		pool, leaseWaiting, boot, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type waiter struct{ id, rank int64 }
	var waiters []waiter
	for rows.Next() {
		var id, priority, queued int64
		if err := rows.Scan(&id, &priority, &queued); err != nil {
			return nil, err
		}
		waiters = append(waiters, waiter{id, priority + (now-queued)/agingInterval.Milliseconds()})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	sort.Slice(waiters, func(i, j int) bool {
		if waiters[i].rank != waiters[j].rank {
			return waiters[i].rank > waiters[j].rank
		}
		return waiters[i].id < waiters[j].id
	})
	ids := make([]int64, len(waiters))
	for i, w := range waiters {
		ids[i] = w.id
	}
	return ids, nil
}

// Renew pushes a lease's expiry a full term ahead and reports whether the
// lease was still valid to renew. A lease whose expiry has passed stays
// lapsed: another process may already have counted its slot as free.
// deadline is the lease's current expiry on the uptime clock; every kind
// of failure is retried until then, because giving up early would lose a
// lease that a moment's trouble should not cost.
func (l *Ledger) Renew(id int64, deadline time.Duration) (held bool, expires time.Duration, err error) {
	retryAll := func(error) bool { return true }
	err = l.withBackoff(deadline, retryAll, func() error {
		tx, err := l.db.Begin()
		if err != nil {
			return err
		}
		now := l.uptimeMS()
		next := now + leaseTTL.Milliseconds()
		res, err := tx.Exec(`UPDATE lease SET expires_up_ms = ? WHERE id = ? AND `+leaseCounts,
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
		return false, 0, fmt.Errorf("ledger: renewing lease %d: %w", id, err)
	}
	return held, expires, nil
}

// End marks a lease as given back. A lease that had already lapsed is
// marked as lapsed instead, so the history says what happened. Ending a
// lease twice is harmless.
func (l *Ledger) End(id int64) error {
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		// Two statements, of which at most one matches: a lease that
		// still counts was released, one that does not had lapsed.
		now := l.uptimeMS()
		boot := l.clock.BootID()
		wall := l.wallText()
		if _, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND `+leaseCounts,
			wall, endReleased, id, boot, now); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`,
			wall, endLapsed, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: ending lease %d: %w", id, err)
	}
	return nil
}

// Holders returns the leases occupying slots in a pool, oldest first.
func (l *Ledger) Holders(pool string) ([]int64, error) {
	var ids []int64
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		ids = nil
		rows, err := tx.Query(`SELECT id FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts+` ORDER BY id`,
			pool, leaseHolding, l.clock.BootID(), l.uptimeMS())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			if err := rows.Scan(&id); err != nil {
				return err
			}
			ids = append(ids, id)
		}
		return rows.Err()
	})
	return ids, err
}

// Queue returns the waiters of a pool in the order they are to be
// admitted.
func (l *Ledger) Queue(pool string) ([]int64, error) {
	var ids []int64
	err := l.write(l.patience(), func(tx *sql.Tx) (err error) {
		ids, err = queueOrder(tx, pool, l.clock.BootID(), l.uptimeMS())
		return err
	})
	return ids, err
}

// Lease is a slot this process holds. A goroutine keeps it renewed until
// Release.
type Lease struct {
	ledger *Ledger
	id     int64
	lost   chan struct{} // closed if the lease lapsed while held
	stop   chan struct{} // closed by Release
	kept   chan struct{} // closed when the renewing goroutine has ended
}

// AcquireArgs describes a slot to wait for.
type AcquireArgs struct {
	LeaseRequest
	Size    int    // how many holders the pool admits at once
	Waiting func() // called once, and only if no slot was free at first
}

// Acquire waits for a slot in a pool and returns it held. It polls: the
// database has no way to wake a waiter in another process.
func (l *Ledger) Acquire(args *AcquireArgs) (*Lease, error) {
	id, err := l.Enqueue(&args.LeaseRequest)
	if err != nil {
		return nil, err
	}
	for announced := false; ; {
		standing, err := l.TryAdmit(id, args.Size)
		if err != nil {
			return nil, err
		}
		switch standing {
		case StandingHolding:
			lease := &Lease{
				ledger: l,
				id:     id,
				lost:   make(chan struct{}),
				stop:   make(chan struct{}),
				kept:   make(chan struct{}),
			}
			// TryAdmit set the expiry a full term from a moment ago;
			// taking it from now errs towards a late deadline by less
			// than the margin every retry already leaves.
			go lease.keep(l.clock.Uptime() + leaseTTL)
			return lease, nil
		case StandingLapsed:
			// This process went too long without visiting. Its old
			// place is gone; it joins the back of the queue.
			if err := l.End(id); err != nil {
				return nil, err
			}
			if id, err = l.Enqueue(&args.LeaseRequest); err != nil {
				return nil, err
			}
			continue
		}
		if !announced && args.Waiting != nil {
			announced = true
			args.Waiting()
		}
		l.sleep(l.jittered(poolPollInterval))
	}
}

// keep renews the lease until it is released or lost.
func (h *Lease) keep(expires time.Duration) {
	defer close(h.kept)
	for {
		due := time.NewTimer(h.ledger.jittered(leaseRenewAfter))
		select {
		case <-h.stop:
			due.Stop()
			return
		case <-due.C:
		}
		held, next, err := h.ledger.Renew(h.id, expires)
		if err != nil || !held {
			close(h.lost)
			return
		}
		expires = next
	}
}

// Lost is closed if the lease lapsed while this process held it: the
// process went too long without renewing, and the slot may now be someone
// else's.
func (h *Lease) Lost() <-chan struct{} { return h.lost }

// Release gives the slot back.
func (h *Lease) Release() error {
	close(h.stop)
	<-h.kept
	return h.ledger.End(h.id)
}
