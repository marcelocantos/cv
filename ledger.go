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
	"cmp"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

	ledgerFileName       = "ledger.db"
	ledgerDriver         = "sqlite3" // github.com/mattn/go-sqlite3: SQLite itself, linked through cgo
	ledgerSchemaVersion  = 10
	preemptCheckInterval = 500 * time.Millisecond
)

// Preemption policies declared on rules via `[preempt: kill | pause | never]`.
const (
	PreemptNever = "never"
	PreemptKill  = "kill"
	PreemptPause = "pause"
)

// errPoolBusy is returned by ClaimImmediate when the pool is already held.
var errPoolBusy = errors.New("pool is already held")

// errAttemptTaken means a claim asked to be a pool's Nth lease and the
// pool already has N or more: another launcher started that attempt.
var errAttemptTaken = errors.New("another launcher started this attempt")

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
    pgid          INTEGER NOT NULL DEFAULT 0,
    token          TEXT    NOT NULL DEFAULT '',
    job_id         TEXT    NOT NULL DEFAULT '',
    preempt        TEXT    NOT NULL DEFAULT 'never' CHECK (preempt IN ('never', 'kill', 'pause')),
    preempt_action TEXT    NOT NULL DEFAULT '' CHECK (preempt_action IN ('', 'kill', 'pause')),
    capacity       TEXT    NOT NULL DEFAULT '',
    boot_id        TEXT    NOT NULL CHECK (boot_id <> ''),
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

-- Every lease a pool has had, ended or not: a job's launches.
CREATE INDEX lease_pool ON lease (pool);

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

CREATE TABLE job_notify (
    job_id        TEXT    PRIMARY KEY,
    lease_id      INTEGER NOT NULL,
    kind          TEXT    NOT NULL CHECK (kind IN ('webhook', 't3')),
    target        TEXT    NOT NULL,
    token         TEXT    NOT NULL DEFAULT '',
    cli_path      TEXT    NOT NULL DEFAULT '',
    sent_at       TEXT,
    sent_state    TEXT,
    last_error    TEXT    NOT NULL DEFAULT '',
    attempts      INTEGER NOT NULL DEFAULT 0,
    claim_up_ms   INTEGER NOT NULL DEFAULT 0,
    claim_boot_id TEXT    NOT NULL DEFAULT '',
    collected_by  INTEGER,
    held_up_ms    INTEGER NOT NULL DEFAULT 0,
    held_boot_id  TEXT    NOT NULL DEFAULT ''
) STRICT;

CREATE TABLE job_submission (
    submission   TEXT PRIMARY KEY CHECK (submission <> ''),
    job_id       TEXT NOT NULL CHECK (job_id <> ''),
    submitted_at TEXT NOT NULL
) STRICT;

CREATE TRIGGER job_submission_is_final BEFORE UPDATE ON job_submission
BEGIN
    SELECT RAISE(ABORT, 'a submission belongs to one job for good');
END;

CREATE TRIGGER job_submission_never_deleted BEFORE DELETE ON job_submission
BEGIN
    SELECT RAISE(ABORT, 'submission rows are never deleted');
END;
` + ledgerJobIDs + `
`

// Version 10 hands out job ids here (ReserveJobID). An id is a job's from
// the moment its row is written, before the job has a directory, a launch
// or a submission: nothing a later reader finds, or fails to find, in the
// registry can make the same number another job's. uid names that one job
// for good, in this ledger and in its record.
const ledgerJobIDs = `
CREATE TABLE job_id (
    id          INTEGER PRIMARY KEY CHECK (id > 0),
    uid         TEXT    NOT NULL UNIQUE CHECK (uid <> ''),
    reserved_at TEXT    NOT NULL
) STRICT;

CREATE TRIGGER job_id_is_final BEFORE UPDATE ON job_id
BEGIN
    SELECT RAISE(ABORT, 'a job id belongs to one job for good');
END;

CREATE TRIGGER job_id_never_deleted BEFORE DELETE ON job_id
BEGIN
    SELECT RAISE(ABORT, 'job ids are never deleted');
END;`

const ledgerMigrateV1ToV2 = `
ALTER TABLE lease ADD COLUMN pgid INTEGER NOT NULL DEFAULT 0;
ALTER TABLE lease ADD COLUMN token TEXT NOT NULL DEFAULT '';

CREATE TABLE job_notify (
    job_id        TEXT    PRIMARY KEY,
    lease_id      INTEGER NOT NULL,
    kind          TEXT    NOT NULL CHECK (kind IN ('webhook', 't3')),
    target        TEXT    NOT NULL,
    token         TEXT    NOT NULL DEFAULT '',
    cli_path      TEXT    NOT NULL DEFAULT '',
    sent_at       TEXT,
    sent_state    TEXT,
    last_error    TEXT    NOT NULL DEFAULT '',
    attempts      INTEGER NOT NULL DEFAULT 0,
    claim_up_ms   INTEGER NOT NULL DEFAULT 0,
    claim_boot_id TEXT    NOT NULL DEFAULT ''
) STRICT;
`

const ledgerMigrateV2ToV3 = `
ALTER TABLE lease ADD COLUMN job_id TEXT NOT NULL DEFAULT '';
`

const ledgerMigrateV3ToV4 = `
ALTER TABLE lease ADD COLUMN preempt TEXT NOT NULL DEFAULT 'never' CHECK (preempt IN ('never', 'kill', 'pause'));
ALTER TABLE lease ADD COLUMN preempt_action TEXT NOT NULL DEFAULT '' CHECK (preempt_action IN ('', 'kill', 'pause'));
`

// Version 6 indexes every lease by pool, so a launch can count the job's
// earlier launches without scanning the whole history.
const ledgerMigrateV5ToV6 = `
CREATE INDEX lease_pool ON lease (pool);
`

// Version 7 let a cv -wait from a job's own T3 thread collect that
// thread's notice instead of having it sent (🎯T20). Version 8 replaces it.
const ledgerMigrateV6ToV7 = `
ALTER TABLE job_notify ADD COLUMN collected_by INTEGER;

-- A cv -wait attending a job from a T3 thread (🎯T20). While one is live,
-- that thread's notice for the job is held back; the waiter marks it
-- collected once it has reported the job's end.
CREATE TABLE job_waiter (
    id            INTEGER PRIMARY KEY AUTOINCREMENT,
    job_id        TEXT    NOT NULL CHECK (job_id <> ''),
    thread        TEXT    NOT NULL CHECK (thread <> ''),
    pid           INTEGER NOT NULL,
    boot_id       TEXT    NOT NULL CHECK (boot_id <> ''),
    expires_up_ms INTEGER NOT NULL,
    started_at    TEXT    NOT NULL,
    ended_at      TEXT
) STRICT;

CREATE INDEX job_waiter_open ON job_waiter (job_id) WHERE ended_at IS NULL;
`

// Version 8 replaces version 7's waiter table with a hold on the notice
// itself: a job started with cv -d -wait is not notified while the cv
// that started it is waiting (🎯T21).
const ledgerMigrateV7ToV8 = `
ALTER TABLE job_notify ADD COLUMN held_up_ms INTEGER NOT NULL DEFAULT 0;
ALTER TABLE job_notify ADD COLUMN held_boot_id TEXT NOT NULL DEFAULT '';
DROP INDEX job_waiter_open;
DROP TABLE job_waiter;
`

// Version 9 records what a [needs: …] holder was granted, so admission
// counts capacity that is granted but not yet visible in the machine's
// reading (🎯T6.11).
const ledgerMigrateV8ToV9 = `
ALTER TABLE lease ADD COLUMN capacity TEXT NOT NULL DEFAULT '';
`

// A detached job's submission key (job.go) is claimed here exactly once,
// so a request that reaches the daemon and is then retried locally
// launches one job, not two.
const ledgerMigrateV4ToV5 = `
CREATE TABLE job_submission (
    submission   TEXT PRIMARY KEY CHECK (submission <> ''),
    job_id       TEXT NOT NULL CHECK (job_id <> ''),
    submitted_at TEXT NOT NULL
) STRICT;

CREATE TRIGGER job_submission_is_final BEFORE UPDATE ON job_submission
BEGIN
    SELECT RAISE(ABORT, 'a submission belongs to one job for good');
END;

CREATE TRIGGER job_submission_never_deleted BEFORE DELETE ON job_submission
BEGIN
    SELECT RAISE(ABORT, 'submission rows are never deleted');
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
	db          *sql.DB
	clock       machineClock
	rand        func() float64                     // uniform in [0, 1)
	sleep       func(time.Duration)                // how a retry or a waiter pauses
	killStalled func(pgid int, token string) error // kills a lapsed exclusive-pool holder
	// readOnly is a connection that cannot write (OpenLedgerReadOnly).
	readOnly bool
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

	l := &Ledger{
		db:    db,
		clock: clock,
		rand:  rand.Float64,
		sleep: time.Sleep,
		killStalled: func(pgid int, token string) error {
			return killVerifiedProcessGroup(pgid, token, stalledKillGrace)
		},
	}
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
		case version == 0:
			if _, err := tx.Exec(ledgerSchema); err != nil {
				return err
			}
		default:
			if version < 2 {
				if _, err := tx.Exec(ledgerMigrateV1ToV2); err != nil {
					return err
				}
			}
			if version < 3 {
				if _, err := tx.Exec(ledgerMigrateV2ToV3); err != nil {
					return err
				}
			}
			if version < 4 {
				if _, err := tx.Exec(ledgerMigrateV3ToV4); err != nil {
					return err
				}
			}
			if version < 5 {
				if _, err := tx.Exec(ledgerMigrateV4ToV5); err != nil {
					return err
				}
			}
			if version < 6 {
				if _, err := tx.Exec(ledgerMigrateV5ToV6); err != nil {
					return err
				}
			}
			if version < 7 {
				if _, err := tx.Exec(ledgerMigrateV6ToV7); err != nil {
					return err
				}
			}
			if version < 8 {
				if _, err := tx.Exec(ledgerMigrateV7ToV8); err != nil {
					return err
				}
			}
			if version < 9 {
				if _, err := tx.Exec(ledgerMigrateV8ToV9); err != nil {
					return err
				}
			}
			if version < 10 {
				if _, err := tx.Exec(ledgerJobIDs); err != nil {
					return err
				}
			}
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
	// has changed enough to matter. It writes, so a reader does not.
	if !l.readOnly {
		_, _ = l.db.Exec("PRAGMA optimize")
	}
	return l.db.Close()
}

// errNoLedger means there is no ledger file: nothing has been launched
// from this state home, or the file was taken away.
var errNoLedger = errors.New("there is no ledger")

// OpenLedgerReadOnly opens the ledger at path for reading and for nothing
// else. An empty path means LedgerFile.
//
// It is for a program that watches (jobwatch.go). It creates no file and
// no directory, sets no journal mode, migrates nothing and writes no
// statistics: the connection is opened read-only, so SQLite itself refuses
// a write. A ledger that is not there is errNoLedger; one whose schema is
// not this cv's is an error that says so, and the reader waits for a cv
// that writes to bring it up.
func OpenLedgerReadOnly(path string) (*Ledger, error) {
	clock, err := newSystemClock()
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	if path == "" {
		if path, err = LedgerFile(); err != nil {
			return nil, err
		}
	}
	if strings.Contains(path, "?") {
		return nil, fmt.Errorf("ledger: path %q contains '?'", path)
	}
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("ledger: %s: %w", path, errNoLedger)
	} else if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	// A file: URI is what carries mode=ro to SQLite. Its path is escaped,
	// so a '%' or '#' in a directory name is not read as part of the URI.
	dsn := (&url.URL{Scheme: "file", Path: path}).String() +
		fmt.Sprintf("?mode=ro&_busy_timeout=%d&_query_only=1", ledgerBusyTimeout.Milliseconds())
	db, err := sql.Open(ledgerDriver, dsn)
	if err != nil {
		return nil, fmt.Errorf("ledger: %w", err)
	}
	db.SetMaxOpenConns(1)
	l := &Ledger{db: db, clock: clock, rand: rand.Float64, sleep: time.Sleep, readOnly: true,
		killStalled: func(int, string) error { return errors.New("ledger: opened read-only") }}
	var version int
	err = l.withBackoff(l.patience(), isBusy, func() error {
		return db.QueryRow("PRAGMA user_version").Scan(&version)
	})
	switch {
	case err != nil:
		err = fmt.Errorf("ledger: reading %s: %w", path, err)
	case version > ledgerSchemaVersion:
		err = fmt.Errorf("ledger: %s was written by a newer cv (schema %d, this cv knows %d)", path, version, ledgerSchemaVersion)
	case version < ledgerSchemaVersion:
		err = fmt.Errorf("ledger: %s is at schema %d and this cv reads %d: the next cv that submits, runs or lists a job brings it up", path, version, ledgerSchemaVersion)
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return l, nil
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
	Token    string // UUID identifying the process/recipe holding this lease
	JobID    string // detached job id owning this pool request, if any
	Preempt  string // PreemptNever (default), PreemptKill, or PreemptPause
	// Attempt, when positive, makes ClaimImmediate a compare-and-set: the
	// claim succeeds only as the pool's Attempt-th lease ever. A job's
	// launches are the leases on its job pool, so a launcher that saw N
	// launches asks for attempt N+1, and of every launcher that saw the
	// same N, one wins.
	Attempt int
	// Needs is stored on a sys:capacity waiter so later admission can see
	// what the head of the queue asked for.
	Needs CapacityNeeds
	// QueuedUpMS, when positive, is the uptime the waiter first joined
	// the queue. A new wait after a grant starts at zero; this field is
	// for tests that reconstruct an older waiter.
	QueuedUpMS int64
	// drainFromUpMS is where a capacity waiter's drain cycle began, when
	// that is later than it first arrived (resumeDrain).
	drainFromUpMS int64
}

func normalizePreempt(p string) string {
	switch p {
	case PreemptKill, PreemptPause:
		return p
	default:
		return PreemptNever
	}
}

// HolderInfo identifies a lease's holding process group.
type HolderInfo struct {
	ID    int64
	PID   int
	PGID  int
	Token string
}

// Enqueue joins the queue for a pool and returns the new lease's id. The
// lease starts as a waiter with a full term; TryAdmit turns it into a
// holder when its turn comes.
func (l *Ledger) Enqueue(req *LeaseRequest) (int64, error) {
	var id int64
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		queued := now
		if req.QueuedUpMS > 0 && req.QueuedUpMS <= now {
			queued = req.QueuedUpMS
		}
		res, err := tx.Exec(`
			INSERT INTO lease (pool, priority, state, owner, pid, pgid, token, job_id, preempt, boot_id, queued_up_ms, expires_up_ms, queued_at, capacity)
			VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?)`,
			req.Pool, req.Priority, leaseWaiting, req.Owner, os.Getpid(), req.Token, req.JobID, normalizePreempt(req.Preempt), l.clock.BootID(),
			queued, now+leaseTTL.Milliseconds(), l.wallText(), waiterNeedsJSON(req.Needs, req.drainFromUpMS))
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

// ClaimImmediate takes an exclusive (size 1) slot immediately without
// queuing, returning errPoolBusy if another live lease already holds it.
// Used for detached-job liveness leases.
func (l *Ledger) ClaimImmediate(req *LeaseRequest) (int64, error) {
	var id int64
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()
		wall := l.wallText()

		// The attempt is checked first: a launcher whose attempt another
		// took has nothing to do, whether that launch is running or over.
		if req.Attempt > 0 {
			var launches int
			if err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ?`, req.Pool).Scan(&launches); err != nil {
				return err
			}
			if launches != req.Attempt-1 {
				return errAttemptTaken
			}
		}
		var holders int
		if err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts,
			req.Pool, leaseHolding, boot, now).Scan(&holders); err != nil {
			return err
		}
		if holders > 0 {
			return errPoolBusy
		}
		// Mark any lapsed open rows on this pool as lapsed so the history
		// reflects them cleanly.
		if _, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE pool = ? AND ended_at IS NULL`,
			wall, endLapsed, req.Pool); err != nil {
			return err
		}
		res, err := tx.Exec(`
			INSERT INTO lease (pool, priority, state, owner, pid, pgid, token, job_id, boot_id, queued_up_ms, expires_up_ms, queued_at, admitted_at)
			VALUES (?, ?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?)`,
			req.Pool, req.Priority, leaseHolding, req.Owner, os.Getpid(), req.Token, req.JobID, boot,
			now, now+leaseTTL.Milliseconds(), wall, wall)
		if err != nil {
			return err
		}
		id, err = res.LastInsertId()
		return err
	})
	if err != nil {
		if errors.Is(err, errPoolBusy) || errors.Is(err, errAttemptTaken) {
			return 0, err
		}
		return 0, fmt.Errorf("ledger: claiming %q: %w", req.Pool, err)
	}
	return id, nil
}

// Launches returns how many leases a pool has ever had. For a job's pool
// that is how many times the job has been started.
func (l *Ledger) Launches(pool string) (int, error) {
	var n int
	if err := l.db.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ?`, pool).Scan(&n); err != nil {
		return 0, fmt.Errorf("ledger: counting launches of %q: %w", pool, err)
	}
	return n, nil
}

// ReserveJobID gives a new job its id and its uid, for good, in one
// transaction: the id after every id a job has had. That is every id
// reserved here, every id with a launch (a lease in the job's pool) or a
// claimed submission from before ids were reserved, and floor, which is the
// highest id the caller found a directory for (a registry that outlived its
// ledger).
//
// Nothing between two callers can give them the same id, whatever either
// does next and however long it takes: the row is the reservation, and it
// is never deleted. A job directory is made only for a reserved id, so
// cleaning the registry, a launcher that pauses, and a launcher that dies
// all leave the id spent.
func (l *Ledger) ReserveJobID(floor uint64) (id uint64, uid string, err error) {
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		var reserved, launched, submitted int64
		if err := tx.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM job_id`).Scan(&reserved); err != nil {
			return err
		}
		// The range is the pools named "job:<id>". The pool index answers
		// it without reading a lease.
		if err := tx.QueryRow(`SELECT COALESCE(MAX(CAST(substr(pool, 5) AS INTEGER)), 0) FROM lease
			WHERE pool >= 'job:' AND pool < 'job;'`).Scan(&launched); err != nil {
			return err
		}
		if err := tx.QueryRow(`SELECT COALESCE(MAX(CAST(job_id AS INTEGER)), 0) FROM job_submission`).Scan(&submitted); err != nil {
			return err
		}
		next := max(reserved, launched, submitted, 0)
		if floor > uint64(math.MaxInt64-1) {
			return fmt.Errorf("job id %d is out of range", floor)
		}
		next = max(next, int64(floor)) + 1
		// The uid begins with the id so that it reads as what it names. The
		// rest is random: no two reservations share it, in this ledger or
		// in one that replaces it.
		uid = strconv.FormatInt(next, 10) + "-" + newToken()
		if _, err := tx.Exec(`INSERT INTO job_id (id, uid, reserved_at) VALUES (?, ?, ?)`, next, uid, l.wallText()); err != nil {
			return err
		}
		id = uint64(next)
		return nil
	})
	if err != nil {
		return 0, "", fmt.Errorf("ledger: reserving a job id: %w", err)
	}
	return id, uid, nil
}

// A jobLaunchState is what the ledger says of one job's launches at one
// moment, in one statement.
type jobLaunchState struct {
	count   int   // how many launches the job has had: its attempt
	leaseID int64 // the latest launch's lease, 0 when there is none
	live    bool  // that lease is held and has not run out: the job runs
	pid     int   // the latest launch's process and its token, to ask
	token   string
}

// generation is what changes when the job is launched again.
func (s jobLaunchState) generation() [2]int64 { return [2]int64{int64(s.count), s.leaseID} }

// jobLaunchState reads a job's launches. It is a plain read: it does not
// take the ledger's write lock.
func (l *Ledger) jobLaunchState(pool string) (jobLaunchState, error) {
	var s jobLaunchState
	// A busy database is not an answer: it is asked again, as a write is.
	err := l.withBackoff(l.patience(), isBusy, func() error {
		return l.db.QueryRow(`SELECT (SELECT COUNT(id) FROM lease WHERE pool = ?1), id, pid, token,
				state = ?2 AND ended_at IS NULL AND boot_id = ?3 AND expires_up_ms > ?4
			FROM lease WHERE pool = ?1 ORDER BY id DESC LIMIT 1`,
			pool, leaseHolding, l.clock.BootID(), l.uptimeMS()).Scan(&s.count, &s.leaseID, &s.pid, &s.token, &s.live)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return jobLaunchState{}, nil
	}
	if err != nil {
		return jobLaunchState{}, fmt.Errorf("ledger: reading the launches of %q: %w", pool, err)
	}
	return s, nil
}

// jobReservation is the uid the ledger reserved an id with. ok is false for
// an id from before ids were reserved, and for one this ledger never gave.
func (l *Ledger) jobReservation(id uint64) (uid string, ok bool, err error) {
	err = l.db.QueryRow(`SELECT uid FROM job_id WHERE id = ?`, int64(id)).Scan(&uid)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("ledger: reading the reservation of job %d: %w", id, err)
	}
	return uid, true, nil
}

// jobReservationsAfter is every reservation above an id.
func (l *Ledger) jobReservationsAfter(id uint64, into map[uint64]string) error {
	rows, err := l.db.Query(`SELECT id, uid FROM job_id WHERE id > ?`, int64(id))
	if err != nil {
		return fmt.Errorf("ledger: reading the job ids: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var n int64
		var uid string
		if err := rows.Scan(&n, &uid); err != nil {
			return fmt.Errorf("ledger: reading the job ids: %w", err)
		}
		into[uint64(n)] = uid
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("ledger: reading the job ids: %w", err)
	}
	return nil
}

// jobLaunchCounts adds, for every job, the launches made by the leases
// above since and up to upTo. With since 0 that is every launch the ledger
// had when upTo was its newest lease.
func (l *Ledger) jobLaunchCounts(since, upTo int64, into map[uint64]int) error {
	rows, err := l.db.Query(`SELECT pool, COUNT(id) FROM lease
		WHERE pool >= 'job:' AND pool < 'job;' AND id > ? AND id <= ? GROUP BY pool`, since, upTo)
	if err != nil {
		return fmt.Errorf("ledger: counting the jobs' launches: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var pool string
		var n int
		if err := rows.Scan(&pool, &n); err != nil {
			return fmt.Errorf("ledger: counting the jobs' launches: %w", err)
		}
		if id, ok := jobPoolID(pool); ok {
			into[id] += n
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("ledger: counting the jobs' launches: %w", err)
	}
	return nil
}

// A jobLeaseSight is what the ledger says of every job's leases at one
// moment, for the job watch (jobwatch.go).
type jobLeaseSight struct {
	top      int64           // the newest lease of any pool
	live     map[uint64]bool // the jobs whose lease is live: they are running
	launched map[uint64]bool // the jobs launched since the lease the caller named
}

// jobPoolID is the job a pool name is the liveness pool of.
func jobPoolID(pool string) (uint64, bool) {
	text, ok := strings.CutPrefix(pool, "job:")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseUint(text, 10, 63)
	return id, err == nil
}

// jobLeaseSight reads the jobs' leases. since is the top of the caller's
// last sight, for launched; below 0 it is not wanted. These are plain
// reads: unlike Holders they do not take the ledger's write lock, so
// watching holds up nobody who is launching or renewing.
func (l *Ledger) jobLeaseSight(since int64) (jobLeaseSight, error) {
	sight := jobLeaseSight{live: map[uint64]bool{}, launched: map[uint64]bool{}}
	fail := func(err error) (jobLeaseSight, error) {
		return jobLeaseSight{}, fmt.Errorf("ledger: reading the jobs' leases: %w", err)
	}
	// Read first, so that a launch made during the reads below is above it.
	if err := l.db.QueryRow(`SELECT COALESCE(MAX(id), 0) FROM lease`).Scan(&sight.top); err != nil {
		return fail(err)
	}
	pools := func(into map[uint64]bool, query string, args ...any) error {
		rows, err := l.db.Query(query, args...)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var pool string
			if err := rows.Scan(&pool); err != nil {
				return err
			}
			if id, ok := jobPoolID(pool); ok {
				into[id] = true
			}
		}
		return rows.Err()
	}
	if err := pools(sight.live, `SELECT pool FROM lease WHERE pool >= 'job:' AND pool < 'job;' AND state = ? AND `+leaseCounts,
		leaseHolding, l.clock.BootID(), l.uptimeMS()); err != nil {
		return fail(err)
	}
	if since >= 0 && sight.top > since {
		if err := pools(sight.launched, `SELECT pool FROM lease WHERE id > ?`, since); err != nil {
			return fail(err)
		}
	}
	return sight, nil
}

// submissionOwnerRead is SubmissionOwner as a plain read, for the job
// watch: it does not take the ledger's write lock.
func (l *Ledger) submissionOwnerRead(submission string) (string, error) {
	var owner string
	err := l.db.QueryRow(`SELECT job_id FROM job_submission WHERE submission = ?`, submission).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ledger: reading submission: %w", err)
	}
	return owner, nil
}

// JobLaunch is one launch of a detached job: a lease in the job's pool.
type JobLaunch struct {
	LeaseID   int64
	QueuedAt  string // RFC 3339, UTC
	EndedAt   string // "" while the lease is open
	EndReason string // "" while open; released, revoked or lapsed
}

// JobLaunches returns every launch of the job, first to last.
func (l *Ledger) JobLaunches(jobID string) ([]JobLaunch, error) {
	rows, err := l.db.Query(`SELECT id, queued_at, COALESCE(ended_at, ''), COALESCE(end_reason, '')
		FROM lease WHERE pool = ? ORDER BY id`, jobPool(jobID))
	if err != nil {
		return nil, fmt.Errorf("ledger: launches of job %s: %w", jobID, err)
	}
	defer rows.Close()
	var out []JobLaunch
	for rows.Next() {
		var r JobLaunch
		if err := rows.Scan(&r.LeaseID, &r.QueuedAt, &r.EndedAt, &r.EndReason); err != nil {
			return nil, fmt.Errorf("ledger: launches of job %s: %w", jobID, err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// SetProcess records the live process id, process group id, and identity
// token on an open lease row. It is a no-op if the lease has already ended.
func (l *Ledger) SetProcess(id int64, pid, pgid int, token string) error {
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		if token != "" {
			_, err := tx.Exec(`UPDATE lease SET pid = ?, pgid = ?, token = ? WHERE id = ? AND ended_at IS NULL`,
				pid, pgid, token, id)
			return err
		}
		_, err := tx.Exec(`UPDATE lease SET pid = ?, pgid = ? WHERE id = ? AND ended_at IS NULL`,
			pid, pgid, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: recording process for lease %d: %w", id, err)
	}
	return nil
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
	standing, _, err := l.tryAdmit(id, size)
	return standing, err
}

// tryAdmit is TryAdmit, additionally returning any same-boot lapsed holders
// of an exclusive (size == 1) pool that this admission superseded. Those
// rows are marked lapsed inside the admission transaction so only the
// winning waiter kills their stalled process groups.
func (l *Ledger) tryAdmit(id int64, size int) (Standing, []HolderInfo, error) {
	standing, _, _, lapsed, err := l.visitPool(id, size, poolVisit{take: true})
	return standing, lapsed, err
}

// poolVisit says what a waiter wants from one visit to its pool.
type poolVisit struct {
	take      bool // take a slot if it is the waiter's turn
	noPreempt bool // do not ask a full pool's holders to stop for it
}

// visitPool is a waiter's visit. turn reports whether the waiter is among
// the first of the queue that the free slots can take, not counting
// waiters ahead of it that are letting others pass (setPoolWait). With
// take it then takes its slot, as TryAdmit does; without, it stays a
// waiter and keeps its place, so a waiter that must first get something
// else (capacity) holds the queue without holding a slot. Either way the
// waiter's lease is renewed when due, and unless told otherwise a full
// pool is asked to preempt for it.
//
// Taking the last free slot clears what the rows of the waiters letting
// others pass say, in the same transaction: they count again until they
// next visit, however soon the slot frees. atTurn is what the waiter's own
// row says, so it can tell that this happened.
func (l *Ledger) visitPool(id int64, size int, v poolVisit) (standing Standing, turn, atTurn bool, lapsed []HolderInfo, err error) {
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		lapsed = nil
		turn, atTurn = false, false
		now := l.uptimeMS()
		boot := l.clock.BootID()

		var pool, state, own string
		var priority, queuedUp, expires int64
		err := tx.QueryRow(`SELECT pool, state, priority, queued_up_ms, expires_up_ms, capacity FROM lease WHERE id = ? AND `+leaseCounts,
			id, boot, now).Scan(&pool, &state, &priority, &queuedUp, &expires, &own)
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
		if g, ok := parseCapacityRecord(own); ok {
			atTurn = g.AtTurn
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
			yields, err := yieldingWaiters(tx, pool, boot, now)
			if err != nil {
				return err
			}
			place := 0
			for _, waiter := range queue {
				if place >= free {
					break
				}
				if waiter != id {
					if _, ok := yields[waiter]; !ok {
						place++
					}
					continue
				}
				turn = true
				if !v.take {
					break
				}
				wall := l.wallText()
				if size == 1 {
					rows, err := tx.Query(`
						SELECT id, pid, pgid, token FROM lease
						WHERE pool = ? AND state = ? AND ended_at IS NULL AND boot_id = ? AND expires_up_ms <= ? AND id <> ?`,
						pool, leaseHolding, boot, now, id)
					if err != nil {
						return err
					}
					for rows.Next() {
						var h HolderInfo
						if err := rows.Scan(&h.ID, &h.PID, &h.PGID, &h.Token); err != nil {
							rows.Close()
							return err
						}
						lapsed = append(lapsed, h)
					}
					if err := rows.Close(); err != nil {
						return err
					}
					if err := rows.Err(); err != nil {
						return err
					}
					for _, h := range lapsed {
						if _, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`,
							wall, endLapsed, h.ID); err != nil {
							return err
						}
					}
				}
				// Taking the last free slot ends every waiter's letting
				// others pass. With a slot still free they have lost
				// nothing, and clearing them would leave it idle behind
				// them (job 9522).
				if free > 1 {
					clear(yields)
				}
				for waiter, g := range yields {
					g.AtTurn, g.Yields = false, false
					data, err := json.Marshal(g)
					if err != nil {
						return err
					}
					if _, err := tx.Exec(`UPDATE lease SET capacity = ? WHERE id = ?`, string(data), waiter); err != nil {
						return err
					}
				}
				_, err := tx.Exec(`UPDATE lease SET state = ?, admitted_at = ?, expires_up_ms = ? WHERE id = ?`,
					leaseHolding, wall, now+leaseTTL.Milliseconds(), id)
				standing = StandingHolding
				return err
			}
		} else if !v.noPreempt {
			// Pool is full: if this waiter is at the head of the queue,
			// request preemption of one lower-priority [preempt: kill]
			// holder (unless one is already tagged to yield).
			queue, err := queueOrder(tx, pool, boot, now)
			if err != nil {
				return err
			}
			if len(queue) > 0 && queue[0] == id {
				var alreadyTagged int
				if err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND state = ? AND preempt_action = 'kill' AND `+leaseCounts,
					pool, leaseHolding, boot, now).Scan(&alreadyTagged); err != nil {
					return err
				}
				if alreadyTagged == 0 {
					waiterRank := priority + (now-queuedUp)/agingInterval.Milliseconds()
					var victimID int64
					err := tx.QueryRow(`
						SELECT id FROM lease
						WHERE pool = ? AND state = ? AND preempt = 'kill' AND preempt_action = '' AND priority < ? AND `+leaseCounts+`
						ORDER BY priority ASC, id DESC LIMIT 1`,
						pool, leaseHolding, waiterRank, boot, now).Scan(&victimID)
					if err == nil {
						if _, err := tx.Exec(`UPDATE lease SET preempt_action = 'kill' WHERE id = ? AND ended_at IS NULL`, victimID); err != nil {
							return err
						}
					} else if !errors.Is(err, sql.ErrNoRows) {
						return err
					}
				}
			}
		}

		standing = StandingWaiting
		if expires-now <= (leaseTTL - leaseRenewAfter).Milliseconds() {
			_, err = tx.Exec(`UPDATE lease SET expires_up_ms = ? WHERE id = ?`, now+leaseTTL.Milliseconds(), id)
		}
		return err
	})
	if err != nil {
		return 0, false, false, nil, fmt.Errorf("ledger: lease %d: %w", id, err)
	}
	return standing, turn, atTurn, lapsed, nil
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

// yieldingWaiters returns the waiters of a pool that are letting others
// pass while they wait for capacity, with what their rows say.
func yieldingWaiters(tx *sql.Tx, pool, boot string, now int64) (map[int64]capacityGrant, error) {
	rows, err := tx.Query(`SELECT id, capacity FROM lease WHERE pool = ? AND state = ? AND capacity <> '' AND `+leaseCounts,
		pool, leaseWaiting, boot, now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	yields := map[int64]capacityGrant{}
	for rows.Next() {
		var id int64
		var text string
		if err := rows.Scan(&id, &text); err != nil {
			return nil, err
		}
		if g, ok := parseCapacityRecord(text); ok && g.Yields {
			yields[id] = g
		}
	}
	return yields, rows.Err()
}

// setPoolWait records on a waiter's pool row whether the pool would admit
// it now, so that it waits only for capacity, and whether it meanwhile
// lets later waiters pass. Its place and arrival time do not change.
// wasAtTurn says the row last read as at its turn: if it no longer does,
// another waiter has taken the last slot (visitPool), and that is left for
// the next visit to see.
func (l *Ledger) setPoolWait(id int64, w poolWait, wasAtTurn bool) error {
	data, err := json.Marshal(capacityGrant{Needs: w.needs, Version: thisBinaryID(), AtTurn: w.atTurn, Yields: w.yields})
	if err != nil {
		return err
	}
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE lease SET capacity = ? WHERE id = ? AND state = ? AND ended_at IS NULL
			AND (NOT ? OR COALESCE(json_extract(NULLIF(capacity, ''), '$.at_turn'), 0))`, string(data), id, leaseWaiting, wasAtTurn)
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: recording what lease %d waits for: %w", id, err)
	}
	return nil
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

// Reclaim gives a holder whose lease lapsed its slot back, if nobody has
// used the gap (🎯T22). A loaded machine can stall a live holder past its
// expiry; ending its recipe for that would cost hours of work while
// protecting no one. The lapse is final once something has acted on it:
// another process ended the row (a waiter on an exclusive pool, a job
// relaunch) or the pool filled up while the lease did not count. Neither
// can happen in this transaction, so a reclaimed lease never takes a slot
// that someone else holds. size is the pool's capacity.
func (l *Ledger) Reclaim(id int64, size int) (held bool, expires time.Duration, err error) {
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()
		var pool string
		err := tx.QueryRow(`SELECT pool FROM lease WHERE id = ? AND state = ? AND ended_at IS NULL AND boot_id = ?`,
			id, leaseHolding, boot).Scan(&pool)
		if errors.Is(err, sql.ErrNoRows) {
			held = false
			return nil
		}
		if err != nil {
			return err
		}
		var others int
		if err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND state = ? AND id <> ? AND `+leaseCounts,
			pool, leaseHolding, id, boot, now).Scan(&others); err != nil {
			return err
		}
		if others >= size {
			held = false
			return nil
		}
		next := now + leaseTTL.Milliseconds()
		if _, err := tx.Exec(`UPDATE lease SET expires_up_ms = ? WHERE id = ?`, next, id); err != nil {
			return err
		}
		held, expires = true, time.Duration(next)*time.Millisecond
		return nil
	})
	if err != nil {
		return false, 0, fmt.Errorf("ledger: reclaiming lease %d: %w", id, err)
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

// Revoke marks an open lease as revoked (or lapsed if its expiry already
// passed). Ending a lease twice is harmless.
func (l *Ledger) Revoke(id int64) error {
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()
		wall := l.wallText()
		if _, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND `+leaseCounts,
			wall, endRevoked, id, boot, now); err != nil {
			return err
		}
		_, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`,
			wall, endLapsed, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: revoking lease %d: %w", id, err)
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

// ActiveHolders returns the live holders of a pool with their process
// identity details, oldest first.
func (l *Ledger) ActiveHolders(pool string) ([]HolderInfo, error) {
	var out []HolderInfo
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		out = nil
		rows, err := tx.Query(`SELECT id, pid, pgid, token FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts+` ORDER BY id`,
			pool, leaseHolding, l.clock.BootID(), l.uptimeMS())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var h HolderInfo
			if err := rows.Scan(&h.ID, &h.PID, &h.PGID, &h.Token); err != nil {
				return err
			}
			out = append(out, h)
		}
		return rows.Err()
	})
	return out, err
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
	ledger      *Ledger
	id          int64
	preempt     string
	size        int           // the pool's capacity, for Reclaim; 0 when admission was not by count
	lost        chan struct{} // closed if the lease lapsed or was revoked while held
	stop        chan struct{} // closed by Release
	kept        chan struct{} // closed when the renewing goroutine has ended
	revoked     atomic.Bool   // true when lost was triggered by a higher-priority preemption
	pauseMu     sync.Mutex
	onPause     func()
	onResume    func()
	releaseOnce sync.Once
	releaseErr  error
}

// ID returns the ledger row id of this lease.
func (h *Lease) ID() int64 { return h.id }

// QueuedUpMS is the uptime at which this lease joined its pool's queue.
func (h *Lease) QueuedUpMS() int64 {
	if h == nil || h.ledger == nil {
		return 0
	}
	var queued int64
	_ = h.ledger.db.QueryRow(`SELECT queued_up_ms FROM lease WHERE id = ?`, h.id).Scan(&queued)
	return queued
}

// WasRevoked reports whether this lease was preempted (tagged for kill by
// higher-priority work) rather than lapsing on its own.
func (h *Lease) WasRevoked() bool { return h.revoked.Load() }

// SetPauseCallbacks registers functions called when a [preempt: pause]
// lease is paused for higher-priority CPU work and resumed afterward.
func (h *Lease) SetPauseCallbacks(onPause, onResume func()) {
	h.pauseMu.Lock()
	h.onPause = onPause
	h.onResume = onResume
	h.pauseMu.Unlock()
}

// SetProcess records the process id and process group id holding this
// lease.
func (h *Lease) SetProcess(pid, pgid int) error {
	return h.ledger.SetProcess(h.id, pid, pgid, "")
}

// Adopt attaches a renewal loop to an already-claimed holding lease
// (such as a detached job lease claimed by StartJob before exec).
func (l *Ledger) Adopt(id int64) (*Lease, error) {
	var expiresMS int64
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()
		var exp int64
		err := tx.QueryRow(`SELECT expires_up_ms FROM lease WHERE id = ? AND state = ? AND `+leaseCounts,
			id, leaseHolding, boot, now).Scan(&exp)
		if err != nil {
			return err
		}
		expiresMS = exp
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("ledger: adopting lease %d: %w", id, err)
	}
	lease := &Lease{
		ledger: l,
		id:     id,
		size:   1, // a claimed lease holds an exclusive pool
		lost:   make(chan struct{}),
		stop:   make(chan struct{}),
		kept:   make(chan struct{}),
	}
	go lease.keep(time.Duration(expiresMS) * time.Millisecond)
	return lease, nil
}

// enqueuePatiently is Enqueue for a waiter: a ledger that stays busy past
// its patience is tried again, not reported, because the caller is about
// to wait anyway (🎯T25).
func (l *Ledger) enqueuePatiently(req *LeaseRequest) (int64, error) {
	for {
		id, err := l.Enqueue(req)
		if !isBusy(err) {
			return id, err
		}
		l.sleep(l.jittered(poolPollInterval))
	}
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
	req := args.LeaseRequest
	if req.QueuedUpMS <= 0 {
		req.QueuedUpMS = l.uptimeMS()
	}
	id, err := l.enqueuePatiently(&req)
	if err != nil {
		return nil, err
	}
	for announced := false; ; {
		standing, lapsed, err := l.tryAdmit(id, args.Size)
		if isBusy(err) {
			// The ledger stayed busy past its patience (a heavily
			// loaded machine): a waiter keeps waiting (🎯T25).
			l.sleep(l.jittered(poolPollInterval))
			continue
		}
		if err != nil {
			return nil, err
		}
		switch standing {
		case StandingHolding:
			return l.heldPoolLease(id, args, lapsed), nil
		case StandingLapsed:
			// This process went too long without visiting. Its row no
			// longer counts, but it is the same waiter: it rejoins with
			// the time it first arrived, so its place and aging stand.
			if err := l.End(id); err != nil && !isBusy(err) {
				return nil, err
			}
			if id, err = l.enqueuePatiently(&req); err != nil {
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

// heldPoolLease starts keeping lease id, just admitted to args' pool. On
// an exclusive pool it first kills any stalled predecessor whose lease
// lapsed, before this holder starts its recipe.
func (l *Ledger) heldPoolLease(id int64, args *AcquireArgs, lapsed []HolderInfo) *Lease {
	lease := &Lease{
		ledger:  l,
		id:      id,
		preempt: normalizePreempt(args.Preempt),
		size:    args.Size,
		lost:    make(chan struct{}),
		stop:    make(chan struct{}),
		kept:    make(chan struct{}),
	}
	// The admission set the expiry a full term from a moment ago; taking
	// it from now errs towards a late deadline by less than the margin
	// every retry already leaves.
	go lease.keep(l.clock.Uptime() + leaseTTL)
	if args.Size == 1 && l.killStalled != nil {
		for _, old := range lapsed {
			if old.PGID > 1 && old.Token != "" {
				_ = l.killStalled(old.PGID, old.Token)
			}
		}
	}
	return lease
}

// keep renews the lease until it is released, lapsed, or preempted.
func (h *Lease) keep(expires time.Duration) {
	defer close(h.kept)
	var preemptTick *time.Ticker
	var preemptCh <-chan time.Time
	if h.preempt != "" && h.preempt != PreemptNever {
		preemptTick = time.NewTicker(preemptCheckInterval)
		defer preemptTick.Stop()
		preemptCh = preemptTick.C
	}
	paused := false
	checkPreempt := func() bool {
		if h.preempt == "" || h.preempt == PreemptNever {
			return false
		}
		action, resumeOK, err := h.ledger.pollPreemptAction(h.id, paused)
		if err != nil {
			return false
		}
		switch action {
		case PreemptKill:
			h.revoked.Store(true)
			close(h.lost)
			return true
		case PreemptPause:
			if !paused {
				paused = true
				h.pauseMu.Lock()
				fn := h.onPause
				h.pauseMu.Unlock()
				if fn != nil {
					fn()
				}
			} else if resumeOK {
				paused = false
				h.pauseMu.Lock()
				fn := h.onResume
				h.pauseMu.Unlock()
				if fn != nil {
					fn()
				}
			}
		default:
			if paused {
				paused = false
				h.pauseMu.Lock()
				fn := h.onResume
				h.pauseMu.Unlock()
				if fn != nil {
					fn()
				}
			}
		}
		return false
	}

	due := time.NewTimer(h.ledger.jittered(leaseRenewAfter))
	defer due.Stop()
	for {
		select {
		case <-h.stop:
			return
		case <-preemptCh:
			if checkPreempt() {
				return
			}
		case <-due.C:
			held, next, err := h.ledger.Renew(h.id, expires)
			if (err != nil || !held) && h.size > 0 {
				// A ledger too busy to answer has not taken the slot:
				// keep trying to reclaim it until it answers (🎯T28).
				for {
					held, next, err = h.ledger.Reclaim(h.id, h.size)
					if !isBusy(err) {
						break
					}
					select {
					case <-h.stop:
						return
					case <-time.After(h.ledger.jittered(leaseRenewAfter)):
					}
				}
			}
			if err != nil || !held {
				close(h.lost)
				return
			}
			expires = next
			if checkPreempt() {
				return
			}
			due.Reset(h.ledger.jittered(leaseRenewAfter))
		}
	}
}

// pollPreemptAction checks whether higher-priority work has tagged lease
// id for kill or pause, and if currently paused, whether it is safe to
// resume (no higher-priority waiter remains queued on the same pool).
func (l *Ledger) pollPreemptAction(id int64, currentlyPaused bool) (action string, resumeOK bool, err error) {
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()
		var pool string
		var priority int64
		err := tx.QueryRow(`SELECT pool, priority, preempt_action FROM lease WHERE id = ? AND `+leaseCounts,
			id, boot, now).Scan(&pool, &priority, &action)
		if errors.Is(err, sql.ErrNoRows) {
			action = ""
			return nil
		}
		if err != nil {
			return err
		}
		if currentlyPaused && action == PreemptPause {
			// Check whether any higher-priority waiter is still waiting on this pool.
			var higher int
			if err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND state = ? AND priority > ? AND `+leaseCounts,
				pool, leaseWaiting, priority, boot, now).Scan(&higher); err != nil {
				return err
			}
			if higher == 0 {
				if _, err := tx.Exec(`UPDATE lease SET preempt_action = '' WHERE id = ? AND ended_at IS NULL`, id); err != nil {
					return err
				}
				resumeOK = true
			}
		}
		return nil
	})
	return action, resumeOK, err
}

// Lost is closed if the lease lapsed or was revoked while this process
// held it.
func (h *Lease) Lost() <-chan struct{} { return h.lost }

// Release gives the slot back. Safe to call more than once.
func (h *Lease) Release() error {
	h.releaseOnce.Do(func() {
		close(h.stop)
		<-h.kept
		if h.revoked.Load() {
			h.releaseErr = h.ledger.Revoke(h.id)
		} else {
			h.releaseErr = h.ledger.End(h.id)
		}
	})
	return h.releaseErr
}

// MarkLapsed immediately marks an open lease row as lapsed. Used by the
// daemon when waitpid confirms a worker died without releasing its lease.
func (l *Ledger) MarkLapsed(id int64) error {
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE lease SET ended_at = ?, end_reason = ? WHERE id = ? AND ended_at IS NULL`,
			l.wallText(), endLapsed, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("ledger: marking lease %d lapsed: %w", id, err)
	}
	return nil
}

// LeaseSnapshot is a read-only view of one live lease row, for `cv -pools`
// and `cv -status`.
type LeaseSnapshot struct {
	ID                int64  `json:"id"`
	Pool              string `json:"pool"`
	State             string `json:"state"` // "holding" or "waiting"
	Owner             string `json:"owner"`
	JobID             string `json:"job_id,omitempty"`
	PID               int    `json:"pid"`
	PGID              int    `json:"pgid,omitempty"`
	Priority          int    `json:"priority"`
	EffectivePriority int64  `json:"effective_priority"`
	QueuedAt          string `json:"queued_at"`
	AdmittedAt        string `json:"admitted_at,omitempty"`
	ExpiresInMS       int64  `json:"expires_in_ms"`
	WaitedMS          int64  `json:"waited_ms"`
	HeldMS            int64  `json:"held_ms,omitempty"`   // for holders: how long the slot has been held
	QueuePos          int    `json:"queue_pos,omitempty"` // 1-based for waiters
	Binary            string `json:"binary,omitempty"`    // executable of the waiter or holder process
	// WaitsFor, on a pool's waiter, is the capacity it still needs when the
	// pool itself would admit it. LetsPass says later waiters may go first
	// meanwhile; otherwise it holds the pool's turn.
	WaitsFor string `json:"waits_for,omitempty"`
	LetsPass bool   `json:"lets_pass,omitempty"`
}

// PoolSnapshot is a read-only view of one user pool's capacity, live
// holders, and queued waiters in admission order.
type PoolSnapshot struct {
	Name    string          `json:"name"`
	Size    int             `json:"size"`
	Holders []LeaseSnapshot `json:"holders"`
	Waiters []LeaseSnapshot `json:"waiters"`
	// PossibleDeadlock, set by cv -pools while the implicit-pool setting is
	// on, says why the pool may be deadlocked (deadlock.go).
	PossibleDeadlock string `json:"possible_deadlock,omitempty"`
}

// PoolSnapshots returns every configured or active user pool (excluding
// internal "job:*" liveness leases), sorted by pool name, with holders in
// admission order and waiters in priority+aging order.
func (l *Ledger) PoolSnapshots(configured map[string]int) ([]PoolSnapshot, error) {
	byPool := map[string]*PoolSnapshot{}
	for name, size := range configured {
		byPool[name] = &PoolSnapshot{
			Name:    name,
			Size:    size,
			Holders: []LeaseSnapshot{},
			Waiters: []LeaseSnapshot{},
		}
	}

	err := l.write(l.patience(), func(tx *sql.Tx) error {
		now := l.uptimeMS()
		boot := l.clock.BootID()
		rows, err := tx.Query(`
			SELECT id, pool, state, owner, job_id, pid, pgid, priority,
			       queued_up_ms, expires_up_ms, queued_at, COALESCE(admitted_at, ''),
			       COALESCE(capacity, '')
			FROM lease
			WHERE pool NOT LIKE 'job:%' AND `+leaseCounts+`
			ORDER BY id`,
			boot, now)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var s LeaseSnapshot
			var queuedUp, expiresUp int64
			var capacity string
			if err := rows.Scan(
				&s.ID, &s.Pool, &s.State, &s.Owner, &s.JobID, &s.PID, &s.PGID, &s.Priority,
				&queuedUp, &expiresUp, &s.QueuedAt, &s.AdmittedAt, &capacity,
			); err != nil {
				return err
			}
			s.WaitedMS = max(0, now-queuedUp)
			if admitted, err := time.Parse(time.RFC3339Nano, s.AdmittedAt); err == nil {
				s.HeldMS = max(0, l.clock.Wall().Sub(admitted).Milliseconds())
			}
			s.ExpiresInMS = max(0, expiresUp-now)
			s.EffectivePriority = int64(s.Priority) + s.WaitedMS/agingInterval.Milliseconds()
			s.Binary = waiterBinary(s.PID, capacity)
			if g, ok := parseCapacityRecord(capacity); ok && s.State == leaseWaiting && g.AtTurn {
				s.WaitsFor, s.LetsPass = g.Needs.String(), g.Yields
			}

			ps := byPool[s.Pool]
			if ps == nil {
				size := defaultPoolSize
				if s.Pool == capacityPoolName {
					// Concurrency is bounded by cpu and mem claims, not a slot count.
					size = 0
				} else if sz, ok := configured[s.Pool]; ok {
					size = sz
				}
				ps = &PoolSnapshot{
					Name:    s.Pool,
					Size:    size,
					Holders: []LeaseSnapshot{},
					Waiters: []LeaseSnapshot{},
				}
				byPool[s.Pool] = ps
			}
			if s.State == leaseHolding {
				ps.Holders = append(ps.Holders, s)
			} else {
				ps.Waiters = append(ps.Waiters, s)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}

	out := make([]PoolSnapshot, 0, len(byPool))
	for _, ps := range byPool {
		sort.Slice(ps.Waiters, func(i, j int) bool {
			if ps.Waiters[i].EffectivePriority != ps.Waiters[j].EffectivePriority {
				return ps.Waiters[i].EffectivePriority > ps.Waiters[j].EffectivePriority
			}
			return ps.Waiters[i].ID < ps.Waiters[j].ID
		})
		for i := range ps.Waiters {
			ps.Waiters[i].QueuePos = i + 1
		}
		out = append(out, *ps)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// AcquireCapacityArgs describes a machine-capacity gate.
type AcquireCapacityArgs struct {
	LeaseRequest
	Needs   CapacityNeeds
	Source  CapacitySource
	Waiting func(reason string) // called once if held back
	// Unavailable is called once loadmon has been missing long enough
	// that admission falls back to host load; Recovered, after that,
	// once loadmon readings are back.
	Unavailable func(endpoint string)
	Recovered   func(endpoint string)
}

// AcquireCapacity waits in priority order on the ledger's "sys:capacity"
// queue until Source reports enough free capacity for Needs. A missing or
// stale reading holds the waiter; it is never admitted unchecked.
func (l *Ledger) AcquireCapacity(args *AcquireCapacityArgs) (*Lease, error) {
	w := l.newCapacityWaiter(args)
	for {
		lease, err := w.visit()
		if lease != nil || err != nil {
			return lease, err
		}
		l.sleep(l.jittered(poolPollInterval))
	}
}

// A capacityWaiter is one wait in the capacity queue. It keeps the time it
// first arrived: a waiter that leaves the queue and comes back (its row
// lapsed, or it stepped out while its pool was not ready for it) rejoins
// with that time, so it keeps its aging and never starts again at the
// back (cv job 7275).
type capacityWaiter struct {
	l    *Ledger
	args *AcquireCapacityArgs
	req  LeaseRequest
	id   int64 // 0 while not in the queue

	announcedWait bool
	fellBack      bool
	draining      bool // at the last visit, cv was holding capacity back for it

	// The drain cycle's origin and the last visit the row counted at, on
	// the uptime clock; 0 before the first.
	drainFromMS, seenMS int64
}

// resumeDrain is the origin of a drain cycle that began at from, for a
// waiter that was out of the capacity queue from left until now. The wait
// before a drain (capacityHeadDrainAfter) goes by meanwhile; the drain
// window itself does not, or jobs passing a pool head could run through
// every window it had (🎯T61).
func resumeDrain(from, left, now int64) int64 {
	pos := (left - from) % (capacityHeadDrainAfter + capacityDrainLimit).Milliseconds()
	if wait := capacityHeadDrainAfter.Milliseconds(); pos < wait {
		pos = min(pos+now-left, wait)
	}
	return now - pos
}

func (l *Ledger) newCapacityWaiter(args *AcquireCapacityArgs) *capacityWaiter {
	req := args.LeaseRequest
	req.Pool = capacityPoolName
	req.Needs = args.Needs
	return &capacityWaiter{l: l, args: args, req: req}
}

// visit joins the queue if need be and tries for admission once. It
// returns the held lease when admitted, and nil while still waiting. A
// waiter whose row has lapsed rejoins and tries again at once: between
// the two it is not in the queue, and nothing is held back for it.
func (w *capacityWaiter) visit() (*Lease, error) {
	lease, lapsed, err := w.visitOnce()
	if lapsed && err == nil {
		lease, _, err = w.visitOnce()
	}
	return lease, err
}

func (w *capacityWaiter) visitOnce() (held *Lease, lapsed bool, err error) {
	l, args := w.l, w.args
	now := l.uptimeMS()
	if w.id == 0 {
		if w.req.QueuedUpMS <= 0 {
			w.req.QueuedUpMS = now
		}
		if w.seenMS == 0 {
			w.drainFromMS = w.req.QueuedUpMS
		} else {
			w.drainFromMS = resumeDrain(w.drainFromMS, w.seenMS, now)
			w.req.drainFromUpMS = w.drainFromMS
		}
		id, err := l.enqueuePatiently(&w.req)
		if err != nil {
			return nil, false, err
		}
		w.id, w.seenMS = id, now
	}

	reading, _ := args.Source.Read()
	switch {
	case reading.FromHost && !w.fellBack:
		w.fellBack = true
		if args.Unavailable != nil {
			args.Unavailable(args.Source.Endpoint())
		}
	case w.fellBack && reading.Available && !reading.FromHost:
		w.fellBack = false
		if args.Recovered != nil {
			args.Recovered(args.Source.Endpoint())
		}
	}

	standing, reason, draining, err := l.visitCapacity(w.id, reading, args.Needs)
	if isBusy(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if standing == StandingLapsed {
		// draining stands until the rejoined row says otherwise.
		return nil, true, w.leave()
	}
	w.draining, w.seenMS = draining, l.uptimeMS()
	if standing == StandingHolding {
		clearCapacityWait()
		id := w.id
		w.id = 0
		lease := &Lease{
			ledger:  l,
			id:      id,
			preempt: normalizePreempt(args.Preempt),
			lost:    make(chan struct{}),
			stop:    make(chan struct{}),
			kept:    make(chan struct{}),
		}
		go lease.keep(l.clock.Uptime() + leaseTTL)
		return lease, false, nil
	}
	if reason == "" {
		reason = "higher-priority work queued ahead"
	}
	writeCapacityWait(reason)
	if !w.announcedWait && args.Waiting != nil {
		w.announcedWait = true
		args.Waiting(reason)
	}
	return nil, false, nil
}

// leave takes the waiter out of the queue. Its next visit rejoins with
// the time it first arrived.
func (w *capacityWaiter) leave() error {
	if w.id == 0 {
		return nil
	}
	err := w.l.End(w.id)
	if err != nil && !isBusy(err) {
		return err
	}
	w.id = 0
	return nil
}

// AcquirePoolWithCapacityArgs describes a pool slot that is to be taken
// only together with machine capacity.
type AcquirePoolWithCapacityArgs struct {
	Pool     AcquireArgs
	Capacity AcquireCapacityArgs
}

// AcquirePoolWithCapacity waits for a pool slot and machine capacity and
// returns both held. The waiter joins the pool's queue once and keeps that
// place, with its aging, for the whole wait. It joins the capacity queue
// only when the pool would admit it, so waiting for the pool reserves no
// capacity; then it waits for capacity without taking the pool's slot. If
// another waiter takes the turn meanwhile, it gives the capacity back and
// waits again in the pool, still in its place, and its capacity wait keeps
// its first arrival too. Nothing is given up on a retry (cv job 7275 lost
// lab six times, each time going to the back).
//
// While it waits for capacity with the pool free, it holds the pool's turn
// only for as long as that can help it: for poolTurnGrace after the pool
// frees, and whenever the capacity queue is draining for it. Otherwise it
// lets later waiters pass (🎯T61: lab stood idle for hours behind a head
// that asked for cpu=6 on a machine with none free). It keeps its place,
// so each time the pool frees it is asked first.
func (l *Ledger) AcquirePoolWithCapacity(args *AcquirePoolWithCapacityArgs) (*Lease, *Lease, error) {
	preq := args.Pool.LeaseRequest
	if preq.QueuedUpMS <= 0 {
		preq.QueuedUpMS = l.uptimeMS()
	}
	id, err := l.enqueuePatiently(&preq)
	if err != nil {
		return nil, nil, err
	}
	cw := l.newCapacityWaiter(&args.Capacity)
	fail := func(err error) (*Lease, *Lease, error) {
		_ = cw.leave()
		_ = l.End(id)
		return nil, nil, err
	}
	announced := false
	var turnSinceMS int64  // when the pool last came free for it; 0 while it is not
	passed := false        // it has let others pass during this wait
	recorded := poolWait{} // what its pool row says
	record := func(w poolWait) error {
		if w == recorded {
			return nil
		}
		err := l.setPoolWait(id, w, recorded.atTurn)
		if err == nil {
			recorded = w
		} else if isBusy(err) {
			return nil // the next visit tries again
		}
		return err
	}
	for {
		// A waiter that let others pass does not then stop them: capacity,
		// not the pool, is what it was waiting for.
		standing, turn, atTurn, _, err := l.visitPool(id, args.Pool.Size, poolVisit{noPreempt: passed})
		if isBusy(err) {
			l.sleep(l.jittered(poolPollInterval))
			continue
		}
		if err != nil {
			return fail(err)
		}
		if standing == StandingLapsed {
			// Same waiter, same arrival time: see Acquire.
			if err := l.End(id); err != nil && !isBusy(err) {
				return fail(err)
			}
			if id, err = l.enqueuePatiently(&preq); err != nil {
				return fail(err)
			}
			recorded, turnSinceMS = poolWait{}, 0
			continue
		}
		if recorded.atTurn && !atTurn {
			// Another waiter took the last slot: this one is asked first
			// again, with the whole grace time.
			recorded, turnSinceMS = poolWait{}, 0
		}
		if !turn {
			// Not the pool's turn: hold no place in the capacity queue,
			// where a waiter at the head would hold back others.
			turnSinceMS = 0
			if err := record(poolWait{}); err != nil {
				return fail(err)
			}
			if cw.id != 0 {
				clearCapacityWait()
			}
			if err := cw.leave(); err != nil {
				return fail(err)
			}
			if !announced && args.Pool.Waiting != nil {
				announced = true
				args.Pool.Waiting()
			}
			l.sleep(l.jittered(poolPollInterval))
			continue
		}

		capLease, err := cw.visit()
		if err != nil {
			return fail(err)
		}
		if capLease == nil {
			now := l.uptimeMS()
			if turnSinceMS == 0 {
				turnSinceMS = now
			}
			yields := !cw.draining && now-turnSinceMS >= poolTurnGrace.Milliseconds()
			passed = passed || yields
			if err := record(poolWait{needs: args.Capacity.Needs, atTurn: true, yields: yields}); err != nil {
				return fail(err)
			}
			l.sleep(l.jittered(poolPollInterval))
			continue
		}

		for {
			standing, _, _, lapsed, err := l.visitPool(id, args.Pool.Size, poolVisit{take: true, noPreempt: passed})
			if isBusy(err) {
				l.sleep(l.jittered(poolPollInterval))
				continue
			}
			if err != nil {
				_ = capLease.Release()
				return fail(err)
			}
			if standing == StandingHolding {
				return l.heldPoolLease(id, &args.Pool, lapsed), capLease, nil
			}
			break
		}
		// Overtaken between the two admissions, or the pool row lapsed:
		// give the capacity back and wait in the pool again. The next
		// visit finds the place (or rejoins with the same arrival time).
		if err := capLease.Release(); err != nil && !isBusy(err) {
			return fail(err)
		}
	}
}

// poolTurnGrace is how long a waiter that has the pool's turn but not yet
// its capacity keeps later waiters back. The load of the pool's last holder
// can stay in the reading for one sample lifetime after it leaves.
const poolTurnGrace = defaultCapacityMaxAge

// A poolWait is what a pool waiter with needs records on its pool row.
type poolWait struct {
	needs  CapacityNeeds
	atTurn bool // the pool would admit it; it waits only for capacity
	yields bool // later waiters may pass it meanwhile
}

// A capacityGrant is what a [needs: …] holder was admitted with: its
// needs, the machine's free capacity when it was admitted, and when
// that grant was written.
type capacityGrant struct {
	Needs       CapacityNeeds   `json:"needs"`
	Free        CapacityReading `json:"free"`
	GrantedUpMS int64           `json:"granted_up_ms,omitempty"`
	Version     string          `json:"version,omitempty"`
	// A waiting head records when this drain first ran out of holders.
	EmptySinceMS int64 `json:"empty_since_ms,omitempty"`
	// DrainFromUpMS is where a capacity waiter's drain cycle began; 0
	// means when it joined (queued_up_ms).
	DrainFromUpMS int64 `json:"drain_from_up_ms,omitempty"`
	// AtTurn and Yields are poolWait's, on a waiter's row in its own pool.
	AtTurn bool `json:"at_turn,omitempty"`
	Yields bool `json:"yields,omitempty"`
}

// A holder that has just started has not yet shown its load in the
// reading. After this long the load is in the reading, and keeping the
// claim would count it twice when other load falls at the same time.
// Three minutes covers a gate's setup (baseline-check, vet, compile)
// on a loaded machine, which often runs past 90 seconds before the
// holder's cores appear. CV_CAPACITY_CLAIM_TTL overrides it.
const (
	defaultCapacityClaimTTL = 3 * time.Minute
	capacityClaimTTLEnv     = "CV_CAPACITY_CLAIM_TTL"
)

func capacityClaimTTL() time.Duration {
	return envDuration(capacityClaimTTLEnv, defaultCapacityClaimTTL)
}

// Give smaller jobs ten minutes to pass, then allow a last 20-minute
// filler to finish (TestSteadySmallJobsDoNotStarveALargeHead) and one
// sample lifetime for its load to disappear. Repeat even if a holder
// never exits. A head that fits always wins, including during backfill.
// The drain window counts only time the head spends in the queue: a pool
// head leaves it while another job has its pool (resumeDrain).
const (
	capacityHeadDrainAfter = 10 * time.Minute
	capacityDrainLimit     = 20*time.Minute + defaultCapacityMaxAge
)

// drainRemaining runs under the admission write lock. Once the last
// holder leaves, protect against a stale low reading for one sample
// lifetime, then let fitting jobs through for the rest of this cycle.
// Record that observation on the head so another poller (or the first
// new holder) cannot restart the grace period. Count live holders even
// after their claims expire.
func drainRemaining(tx *sql.Tx, id, queued, now int64, head capacityGrant, holders int) (time.Duration, error) {
	waited := time.Duration(now-cmp.Or(head.DrainFromUpMS, queued)) * time.Millisecond
	elapsed := waited%(capacityHeadDrainAfter+capacityDrainLimit) - capacityHeadDrainAfter
	if elapsed < 0 {
		return 0, nil
	}
	left := capacityDrainLimit - elapsed
	if head.EmptySinceMS < now-elapsed.Milliseconds() {
		if holders > 0 {
			return left, nil
		}
		head.EmptySinceMS = now
		data, err := json.Marshal(head)
		if err != nil {
			return 0, err
		}
		if _, err := tx.Exec(`UPDATE lease SET capacity = ? WHERE id = ?`, string(data), id); err != nil {
			return 0, err
		}
	}
	return min(left, defaultCapacityMaxAge-time.Duration(now-head.EmptySinceMS)*time.Millisecond), nil
}

func waiterNeedsJSON(needs CapacityNeeds, drainFromUpMS int64) string {
	if needs.Empty() {
		return ""
	}
	b, err := json.Marshal(capacityGrant{Needs: needs, Version: thisBinaryID(), DrainFromUpMS: drainFromUpMS})
	if err != nil {
		return ""
	}
	return string(b)
}

// thisBinaryID is the version of the cv process writing the lease, so
// `cv -pools` can tell a waiter that started on an older binary from
// one that started after an install. The executable path is the same.
func thisBinaryID() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	rev := ""
	dirty := false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
			if len(rev) > 12 {
				rev = rev[:12]
			}
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	ver := info.Main.Version
	if ver == "" || ver == "(devel)" {
		if rev == "" {
			return "dev"
		}
		if dirty {
			return rev + "-dirty"
		}
		return rev
	}
	return ver
}

func waiterBinary(pid int, capacity string) string {
	bin := processBinary(pid)
	g, ok := parseCapacityRecord(capacity)
	if !ok || g.Version == "" {
		return bin
	}
	if bin == "" {
		return g.Version
	}
	return bin + "@" + g.Version
}

func parseCapacityRecord(text string) (capacityGrant, bool) {
	if text == "" {
		return capacityGrant{}, false
	}
	var g capacityGrant
	if json.Unmarshal([]byte(text), &g) != nil {
		return capacityGrant{}, false
	}
	return g, true
}

func grantStillClaimed(g capacityGrant, nowMS int64, admittedAt string, wall time.Time) bool {
	ttl := capacityClaimTTL()
	if g.GrantedUpMS > 0 {
		return nowMS-g.GrantedUpMS < ttl.Milliseconds()
	}
	if admitted, err := time.Parse(time.RFC3339Nano, admittedAt); err == nil {
		return wall.Sub(admitted) < ttl
	}
	return true
}

// unclaimed is the capacity in reading that the current holders have not
// already been granted (🎯T6.11). A holder's load takes time to show in
// the reading, so a burst admitted against one reading would all see the
// same free capacity. Each holder's need counts against the reading until
// its load appears: the drop in free capacity since the earliest holder
// was admitted is taken as holders' load already counted, up to what
// they were granted, so a need is never counted twice.
func unclaimed(reading CapacityReading, grants []capacityGrant) CapacityReading {
	if len(grants) == 0 || !reading.Available {
		return reading
	}
	base := firstAdmitted(grants).Free
	var claims CapacityNeeds
	for _, g := range grants {
		claims.MemBytes += g.Needs.MemBytes
		claims.DiskBytes += g.Needs.DiskBytes
		claims.CPUCores += g.Needs.CPUCores
		claims.CPUPct += g.Needs.CPUPct
	}
	pending := func(claimed, baseline, now float64) float64 {
		shown := min(max(baseline-now, 0), claimed)
		return claimed - shown
	}
	out := reading
	out.FreeMem -= int64(pending(float64(claims.MemBytes), float64(base.FreeMem), float64(reading.FreeMem)))
	out.FreeDisk -= int64(pending(float64(claims.DiskBytes), float64(base.FreeDisk), float64(reading.FreeDisk)))
	out.FreeCPU -= pending(claims.CPUCores, base.FreeCPU, reading.FreeCPU)
	out.FreeCPUPct -= pending(claims.CPUPct, base.FreeCPUPct, reading.FreeCPUPct)
	return out
}

// firstAdmitted is the holder whose grant was written first. Lease id
// order is enqueue order, and backfill can admit a later id first.
func firstAdmitted(grants []capacityGrant) capacityGrant {
	best := grants[0]
	// Legacy grants have no uptime. Keep the query's admitted_at order
	// when the earliest grant predates that field.
	if best.GrantedUpMS == 0 {
		return best
	}
	for _, g := range grants[1:] {
		if g.GrantedUpMS > 0 && g.GrantedUpMS < best.GrantedUpMS {
			best = g
		}
	}
	return best
}

// tryAdmitCapacity admits waiter id when its needs fit what reading has
// left after the current holders' grants. The head is admitted first when
// it fits. A later waiter can pass a blocked or unknown head outside
// the bounded drain windows. While the waiter waits, it returns why.
func (l *Ledger) tryAdmitCapacity(id int64, reading CapacityReading, needs CapacityNeeds) (Standing, string, error) {
	standing, reason, _, err := l.visitCapacity(id, reading, needs)
	return standing, reason, err
}

// visitCapacity is tryAdmitCapacity, additionally returning whether the
// queue is draining for this waiter: it is the head, and cv is holding
// fitting jobs back so that capacity collects for it.
func (l *Ledger) visitCapacity(id int64, reading CapacityReading, needs CapacityNeeds) (Standing, string, bool, error) {
	var standing Standing
	var reason string
	var draining bool
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		draining = false
		now := l.uptimeMS()
		boot := l.clock.BootID()

		var state, stored, headJob string
		var priority, queuedUp, expires int64
		err := tx.QueryRow(`SELECT state, priority, queued_up_ms, expires_up_ms, capacity, job_id FROM lease WHERE id = ? AND `+leaseCounts,
			id, boot, now).Scan(&state, &priority, &queuedUp, &expires, &stored, &headJob)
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
		if stored == "" && !needs.Empty() {
			stored = waiterNeedsJSON(needs, 0)
			if _, err := tx.Exec(`UPDATE lease SET capacity = ? WHERE id = ? AND state = ?`, stored, id, leaseWaiting); err != nil {
				return err
			}
		}

		var grants []capacityGrant
		holders := 0
		rows, err := tx.Query(`SELECT capacity, COALESCE(admitted_at, '') FROM lease WHERE pool = ? AND state = ? AND `+leaseCounts+` ORDER BY admitted_at, id`,
			capacityPoolName, leaseHolding, boot, now)
		if err != nil {
			return err
		}
		wall := l.clock.Wall()
		for rows.Next() {
			holders++
			var text, admittedAt string
			if err := rows.Scan(&text, &admittedAt); err != nil {
				rows.Close()
				return err
			}
			g, ok := parseCapacityRecord(text)
			if !ok || g.Needs.Empty() {
				continue
			}
			if grantStillClaimed(g, now, admittedAt, wall) {
				grants = append(grants, g)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		left := unclaimed(reading, grants)
		fits, why, cpuOnlyShort := left.fitsDetail(needs)
		reason = why

		queue, err := queueOrder(tx, capacityPoolName, boot, now)
		if err != nil {
			return err
		}
		atHead := len(queue) > 0 && queue[0] == id
		admit := fits && atHead
		if !admit && len(queue) > 0 && (atHead || fits) {
			headCap, headQueued := stored, queuedUp
			if !atHead {
				if err := tx.QueryRow(`SELECT capacity, queued_up_ms, job_id FROM lease WHERE id = ?`, queue[0]).Scan(&headCap, &headQueued, &headJob); err != nil {
					return err
				}
			}
			head, _ := parseCapacityRecord(headCap)
			if atHead {
				head.Needs = needs
			}
			headFits, shortage, _ := left.fitsDetail(head.Needs)
			if head.Needs.Empty() {
				headFits, shortage = false, "unknown needs"
			}
			if headFits {
				reason = "higher-priority work queued ahead"
			} else {
				remaining, err := drainRemaining(tx, queue[0], headQueued, now, head, holders)
				if err != nil {
					return err
				}
				admit = fits && remaining <= 0
				draining = atHead && remaining > 0
				if reading.Available && !admit {
					load := fmt.Sprintf("%d cv capacity holders", holders)
					if holders == 0 {
						load = "no cv capacity holders, check outside load"
					}
					who := fmt.Sprintf("lease %d", queue[0])
					if headJob != "" {
						who = "job " + headJob
					}
					reason = fmt.Sprintf("queue head %s needs capacity (%s, %s)", who, shortage, load)
					if remaining > 0 {
						reason += fmt.Sprintf(", draining for at most %s", (remaining + time.Second - time.Millisecond).Truncate(time.Second))
					} else {
						reason += ", fitting jobs may pass"
					}
				}
			}
		}
		if admit {
			grant := ""
			if reading.Available && !needs.Empty() {
				b, err := json.Marshal(capacityGrant{Needs: needs, Free: reading, GrantedUpMS: now, Version: thisBinaryID()})
				if err != nil {
					return err
				}
				grant = string(b)
			}
			_, err := tx.Exec(`UPDATE lease SET state = ?, admitted_at = ?, expires_up_ms = ?, capacity = ? WHERE id = ?`,
				leaseHolding, l.wallText(), now+leaseTTL.Milliseconds(), grant, id)
			standing = StandingHolding
			return err
		}
		if !fits && atHead && reading.Available && !reading.FromHost {
			waiterRank := priority + (now-queuedUp)/agingInterval.Milliseconds()
			if cpuOnlyShort {
				// Pause is offered only when CPU is the short resource.
				if _, err := tx.Exec(`
					UPDATE lease SET preempt_action = 'pause'
					WHERE pool = ? AND state = ? AND preempt = 'pause' AND preempt_action = '' AND priority < ? AND `+leaseCounts,
					capacityPoolName, leaseHolding, waiterRank, boot, now); err != nil {
					return err
				}
			}
			// If memory/disk is short (or no pauseable holder exists),
			// tag one lower-priority [preempt: kill] holder to yield.
			var alreadyKilling int
			if err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND state = ? AND preempt_action = 'kill' AND `+leaseCounts,
				capacityPoolName, leaseHolding, boot, now).Scan(&alreadyKilling); err != nil {
				return err
			}
			if alreadyKilling == 0 {
				var victimID int64
				err := tx.QueryRow(`
					SELECT id FROM lease
					WHERE pool = ? AND state = ? AND preempt = 'kill' AND preempt_action = '' AND priority < ? AND `+leaseCounts+`
					ORDER BY priority ASC, id DESC LIMIT 1`,
					capacityPoolName, leaseHolding, waiterRank, boot, now).Scan(&victimID)
				if err == nil {
					if _, err := tx.Exec(`UPDATE lease SET preempt_action = 'kill' WHERE id = ? AND ended_at IS NULL`, victimID); err != nil {
						return err
					}
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
		}

		standing = StandingWaiting
		if expires-now <= (leaseTTL - leaseRenewAfter).Milliseconds() {
			_, err = tx.Exec(`UPDATE lease SET expires_up_ms = ? WHERE id = ?`, now+leaseTTL.Milliseconds(), id)
		}
		return err
	})
	if err != nil {
		return 0, "", false, fmt.Errorf("ledger: capacity lease %d: %w", id, err)
	}
	return standing, reason, draining, nil
}

// JobLeases returns active user-pool leases grouped by detached job id.
func (l *Ledger) JobLeases() (map[string][]LeaseSnapshot, error) {
	pools, err := l.PoolSnapshots(nil)
	if err != nil {
		return nil, err
	}
	out := map[string][]LeaseSnapshot{}
	for _, p := range pools {
		for _, h := range p.Holders {
			if h.JobID != "" {
				out[h.JobID] = append(out[h.JobID], h)
			}
		}
		for _, w := range p.Waiters {
			if w.JobID != "" {
				out[w.JobID] = append(out[w.JobID], w)
			}
		}
	}
	return out, nil
}

// ClaimSubmission records that a submission key belongs to jobID, unless
// another job claimed it first. It returns the job that owns the key:
// jobID when this call won, the earlier job otherwise.
func (l *Ledger) ClaimSubmission(submission, jobID string) (owner string, err error) {
	err = l.write(l.patience(), func(tx *sql.Tx) error {
		if _, err := tx.Exec(`INSERT INTO job_submission (submission, job_id, submitted_at) VALUES (?, ?, ?)
			ON CONFLICT (submission) DO NOTHING`, submission, jobID, l.wallText()); err != nil {
			return err
		}
		return tx.QueryRow(`SELECT job_id FROM job_submission WHERE submission = ?`, submission).Scan(&owner)
	})
	if err != nil {
		return "", fmt.Errorf("ledger: claiming submission for job %s: %w", jobID, err)
	}
	return owner, nil
}

// SubmissionOwner returns the job that claimed a submission key, or ""
// when no job has claimed it yet.
func (l *Ledger) SubmissionOwner(submission string) (string, error) {
	var owner string
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		err := tx.QueryRow(`SELECT job_id FROM job_submission WHERE submission = ?`, submission).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			owner = ""
			return nil
		}
		return err
	})
	if err != nil {
		return "", fmt.Errorf("ledger: reading submission: %w", err)
	}
	return owner, nil
}
