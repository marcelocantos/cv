// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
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
	n, err := ParseCapacityNeeds("mem=512M cpu=1 disk=1G")
	if err != nil {
		t.Fatalf("ParseCapacityNeeds: %v", err)
	}
	if n.MemBytes != 512*1024*1024 {
		t.Errorf("MemBytes = %d, want 512 MiB", n.MemBytes)
	}
	if n.CPUCores != 1 {
		t.Errorf("CPUCores = %v, want 1", n.CPUCores)
	}
	if n.DiskBytes != 1024*1024*1024 {
		t.Errorf("DiskBytes = %d, want 1 GiB", n.DiskBytes)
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
	needs := CapacityNeeds{MemBytes: 8 * gib}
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
	needs := CapacityNeeds{CPUCores: 4}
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
	needs := CapacityNeeds{CPUCores: 4}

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
	case <-time.After(testWaitLimit):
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
	needs := CapacityNeeds{CPUCores: 4}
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
	needs := CapacityNeeds{CPUCores: 4}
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
	needs := CapacityNeeds{CPUCores: 4}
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
	needs := CapacityNeeds{CPUCores: 4}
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
			Use: &RunUse{Wall: 13 * time.Minute, CPU: 19 * time.Minute, Cores: 16, BusyPct: 95},
		},
	}
	if got := starvedNote(st); got != "starved" {
		t.Fatalf("starvedNote = %q, want starved", got)
	}
	st.Impatience.Use.BusyPct = 20
	st.Impatience.Use.Load = 223
	if got := starvedNote(st); got != "" {
		t.Fatalf("load-average-only starvedNote = %q, want empty", got)
	}
	st.Impatience.Use = &RunUse{Wall: 13 * time.Minute, CPU: 15 * 13 * time.Minute, Cores: 16, BusyPct: 95}
	if got := starvedNote(st); got != "" {
		t.Fatalf("self-saturating starvedNote = %q, want empty", got)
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
		{"oldest grant predates uptime", 6, []capacityGrant{
			g(4, 8),
			{Needs: CapacityNeeds{CPUCores: 4}, Free: CapacityReading{Available: true, FreeCPU: 4}, GrantedUpMS: 20},
		}, 0},
		{"baseline is the first admitted, not the lowest id", 6, []capacityGrant{
			{Needs: CapacityNeeds{CPUCores: 4}, Free: CapacityReading{Available: true, FreeCPU: 4}, GrantedUpMS: 20},
			{Needs: CapacityNeeds{CPUCores: 4}, Free: CapacityReading{Available: true, FreeCPU: 8}, GrantedUpMS: 10},
		}, 0},
	} {
		got := unclaimed(CapacityReading{Available: true, FreeCPU: tc.now}, tc.grants).FreeCPU
		if got != tc.want {
			t.Errorf("%s: unclaimed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func enqueueNeeds(t *testing.T, l *Ledger, priority int, needs CapacityNeeds) int64 {
	t.Helper()
	id, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Priority: priority, Owner: "job", Needs: needs})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func advanceRenewing(t *testing.T, l *Ledger, clock *fakeClock, d time.Duration, ids ...int64) {
	t.Helper()
	left := d
	for left > 0 {
		step := leaseRenewAfter
		if step > left {
			step = left
		}
		clock.up += step
		clock.wall = clock.wall.Add(step)
		left -= step
		for _, id := range ids {
			held, _, err := l.Renew(id, clock.up+leaseTTL)
			if err != nil {
				t.Fatal(err)
			}
			if !held {
				t.Fatalf("lease %d lapsed while advancing the clock", id)
			}
		}
	}
}

func TestBackfillAdmitsALaterWaiterThatFits(t *testing.T) {
	l := testLedger(t, newFakeClock())
	headNeeds := CapacityNeeds{CPUCores: 6}
	smallNeeds := CapacityNeeds{CPUCores: 2}
	head := enqueueNeeds(t, l, 0, headNeeds)
	small := enqueueNeeds(t, l, 0, smallNeeds)
	reading := CapacityReading{Available: true, FreeCPU: 4}
	if st, _, err := l.tryAdmitCapacity(head, reading, headNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("head cpu=6 against 4 free: (%d, %v), want waiting", st, err)
	}
	if st, _, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("later cpu=2 should pass a head that does not fit: (%d, %v)", st, err)
	}
}

func TestLaterWaiterBackfillsUntilTheHeadHasWaitedTenMinutes(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holderNeeds := CapacityNeeds{CPUCores: 2}
	holder := enqueueNeeds(t, l, 0, holderNeeds)
	admitReading := CapacityReading{Available: true, FreeCPU: 6}
	reading := CapacityReading{Available: true, FreeCPU: 4}
	if st, _, err := l.tryAdmitCapacity(holder, admitReading, holderNeeds); err != nil || st != StandingHolding {
		t.Fatalf("holder: (%d, %v)", st, err)
	}
	headNeeds := CapacityNeeds{CPUCores: 6}
	smallNeeds := CapacityNeeds{CPUCores: 2}
	head := enqueueNeeds(t, l, 0, headNeeds)
	small := enqueueNeeds(t, l, 0, smallNeeds)
	if st, _, err := l.tryAdmitCapacity(head, reading, headNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("head: (%d, %v), want waiting", st, err)
	}
	if st, _, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("before the drain, a later waiter that fits should pass: (%d, %v)", st, err)
	}
}

func TestHeadDrainsTheMachineAfterTenMinutes(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holderNeeds := CapacityNeeds{CPUCores: 6}
	holder := enqueueNeeds(t, l, 0, holderNeeds)
	reading := CapacityReading{Available: true, FreeCPU: 2.6}
	if st, _, err := l.tryAdmitCapacity(holder, CapacityReading{Available: true, FreeCPU: 8}, holderNeeds); err != nil || st != StandingHolding {
		t.Fatalf("holder: (%d, %v)", st, err)
	}
	headNeeds := CapacityNeeds{CPUCores: 8}
	smallNeeds := CapacityNeeds{CPUCores: 2}
	head := enqueueNeeds(t, l, 0, headNeeds)
	small := enqueueNeeds(t, l, 0, smallNeeds)
	if st, _, err := l.tryAdmitCapacity(head, reading, headNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("head: (%d, %v), want waiting", st, err)
	}
	if st, _, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("before the drain a fitting waiter should pass: (%d, %v)", st, err)
	}
	if err := l.End(small); err != nil {
		t.Fatal(err)
	}
	small = enqueueNeeds(t, l, 0, smallNeeds)
	advanceRenewing(t, l, clock, capacityHeadDrainAfter, holder, head, small)
	if st, reason, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("after 10 min later waiters must wait so the machine drains: (%d, %q, %v)", st, reason, err)
	}
}

func TestUnknownHeadDrainsAfterTenMinutesWhenHoldersRemain(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holderNeeds := CapacityNeeds{CPUCores: 2}
	holder := enqueueNeeds(t, l, 0, holderNeeds)
	reading := CapacityReading{Available: true, FreeCPU: 4}
	if st, _, err := l.tryAdmitCapacity(holder, CapacityReading{Available: true, FreeCPU: 8}, holderNeeds); err != nil || st != StandingHolding {
		t.Fatalf("holder: (%d, %v)", st, err)
	}
	head, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Owner: "old-binary"})
	if err != nil {
		t.Fatal(err)
	}
	smallNeeds := CapacityNeeds{CPUCores: 2}
	small := enqueueNeeds(t, l, 0, smallNeeds)
	if st, _, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("unknown head before the drain: later waiter should pass: (%d, %v)", st, err)
	}
	if err := l.End(small); err != nil {
		t.Fatal(err)
	}
	small = enqueueNeeds(t, l, 0, smallNeeds)
	advanceRenewing(t, l, clock, capacityHeadDrainAfter, holder, head, small)
	if st, reason, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("unknown head after 10 min with holders: later waiter standing (%d, %q, %v), want waiting", st, reason, err)
	}
}

func TestUnknownHeadNeedsDoNotBlockAFittingWaiter(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	head, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Owner: "old-binary"})
	if err != nil {
		t.Fatal(err)
	}
	smallNeeds := CapacityNeeds{CPUCores: 2}
	small := enqueueNeeds(t, l, 0, smallNeeds)
	reading := CapacityReading{Available: true, FreeCPU: 16}
	if head == 0 {
		t.Fatal("missing unknown head")
	}
	if st, _, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("unknown head needs before the drain: later waiter should pass: (%d, %v)", st, err)
	}
}

func TestUnknownHeadDrainsAfterTenMinutesWithNoHolders(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	head, err := l.Enqueue(&LeaseRequest{Pool: capacityPoolName, Owner: "old-binary"})
	if err != nil {
		t.Fatal(err)
	}
	smallNeeds := CapacityNeeds{CPUCores: 2}
	small := enqueueNeeds(t, l, 0, smallNeeds)
	reading := CapacityReading{Available: true, FreeCPU: 16}
	advanceRenewing(t, l, clock, capacityHeadDrainAfter, head, small)
	if st, reason, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("unknown head after 10 min: later waiter standing (%d, %q, %v), want waiting", st, reason, err)
	}
}

func TestCapacityWaiterSnapshotNamesItsBinary(t *testing.T) {
	l := testLedger(t, newFakeClock())
	id := enqueueNeeds(t, l, 0, CapacityNeeds{CPUCores: 2})
	snaps, err := l.PoolSnapshots(nil)
	if err != nil {
		t.Fatal(err)
	}
	var got string
	for _, s := range snaps {
		if s.Name != capacityPoolName {
			continue
		}
		for _, w := range s.Waiters {
			if w.ID == id {
				got = w.Binary
			}
		}
	}
	if got == "" {
		t.Fatal("capacity waiter snapshot has no binary")
	}
	if !strings.Contains(got, "@") {
		t.Fatalf("capacity waiter binary = %q, want path@version so old and new waiters differ", got)
	}
}

func TestGiveBackStartsANewCapacityWait(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	needs := CapacityNeeds{CPUCores: 2}
	id := enqueueNeeds(t, l, 0, needs)
	advanceRenewing(t, l, clock, capacityHeadDrainAfter, id)
	if st, _, err := l.tryAdmitCapacity(id, CapacityReading{Available: true, FreeCPU: 2}, needs); err != nil || st != StandingHolding {
		t.Fatalf("grant before give-back: %v, %v", st, err)
	}
	if err := l.End(id); err != nil {
		t.Fatal(err)
	}
	clock.up += 5 * time.Second
	clock.wall = clock.wall.Add(5 * time.Second)
	enqueueNeeds(t, l, 0, needs)
	small := CapacityNeeds{CPUCores: 1}
	next := enqueueNeeds(t, l, 0, small)
	if st, reason, err := l.tryAdmitCapacity(next, CapacityReading{Available: true, FreeCPU: 1}, small); err != nil || st != StandingHolding {
		t.Fatalf("old drain carried over to new wait: %v, %q, %v", st, reason, err)
	}
}

func TestOutsideLoadCannotFreezeBackfill(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	headNeeds := CapacityNeeds{CPUCores: 6}
	smallNeeds := CapacityNeeds{CPUCores: 2}
	head := enqueueNeeds(t, l, 0, headNeeds)
	small := enqueueNeeds(t, l, 0, smallNeeds)
	reading := CapacityReading{Available: true, FreeCPU: 4}
	if st, _, err := l.tryAdmitCapacity(head, reading, headNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("head: (%d, %v)", st, err)
	}
	if st, _, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("0 holders before the drain: later waiter should backfill: (%d, %v)", st, err)
	}
	if err := l.End(small); err != nil {
		t.Fatal(err)
	}
	small = enqueueNeeds(t, l, 0, smallNeeds)
	advanceRenewing(t, l, clock, capacityHeadDrainAfter+time.Second, head, small)
	if st, reason, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("0 holders after the drain: later waiter standing (%d, %q, %v), want waiting", st, reason, err)
	}
	advanceRenewing(t, l, clock, 30*time.Second, head, small)
	if st, reason, err := l.tryAdmitCapacity(small, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("outside load froze backfill: %v, %q, %v", st, reason, err)
	}
	next := enqueueNeeds(t, l, 0, smallNeeds)
	if st, reason, err := l.tryAdmitCapacity(next, reading, smallNeeds); err != nil || st != StandingHolding {
		t.Fatalf("first backfill restarted the drain: %v, %q, %v", st, reason, err)
	}
}

func TestLongLivedHolderCannotFreezeBackfill(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	small := CapacityNeeds{CPUCores: 1}
	holder := enqueueNeeds(t, l, 0, small)
	reading := CapacityReading{Available: true, FreeCPU: 4}
	if st, _, err := l.tryAdmitCapacity(holder, reading, small); err != nil || st != StandingHolding {
		t.Fatalf("holder: %v, %v", st, err)
	}
	head := enqueueNeeds(t, l, 0, CapacityNeeds{CPUCores: 8})
	next := enqueueNeeds(t, l, 0, small)
	advanceRenewing(t, l, clock, 31*time.Minute, holder, head, next)
	if st, reason, err := l.tryAdmitCapacity(next, reading, small); err != nil || st != StandingHolding {
		t.Fatalf("no escape with a long-running holder: %v, %q, %v", st, reason, err)
	}
	later := enqueueNeeds(t, l, 0, small)
	advanceRenewing(t, l, clock, 10*time.Minute, holder, head, next, later)
	if st, reason, err := l.tryAdmitCapacity(later, reading, small); err != nil || st != StandingWaiting {
		t.Fatalf("head not protected again: %v, %q, %v", st, reason, err)
	}
}

func TestClaimExpiresAfterLoadHasShown(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	needs := CapacityNeeds{CPUCores: 6}
	id := enqueueNeeds(t, l, 0, needs)
	admitReading := CapacityReading{Available: true, FreeCPU: 8}
	if st, _, err := l.tryAdmitCapacity(id, admitReading, needs); err != nil || st != StandingHolding {
		t.Fatalf("admit: (%d, %v)", st, err)
	}
	nextNeeds := CapacityNeeds{CPUCores: 3}
	next := enqueueNeeds(t, l, 0, nextNeeds)
	// Outside load fell: 5.6 free, but the 6-core claim still hides it.
	hidden := CapacityReading{Available: true, FreeCPU: 5.6}
	if st, _, err := l.tryAdmitCapacity(next, hidden, nextNeeds); err != nil || st != StandingWaiting {
		t.Fatalf("fresh claim should still count: (%d, %v)", st, err)
	}
	advanceRenewing(t, l, clock, capacityClaimTTL(), id, next)
	if st, _, err := l.tryAdmitCapacity(next, hidden, nextNeeds); err != nil || st != StandingHolding {
		t.Fatalf("expired claim should not hide 5.6 free cores: (%d, %v)", st, err)
	}
}

func TestClaimTTLIsConfigurable(t *testing.T) {
	t.Setenv(capacityClaimTTLEnv, "30s")
	if got := capacityClaimTTL(); got != 30*time.Second {
		t.Fatalf("capacityClaimTTL = %s, want 30s", got)
	}
}

func TestSeveralSmallJobsThatFitAreAdmittedTogether(t *testing.T) {
	l := testLedger(t, newFakeClock())
	needs := CapacityNeeds{CPUCores: 1}
	reading := CapacityReading{Available: true, FreeCPU: 8, FreeMem: 16 << 30}
	var ids []int64
	for range 4 {
		ids = append(ids, enqueueNeeds(t, l, 0, needs))
	}
	holding := 0
	for _, id := range ids {
		st, _, err := l.tryAdmitCapacity(id, reading, needs)
		if err != nil {
			t.Fatal(err)
		}
		if st == StandingHolding {
			holding++
		}
	}
	if holding != 4 {
		t.Fatalf("%d of 4 cpu=1 jobs admitted together, want 4 (sys:capacity is not a size-1 lock)", holding)
	}
	snaps, err := l.PoolSnapshots(nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range snaps {
		if s.Name == capacityPoolName && s.Size == 1 {
			t.Fatal("sys:capacity reported size 1")
		}
	}
}

func TestImpossibleNeedIsRejected(t *testing.T) {
	tooMany := runtime.NumCPU() + 16
	_, err := ParseCapacityNeeds(fmt.Sprintf("cpu=%d", tooMany))
	if err == nil {
		t.Fatalf("cpu=%d on %d cores was accepted", tooMany, runtime.NumCPU())
	}
}

// waitForLoadmon lets a slow reply from a test's fake loadmon arrive: the
// product's bound would turn it into no reading.
func waitForLoadmon(t *testing.T) {
	old := loadmonHTTPTimeout
	t.Cleanup(func() { loadmonHTTPTimeout = old })
	loadmonHTTPTimeout = testWaitLimit
}

func TestNullSampleAgeIsNoReading(t *testing.T) {
	waitForLoadmon(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/pressure":
			fmt.Fprint(w, `{"level":"ok","cpu":{"percent":0},"memory":{"percent":10,"free_bytes":16000000000},"disk":{"free_bytes":100000000000}}`)
		case "/v1/health":
			fmt.Fprint(w, `{"state":"empty","sample_age_seconds":null}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	src := &loadmonSource{baseURL: srv.URL, totalCPU: 16, totalMem: 32 << 30, client: srv.Client()}
	got, err := src.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got.Available {
		t.Fatal("null sample_age_seconds was treated as a reading")
	}
}

func TestFailedHealthIsNoReading(t *testing.T) {
	waitForLoadmon(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/pressure" {
			fmt.Fprint(w, `{"level":"ok","cpu":{"percent":10},"memory":{"percent":10,"free_bytes":16000000000},"disk":{"free_bytes":100000000000}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	src := &loadmonSource{baseURL: srv.URL, totalCPU: 16, totalMem: 32 << 30, client: srv.Client()}
	got, err := src.Read()
	if err != nil {
		t.Fatal(err)
	}
	if got.Available {
		t.Fatal("missing health was treated as a fresh reading")
	}
}

func TestFreshHealthAgeIsAReading(t *testing.T) {
	waitForLoadmon(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/pressure":
			fmt.Fprint(w, `{"level":"ok","cpu":{"percent":10},"memory":{"percent":10,"free_bytes":16000000000},"disk":{"free_bytes":100000000000}}`)
		case "/v1/health":
			_ = json.NewEncoder(w).Encode(map[string]any{"state": "ok", "sample_age_seconds": 1.0})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	src := &loadmonSource{baseURL: srv.URL, totalCPU: 16, totalMem: 32 << 30, client: srv.Client()}
	got, err := src.Read()
	if err != nil {
		t.Fatal(err)
	}
	if !got.Available {
		t.Fatal("fresh health age was not a reading")
	}
}

// A six-hour stream of 20-minute cpu=2 jobs must not keep a cpu=8 head
// from starting. After the head has waited capacityHeadDrainAfter, later
// waiters stop, running jobs finish, and the head starts. Worst case is
// the drain wait plus one small job's remaining run.
func TestSteadySmallJobsDoNotStarveALargeHead(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	const cores, outside = 12.0, 4.0
	smallNeeds := CapacityNeeds{CPUCores: 2}
	headNeeds := CapacityNeeds{CPUCores: 8}
	smallRun := 20 * time.Minute

	type holder struct {
		id   int64
		left time.Duration
	}
	var running []holder
	free := cores - outside
	live := func() []int64 {
		ids := make([]int64, 0, len(running)+8)
		for _, h := range running {
			ids = append(ids, h.id)
		}
		return ids
	}
	admit := func(id int64, needs CapacityNeeds) Standing {
		t.Helper()
		st, _, err := l.tryAdmitCapacity(id, CapacityReading{Available: true, FreeCPU: free}, needs)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}

	// Stagger the first jobs so one cpu=2 waiter can start just before
	// the drain and run a full 20 minutes after it.
	ends := []time.Duration{9 * time.Minute, 12 * time.Minute, 15 * time.Minute, 20 * time.Minute}
	for i, end := range ends {
		id := enqueueNeeds(t, l, 0, smallNeeds)
		if admit(id, smallNeeds) != StandingHolding {
			t.Fatalf("could not start filler %d", i)
		}
		running = append(running, holder{id, end})
		free -= smallNeeds.CPUCores
	}

	head := enqueueNeeds(t, l, 0, headNeeds)
	if admit(head, headNeeds) != StandingWaiting {
		t.Fatal("cpu=8 head started on a full machine")
	}

	var waiting []int64
	elapsed := time.Duration(0)
	step := time.Minute
	started := time.Duration(-1)
	for elapsed < 6*time.Hour {
		ids := append(live(), head)
		ids = append(ids, waiting...)
		advanceRenewing(t, l, clock, step, ids...)
		elapsed += step

		kept := running[:0]
		for _, h := range running {
			h.left -= step
			if h.left <= 0 {
				if err := l.End(h.id); err != nil {
					t.Fatal(err)
				}
				free += smallNeeds.CPUCores
				continue
			}
			kept = append(kept, h)
		}
		running = kept

		// A small waiter polls first on the last holder's exit, before
		// the monitor has reflected the release.
		if len(running) == 0 && len(waiting) > 0 {
			free -= smallNeeds.CPUCores
			if admit(waiting[0], smallNeeds) != StandingWaiting {
				t.Fatal("stale reading let a small job refill the machine")
			}
			free += smallNeeds.CPUCores
		}
		if admit(head, headNeeds) == StandingHolding {
			started = elapsed
			break
		}

		for len(waiting) < 4 {
			waiting = append(waiting, enqueueNeeds(t, l, 0, smallNeeds))
		}
		still := waiting[:0]
		for _, id := range waiting {
			if admit(id, smallNeeds) == StandingHolding {
				running = append(running, holder{id, smallRun})
				free -= smallNeeds.CPUCores
				continue
			}
			still = append(still, id)
		}
		waiting = still
	}
	if started < 0 {
		t.Fatal("cpu=8 head never started during a 6-hour stream of cpu=2 jobs")
	}
	bound := capacityHeadDrainAfter + smallRun
	if started > bound {
		t.Fatalf("cpu=8 head started at %s, want within %s", started, bound)
	}
	t.Logf("cpu=8 head started at %s (bound %s)", started, bound)
}
