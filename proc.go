// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"crypto/rand"
	"fmt"
	"sync"
	"time"
)

// stalledKillGrace is how long a new holder on an exclusive pool waits
// after SIGTERM before sending SIGKILL to a stalled predecessor whose
// lease lapsed.
const stalledKillGrace = 2 * time.Second

// newToken returns a random UUID v4 used to identify a recipe or detached
// job process group so cv never signals a reused PID.
func newToken() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("cv: reading random bytes: " + err.Error())
	}
	b[6] = (b[6] & 0x0f) | 0x40 // version 4
	b[8] = (b[8] & 0x3f) | 0x80 // RFC 4122 variant
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

type trackedRecipe struct {
	pgid  int
	token string
}

var (
	activeRecipesMu sync.Mutex
	activeRecipes   = map[int]trackedRecipe{}
)

// trackRecipe registers a running recipe process group so that if cv
// itself is cancelled (SIGTERM), it terminates its separate-PGID recipes.
func trackRecipe(pgid int, token string) func() {
	activeRecipesMu.Lock()
	activeRecipes[pgid] = trackedRecipe{pgid: pgid, token: token}
	activeRecipesMu.Unlock()
	return func() {
		activeRecipesMu.Lock()
		delete(activeRecipes, pgid)
		activeRecipesMu.Unlock()
	}
}

// killActiveRecipes terminates all tracked separate-PGID recipe groups.
func killActiveRecipes(grace time.Duration) {
	activeRecipesMu.Lock()
	snapshot := make([]trackedRecipe, 0, len(activeRecipes))
	for _, r := range activeRecipes {
		snapshot = append(snapshot, r)
	}
	activeRecipesMu.Unlock()
	for _, r := range snapshot {
		_ = killVerifiedProcessGroup(r.pgid, r.token, grace)
	}
}
