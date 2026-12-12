// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

type fakeCapacitySource struct {
	mu      sync.Mutex
	reading CapacityReading
}

func (f *fakeCapacitySource) Endpoint() string { return "http://fake-loadmon" }

func (f *fakeCapacitySource) Read() (CapacityReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reading, nil
}

func (f *fakeCapacitySource) Set(r CapacityReading) {
	f.mu.Lock()
	f.reading = r
	f.mu.Unlock()
}

func TestParseCapacityNeeds(t *testing.T) {
	n, err := ParseCapacityNeeds("mem=8G cpu=4 disk=20G")
	if err != nil {
		t.Fatalf("ParseCapacityNeeds: %v", err)
	}
	if n.MemBytes != 8*1024*1024*1024 {
		t.Errorf("MemBytes = %d, want 8 GiB", n.MemBytes)
	}
	if n.CPUCores != 4 {
		t.Errorf("CPUCores = %v, want 4", n.CPUCores)
	}
	if n.DiskBytes != 20*1024*1024*1024 {
		t.Errorf("DiskBytes = %d, want 20 GiB", n.DiskBytes)
	}

	pct, err := ParseCapacityNeeds("cpu=50% mem=512M")
	if err != nil {
		t.Fatalf("ParseCapacityNeeds pct: %v", err)
	}
	if pct.CPUPct != 50 || pct.MemBytes != 512*1024*1024 {
		t.Errorf("unexpected pct parse: %+v", pct)
	}

	for _, bad := range []string{"", "mem=", "mem=abc", "cpu=0", "cpu=120%", "gpu=1", "nope"} {
		if _, err := ParseCapacityNeeds(bad); err == nil {
			t.Errorf("ParseCapacityNeeds(%q) succeeded, want error", bad)
		}
	}
}

func TestAcquireCapacityHoldsUntilFreeAndRespectsPriority(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)

	const gib = int64(1024 * 1024 * 1024)
	src := &fakeCapacitySource{
		reading: CapacityReading{Available: true, FreeMem: 2 * gib, FreeCPU: 1},
	}

	low, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Priority: 0, Owner: "low"})
	if err != nil {
		t.Fatal(err)
	}
	high, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Priority: 5, Owner: "high"})
	if err != nil {
		t.Fatal(err)
	}

	// Capacity short: neither is admitted.
	needs, _ := ParseCapacityNeeds("mem=8G")
	fits, _ := src.reading.Fits(needs)
	if fits {
		t.Fatal("2G should not fit 8G")
	}
	if st, _, err := l.tryAdmitCapacity(high, src.reading, needs); err != nil || st != StandingWaiting {
		t.Fatalf("high standing while short = (%d, %v), want waiting", st, err)
	}

	// Capacity returns: high-priority waiter is admitted, low must wait behind high.
	src.Set(CapacityReading{Available: true, FreeMem: 16 * gib, FreeCPU: 8})
	fits, _ = src.reading.Fits(needs)
	if !fits {
		t.Fatal("16G should fit 8G")
	}
	if st, _, err := l.tryAdmitCapacity(low, src.reading, needs); err != nil || st != StandingWaiting {
		t.Fatalf("low jumped ahead of high: (%d, %v)", st, err)
	}
	if st, _, err := l.tryAdmitCapacity(high, src.reading, needs); err != nil || st != StandingHolding {
		t.Fatalf("high not admitted when capacity returned: (%d, %v)", st, err)
	}
	// Now low is head of queue and fits.
	if st, _, err := l.tryAdmitCapacity(low, src.reading, needs); err != nil || st != StandingHolding {
		t.Fatalf("low not admitted once head: (%d, %v)", st, err)
	}
}

func TestAcquireCapacityAdmitsWhenLoadmonUnavailable(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	src := &fakeCapacitySource{reading: CapacityReading{Available: false}}
	needs, _ := ParseCapacityNeeds("mem=64G")

	warned := 0
	lease, err := l.AcquireCapacity(&AcquireCapacityArgs{
		LeaseRequest: LeaseRequest{Owner: "test"},
		Needs:        needs,
		Source:       src,
		Unavailable:  func(string) { warned++ },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if warned != 1 {
		t.Fatalf("Unavailable called %d times, want 1", warned)
	}
}

// 🎯T6.11: a burst of jobs is admitted against one reading only as far as
// that reading goes. With 8 cores free and the load not yet risen, at most
// two cpu=4 jobs hold at once, and the next is admitted when one ends.
func TestABurstIsAdmittedOnlyAsFarAsTheReadingGoes(t *testing.T) {
	l := testLedger(t, newFakeClock())
	reading := CapacityReading{Available: true, FreeCPU: 8}
	needs, _ := ParseCapacityNeeds("cpu=4")
	var ids []int64
	for range 4 {
		id, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Owner: "burst"})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	holding := func() int {
		n := 0
		for _, id := range ids {
			st, _, err := l.tryAdmitCapacity(id, reading, needs)
			if err != nil {
				t.Fatal(err)
			}
			if st == StandingHolding {
				n++
			}
		}
		return n
	}
	if n := holding(); n != 2 {
		t.Fatalf("%d of 4 cpu=4 jobs admitted against 8 free cores, want 2", n)
	}
	if n := holding(); n != 2 {
		t.Fatalf("%d holding on a second pass with the reading unchanged, want 2", n)
	}
	if err := l.End(ids[0]); err != nil {
		t.Fatal(err)
	}
	ids = ids[1:]
	if n := holding(); n != 2 {
		t.Fatalf("%d holding after one ended, want 2 (one more admitted)", n)
	}
}

// Once holders' load shows in the reading, their needs are not counted a
// second time.
func TestAHoldersLoadIsNotCountedTwice(t *testing.T) {
	l := testLedger(t, newFakeClock())
	needs, _ := ParseCapacityNeeds("cpu=4")
	admit := func(reading CapacityReading) Standing {
		t.Helper()
		id, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Owner: "job"})
		if err != nil {
			t.Fatal(err)
		}
		st, _, err := l.tryAdmitCapacity(id, reading, needs)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	before := CapacityReading{Available: true, FreeCPU: 12}
	if admit(before) != StandingHolding || admit(before) != StandingHolding {
		t.Fatal("two cpu=4 jobs against 12 free cores were not both admitted")
	}
	// The two holders now use their 8 cores: 4 are free, and 4 is what a
	// third needs.
	if st := admit(CapacityReading{Available: true, FreeCPU: 4}); st != StandingHolding {
		t.Fatalf("third job against 4 free cores with the holders' load shown: standing %d, want holding", st)
	}
}

func TestUnclaimedCapacity(t *testing.T) {
	g := func(cpu, free float64) capacityGrant {
		return capacityGrant{Needs: CapacityNeeds{CPUCores: cpu}, Free: CapacityReading{Available: true, FreeCPU: free}}
	}
	for _, tc := range []struct {
		name   string
		now    float64
		grants []capacityGrant
		want   float64
	}{
		{"no holders", 8, nil, 8},
		{"load not yet shown", 8, []capacityGrant{g(4, 8), g(4, 8)}, 0},
		{"load half shown", 6, []capacityGrant{g(4, 8)}, 4},
		{"load fully shown", 4, []capacityGrant{g(4, 8)}, 4},
		{"more load than granted", 2, []capacityGrant{g(4, 8)}, 2},
		{"load went away", 10, []capacityGrant{g(4, 8)}, 6},
	} {
		got := unclaimed(CapacityReading{Available: true, FreeCPU: tc.now}, tc.grants).FreeCPU
		if got != tc.want {
			t.Errorf("%s: unclaimed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// What loadmon really reports decides the brake and the hold. The first
// file is a response recorded from the loadmon running on this machine
// on 2026-12-12 (its level is busy only because the disk is low); the
// others are that response with the one state changed that loadmon's
// Rules.swift defines: cpu is ok or busy, memory is ok, warn or critical,
// and nothing makes cpu "critical".
func TestRecordedLoadmonResponsesMapToBrakeAndBusy(t *testing.T) {
	for _, c := range []struct {
		file        string
		brake, busy bool
	}{
		{"recorded-2026-12-12-cpu-ok-level-busy-disk-low.json", false, false},
		{"derived-cpu-busy.json", false, true},
		{"derived-memory-warn.json", false, true},
		{"derived-memory-critical.json", true, false},
	} {
		body, err := os.ReadFile(filepath.Join("testdata", "loadmon", c.file))
		if err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Write(body)
		}))
		t.Setenv(loadmonEnvVar, srv.URL)
		reading, err := NewLoadmonSource().Read()
		srv.Close()
		if err != nil || !reading.Available {
			t.Fatalf("%s: %+v, %v", c.file, reading, err)
		}
		if (reading.Brake != "") != c.brake || (reading.Busy != "") != c.busy {
			t.Errorf("%s: brake %q, busy %q; want brake %v, busy %v", c.file, reading.Brake, reading.Busy, c.brake, c.busy)
		}
	}
}
