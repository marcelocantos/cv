// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

// Slot reuse (🎯T37), for one case only. A detached ad-hoc command that
// this feature admitted to the default pool (implicit_pool) holds that slot
// for its whole process tree. cv work inside the tree that asks for
// default, a rule with [pool: default] or a foreground cv -pool default,
// uses the slot rather than queueing for another: otherwise a pool full of
// such commands each wait for a slot only another of them can free.
//
// Nothing else is reused. A job with an explicit -pool, any other pool, a
// cvfile job's own pools, and a detached child (which is exempt from the
// implicit pool for being nested, and shares no slot) all behave as on
// master. The holder passes its own slot down in the environment as
// heldLeasesEnv ("default=<token>"), replacing whatever it inherited, and a
// job supervisor drops it, so it names only the holder's own live slot.
// With the setting off nothing is reused.

package cv

import (
	"database/sql"
	"os"
	"strings"
)

// heldLeasesEnv names the implicit default slot the running process tree
// holds, as "default=<token>".
const heldLeasesEnv = "CV_HELD_LEASES"

// withHeldLease returns env naming the default slot (token) as the tree's
// own, replacing any inherited entry.
func withHeldLease(env []string, token string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, heldLeasesEnv+"=") {
			out = append(out, kv)
		}
	}
	return append(out, heldLeasesEnv+"="+implicitPoolValue+"="+token)
}

// HoldsOwnSlot reports whether this process runs inside a command that this
// feature admitted to pool, and whose slot is still live: the token it
// inherited names a holding lease in the ledger. Only the default pool, and
// only while the setting is on.
func (l *Ledger) HoldsOwnSlot(pool string) bool {
	if pool != implicitPoolValue || !ImplicitPoolOn() {
		return false
	}
	token, ok := strings.CutPrefix(os.Getenv(heldLeasesEnv), implicitPoolValue+"=")
	if !ok || token == "" {
		return false
	}
	held := false
	err := l.write(l.patience(), func(tx *sql.Tx) error {
		var n int
		err := tx.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND token = ? AND state = ? AND `+leaseCounts,
			pool, token, leaseHolding, l.clock.BootID(), l.uptimeMS()).Scan(&n)
		held = n > 0
		return err
	})
	return err == nil && held
}
