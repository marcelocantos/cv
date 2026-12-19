// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Naming a possible pool deadlock (🎯T37). Diagnostic only: nothing here
// fails, cancels, delays or reorders a job.
//
// A holder that runs cv work needing its own pool uses its own slot
// (reentrant.go). Work that was not recognised, because it lost the
// environment that says whose it is, queues like anyone else, and a pool
// can fill with holders that each wait for such work: nobody can finish.
// Nothing in the ledger says who waits on whom, only who was submitted
// from where, so this can only say the pool *may* be deadlocked: every slot
// is held by a command whose own process group also contains a waiter for
// the same pool (a foreground cv in that group, or a job whose submitting
// cv -d ran there, recorded as submitGroupEnv), and those waiters have
// waited deadlockAfter. A holder that submitted work and carried on matches
// too; an ordinary busy pool, whose holders' groups hold no waiter, does
// not. cv -pools, cv -status and cv_job show the finding for a person or an
// agent to look at and clear.
//
// This is active only while the implicit-pool setting is on.

package cv

import (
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
	// deadlockAfterEnv overrides how long the waiters must have waited
	// before a pool is flagged (tests; a machine that wants it shorter).
	deadlockAfterEnv     = "CV_DEADLOCK_AFTER"
	defaultDeadlockAfter = time.Minute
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

// waiterGroups returns the process groups a waiter is in: its own, and the
// one its job's submitter ran in.
func waiterGroups(w LeaseSnapshot) []int {
	var gs []int
	if g := processGroupOf(w.PID); g > 1 {
		gs = append(gs, g)
	}
	if w.JobID != "" {
		if dir, err := jobDir(w.JobID); err == nil {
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

// PossibleDeadlocks returns, for each pool of snaps that may be deadlocked,
// a message naming its holders and waiters. It is empty while the
// implicit-pool setting is off.
func PossibleDeadlocks(snaps []PoolSnapshot) map[string]string {
	if !ImplicitPoolOn() {
		return nil
	}
	found := map[string]string{}
	after := deadlockAfter().Milliseconds()
	for _, p := range snaps {
		// A capacity queue has no slots to exhaust. Its waiters report
		// the measured shortage and drain time instead.
		if p.Size <= 0 || len(p.Holders) < p.Size || len(p.Waiters) == 0 {
			continue
		}
		groups := make([][]int, len(p.Waiters))
		for i, w := range p.Waiters {
			groups[i] = waiterGroups(w)
		}
		blockedBy := map[int]bool{}
		var holders []string
		all := true
		for _, h := range p.Holders {
			blocked := false
			if h.PGID > 1 {
				for i, w := range p.Waiters {
					if w.WaitedMS < after {
						continue
					}
					for _, g := range groups[i] {
						if g == h.PGID {
							blocked = true
							blockedBy[i] = true
						}
					}
				}
			}
			if !blocked {
				all = false
				break
			}
			holders = append(holders, describeLease(h))
		}
		if !all {
			continue
		}
		var waiters []string
		for i, w := range p.Waiters {
			if blockedBy[i] {
				waiters = append(waiters, describeLease(w))
			}
		}
		found[p.Name] = fmt.Sprintf("pool %q may be deadlocked: all %d slots are held by commands whose own process group also holds a waiter for the pool, so they may be waiting on it. Holders: %s. Waiters: %s. Nothing has been stopped; if they are stuck, cancel a waiter (cv -cancel JOB) or the holder.",
			p.Name, p.Size, strings.Join(holders, "; "), strings.Join(waiters, "; "))
	}
	return found
}

func describeLease(l LeaseSnapshot) string {
	owner := l.Owner
	if len(owner) > 60 {
		owner = owner[:57] + "..."
	}
	if l.JobID != "" {
		return fmt.Sprintf("job %s (%s)", l.JobID, owner)
	}
	return fmt.Sprintf("lease %d (%s)", l.ID, owner)
}

// possibleDeadlocks is PossibleDeadlocks over the ledger's current pools.
func (l *Ledger) possibleDeadlocks() map[string]string {
	if !ImplicitPoolOn() {
		return nil
	}
	sizes, err := LoadPoolSizes()
	if err != nil {
		return nil
	}
	snaps, err := l.PoolSnapshots(sizes)
	if err != nil {
		return nil
	}
	return PossibleDeadlocks(snaps)
}

// deadlockNote is the finding for a job that holds or waits in a flagged pool.
func deadlockNote(leases []LeaseSnapshot, flagged map[string]string) string {
	for _, lease := range leases {
		if msg := flagged[lease.Pool]; msg != "" {
			return msg
		}
	}
	return ""
}
