// Copyright 2026 The cv Authors
// SPDX-License-Identifier: Apache-2.0

package cv

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// A rule that needs both a pool and machine capacity keeps its place in
// the pool's queue while capacity is short (cv job 7275, 2026-12-22). That
// job, [pool: lab] with cpu=6, waited 96 minutes while 12 later lab jobs ran
// first: it watched the pool from outside the queue, took capacity whenever
// lab looked free, and lost lab to a queued waiter each time.
//
// Here lab is busy when the rule arrives, and later lab jobs arrive behind
// it at priority 0 and 5. Lab is then released while capacity is still
// short. The rule must hold the head of lab's queue against later arrivals
// of its own priority until capacity returns, and then run before them.
// Later priority-5 arrivals may go first: they outrank it.
func TestAPoolRuleWithNeedsKeepsItsPlaceWhileCapacityIsShort(t *testing.T) {
	state := t.TempDir()
	t.Setenv("CV_STATE_HOME", state)
	t.Setenv("CV_CONFIG_HOME", t.TempDir())

	dir := t.TempDir()
	// The need is every core this machine has: the largest the parser
	// accepts, and one a half-loaded reading cannot meet, whatever the
	// runner's size.
	needCPU := max(1, runtime.NumCPU())
	shortCPU := float64(needCPU) / 2
	ampleCPU := float64(needCPU) * 2
	cvfile := fmt.Sprintf("!device-test [pool: lab] [needs: cpu=%d]:\n    true\n", needCPU)
	writeFile(t, filepath.Join(dir, "cvfile"), cvfile)
	old, _ := os.Getwd()
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	defer os.Chdir(old)
	f, err := Parse(strings.NewReader(cvfile))
	if err != nil {
		t.Fatal(err)
	}
	bs := &BuildState{Targets: map[string]*TargetState{}}
	g, err := BuildGraph(f, NewVars(), bs, nil)
	if err != nil {
		t.Fatal(err)
	}

	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	// Someone has lab when the rule arrives.
	first, err := l.Acquire(&AcquireArgs{LeaseRequest: LeaseRequest{Pool: "lab", Owner: "first"}, Size: 1})
	if err != nil {
		t.Fatal(err)
	}

	src := &fakeCapacitySource{reading: CapacityReading{Available: true, FreeCPU: shortCPU, FreeMem: 1 << 34, FreeDisk: 1 << 40}}
	e := NewExecutor(g, bs, NewVars(), &ExecutorArgs{CapacitySource: src})
	defer e.Close()
	built := make(chan error, 1)
	go func() { built <- e.Build("device-test") }()
	time.Sleep(time.Second)

	// Later lab jobs, without needs, each holding lab for a moment.
	type later struct {
		owner    string
		priority int
	}
	var arrivals []later
	for i := range 4 {
		arrivals = append(arrivals, later{fmt.Sprintf("later-p0-%d", i), 0})
		if i < 3 {
			arrivals = append(arrivals, later{fmt.Sprintf("later-p5-%d", i), 5})
		}
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(arrivals))
	for _, a := range arrivals {
		wg.Add(1)
		go func() {
			defer wg.Done()
			lease, err := l.Acquire(&AcquireArgs{LeaseRequest: LeaseRequest{Pool: "lab", Owner: a.owner, Priority: a.priority}, Size: 1})
			if err != nil {
				errs <- err
				return
			}
			time.Sleep(100 * time.Millisecond)
			errs <- lease.Release()
		}()
		time.Sleep(30 * time.Millisecond)
	}

	// Lab frees while capacity is still short; capacity returns later,
	// long enough after for every later job to have run if it could.
	if err := first.Release(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	src.Set(CapacityReading{Available: true, FreeCPU: ampleCPU, FreeMem: 1 << 34, FreeDisk: 1 << 40})

	select {
	case err := <-built:
		if err != nil {
			t.Fatalf("build: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the rule never ran")
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}

	// Read who held lab, in admission order.
	db, err := sql.Open(ledgerDriver, filepath.Join(state, ledgerFileName))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query(`SELECT owner, admitted_at FROM lease WHERE pool = 'lab' AND admitted_at IS NOT NULL`)
	if err != nil {
		t.Fatal(err)
	}
	type admission struct {
		owner string
		at    time.Time
	}
	var order []admission
	for rows.Next() {
		var owner, at string
		if err := rows.Scan(&owner, &at); err != nil {
			t.Fatal(err)
		}
		ts, err := time.Parse(time.RFC3339Nano, at)
		if err != nil {
			t.Fatal(err)
		}
		order = append(order, admission{owner, ts})
	}
	rows.Close()
	sort.Slice(order, func(i, j int) bool { return order[i].at.Before(order[j].at) })
	var names []string
	ruleAt := -1
	for i, a := range order {
		names = append(names, a.owner)
		if strings.HasPrefix(a.owner, "device-test") {
			if ruleAt >= 0 {
				t.Errorf("the rule took lab twice: %v", names)
			}
			ruleAt = i
		}
	}
	if ruleAt < 0 {
		t.Fatalf("the rule never held lab: %v", names)
	}
	t.Logf("lab order: %v", names)
	for _, a := range order[:ruleAt] {
		if strings.HasPrefix(a.owner, "later-p0-") {
			t.Fatalf("later arrival %s of the rule's own priority took lab before it; lab order: %v", a.owner, names)
		}
	}

	// Bounded retries: the rule waited for capacity once, not once per
	// time lab looked free (7275 took capacity six times).
	var capWaits int
	if err := db.QueryRow(`SELECT COUNT(id) FROM lease WHERE pool = ? AND owner LIKE 'device-test%'`, capacityPoolName).Scan(&capWaits); err != nil {
		t.Fatal(err)
	}
	if capWaits > 2 {
		t.Errorf("the rule joined the capacity queue %d times, want at most 2", capWaits)
	}
}

// A waiter that leaves the capacity queue and comes back, because its pool
// was not ready for it or its row lapsed, rejoins with the time it first
// arrived: a later arrival it had out-waited does not pass it.
func TestACapacityWaiterThatRejoinsKeepsItsAging(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	src := &fakeCapacitySource{reading: CapacityReading{Available: true, FreeCPU: 2}}
	w := l.newCapacityWaiter(&AcquireCapacityArgs{
		LeaseRequest: LeaseRequest{Owner: "early"},
		Needs:        CapacityNeeds{CPUCores: 6},
		Source:       src,
	})
	if lease, err := w.visit(); lease != nil || err != nil {
		t.Fatalf("first visit = (%v, %v), want waiting", lease, err)
	}
	clock.up += 10 * time.Minute
	if err := w.leave(); err != nil {
		t.Fatal(err)
	}
	later := enqueue(t, l, capacityPoolName, 5)
	if lease, err := w.visit(); lease != nil || err != nil {
		t.Fatalf("rejoining visit = (%v, %v), want waiting", lease, err)
	}
	queue, err := l.Queue(capacityPoolName)
	if err != nil {
		t.Fatal(err)
	}
	if len(queue) != 2 || queue[0] != w.id || queue[1] != later {
		t.Fatalf("capacity queue = %v, want the rejoined waiter %d (10 min of aging) before later priority-5 arrival %d", queue, w.id, later)
	}
}

// A pool waiter whose lease lapsed (its process stalled past the term)
// rejoins with its first arrival time, so a waiter that came after it does
// not take its place.
func TestAPoolWaiterWhoseLeaseLapsedKeepsItsPlace(t *testing.T) {
	clock := newFakeClock()
	l := testLedger(t, clock)
	holder := hold(t, l, "lab")
	var later int64
	sleeps := 0
	l.sleep = func(d time.Duration) {
		sleeps++
		switch sleeps {
		case 1:
			// The waiter stalls for over a minute. The holder is kept,
			// and a later waiter of the same priority arrives.
			clock.up += time.Minute + time.Second
			if held, _, err := l.Reclaim(holder, 1); err != nil || !held {
				t.Fatalf("reclaiming the holder = (%v, %v)", held, err)
			}
			later = enqueue(t, l, "lab", 0)
		case 2:
			if err := l.End(holder); err != nil {
				t.Fatal(err)
			}
		case 50:
			t.Fatalf("the waiter was not admitted after the holder left; queue order put later waiter %d first", later)
		}
		clock.up += d
	}
	lease, err := l.Acquire(&AcquireArgs{LeaseRequest: LeaseRequest{Pool: "lab", Owner: "stalled"}, Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer lease.Release()
	if q, _ := l.Queue("lab"); len(q) != 1 || q[0] != later {
		t.Fatalf("lab queue = %v, want only the later waiter %d", q, later)
	}
}

// Waiting for a pool reserves no capacity: a pool+needs waiter is in the
// pool's queue, not the capacity queue, while the pool is busy.
func TestWaitingForAPoolReservesNoCapacity(t *testing.T) {
	t.Setenv("CV_STATE_HOME", t.TempDir())
	l, err := OpenLedger("")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	busy, err := l.Acquire(&AcquireArgs{LeaseRequest: LeaseRequest{Pool: "lab", Owner: "busy"}, Size: 1})
	if err != nil {
		t.Fatal(err)
	}
	src := &fakeCapacitySource{reading: CapacityReading{Available: true, FreeCPU: 8, FreeMem: 1 << 34}}
	type got struct {
		pool, cap *Lease
		err       error
	}
	done := make(chan got, 1)
	go func() {
		p, c, err := l.AcquirePoolWithCapacity(&AcquirePoolWithCapacityArgs{
			Pool:     AcquireArgs{LeaseRequest: LeaseRequest{Pool: "lab", Owner: "both"}, Size: 1},
			Capacity: AcquireCapacityArgs{LeaseRequest: LeaseRequest{Owner: "both"}, Needs: CapacityNeeds{CPUCores: 6}, Source: src},
		})
		done <- got{p, c, err}
	}()
	time.Sleep(time.Second)
	labQ, _ := l.Queue("lab")
	capQ, _ := l.Queue(capacityPoolName)
	capHolders, _ := l.Holders(capacityPoolName)
	if len(labQ) != 1 || len(capQ) != 0 || len(capHolders) != 0 {
		t.Fatalf("while lab is busy: lab queue %v, capacity queue %v, capacity holders %v; want one lab waiter and nothing in capacity", labQ, capQ, capHolders)
	}
	if err := busy.Release(); err != nil {
		t.Fatal(err)
	}
	select {
	case g := <-done:
		if g.err != nil {
			t.Fatal(g.err)
		}
		g.pool.Release()
		g.cap.Release()
	case <-time.After(10 * time.Second):
		t.Fatal("not admitted once lab was free and capacity fit")
	}
}

type scriptedCapacitySource struct{ readings []CapacityReading }

func (s *scriptedCapacitySource) Endpoint() string { return "http://fake-loadmon" }
func (s *scriptedCapacitySource) Read() (CapacityReading, error) {
	r := s.readings[0]
	if len(s.readings) > 1 {
		s.readings = s.readings[1:]
	}
	return r, nil
}

// A missed loadmon reading is not reported as an outage. The waiter says
// loadmon is unavailable once admission falls back to host load, and says
// once when loadmon readings return.
func TestLoadmonOutageIsReportedWhenTheFallbackStartsAndOnRecovery(t *testing.T) {
	l := testLedger(t, newFakeClock())
	missed := CapacityReading{Available: false}
	host := CapacityReading{Available: true, FromHost: true, FreeCPU: 1}
	loadmon := CapacityReading{Available: true, FreeCPU: 1}
	src := &scriptedCapacitySource{readings: []CapacityReading{missed, missed, missed, host, host, loadmon, loadmon}}
	var events []string
	w := l.newCapacityWaiter(&AcquireCapacityArgs{
		LeaseRequest: LeaseRequest{Owner: "test"},
		Needs:        CapacityNeeds{CPUCores: 6},
		Source:       src,
		Unavailable:  func(string) { events = append(events, "unavailable") },
		Recovered:    func(string) { events = append(events, "recovered") },
	})
	var want []string
	for i, after := range []string{"", "", "", "unavailable", "", "recovered", ""} {
		if lease, err := w.visit(); lease != nil || err != nil {
			t.Fatalf("visit %d = (%v, %v), want waiting", i, lease, err)
		}
		if after != "" {
			want = append(want, after)
		}
		if strings.Join(events, ",") != strings.Join(want, ",") {
			t.Fatalf("after visit %d: events %v, want %v", i, events, want)
		}
	}

	// The source marks the fallback itself, even when host load cannot be
	// measured either.
	now := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	mc := newMachineCapacity(&scriptedCapacitySource{readings: []CapacityReading{missed}},
		func() CapacityReading { return CapacityReading{Available: false} },
		func() time.Time { return now }, time.Minute, 30*time.Second)
	if r, _ := mc.Read(); r.FromHost {
		t.Fatal("first missed reading already reported as the host fallback")
	}
	now = now.Add(31 * time.Second)
	if r, _ := mc.Read(); !r.FromHost {
		t.Fatal("no host fallback after 31 s without a loadmon reading")
	}
}
