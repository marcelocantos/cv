// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// A pool slot is held by a tree of processes, not by one process (🎯T37).
// A command that holds a slot in pool P and then runs cv work that asks
// for P, a rule with [pool: P] or a foreground `cv -pool P`, uses the slot
// it has rather than queueing for another one: otherwise a full pool of
// such holders each wait for a slot only another holder can free.
//
// The holder recognises its own tree by the leases it passes down in the
// environment. A process that has lost the environment is not recognised
// and queues like anyone else; deadlock.go catches the cycle that can
// leave behind.

package cv

import (
	"database/sql"
	"os"
	"strings"
)

// heldLeasesEnv lists the slots the running process tree holds, as
// "pool=token" entries separated by spaces. Each leased command adds its own
// to what it inherited, so work nested two slots deep sees both.
const heldLeasesEnv = "CV_HELD_LEASES"

// withHeldLease returns env with the lease on pool (identified by token)
// added to heldLeasesEnv.
func withHeldLease(env []string, pool, token string) []string {
	entries := []string{pool + "=" + token}
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, heldLeasesEnv+"="); ok {
			entries = append(strings.Fields(v), entries...)
			continue
		}
		out = append(out, kv)
	}
	return append(out, heldLeasesEnv+"="+strings.Join(entries, " "))
}

// HoldsOwnSlot reports whether this process runs inside a command that
// holds a live slot in pool: the token it inherited for that pool names a
// holding lease in the ledger. A token whose lease has ended proves nothing.
func (l *Ledger) HoldsOwnSlot(pool string) bool {
	var tokens []string
	for _, entry := range strings.Fields(os.Getenv(heldLeasesEnv)) {
		if p, token, ok := strings.Cut(entry, "="); ok && p == pool && token != "" {
			tokens = append(tokens, token)
		}
	}
	for _, token := range tokens {
		held := false
		err := l.write(l.patience(), func(tx *sql.Tx) error {
			var n int
			err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND token = ? AND state = ? AND `+leaseCounts,
				pool, token, leaseHolding, l.clock.BootID(), l.uptimeMS()).Scan(&n)
			held = n > 0
			return err
		})
		if err == nil && held {
			return true
		}
	}
	return false
}
