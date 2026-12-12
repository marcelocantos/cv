// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Naming and breaking a pool deadlock (🎯T37).
//
// A holder that runs cv work needing its own pool uses its own slot
// (reentrant.go). When it cannot be recognised, because the work lost the
// environment that says whose it is, the pool can fill with holders that
// each wait for work that needs the pool: nobody can finish, and without
// this the waiters wait for ever.
//
// The pool is deadlocked when every slot is held by a command whose own
// process group also contains a waiter for the same pool. A waiter is in a
// holder's group when its process is (a foreground cv), or when the cv -d
// that submitted its job ran there (the submitter records its group in the
// job's environment as submitGroupEnv). Nothing else can free a slot: each
// holder is blocked on a request only a slot can satisfy. The condition
// must also have held for deadlockAfter, so a holder that submits work and
// is about to finish is left alone, and an ordinary busy pool, whose
// holders run commands that wait for nothing, never matches. The newest
// waiter in the cycle then fails, naming it, so its holder can end and the
// rest drain.

package cv

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	// submitGroupEnv carries the process group of the cv -d that submitted a
	// job, in the job's environment.
	submitGroupEnv = "CV_SUBMIT_PGID"
	// deadlockAfterEnv overrides how long a pool must have been deadlocked
	// before a waiter fails. For tests and for a machine that wants it
	// shorter or longer.
	deadlockAfterEnv     = "CV_DEADLOCK_AFTER"
	defaultDeadlockAfter = time.Minute
	deadlockCheckEvery   = 2 * time.Second
	// noteFile, in a job's directory, is shown by cv -status ID.
	noteFile = "note"
)

func deadlockAfter() time.Duration {
	if d, err := time.ParseDuration(os.Getenv(deadlockAfterEnv)); err == nil && d > 0 {
		return d
	}
	return defaultDeadlockAfter
}

// WithSubmitGroup returns env with the calling process's group recorded as
// the submitter's, replacing any inherited one.
func WithSubmitGroup(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, submitGroupEnv+"=") {
			out = append(out, kv)
		}
	}
	return append(out, submitGroupEnv+"="+strconv.Itoa(processGroupOf(os.Getpid())))
}

// PoolDeadlockError is returned to the waiter that breaks a pool deadlock.
type PoolDeadlockError struct{ Message string }

func (e *PoolDeadlockError) Error() string { return e.Message }

type poolMember struct {
	id         int64
	pid, pgid  int
	jobID, own string
}

// groups returns the process groups a waiter is in: its own, and the one
// its job's submitter ran in.
func (w poolMember) groups() []int {
	var gs []int
	if g := processGroupOf(w.pid); g > 1 {
		gs = append(gs, g)
	}
	if w.jobID != "" {
		if dir, err := jobDir(w.jobID); err == nil {
			var job Job
			if readJSONFile(filepath.Join(dir, "job.json"), &job) == nil {
				if g, err := strconv.Atoi(envValue(job.Env, submitGroupEnv)); err == nil && g > 1 {
					gs = append(gs, g)
				}
			}
		}
	}
	return gs
}

// poolCycle reports whether pool is deadlocked now, and the waiter that
// should fail: the newest one holding a holder blocked. cycle is "" when
// the pool is not deadlocked.
func (l *Ledger) poolCycle(pool string, size int) (cycle string, newest int64) {
	var holders, waiters []poolMember
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		holders, waiters = nil, nil
		rows, err := tx.Query(`SELECT id, state, pid, pgid, job_id, owner FROM lease WHERE pool = ? AND `+leaseCounts+` ORDER BY id`,
			pool, l.clock.BootID(), l.uptimeMS())
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var m poolMember
			var state string
			if err := rows.Scan(&m.id, &state, &m.pid, &m.pgid, &m.jobID, &m.own); err != nil {
				return err
			}
			if state == leaseHolding {
				holders = append(holders, m)
			} else {
				waiters = append(waiters, m)
			}
		}
		return rows.Err()
	})
	if err != nil || len(holders) < size || len(waiters) == 0 {
		return "", 0
	}
	waiterGroups := make([][]int, len(waiters))
	for i, w := range waiters {
		waiterGroups[i] = w.groups()
	}
	blockers := map[int64]bool{}
	var held []string
	for _, h := range holders {
		if h.pgid <= 1 {
			return "", 0 // just admitted, command not started: it can still finish
		}
		blocked := false
		for i, w := range waiters {
			for _, g := range waiterGroups[i] {
				if g == h.pgid {
					blocked = true
					blockers[w.id] = true
				}
			}
		}
		if !blocked {
			return "", 0
		}
		held = append(held, fmt.Sprintf("lease %d (%s)", h.id, shorten(h.own)))
	}
	for id := range blockers {
		newest = max(newest, id)
	}
	return fmt.Sprintf("pool %q is deadlocked: all %d slots are held by commands that each wait for work that needs a slot in the same pool, so none can finish: %s",
		pool, size, strings.Join(held, "; ")), newest
}

func shorten(s string) string {
	if len(s) > 60 {
		return s[:57] + "..."
	}
	return s
}

// noteJob records a message cv -status ID shows for the detached job this
// process is, if it is one.
func noteJob(msg string) {
	id := CurrentJobID()
	if id == "" {
		return
	}
	if dir, err := jobDir(id); err == nil {
		_ = os.WriteFile(filepath.Join(dir, noteFile), []byte(msg+"\n"), 0o600)
	}
}
