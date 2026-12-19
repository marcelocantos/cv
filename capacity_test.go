// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"sync"
	"testing"
	"time"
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

func TestFitsRefusesWorkWithoutACapacityReading(t *testing.T) {
	needs, _ := ParseCapacityNeeds("cpu=4")
	ok, reason := CapacityReading{Available: false}.Fits(needs)
	if ok {
		t.Fatal("unavailable reading admitted cpu=4")
	}
	if reason != waitingForCapacityReading {
		t.Fatalf("reason = %q, want %q", reason, waitingForCapacityReading)
	}
}

func TestAcquireCapacityWaitsWhenLoadmonUnavailable(t *testing.T) {
	l := testLedger(t, newFakeClock())
	src := &fakeCapacitySource{reading: CapacityReading{Available: false}}
	needs, _ := ParseCapacityNeeds("cpu=4")

	done := make(chan *Lease, 1)
	errc := make(chan error, 1)
	go func() {
		lease, err := l.AcquireCapacity(&AcquireCapacityArgs{
			LeaseRequest: LeaseRequest{Owner: "test"},
			Needs:        needs,
			Source:       src,
		})
		if err != nil {
			errc <- err
			return
		}
		done <- lease
	}()

	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		select {
		case lease := <-done:
			lease.Release()
			t.Fatal("admitted work with no capacity reading")
		case err := <-errc:
			t.Fatal(err)
		default:
			time.Sleep(20 * time.Millisecond)
		}
	}

	src.Set(CapacityReading{Available: true, FreeCPU: 8})
	select {
	case lease := <-done:
		lease.Release()
	case err := <-errc:
		t.Fatal(err)
	case <-time.After(2 * time.Second):
		t.Fatal("did not admit after a reading returned")
	}
}

func TestStaleReadingIsNotUsed(t *testing.T) {
	now := time.Now()
	src := newMachineCapacity(
		&fakeCapacitySource{reading: CapacityReading{
			Available: true, FreeCPU: 16, Age: 31 * time.Second, TakenAt: now,
		}},
		func() CapacityReading { return CapacityReading{Available: false} },
		func() time.Time { return now },
		30*time.Second,
		time.Hour, // stay in the wait, do not fall back
	)
	got, err := src.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got.Available {
		t.Fatal("stale reading was treated as available")
	}
	needs, _ := ParseCapacityNeeds("cpu=4")
	if ok, _ := got.Fits(needs); ok {
		t.Fatal("stale reading admitted cpu=4")
	}
}

func TestFallbackHostLoadAdmitsWhenItFits(t *testing.T) {
	now := time.Now()
	src := newMachineCapacity(
		&fakeCapacitySource{reading: CapacityReading{Available: false}},
		func() CapacityReading {
			return CapacityReading{Available: true, FreeCPU: 8, FromHost: true, TakenAt: now}
		},
		func() time.Time { return now },
		30*time.Second,
		0,
	)
	got, err := src.Read()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Available || !got.FromHost {
		t.Fatalf("fallback reading = %+v, want available host reading", got)
	}
	needs, _ := ParseCapacityNeeds("cpu=4")
	if ok, reason := got.Fits(needs); !ok {
		t.Fatalf("host reading with 8 free cores refused cpu=4: %s", reason)
	}

	tight := newMachineCapacity(
		&fakeCapacitySource{reading: CapacityReading{Available: false}},
		func() CapacityReading {
			return CapacityReading{Available: true, FreeCPU: 0.2, FromHost: true, TakenAt: now}
		},
		func() time.Time { return now },
		30*time.Second,
		0,
	)
	got, err = tight.Read()
	if err != nil {
		t.Fatal(err)
	}
	if ok, _ := got.Fits(needs); ok {
		t.Fatal("host reading with 0.2 free cores admitted cpu=4")
	}
}

func TestLoadmonDownWaitsBeforeFallback(t *testing.T) {
	now := time.Now()
	clock := now
	src := newMachineCapacity(
		&fakeCapacitySource{reading: CapacityReading{Available: false}},
		func() CapacityReading {
			return CapacityReading{Available: true, FreeCPU: 16, FromHost: true}
		},
		func() time.Time { return clock },
		30*time.Second,
		30*time.Second,
	)
	got, err := src.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got.Available {
		t.Fatal("fell back immediately; want waiting for a capacity reading")
	}
	clock = now.Add(31 * time.Second)
	got, err = src.Read()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Available || !got.FromHost {
		t.Fatalf("after fallback delay reading = %+v, want host reading", got)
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

func TestStarvedNoteOnAFailedJob(t *testing.T) {
	st := &JobStatus{
		State: JobFailed,
		Impatience: &JobImpatience{
			Use: &RunUse{Wall: 13 * time.Minute, CPU: 19 * time.Minute, Cores: 16, Load: 223},
		},
	}
	if got := starvedNote(st); got != "starved" {
		t.Fatalf("starvedNote = %q, want starved", got)
	}
	st.Impatience.Use.Load = 4
	if got := starvedNote(st); got != "" {
		t.Fatalf("idle failure starvedNote = %q, want empty", got)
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
