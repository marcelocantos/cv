// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/marcelocantos/cv"
)

// cv -pools says which waiter waits only for capacity, for what, and
// whether it keeps the others waiting (🎯T61).
func TestPoolsShowsAWaiterThatWaitsForCapacity(t *testing.T) {
	m := newMachine(t)
	path := filepath.Join(m.root, "state", "ledger.db")
	ledger, err := cv.OpenLedger(path)
	if err != nil {
		t.Fatal(err)
	}
	defer ledger.Close()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// A head's row says this once the pool would admit it (ledger.go).
	for _, w := range []struct{ pool, owner, record string }{
		{"holding", "holder-head", `{"needs":{"CPUCores":6},"at_turn":true}`},
		{"passing", "yielding-head", `{"needs":{"CPUCores":6},"at_turn":true,"yields":true}`},
		{"passing", "plain", ""},
	} {
		id, err := ledger.Enqueue(&cv.LeaseRequest{Pool: w.pool, Owner: w.owner})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE lease SET capacity = ? WHERE id = ?`, w.record, id); err != nil {
			t.Fatal(err)
		}
	}

	text, err := m.cv(t.TempDir(), "-pools").CombinedOutput()
	if err != nil {
		t.Fatalf("cv -pools: %v\n%s", err, text)
	}
	for _, want := range []string{
		"wait#1:holder-head[p0->0] waits for capacity (cpu=6), holds the turn",
		"wait#1:yielding-head[p0->0] waits for capacity (cpu=6), others may pass",
	} {
		if !strings.Contains(string(text), want) {
			t.Errorf("cv -pools does not say %q:\n%s", want, text)
		}
	}
	if n := strings.Count(string(text), "waits for capacity"); n != 2 {
		t.Errorf("cv -pools says %d waiters wait for capacity, want 2:\n%s", n, text)
	}

	out, err := m.cv(t.TempDir(), "-pools", "-json").Output()
	if err != nil {
		t.Fatalf("cv -pools -json: %v", err)
	}
	var pools []struct {
		Waiters []map[string]any `json:"waiters"`
	}
	if err := json.Unmarshal(out, &pools); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	got := map[any][2]any{}
	for _, p := range pools {
		for _, w := range p.Waiters {
			got[w["owner"]] = [2]any{w["waits_for"], w["lets_pass"]}
		}
	}
	for owner, want := range map[string][2]any{
		"holder-head":   {"cpu=6", nil},
		"yielding-head": {"cpu=6", true},
		"plain":         {nil, nil},
	} {
		if got[owner] != want {
			t.Errorf("-pools -json %s: waits_for, lets_pass = %v, want %v\n%s", owner, got[owner], want, out)
		}
	}
}
