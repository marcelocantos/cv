// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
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
	if st, err := l.tryAdmitCapacity(high, fits, false); err != nil || st != StandingWaiting {
		t.Fatalf("high standing while short = (%d, %v), want waiting", st, err)
	}

	// Capacity returns: high-priority waiter is admitted, low must wait behind high.
	src.Set(CapacityReading{Available: true, FreeMem: 16 * gib, FreeCPU: 8})
	fits, _ = src.reading.Fits(needs)
	if !fits {
		t.Fatal("16G should fit 8G")
	}
	if st, err := l.tryAdmitCapacity(low, fits, false); err != nil || st != StandingWaiting {
		t.Fatalf("low jumped ahead of high: (%d, %v)", st, err)
	}
	if st, err := l.tryAdmitCapacity(high, fits, false); err != nil || st != StandingHolding {
		t.Fatalf("high not admitted when capacity returned: (%d, %v)", st, err)
	}
	// Now low is head of queue and fits.
	if st, err := l.tryAdmitCapacity(low, fits, false); err != nil || st != StandingHolding {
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
